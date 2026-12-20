package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	"github.com/filipowm/go-unifi/unifi"
	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	GatewayFinalizerLabel        = "unifi-port-forward.fiskhe.st/gateway-protection"
	GatewayPortForwardNamePrefix = ""
	DstIPAnnotation              = "unifi-port-forward.fiskhe.st/dst-ip"
)

type GatewayReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Router          routers.Router
	Config          *config.Config
	Recorder        record.EventRecorder
	RouterMutations *RouterMutationLock
}

func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx).WithValues("gateway", req.NamespacedName)

	gateway := &gatewayv1.Gateway{}
	if err := r.Get(ctx, req.NamespacedName, gateway); err != nil {
		if errors.IsNotFound(err) {
			return r.handleGatewayDeletion(ctx, req.NamespacedName)
		}
		logger.Error(err, "Failed to get Gateway")
		return ctrl.Result{}, err
	}

	hasMapping := hasPortForwardMappingAnnotation(gateway)
	if !gateway.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(gateway, GatewayFinalizerLabel) {
			return ctrl.Result{}, nil
		}
		return r.handleGatewayDeletion(ctx, req.NamespacedName)
	}
	if !controllerutil.ContainsFinalizer(gateway, GatewayFinalizerLabel) {
		if hasMapping {
			controllerutil.AddFinalizer(gateway, GatewayFinalizerLabel)
			if err := r.Update(ctx, gateway); err != nil {
				logger.Error(err, "Failed to add finalizer")
				return ctrl.Result{}, err
			}
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, nil
	}

	if !hasMapping {
		if err := r.deleteGatewayPortForwards(ctx, gateway); err != nil {
			logger.Error(err, "Failed to clean up port forwards after mapping annotation removal")
			return ctrl.Result{}, err
		}
		if controllerutil.ContainsFinalizer(gateway, GatewayFinalizerLabel) {
			controllerutil.RemoveFinalizer(gateway, GatewayFinalizerLabel)
			if err := r.Update(ctx, gateway); err != nil {
				logger.Error(err, "Failed to remove finalizer after mapping annotation removal")
				return ctrl.Result{}, err
			}
		}
		logger.V(1).Info("Gateway has no port forward mapping annotation, cleaned up")
		return ctrl.Result{}, nil
	}

	dstIP, err := r.resolveGatewayAddress(ctx, gateway)
	if err != nil {
		logger.Error(err, "Failed to resolve Gateway address")
		if r.Recorder != nil {
			r.Recorder.Event(gateway, corev1.EventTypeWarning, "AddressNotReady",
				fmt.Sprintf("Gateway address not available: %v", err))
		}
		return ctrl.Result{RequeueAfter: time.Minute * 2}, nil
	}

	if err := r.reconcileGatewayPortForwards(ctx, gateway, dstIP); err != nil {
		logger.Error(err, "Failed to reconcile port forwards")
		return ctrl.Result{RequeueAfter: time.Minute * 1}, nil
	}

	if r.Recorder != nil {
		r.Recorder.Event(gateway, corev1.EventTypeNormal, "PortForwardsReconciled",
			"Port forwarding rules reconciled for gateway")
	}

	logger.V(1).Info("Successfully reconciled Gateway port forwards")
	return ctrl.Result{RequeueAfter: time.Minute * 5}, nil
}

func hasPortForwardMappingAnnotation(gateway *gatewayv1.Gateway) bool {
	if gateway == nil {
		return false
	}
	_, ok := gateway.Annotations[config.FilterAnnotation]
	return ok
}

func (r *GatewayReconciler) resolveGatewayAddress(ctx context.Context, gateway *gatewayv1.Gateway) (string, error) {
	logger := ctrllog.FromContext(ctx)

	dest, err := (&destination.Resolver{}).ForGateway(gateway)
	if err != nil {
		return "", err
	}
	if dest.Warning != "" {
		logger.Info(dest.Warning)
	}
	logger.V(1).Info("Resolved Gateway address", "source", dest.Source, "ip", dest.IP)
	return dest.IP, nil
}

type portMapping struct {
	Protocol string
	Ports    ports.Spec
}

// parseGatewayMappingAnnotation parses "TCP:80,UDP:53" style annotations. The
// port side may also be an inclusive range ("TCP:8000-8100"). Commas already
// separate mappings, so a port list is written as repeated entries -
// "TCP:80,TCP:443" - which yields one rule per entry.
func parseGatewayMappingAnnotation(mapping string) ([]portMapping, error) {
	if mapping == "" {
		return nil, fmt.Errorf("empty mapping")
	}

	var mappings []portMapping

	for part := range strings.SplitSeq(mapping, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		kv := strings.Split(part, ":")
		if len(kv) != 2 {
			return nil, fmt.Errorf("invalid mapping format: %s (expected Protocol:Port)", part)
		}

		protocol := strings.ToUpper(strings.TrimSpace(kv[0]))
		if _, ok := gatewayTransport(protocol); !ok {
			return nil, fmt.Errorf("unsupported protocol %q in mapping %q", protocol, part)
		}

		portSpec, err := ports.Parse(strings.TrimSpace(kv[1]))
		if err != nil {
			return nil, fmt.Errorf("invalid port in mapping %q: %w", part, err)
		}

		mappings = append(mappings, portMapping{
			Protocol: protocol,
			Ports:    portSpec,
		})
	}

	if len(mappings) == 0 {
		return nil, fmt.Errorf("no valid port mappings found")
	}

	return mappings, nil
}

