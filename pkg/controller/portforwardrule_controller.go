package controller

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// PortForwardRuleReconciler reconciles PortForwardRule resources
type PortForwardRuleReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Router          routers.Router
	Config          *config.Config
	Recorder        record.EventRecorder
	RouterMutations *RouterMutationLock
}

// Reconcile implements the reconciliation logic for PortForwardRule resources
func (r *PortForwardRuleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx).WithValues("portforwardrule", req.NamespacedName)

	rule := &v1alpha1.PortForwardRule{}
	if err := r.Get(ctx, req.NamespacedName, rule); err != nil {
		if errors.IsNotFound(err) {
			// PortForwardRule deleted - clean up port forwards
			return r.handleRuleDeletion(ctx, req.NamespacedName)
		}
		logger.Error(err, "Failed to get PortForwardRule")
		return ctrl.Result{}, err
	}

	if !controllerutil.ContainsFinalizer(rule, config.FinalizerLabel) {
		if !rule.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		controllerutil.AddFinalizer(rule, config.FinalizerLabel)
		if err := r.Update(ctx, rule); err != nil {
			logger.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if !rule.DeletionTimestamp.IsZero() {
		return r.handleRuleDeletion(ctx, req.NamespacedName)
	}

	wasActive := rule.Status.Phase == v1alpha1.PhaseActive
	previousStatus := *rule.Status.DeepCopy()
	clearInactiveDestinationStatus(rule)

	if err := r.validateRule(ctx, rule); err != nil {
		logger.Error(err, "Rule validation failed")
		statusErr := r.updateRuleStatusWithRetryFrom(ctx, rule, v1alpha1.PhaseFailed, err.Error(), &previousStatus)
		if statusErr != nil {
			return ctrl.Result{}, stderrors.Join(err, statusErr)
		}
		return ctrl.Result{}, err
	}

	if err := r.reconcilePortForwardRule(ctx, rule); err != nil {
		if isGatewayTargetUnavailable(err) {
			logger.Info("Gateway target unavailable, holding current port forward rule", "error", err.Error())
			if statusErr := r.updateRuleStatusWithRetryFrom(ctx, rule, v1alpha1.PhasePending, err.Error(), &previousStatus); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: time.Minute * 5}, nil
		}
		// Check for special overlap error that needs backoff
		if stderrors.Is(err, ErrPortForwardOverlaps) {
			logger.Info("Port forward overlap detected, applying exponential backoff",
				"rule", rule.Name,
				"namespace", rule.Namespace)
			if statusErr := r.updateRuleStatusWithRetryFrom(ctx, rule, v1alpha1.PhaseFailed, "Port forward overlap conflict", &previousStatus); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: time.Minute * 5}, nil
		} else {
			// For any other error, apply a shorter backoff to prevent spam
			logger.Info("Port forward reconciliation failed, applying backoff",
				"rule", rule.Name,
				"namespace", rule.Namespace,
				"error", err.Error())
			if statusErr := r.updateRuleStatusWithRetryFrom(ctx, rule, v1alpha1.PhaseFailed, err.Error(), &previousStatus); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: time.Minute * 1}, nil
		}
	}

	if statusErr := r.updateRuleStatusWithRetryFrom(ctx, rule, v1alpha1.PhaseActive, "", &previousStatus); statusErr != nil {
		return ctrl.Result{}, statusErr
	}
	if !wasActive || portForwardRuleStateChanged(&previousStatus, &rule.Status) {
		if r.Recorder != nil {
			r.Recorder.Event(rule, corev1.EventTypeNormal, "RuleApplied",
				fmt.Sprintf("Port forwarding rule applied to router (ID: %s)", rule.Status.RouterRuleID))
		}
	}

	logger.V(1).Info("Successfully reconciled PortForwardRule")
	return ctrl.Result{RequeueAfter: time.Minute * 5}, nil
}

func portForwardRuleStateChanged(before, after *v1alpha1.PortForwardRuleStatus) bool {
	return before.RouterRuleID != after.RouterRuleID ||
		before.ExternalPorts != after.ExternalPorts ||
		before.ObservedGeneration != after.ObservedGeneration ||
		!reflect.DeepEqual(before.ServiceStatus, after.ServiceStatus) ||
		!reflect.DeepEqual(before.GatewayStatus, after.GatewayStatus)
}

// clearInactiveDestinationStatus drops status fields that belong to a destination
// mode no longer selected by the spec.
func clearInactiveDestinationStatus(rule *v1alpha1.PortForwardRule) {
	if rule.Spec.ServiceRef == nil {
		rule.Status.ServiceStatus = nil
	}
	if rule.Spec.GatewayRef == nil {
		rule.Status.GatewayStatus = nil
	}
}

// validateRule validates the PortForwardRule
func (r *PortForwardRuleReconciler) validateRule(ctx context.Context, rule *v1alpha1.PortForwardRule) error {
	if err := rule.ValidateCreate(); len(err) > 0 {
		return fmt.Errorf("validation failed: %v", err)
	}

	if rule.Spec.ServiceRef != nil {
		if validationErrs := rule.ValidateServiceExists(ctx, r.Client); len(validationErrs) > 0 {
			return fmt.Errorf("service validation failed: %v", validationErrs)
		}
	}

	conflictErrs := rule.ValidateCrossNamespacePortConflict(ctx, r.Client)
	if len(conflictErrs) == 0 {
		rule.Status.Conflicts = nil
		return nil
	}

	policy := rule.Spec.ConflictPolicy
	if policy == "" {
		policy = "warn"
	}
	if policy == "ignore" {
		rule.Status.Conflicts = nil
		return nil
	}

	severity := "Warning"
	if policy == "error" {
		severity = "Error"
	}
	now := metav1.Now()
	conflicts := make([]v1alpha1.PortConflict, 0, len(conflictErrs))
	for _, err := range conflictErrs {
		if err.Type != field.ErrorTypeForbidden {
			continue
		}
		conflicts = append(conflicts, v1alpha1.PortConflict{
			ConflictType: "PortConflict",
			Description:  err.Detail,
			Severity:     severity,
			Timestamp:    &now,
		})
	}
	if len(conflicts) == 0 {
		return nil
	}
	changed := !reflect.DeepEqual(rule.Status.Conflicts, conflicts)
	rule.Status.Conflicts = conflicts
	if policy == "warn" && changed && r.Recorder != nil {
		r.Recorder.Event(rule, corev1.EventTypeWarning, "PortConflict", conflicts[0].Description)
	}
	return fmt.Errorf("port conflict: %s", conflicts[0].Description)
}

// ErrPortForwardOverlaps signals that UniFi rejected a rule because it overlaps
// an existing one. Reconcile matches on the message and backs off rather than
// retrying immediately.
var ErrPortForwardOverlaps = fmt.Errorf("PortForwardOverlaps: requires backoff")

func routerRuleName(rule *v1alpha1.PortForwardRule, binding routerRuleBinding) string {
	return fmt.Sprintf("portforwardrule/%s/%s:%s", rule.Namespace, rule.Name, binding.DstPorts)
}

func routerRuleKey(name, protocol string, dst ports.Spec) string {
	return fmt.Sprintf("%s|%s|%s", name, strings.ToLower(protocol), dst)
}

func validRouterRuleSuffix(rest string) bool {
	portPart, suffix, hasSuffix := strings.Cut(rest, "/")
	if hasSuffix {
		switch suffix {
		case protocolTCP, protocolUDP, protocolBoth, routerProtocolBoth:
		default:
			return false
		}
	}
	_, err := ports.Parse(portPart)
	return err == nil
}

// ownsRouterRule reports whether name follows this PortForwardRule's naming
// scheme: "portforwardrule/{namespace}/{name}:<port-spec>" with an optional
// protocol suffix. Legacy "{namespace}/{name}:<port-spec>" names are also
// recognized so existing rules can be swept on update or deletion.
func ownsRouterRule(rule *v1alpha1.PortForwardRule, name string) bool {
	prefix := fmt.Sprintf("portforwardrule/%s/%s:", rule.Namespace, rule.Name)
	if rest, ok := strings.CutPrefix(name, prefix); ok {
		return validRouterRuleSuffix(rest)
	}
	rest, ok := strings.CutPrefix(name, fmt.Sprintf("%s/%s:", rule.Namespace, rule.Name))
	return ok && validRouterRuleSuffix(rest)
}