func gatewayPortForwardName(gateway *gatewayv1.Gateway, protocol string, portSpec ports.Spec) string {
	return fmt.Sprintf("gateway/%s/%s:%s-%s", gateway.Namespace, gateway.Name, strings.ToLower(protocol), portSpec)
}

func gatewayTransport(protocol string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(protocol)) {
	case "TCP", "HTTP", "HTTPS", "TLS":
		return "tcp", true
	case "UDP":
		return "udp", true
	default:
		return "", false
	}
}

func gatewayRuleProtocol(mapping portMapping) string {
	protocol, _ := gatewayTransport(mapping.Protocol)
	return protocol
}

func validGatewayRuleRest(rest string) bool {
	protocol, portPart, ok := strings.Cut(rest, "-")
	if !ok {
		return false
	}
	if _, ok := gatewayTransport(protocol); !ok {
		return false
	}
	_, err := ports.Parse(portPart)
	return err == nil
}

func gatewayOwnsRule(gateway *gatewayv1.Gateway, ruleName string) bool {
	prefix := fmt.Sprintf("gateway/%s/%s:", gateway.Namespace, gateway.Name)
	if rest, ok := strings.CutPrefix(ruleName, prefix); ok {
		return validGatewayRuleRest(rest)
	}
	// Legacy names predate namespace qualification.
	rest, ok := strings.CutPrefix(ruleName, gateway.Name+"/")
	return ok && validGatewayRuleRest(rest)
}

func gatewayRulePorts(mapping portMapping) ([]ports.Spec, error) {
	if err := mapping.Ports.CheckExpandedSize(); err != nil {
		return nil, err
	}
	return mapping.Ports.Singles(), nil
}

func (r *GatewayReconciler) reconcileGatewayPortForwards(ctx context.Context, gateway *gatewayv1.Gateway, dstIP string) error {
	logger := ctrllog.FromContext(ctx)

	mappingVal, ok := gateway.Annotations[config.FilterAnnotation]
	if !ok {
		return nil
	}

	mappings, err := parseGatewayMappingAnnotation(mappingVal)
	if err != nil {
		logger.Error(err, "Failed to parse mapping annotation")
		return err
	}

	return r.RouterMutations.Do(ctx, func() error {
		desiredNames := make(map[string]bool)
		usedPorts := make(map[string]bool)
		var firstErr error
		for _, m := range mappings {
			protocol := gatewayRuleProtocol(m)
			key := protocol + ":" + m.Ports.String()
			if usedPorts[key] {
				logger.V(1).Info("Port already processed, skipping duplicate",
					"protocol", m.Protocol, "port", m.Ports)
				continue
			}
			usedPorts[key] = true
			portSpecs, expandErr := gatewayRulePorts(m)
			if expandErr != nil {
				logger.Error(expandErr, "Failed to expand gateway port mapping", "protocol", m.Protocol, "port", m.Ports)
				if firstErr == nil {
					firstErr = expandErr
				}
				continue
			}

			for _, portSpec := range portSpecs {
				ruleName := gatewayPortForwardName(gateway, m.Protocol, portSpec)
				desiredNames[ruleName] = true

				routerRule := routers.PortConfig{
					Name:      ruleName,
					Enabled:   true,
					Interface: "wan",
					DstPort:   portSpec,
					FwdPort:   portSpec,
					SrcIP:     "any",
					DstIP:     dstIP,
					Protocol:  protocol,
				}

				if err := checkStandardPortForwardNATConflicts(ctx, r.Router, routerRule); err != nil {
					logger.Error(err, "Failed to reconcile router rule due to NAT policy conflict",
						"port", portSpec, "protocol", protocol)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}

				existingRule, exists, checkErr := r.Router.CheckPort(ctx, portSpec, protocol)
				if checkErr != nil {
					logger.Error(checkErr, "Failed to check existing router rule")
					if firstErr == nil {
						firstErr = checkErr
					}
					continue
				}

				if exists && existingRule != nil {
					if !gatewayOwnsRule(gateway, existingRule.Name) {
						if kind := controllerRuleKind(existingRule.Name); kind != ruleKindManual {
							conflictErr := fmt.Errorf("%w: existing %s rule %q overlaps port %s/%s",
								ErrPortForwardOverlaps, kind, existingRule.Name, portSpec, protocol)
							logger.Error(conflictErr, "Refusing to overwrite rule owned by another controller",
								"port", portSpec, "protocol", protocol, "existingName", existingRule.Name)
							if firstErr == nil {
								firstErr = conflictErr
							}
							continue
						}
					}
					if mismatch := routerRuleMismatch(existingRule, routerRule); mismatch != "" {
						logger.Info("Updating existing port forward rule",
							"port", portSpec, "protocol", protocol,
							"existingName", existingRule.Name, "newName", routerRule.Name)
						if err := r.Router.UpdatePort(ctx, portSpec, routerRule); err != nil {
							logger.Error(err, "Failed to update router rule")
							if firstErr == nil {
								firstErr = err
							}
							continue
						}
					}
				} else {
					logger.Info("Creating new port forward rule",
						"port", portSpec, "protocol", protocol, "dstIP", dstIP)
					if err := r.Router.AddPort(ctx, routerRule); err != nil {
						logger.Error(err, "Failed to create router rule")
						if firstErr == nil {
							firstErr = err
						}
						continue
					}
				}
			}
		}
		if firstErr != nil {
			// Still sweep stale rules so a partial apply cannot strand rules for
			// ports that were removed from the annotation.
			if allRules, listErr := r.Router.ListAllPortForwards(ctx); listErr == nil {
				if cleanupErr := r.deleteStaleGatewayRules(ctx, gateway, desiredNames, allRules, logger); cleanupErr != nil {
					logger.Error(cleanupErr, "Failed to clean stale router rules after apply failure")
				}
			}
			return firstErr
		}

		allRules, err := r.Router.ListAllPortForwards(ctx)
		if err != nil {
			return fmt.Errorf("listing router rules for stale cleanup: %w", err)
		}
		return r.deleteStaleGatewayRules(ctx, gateway, desiredNames, allRules, logger)
	})
}