// reconcilePortForwardRule creates/updates the port forwarding rule on the router
func (r *PortForwardRuleReconciler) reconcilePortForwardRule(ctx context.Context, rule *v1alpha1.PortForwardRule) error {
	logger := ctrllog.FromContext(ctx)

	externalPorts, err := rule.Spec.ExternalPortSpec()
	if err != nil {
		return fmt.Errorf("invalid externalPort: %w", err)
	}

	resolved, err := r.destinationBindings(ctx, rule, externalPorts)
	if err != nil {
		return fmt.Errorf("failed to get destination: %w", err)
	}

	bindings, err := expandRouterRuleBindings(externalPorts, resolved.bindings)
	if err != nil {
		return fmt.Errorf("failed to expand destination bindings: %w", err)
	}

	protocolSuffix := false
	seenDstPorts := make(map[string]bool, len(bindings))
	for _, binding := range bindings {
		key := binding.DstPorts.String()
		if seenDstPorts[key] {
			protocolSuffix = true
			break
		}
		seenDstPorts[key] = true
	}

	srcIP := "any"
	if rule.Spec.SourceIPRestriction != nil && *rule.Spec.SourceIPRestriction != "" {
		srcIP = routers.NormalizeSourceIP(*rule.Spec.SourceIPRestriction)
	}

	planned := make([]routers.PortConfig, 0, len(bindings))
	desiredKeys := make(map[string]bool, len(bindings))
	for _, binding := range bindings {
		// UniFi keys rules by name, so rules that split across protocols on
		// the same external port have to include the protocol or they
		// would collide and each reconcile would rewrite the other.
		name := routerRuleName(rule, binding)
		if protocolSuffix {
			name = fmt.Sprintf("%s/%s", name, binding.Protocol)
		}

		routerRule := routers.PortConfig{
			Name:      name,
			Enabled:   rule.Spec.Enabled,
			Interface: rule.Spec.Interface,
			DstPort:   binding.DstPorts, // External port(s) (what users connect to)
			FwdPort:   binding.FwdPorts, // Internal port(s) (what the service listens on)
			SrcIP:     srcIP,
			DstIP:     binding.IP,
			Protocol:  binding.Protocol,
		}
		planned = append(planned, routerRule)
		desiredKeys[routerRuleKey(name, binding.Protocol, binding.DstPorts)] = true
	}

	ruleIDs := make([]string, 0, len(planned))
	err = r.RouterMutations.Do(ctx, func() error {
		existingRules, err := r.Router.ListAllPortForwards(ctx)
		if err != nil {
			return fmt.Errorf("failed to list router rules before apply: %w", err)
		}
		var staleIDs []string
		for _, existing := range existingRules {
			if existing == nil || !ownsRouterRule(rule, existing.Name) {
				continue
			}
			key := routerRuleKey(existing.Name, existing.Proto, ports.ParseOrEmpty(existing.DstPort))
			if desiredKeys[key] {
				continue
			}
			logger.Info("Deleting stale router rule",
				"routerRuleID", existing.ID,
				"name", existing.Name,
				"port", existing.DstPort,
				"protocol", existing.Proto)
			staleIDs = append(staleIDs, existing.ID)
		}
		for _, id := range staleIDs {
			if err := r.Router.DeletePortForwardByID(ctx, id); err != nil {
				return err
			}
		}

		for _, plannedRule := range planned {
			if err := r.applyRouterRuleLocked(ctx, rule, plannedRule.DstPort, plannedRule); err != nil {
				return err
			}
			ruleIDs = append(ruleIDs, plannedRule.Name)
		}
		return nil
	})
	if err != nil {
		return err
	}

	now := metav1.Now()
	ruleIDValue := strings.Join(ruleIDs, ",")
	newServiceStatus := (*v1alpha1.ServiceStatus)(nil)
	if rule.Spec.ServiceRef != nil {
		namespace := rule.Namespace
		if rule.Spec.ServiceRef.Namespace != nil {
			namespace = *rule.Spec.ServiceRef.Namespace
		}

		internal := make([]string, 0, len(resolved.bindings))
		for _, binding := range resolved.bindings {
			if len(resolved.bindings) > 1 {
				internal = append(internal, fmt.Sprintf("%s/%s", binding.Ports, binding.Protocol))
			} else {
				internal = append(internal, binding.Ports.String())
			}
		}

		newServiceStatus = &v1alpha1.ServiceStatus{
			Name:           rule.Spec.ServiceRef.Name,
			Namespace:      namespace,
			LoadBalancerIP: resolved.bindings[0].IP,
			ServicePort:    int32(resolved.bindings[0].Ports.Low()),
			ServicePorts:   strings.Join(internal, ","),
		}
	}
	var newGatewayStatus *v1alpha1.GatewayStatus
	if rule.Spec.GatewayRef != nil {
		newGatewayStatus = resolved.gatewayStatus
	}

	stateChanged := rule.Status.RouterRuleID != ruleIDValue ||
		rule.Status.ExternalPorts != externalPorts.String() ||
		rule.Status.ObservedGeneration != rule.Generation ||
		!reflect.DeepEqual(rule.Status.ServiceStatus, newServiceStatus) ||
		!reflect.DeepEqual(rule.Status.GatewayStatus, newGatewayStatus)

	rule.Status.RouterRuleID = ruleIDValue
	rule.Status.ExternalPorts = externalPorts.String()
	rule.Status.ObservedGeneration = rule.Generation
	rule.Status.ServiceStatus = newServiceStatus
	rule.Status.GatewayStatus = newGatewayStatus
	rule.Status.Conflicts = nil
	if stateChanged || rule.Status.LastAppliedTime == nil {
		rule.Status.LastAppliedTime = &now
	}

	logger.V(1).Info("Successfully applied port forwarding rule", "routerRuleID", rule.Status.RouterRuleID)
	return nil
}

// applyRouterRuleLocked creates or takes ownership of one router rule. The
// caller must hold the router mutation transaction.
func (r *PortForwardRuleReconciler) applyRouterRuleLocked(ctx context.Context, rule *v1alpha1.PortForwardRule, externalPorts ports.Spec, routerRule routers.PortConfig) error {
	logger := ctrllog.FromContext(ctx)

	if err := checkStandardPortForwardNATConflicts(ctx, r.Router, routerRule); err != nil {
		return err
	}

	// Property-based discovery: find rule by port+protocol (annotation controller pattern)
	existingRule, exists, err := r.Router.CheckPort(ctx, externalPorts, routerRule.Protocol)
	if err != nil {
		return fmt.Errorf("failed to check existing router rule: %w", err)
	}

	if exists && existingRule != nil {
		// Adopt annotation controller's aggressive ownership strategy
		needsOwnership := false
		reason := ""

		if !ownsRouterRule(rule, existingRule.Name) {
			if kind := controllerRuleKind(existingRule.Name); kind != ruleKindManual {
				return fmt.Errorf("%w: existing %s rule %q overlaps port %s/%s",
					ErrPortForwardOverlaps, kind, existingRule.Name, externalPorts, routerRule.Protocol)
			}
		}

		// Check if we need to take ownership or update existing rule
		if !ownsRouterRule(rule, existingRule.Name) {
			needsOwnership = true
			reason = "ownership_takeover"
		} else if mismatch := routerRuleMismatch(existingRule, routerRule); mismatch != "" {
			needsOwnership = true
			reason = mismatch + "_mismatch"
		}

		if needsOwnership {
			logger.Info("Taking ownership of existing port forward rule",
				"port", externalPorts,
				"protocol", routerRule.Protocol,
				"existing_rule_id", existingRule.ID,
				"existing_rule_name", existingRule.Name,
				"new_rule_name", routerRule.Name,
				"reason", reason)

			// Update the rule to take ownership and fix configuration
			if err := r.Router.UpdatePort(ctx, externalPorts, routerRule); err != nil {
				if strings.Contains(err.Error(), "PortForwardOverlaps") {
					logger.Info("Port forward overlap detected during ownership takeover, applying exponential backoff",
						"port", externalPorts,
						"protocol", routerRule.Protocol,
						"rule_name", routerRule.Name)
					return ErrPortForwardOverlaps
				}
				return fmt.Errorf("failed to update router rule during ownership takeover: %w", err)
			}
			logger.Info("Successfully took ownership of port forward rule",
				"port", externalPorts,
				"protocol", routerRule.Protocol,
				"rule_id", existingRule.ID)
		} else {
			logger.V(1).Info("Port forward rule exists and matches desired configuration",
				"port", externalPorts,
				"protocol", routerRule.Protocol,
				"rule_id", existingRule.ID)
		}
	} else {
		// No existing rule found - create new one
		if err := r.Router.AddPort(ctx, routerRule); err != nil {
			if strings.Contains(err.Error(), "PortForwardOverlaps") {
				logger.Info("Port forward overlap detected during creation, applying exponential backoff",
					"port", externalPorts,
					"protocol", routerRule.Protocol,
					"rule_name", routerRule.Name)
				return ErrPortForwardOverlaps
			}
			return fmt.Errorf("failed to create router rule: %w", err)
		}
		logger.Info("Successfully created new port forward rule",
			"port", externalPorts,
			"protocol", routerRule.Protocol,
			"rule_name", routerRule.Name)
	}

	return nil
}