func (r *GatewayReconciler) deleteStaleGatewayRules(ctx context.Context, gateway *gatewayv1.Gateway, desiredNames map[string]bool, rules []*unifi.PortForward, logger logr.Logger) error {
	var deleteIDs []string
	for _, pf := range rules {
		if pf == nil || !gatewayOwnsRule(gateway, pf.Name) || desiredNames[pf.Name] {
			continue
		}
		logger.Info("Deleting stale port forward rule",
			"port", pf.DstPort, "protocol", pf.Proto, "ruleID", pf.ID, "name", pf.Name)
		deleteIDs = append(deleteIDs, pf.ID)
	}
	for _, id := range deleteIDs {
		if err := r.Router.DeletePortForwardByID(ctx, id); err != nil {
			logger.Error(err, "Failed to delete stale router rule")
			return err
		}
	}
	return nil
}

func (r *GatewayReconciler) deleteGatewayPortForwards(ctx context.Context, gateway *gatewayv1.Gateway) error {
	logger := ctrllog.FromContext(ctx)

	return r.RouterMutations.Do(ctx, func() error {
		rules, err := r.Router.ListAllPortForwards(ctx)
		if err != nil {
			return fmt.Errorf("listing router rules for deletion: %w", err)
		}
		var deleteIDs []string
		for _, pf := range rules {
			if pf == nil || !gatewayOwnsRule(gateway, pf.Name) {
				continue
			}
			logger.Info("Deleting port forward rule",
				"port", pf.DstPort, "protocol", pf.Proto, "ruleID", pf.ID, "name", pf.Name)
			deleteIDs = append(deleteIDs, pf.ID)
		}
		for _, id := range deleteIDs {
			if err := r.Router.DeletePortForwardByID(ctx, id); err != nil {
				logger.Error(err, "Failed to delete router rule")
				return err
			}
		}
		return nil
	})
}

func (r *GatewayReconciler) handleGatewayDeletion(ctx context.Context, namespacedName client.ObjectKey) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx)

	gateway := &gatewayv1.Gateway{}
	err := r.Get(ctx, namespacedName, gateway)

	if err == nil {
		if err := r.deleteGatewayPortForwards(ctx, gateway); err != nil {
			logger.Error(err, "Failed to delete port forwards")
			return ctrl.Result{}, err
		}

		controllerutil.RemoveFinalizer(gateway, GatewayFinalizerLabel)
		if err := r.Update(ctx, gateway); err != nil {
			logger.Error(err, "Failed to remove finalizer")
			return ctrl.Result{}, err
		}
	} else if errors.IsNotFound(err) {
		logger.V(1).Info("Gateway already deleted")
	} else {
		logger.Error(err, "Failed to get Gateway during deletion")
		return ctrl.Result{}, err
	}

	logger.V(1).Info("Successfully handled Gateway deletion")
	return ctrl.Result{}, nil
}

func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.RouterMutations.validate(); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&gatewayv1.Gateway{}).
		Complete(r)
}