// Protocol values accepted by PortForwardRuleSpec.Protocol.
const (
	protocolTCP        = "tcp"
	protocolUDP        = "udp"
	protocolBoth       = "both"
	routerProtocolBoth = "tcp_udp"
)

func routerProtocol(protocol string) string {
	if protocol == protocolBoth {
		return routerProtocolBoth
	}
	return protocol
}

// destinationBinding is one router rule's worth of resolved destination: the
// protocol it carries, and where that protocol's traffic is sent.
type destinationBinding struct {
	Protocol string
	IP       string
	Ports    ports.Spec
}

// routerRuleBinding is one concrete router rule. Unlike destinationBinding, an
// expanded rule has a single external port and a single forward port.
type routerRuleBinding struct {
	Protocol string
	IP       string
	DstPorts ports.Spec
	FwdPorts ports.Spec
}

// expandRouterRuleBindings turns resolved destination bindings into the
// individual rules UniFi can actually accept. UniFi rejects a multi-port
// fwd_port, so multi-port destination specs are paired one-for-one with the
// external ports; a single destination port keeps the external spec intact
// (ranges/lists on dst_port are supported).
func expandRouterRuleBindings(externalPorts ports.Spec, bindings []destinationBinding) ([]routerRuleBinding, error) {
	expanded := make([]routerRuleBinding, 0, len(bindings))
	for _, binding := range bindings {
		protocol := routerProtocol(binding.Protocol)
		if binding.Ports.IsEmpty() {
			return nil, fmt.Errorf("destination ports are empty")
		}
		if binding.Ports.Count() <= 1 {
			expanded = append(expanded, routerRuleBinding{
				Protocol: protocol,
				IP:       binding.IP,
				DstPorts: externalPorts,
				FwdPorts: binding.Ports,
			})
			continue
		}
		if err := binding.Ports.CheckExpandedSize(); err != nil {
			return nil, err
		}

		dstPorts := externalPorts.Singles()
		fwdPorts := binding.Ports.Singles()
		if len(dstPorts) != len(fwdPorts) {
			return nil, fmt.Errorf("destination ports %s cover %d ports but external ports %s cover %d; must match one-for-one",
				binding.Ports, len(fwdPorts), externalPorts, len(dstPorts))
		}
		for i := range fwdPorts {
			expanded = append(expanded, routerRuleBinding{
				Protocol: protocol,
				IP:       binding.IP,
				DstPorts: dstPorts[i],
				FwdPorts: fwdPorts[i],
			})
		}
	}
	return expanded, nil
}

type destinationResolution struct {
	bindings      []destinationBinding
	gatewayStatus *v1alpha1.GatewayStatus
}

// destinationBindings resolves a rule into the router rules needed to serve it.
//
// Nearly every rule resolves to exactly one binding. The exception is a "both"
// rule pointing at a NodePort Service: Kubernetes allocates the TCP and UDP
// nodePorts of a port pair independently, so the two protocols land on different
// internal ports and no single UniFi rule - which carries one fwd_port - can
// express the pair. Those split into one binding per protocol.
func (r *PortForwardRuleReconciler) destinationBindings(ctx context.Context, rule *v1alpha1.PortForwardRule, externalPorts ports.Spec) (destinationResolution, error) {
	if rule.Spec.GatewayRef != nil {
		return r.getGatewayDestinations(ctx, rule, externalPorts)
	}
	if rule.Spec.ServiceRef == nil {
		if rule.Spec.DestinationIP == nil || rule.Spec.DestinationPort == nil {
			return destinationResolution{}, fmt.Errorf("invalid rule: neither serviceRef, gatewayRef nor destinationIP specified")
		}
		destPorts, err := rule.Spec.DestinationPortSpec()
		if err != nil {
			return destinationResolution{}, err
		}
		return destinationResolution{bindings: []destinationBinding{{
			Protocol: rule.Spec.Protocol,
			IP:       *rule.Spec.DestinationIP,
			Ports:    destPorts,
		}}}, nil
	}
	bindings, err := r.getServiceDestinations(ctx, rule, externalPorts)
	return destinationResolution{bindings: bindings}, err
}

func (r *PortForwardRuleReconciler) getGatewayDestinations(ctx context.Context, rule *v1alpha1.PortForwardRule, externalPorts ports.Spec) (destinationResolution, error) {
	gateway, dest, err := resolveGatewayRef(ctx, r.Client, rule.Spec.GatewayRef, rule.Namespace)
	if err != nil {
		return destinationResolution{}, gatewayTargetUnavailable("%w", err)
	}
	destPorts, err := resolveGatewayPFPorts(gateway, rule, externalPorts)
	if err != nil {
		return destinationResolution{}, gatewayTargetUnavailable("%w", err)
	}
	effectiveProtocol := rule.Spec.Protocol
	if effectiveProtocol == "" {
		effectiveProtocol = protocolTCP
	}
	return destinationResolution{
		bindings: []destinationBinding{{
			Protocol: effectiveProtocol,
			IP:       dest.IP,
			Ports:    destPorts,
		}},
		gatewayStatus: &v1alpha1.GatewayStatus{
			Name:             gateway.Name,
			Namespace:        gateway.Namespace,
			Address:          dest.IP,
			DestinationPorts: destPorts.String(),
			Message:          dest.Warning,
		},
	}, nil
}

// getServiceDestinations gets the destination IP and port(s) from a service
// reference. Both are derived from the Service, so a rule using serviceRef never
// has to name a destination port itself.
//
// The address depends on how the Service is exposed - a LoadBalancer ingress IP,
// or a node's address for a NodePort service. The internal ports follow:
//
//   - a single external port forwards to the service port (nodePort for NodePort)
//   - a contiguous external range forwards to a same-sized range starting there,
//     preserving the offset of each port
//   - a discontinuous external list forwards all of its ports to the single port
//
// The range offset is skipped for NodePort services, whose nodePorts are
// allocated individually and are not contiguous.
func (r *PortForwardRuleReconciler) getServiceDestinations(ctx context.Context, rule *v1alpha1.PortForwardRule, externalPorts ports.Spec) ([]destinationBinding, error) {
	namespace := rule.Namespace
	if rule.Spec.ServiceRef.Namespace != nil {
		namespace = *rule.Spec.ServiceRef.Namespace
	}

	var service corev1.Service
	if err := r.Get(ctx, client.ObjectKey{Name: rule.Spec.ServiceRef.Name, Namespace: namespace}, &service); err != nil {
		return nil, fmt.Errorf("failed to get service: %w", err)
	}

	dest, err := resolveServiceDestination(ctx, r.Client, &service)
	if err != nil {
		return nil, err
	}

	// Find the referenced service port
	servicePort, err := selectServicePort(&service, rule.Spec.ServiceRef.Port, rule.Spec.Protocol)
	if err != nil {
		return nil, err
	}

	isNodePort := service.Spec.Type == corev1.ServiceTypeNodePort

	if rule.Spec.Protocol == protocolBoth && isNodePort {
		split, err := r.splitNodePortBindings(&service, servicePort, dest.IP, namespace, rule.Spec.ServiceRef.Name)
		if err != nil {
			return nil, err
		}
		if split != nil {
			return split, nil
		}
	}

	destPort := int(servicePort.Port)
	offsetRanges := true
	if isNodePort {
		if servicePort.NodePort == 0 {
			return nil, fmt.Errorf("port %s of NodePort service %s/%s has no nodePort allocated yet",
				rule.Spec.ServiceRef.Port, namespace, rule.Spec.ServiceRef.Name)
		}
		destPort = int(servicePort.NodePort)
		offsetRanges = false
	}

	if externalPorts.IsSinglePort() || !externalPorts.IsContiguous() || !offsetRanges {
		return []destinationBinding{{Protocol: rule.Spec.Protocol, IP: dest.IP, Ports: ports.FromPort(destPort)}}, nil
	}

	destPorts, err := ports.ContiguousFrom(destPort, externalPorts.Count())
	if err != nil {
		return nil, fmt.Errorf("cannot forward external ports %s to service %s/%s port %d: %w",
			externalPorts, namespace, rule.Spec.ServiceRef.Name, destPort, err)
	}
	return []destinationBinding{{Protocol: rule.Spec.Protocol, IP: dest.IP, Ports: destPorts}}, nil
}

// splitNodePortBindings returns one binding per protocol when a "both" rule
// points at a NodePort Service whose TCP and UDP nodePorts differ.
//
// It returns nil - meaning "do not split, handle this as a single both rule" -
// when the referenced port has no sibling of the other protocol, or when the two
// were pinned to a shared nodePort, which Kubernetes permits only when set
// explicitly. Both cases are what a single "both" rule already handles correctly.
func (r *PortForwardRuleReconciler) splitNodePortBindings(service *corev1.Service, servicePort *corev1.ServicePort, destIP, namespace, serviceName string) ([]destinationBinding, error) {
	// The sibling is the entry exposing the same service port over the other
	// protocol, which is how a TCP+UDP service is spelled in a Service spec.
	var sibling *corev1.ServicePort
	for i := range service.Spec.Ports {
		candidate := &service.Spec.Ports[i]
		if candidate.Port == servicePort.Port && candidate.Protocol != servicePort.Protocol {
			sibling = candidate
			break
		}
	}

	if sibling == nil || sibling.NodePort == servicePort.NodePort {
		return nil, nil
	}

	tcp, udp := servicePort, sibling
	if servicePort.Protocol == corev1.ProtocolUDP {
		tcp, udp = sibling, servicePort
	}

	for _, p := range []*corev1.ServicePort{tcp, udp} {
		if p.NodePort == 0 {
			return nil, fmt.Errorf("port %s/%s of NodePort service %s/%s has no nodePort allocated yet",
				p.Name, strings.ToLower(string(p.Protocol)), namespace, serviceName)
		}
	}

	return []destinationBinding{
		{Protocol: protocolTCP, IP: destIP, Ports: ports.FromPort(int(tcp.NodePort))},
		{Protocol: protocolUDP, IP: destIP, Ports: ports.FromPort(int(udp.NodePort))},
	}, nil
}

// applyPortForwardRuleStatus applies status metadata for a reconcile outcome.
func applyPortForwardRuleStatus(base *v1alpha1.PortForwardRule, current v1alpha1.PortForwardRuleStatus, phase, errorMsg string) v1alpha1.PortForwardRuleStatus {
	status := *current.DeepCopy()
	status.Phase = phase
	status.ObservedGeneration = base.Generation

	conditionStatus := metav1.ConditionFalse
	reason := "Failed"
	message := errorMsg
	switch phase {
	case v1alpha1.PhaseActive:
		conditionStatus = metav1.ConditionTrue
		reason = "RuleApplied"
		message = "Port forwarding rule successfully applied"
	case v1alpha1.PhasePending:
		reason = "TargetUnresolved"
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               "RuleReady",
		Status:             conditionStatus,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: base.Generation,
	})

	if phase == v1alpha1.PhasePending && base.Spec.GatewayRef != nil {
		status.GatewayStatus = gatewayStatusForError(base.Namespace, base.Spec.GatewayRef, status.GatewayStatus, errorMsg)
	}

	if phase == v1alpha1.PhaseFailed {
		var retryCount int
		if status.ErrorInfo != nil {
			retryCount = status.ErrorInfo.RetryCount + 1
		}
		now := metav1.Now()
		status.ErrorInfo = &v1alpha1.ErrorInfo{
			Code:            "ReconciliationError",
			Message:         errorMsg,
			LastFailureTime: &now,
			RetryCount:      retryCount,
		}
	} else {
		status.ErrorInfo = nil
	}
	return status
}

// updateRuleStatusWithRetry updates status of PortForwardRule with retry logic for conflicts
func (r *PortForwardRuleReconciler) updateRuleStatusWithRetry(ctx context.Context, rule *v1alpha1.PortForwardRule, phase, errorMsg string) error {
	return r.updateRuleStatusWithRetryFrom(ctx, rule, phase, errorMsg, nil)
}

func (r *PortForwardRuleReconciler) updateRuleStatusWithRetryFrom(ctx context.Context, rule *v1alpha1.PortForwardRule, phase, errorMsg string, before *v1alpha1.PortForwardRuleStatus) error {
	logger := ctrllog.FromContext(ctx)

	// Keep the status fields computed by reconcilePortForwardRule across a
	// conflict refresh, which otherwise replaces the whole object.
	desiredStatus := *rule.Status.DeepCopy()
	nextStatus := applyPortForwardRuleStatus(rule, desiredStatus, phase, errorMsg)
	if before != nil && reflect.DeepEqual(*before, nextStatus) {
		logger.V(1).Info("Rule status unchanged, skipping update", "phase", phase, "rule", rule.Name)
		return nil
	}
	rule.Status = nextStatus

	key := client.ObjectKey{Namespace: rule.Namespace, Name: rule.Name}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		updateErr := r.Status().Update(ctx, rule)
		if updateErr == nil {
			return nil
		}
		if !errors.IsConflict(updateErr) {
			return updateErr
		}
		latest := &v1alpha1.PortForwardRule{}
		if getErr := r.Get(ctx, key, latest); getErr != nil {
			return getErr
		}
		latest.Status = applyPortForwardRuleStatus(latest, desiredStatus, phase, errorMsg)
		*rule = *latest
		return updateErr
	})
	if err != nil {
		logger.Error(err, "Failed to update rule status", "phase", phase, "rule", rule.Name, "namespace", rule.Namespace)
		return err
	}
	return nil
}

// deleteRouterRuleByID deletes every router rule owned by this PortForwardRule.
//
// Ownership is the "{namespace}/{name}:<port-spec>[/protocol]" name prefix.
// A rule may have been applied as one multi-port rule, expanded into one rule
// per port, split across protocols, or applied under an earlier spec; sweeping
// by ownership alone covers all shapes with a single router read.
func (r *PortForwardRuleReconciler) deleteRouterRuleByID(ctx context.Context, rule *v1alpha1.PortForwardRule) error {
	return r.RouterMutations.Do(ctx, func() error {
		logger := ctrllog.FromContext(ctx)

		rules, err := r.Router.ListAllPortForwards(ctx)
		if err != nil {
			return fmt.Errorf("failed to list router rules for deletion: %w", err)
		}

		var deleteIDs []string
		for _, pf := range rules {
			if pf == nil || !ownsRouterRule(rule, pf.Name) {
				continue
			}

			logger.V(1).Info("Deleting router rule by ID",
				"routerRuleID", pf.ID,
				"port", pf.DstPort,
				"protocol", pf.Proto,
				"name", pf.Name)
			deleteIDs = append(deleteIDs, pf.ID)
		}
		for _, id := range deleteIDs {
			if err := r.Router.DeletePortForwardByID(ctx, id); err != nil {
				return err
			}
		}
		deleted := len(deleteIDs)

		if deleted == 0 {
			logger.V(1).Info("Router rule not found during deletion, assuming already cleaned up",
				"routerRuleID", rule.Status.RouterRuleID)
		}

		return nil
	})
}

// handleRuleDeletion handles the deletion of a PortForwardRule
func (r *PortForwardRuleReconciler) handleRuleDeletion(ctx context.Context, namespacedName client.ObjectKey) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx)

	// Try to get the rule to extract router deletion information
	rule := &v1alpha1.PortForwardRule{}
	err := r.Get(ctx, namespacedName, rule)

	if err == nil {
		// Rule still exists - remove every router rule it owns before allowing
		// Kubernetes to delete it, regardless of what status recorded.
		if delErr := r.deleteRouterRuleByID(ctx, rule); delErr != nil {
			logger.Error(delErr, "Failed to delete router rule", "routerRuleID", rule.Status.RouterRuleID)
			// CRITICAL: Don't remove finalizer if router deletion failed
			return ctrl.Result{}, fmt.Errorf("router rule deletion failed: %w", delErr)
		}
		logger.Info("Successfully deleted router rules during rule deletion", "routerRuleID", rule.Status.RouterRuleID)

		// Remove finalizer only after router rule is successfully deleted
		controllerutil.RemoveFinalizer(rule, config.FinalizerLabel)
		if updErr := r.Update(ctx, rule); updErr != nil {
			logger.Error(updErr, "Failed to remove finalizer")
			return ctrl.Result{}, updErr
		}
	} else if errors.IsNotFound(err) {
		// Rule is already deleted from K8s - this can happen if deletion was already processed
		logger.V(1).Info("PortForwardRule not found during deletion handling, likely already processed")
	} else {
		// Some other error occurred
		logger.Error(err, "Failed to get PortForwardRule during deletion")
		return ctrl.Result{}, err
	}

	logger.V(1).Info("Successfully handled PortForwardRule deletion")
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager
func (r *PortForwardRuleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.RouterMutations.validate(); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.PortForwardRule{}, builder.WithPredicates(PortForwardRuleChangePredicate{})).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.rulesForService)).
		Watches(&gatewayv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.rulesForGateway)).
		Complete(r)
}

func (r *PortForwardRuleReconciler) rulesForGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	gateway, ok := obj.(*gatewayv1.Gateway)
	if !ok {
		return nil
	}
	return matchingGatewayRequests(ctx, r.Client, &v1alpha1.PortForwardRuleList{}, gateway)
}

func (r *PortForwardRuleReconciler) rulesForService(ctx context.Context, obj client.Object) []reconcile.Request {
	svc, ok := obj.(*corev1.Service)
	if !ok {
		return nil
	}
	return matchingServiceRequests(ctx, r.Client, &v1alpha1.PortForwardRuleList{}, svc)
}
