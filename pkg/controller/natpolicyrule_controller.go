package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/natpolicy"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const natFinalizer = "unifi-port-forward.fiskhe.st/nat-policy-protection"

// NATPolicyRuleReconciler reconciles NATPolicyRule resources.
type NATPolicyRuleReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Router          routers.NATRouter
	Config          *config.Config
	Recorder        record.EventRecorder
	RouterMutations *RouterMutationLock
}

type natApplyAction int

const (
	natApplyUnchanged natApplyAction = iota
	natApplyCreated
	natApplyUpdated
	natApplyRecreated
)

type natConflictError struct {
	conflicts []v1alpha1.NATConflict
	message   string
}

func (e *natConflictError) Error() string {
	if e.message != "" {
		return e.message
	}
	if len(e.conflicts) == 0 {
		return "NAT policy overlaps an existing router rule"
	}
	c := e.conflicts[0]
	return fmt.Sprintf("NAT policy overlaps %s %q on port %s/%s", c.Kind, c.Name, c.Port, c.Protocol)
}

// Reconcile applies one NATPolicyRule to the router.
func (r *NATPolicyRuleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx).WithValues("natpolicyrule", req.NamespacedName)

	rule := &v1alpha1.NATPolicyRule{}
	if err := r.Get(ctx, req.NamespacedName, rule); err != nil {
		if apierrors.IsNotFound(err) {
			// A policy left behind by a bypassed finalizer is deliberately not
			// garbage-collected. A later CR with the same identity may adopt it.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !controllerutil.ContainsFinalizer(rule, natFinalizer) {
		if !rule.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		controllerutil.AddFinalizer(rule, natFinalizer)
		if err := r.Update(ctx, rule); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if !rule.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, rule)
	}

	previousStatus := *rule.Status.DeepCopy()
	clearInactiveNATDestinationStatus(rule)

	if errs := v1alpha1.ValidateNATPolicyRule(rule); len(errs) > 0 {
		msg := fmt.Sprintf("validation failed: %v", errs)
		return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "ValidationFailed", msg, nil, &previousStatus, 5*time.Minute)
	}

	target, err := r.resolveNATTarget(ctx, rule)
	if err != nil {
		if isDefinitiveResolutionError(err) {
			// Desired state no longer names a target: withdraw any live policy.
			if delErr := r.withdrawOwnedPolicy(ctx, rule); delErr != nil {
				logger.Error(delErr, "Failed to withdraw NAT policy after target disappeared")
				return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "WithdrawFailed", delErr.Error(), nil, &previousStatus, time.Minute)
			}
			return r.updateStatusResult(ctx, rule, v1alpha1.NATPhasePending, "TargetUnresolved", err.Error(), nil, &previousStatus, 5*time.Minute)
		}

		logger.Error(err, "Transient failure resolving NAT target")
		return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "TargetResolutionError", err.Error(), nil, &previousStatus, time.Minute)
	}

	interfaceID, interfaceWarning, err := r.resolveWANInterface(ctx, rule)
	if err != nil {
		logger.Error(err, "Failed to resolve WAN interface")
		return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "InterfaceUnresolved", err.Error(), nil, &previousStatus, time.Minute)
	}

	unifiProtocol, err := natpolicy.UniFiProtocol(target.Protocol)
	if err != nil {
		return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "ValidationFailed", err.Error(), nil, &previousStatus, 0)
	}

	description, err := natpolicy.GenerateDescription(rule.Spec.Description, rule.Namespace, rule.Name)
	if err != nil {
		return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "ValidationFailed", err.Error(), nil, &previousStatus, 0)
	}

	desired := &routers.NATPolicy{
		Type:        "DNAT",
		Enabled:     rule.Spec.Enabled,
		Description: description,
		Protocol:    unifiProtocol,
		InInterface: interfaceID,
		IPAddress:   target.IP,
		Port:        strconv.Itoa(int(target.Port)),
		DestinationFilter: routers.NATFilter{
			FilterType: "ADDRESS_AND_PORT",
			Port:       strconv.Itoa(int(rule.Spec.WANPort)),
		},
		Logging:   rule.Spec.Logging,
		IPVersion: "IPV4",
		RuleIndex: rule.Spec.RuleIndex,
	}

	action, applyErr := r.applyDesired(ctx, rule, desired)
	if applyErr != nil {
		var conflictErr *natConflictError
		if errors.As(applyErr, &conflictErr) {
			logger.Info("NAT policy blocked by router conflict", "error", applyErr.Error())
			changed := r.setCondition(rule, v1alpha1.NATPhaseFailed, "Conflict", applyErr.Error(), conflictErr.conflicts)
			if changed && r.Recorder != nil {
				r.Recorder.Event(rule, corev1.EventTypeWarning, "Conflict", applyErr.Error())
			}
			if !reflect.DeepEqual(previousStatus, rule.Status) {
				if err := r.updateStatus(ctx, rule); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{RequeueAfter: time.Minute}, nil
		}
		logger.Error(applyErr, "Failed to apply NAT policy")
		return r.updateStatusResult(ctx, rule, v1alpha1.NATPhaseFailed, "RouterError", applyErr.Error(), nil, &previousStatus, time.Minute)
	}

	rule.Status.ResolvedWANInterfaceID = interfaceID
	rule.Status.BoundWANInterfaceName = rule.Spec.WANInterface
	rule.Status.ResolvedDestinationIP = target.IP
	rule.Status.ResolvedDestinationPort = target.Port
	rule.Status.ResolvedProtocol = target.Protocol
	rule.Status.ServiceStatus = target.ServiceStatus
	rule.Status.GatewayStatus = target.GatewayStatus
	if action != natApplyUnchanged || rule.Status.LastAppliedTime == nil {
		now := metav1.Now()
		rule.Status.LastAppliedTime = &now
	}
	r.setCondition(rule, v1alpha1.NATPhaseActive, "PolicyApplied", "DNAT policy applied to router", nil)
	if interfaceWarning != "" {
		meta.SetStatusCondition(&rule.Status.Conditions, metav1.Condition{
			Type:               "InterfaceNameChanged",
			Status:             metav1.ConditionTrue,
			Reason:             "BoundWANRenamed",
			Message:            interfaceWarning,
			ObservedGeneration: rule.Generation,
		})
	} else {
		meta.RemoveStatusCondition(&rule.Status.Conditions, "InterfaceNameChanged")
	}
	if !reflect.DeepEqual(previousStatus, rule.Status) {
		if err := r.updateStatus(ctx, rule); err != nil {
			logger.Error(err, "Failed to update NAT policy status")
			return ctrl.Result{}, err
		}
	}

	r.recordApplyEvent(rule, action)
	interval := 5 * time.Minute
	if r.Config != nil && r.Config.SyncInterval > 0 {
		interval = r.Config.SyncInterval
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

func (r *NATPolicyRuleReconciler) updateStatusResult(ctx context.Context, rule *v1alpha1.NATPolicyRule, phase, reason, message string, conflicts []v1alpha1.NATConflict, before *v1alpha1.NATPolicyRuleStatus, requeueAfter time.Duration) (ctrl.Result, error) {
	r.setCondition(rule, phase, reason, message, conflicts)
	if before == nil || !reflect.DeepEqual(*before, rule.Status) {
		if err := r.updateStatus(ctx, rule); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *NATPolicyRuleReconciler) recordApplyEvent(rule *v1alpha1.NATPolicyRule, action natApplyAction) {
	if r.Recorder == nil {
		return
	}
	switch action {
	case natApplyCreated:
		r.Recorder.Eventf(rule, corev1.EventTypeNormal, "PolicyCreated", "DNAT policy created on router (ID: %s)", rule.Status.RouterRuleID)
	case natApplyUpdated:
		r.Recorder.Event(rule, corev1.EventTypeNormal, "PolicyUpdated", "DNAT policy updated in place")
	case natApplyRecreated:
		r.Recorder.Event(rule, corev1.EventTypeNormal, "PolicyRecreated", "DNAT policy recreated to apply routing changes")
	}
}

func (r *NATPolicyRuleReconciler) applyDesired(ctx context.Context, rule *v1alpha1.NATPolicyRule, desired *routers.NATPolicy) (natApplyAction, error) {
	var action natApplyAction
	err := r.RouterMutations.Do(ctx, func() error {
		var err error
		action, err = r.applyDesiredLocked(ctx, rule, desired)
		return err
	})
	if err != nil {
		return natApplyUnchanged, err
	}
	return action, nil
}

// applyDesiredLocked must be called while holding a router mutation transaction.
func (r *NATPolicyRuleReconciler) applyDesiredLocked(ctx context.Context, rule *v1alpha1.NATPolicyRule, desired *routers.NATPolicy) (natApplyAction, error) {
	policies, err := r.Router.ListNATRules(ctx)
	if err != nil {
		return natApplyUnchanged, fmt.Errorf("listing NAT policies: %w", err)
	}
	owned, err := findOwnedPolicy(policies, rule)
	if err != nil {
		return natApplyUnchanged, err
	}

	if err := checkRuleIndexAvailable(policies, owned, desired.RuleIndex); err != nil {
		return natApplyUnchanged, err
	}
	portForwards, err := r.Router.ListAllPortForwards(ctx)
	if err != nil {
		return natApplyUnchanged, fmt.Errorf("listing port forwards: %w", err)
	}
	conflicts := detectNATConflicts(policies, portForwards, rule, owned, desired)
	if len(conflicts) > 0 {
		return natApplyUnchanged, &natConflictError{conflicts: conflicts}
	}

	if owned == nil {
		if err := r.createPolicy(ctx, rule, desired, policies, ""); err != nil {
			return natApplyUnchanged, err
		}
		return natApplyCreated, nil
	}

	if !needsAnyChange(owned, desired, rule) {
		rule.Status.RouterRuleID = owned.ID
		rule.Status.RuleIndex = owned.RuleIndex
		return natApplyUnchanged, nil
	}

	if needsRecreate(owned, desired) {
		if err := r.Router.DeleteNATRule(ctx, owned.ID); err != nil {
			return natApplyUnchanged, fmt.Errorf("deleting NAT policy for recreation: %w", err)
		}
		clearAppliedNATStatus(rule)
		if err := r.createPolicy(ctx, rule, desired, policies, owned.ID); err != nil {
			return natApplyUnchanged, fmt.Errorf("recreating NAT policy: %w", err)
		}
		return natApplyRecreated, nil
	}

	updated, err := r.Router.UpdateNATRule(ctx, owned, desired)
	if err != nil {
		return natApplyUnchanged, fmt.Errorf("updating NAT policy: %w", err)
	}
	rule.Status.RouterRuleID = owned.ID
	rule.Status.RuleIndex = owned.RuleIndex
	if updated != nil {
		if updated.ID != "" {
			rule.Status.RouterRuleID = updated.ID
		}
		if updated.RuleIndex != nil {
			rule.Status.RuleIndex = updated.RuleIndex
		}
	}
	return natApplyUpdated, nil
}

func (r *NATPolicyRuleReconciler) createPolicy(ctx context.Context, rule *v1alpha1.NATPolicyRule, desired *routers.NATPolicy, policies []*routers.NATPolicy, excludeID string) error {
	created, err := r.Router.CreateNATRule(ctx, desired)
	if err != nil && desired.RuleIndex == nil && isDuplicateRuleIndexError(err) {
		// Some controllers reject an omitted rule_index with "duplicate
		// rule_index" when an existing policy has no index. Retry once with the
		// next free index while keeping the index unmanaged in desired state.
		if fallback := nextRuleIndex(policies, excludeID); fallback != nil {
			withIndex := *desired
			withIndex.RuleIndex = fallback
			created, err = r.Router.CreateNATRule(ctx, &withIndex)
		}
	}
	if err != nil {
		// The POST may have succeeded even though the response was lost or
		// errored. Recover by marker before surfacing a temporary failure.
		found, recoverErr := r.recoverCreatedPolicy(ctx, rule)
		if recoverErr == nil && found != nil {
			rule.Status.RouterRuleID = found.ID
			rule.Status.RuleIndex = found.RuleIndex
			return nil
		}
		return fmt.Errorf("creating NAT policy: %w", err)
	}
	if created != nil && created.ID != "" {
		rule.Status.RouterRuleID = created.ID
		rule.Status.RuleIndex = created.RuleIndex
		return nil
	}

	// Recover the ID by marker rather than risking a duplicate on retry.
	found, err := r.recoverCreatedPolicy(ctx, rule)
	if err != nil {
		return fmt.Errorf("recovering created NAT policy ID: %w", err)
	}
	if found == nil {
		return fmt.Errorf("created NAT policy could not be found by its ownership marker")
	}
	rule.Status.RouterRuleID = found.ID
	rule.Status.RuleIndex = found.RuleIndex
	return nil
}

func (r *NATPolicyRuleReconciler) recoverCreatedPolicy(ctx context.Context, rule *v1alpha1.NATPolicyRule) (*routers.NATPolicy, error) {
	refreshed, err := r.Router.ListNATRules(ctx)
	if err != nil {
		return nil, err
	}
	found, err := findOwnedPolicy(refreshed, rule)
	if err != nil {
		return nil, err
	}
	if found == nil || found.ID == "" {
		return nil, nil
	}
	return found, nil
}

func (r *NATPolicyRuleReconciler) withdrawOwnedPolicy(ctx context.Context, rule *v1alpha1.NATPolicyRule) error {
	var owned *routers.NATPolicy
	err := r.RouterMutations.Do(ctx, func() error {
		var err error
		owned, err = r.deleteOwnedPolicyLocked(ctx, rule)
		return err
	})
	if err != nil {
		return err
	}
	clearAppliedNATStatus(rule)
	if owned != nil && r.Recorder != nil {
		r.Recorder.Event(rule, corev1.EventTypeNormal, "PolicyWithdrawn", "DNAT policy removed because its target is no longer resolvable")
	}
	return nil
}

// deleteOwnedPolicyLocked removes any policy owned by rule. The caller must
// hold the router mutation transaction.
func (r *NATPolicyRuleReconciler) deleteOwnedPolicyLocked(ctx context.Context, rule *v1alpha1.NATPolicyRule) (*routers.NATPolicy, error) {
	policies, err := r.Router.ListNATRules(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing NAT policies: %w", err)
	}
	owned, err := findOwnedPolicy(policies, rule)
	if err != nil {
		return nil, err
	}
	if owned != nil {
		if err := r.Router.DeleteNATRule(ctx, owned.ID); err != nil && !isRouterNotFound(err) {
			return nil, fmt.Errorf("deleting NAT policy %s: %w", owned.ID, err)
		}
	}
	return owned, nil
}

func clearAppliedNATStatus(rule *v1alpha1.NATPolicyRule) {
	rule.Status.RouterRuleID = ""
	rule.Status.RuleIndex = nil
	rule.Status.ResolvedWANInterfaceID = ""
	rule.Status.BoundWANInterfaceName = ""
	rule.Status.ResolvedDestinationIP = ""
	rule.Status.ResolvedDestinationPort = 0
	rule.Status.ResolvedProtocol = ""
	rule.Status.ServiceStatus = nil
	rule.Status.GatewayStatus = nil
}

func clearInactiveNATDestinationStatus(rule *v1alpha1.NATPolicyRule) {
	if rule.Spec.ServiceRef == nil {
		rule.Status.ServiceStatus = nil
	}
	if rule.Spec.GatewayRef == nil {
		rule.Status.GatewayStatus = nil
	}
}

func (r *NATPolicyRuleReconciler) resolveWANInterface(ctx context.Context, rule *v1alpha1.NATPolicyRule) (interfaceID, warning string, err error) {
	networks, err := r.Router.ListWANNetworks(ctx)
	if err != nil {
		return "", "", fmt.Errorf("listing WAN networks: %w", err)
	}

	desiredName := rule.Spec.WANInterface
	boundID := rule.Status.ResolvedWANInterfaceID
	boundName := rule.Status.BoundWANInterfaceName
	if boundID != "" && boundName == "" {
		// Status written before BoundWANInterfaceName existed: treat the current
		// spec as the name the binding was made under.
		boundName = desiredName
	}

	// A binding follows UniFi-side renames only while the spec still names the
	// interface it was bound under. Changing spec.wanInterface is an intentional
	// rebind request.
	if boundID != "" && boundName == desiredName {
		for _, network := range networks {
			if network.ID == boundID {
				if network.Name != desiredName {
					return network.ID, fmt.Sprintf("bound WAN network is now named %q, not %q", network.Name, desiredName), nil
				}
				return network.ID, "", nil
			}
		}
	}

	var matches []routers.WANNetwork
	for _, network := range networks {
		if network.Name == desiredName {
			matches = append(matches, network)
		}
	}
	if len(matches) == 0 {
		return "", "", fmt.Errorf("WAN network %q not found", desiredName)
	}
	if len(matches) > 1 {
		return "", "", fmt.Errorf("WAN network name %q is ambiguous (%d matches)", desiredName, len(matches))
	}
	return matches[0].ID, "", nil
}

func (r *NATPolicyRuleReconciler) handleDeletion(ctx context.Context, rule *v1alpha1.NATPolicyRule) (ctrl.Result, error) {
	var owned *routers.NATPolicy
	err := r.RouterMutations.Do(ctx, func() error {
		var err error
		owned, err = r.deleteOwnedPolicyLocked(ctx, rule)
		return err
	})
	if err != nil {
		return r.blockDeletion(ctx, rule, err)
	}

	if r.Recorder != nil && owned != nil {
		r.Recorder.Event(rule, corev1.EventTypeNormal, "PolicyDeleted", "DNAT policy deleted from router")
	}
	controllerutil.RemoveFinalizer(rule, natFinalizer)
	if err := r.Update(ctx, rule); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *NATPolicyRuleReconciler) blockDeletion(ctx context.Context, rule *v1alpha1.NATPolicyRule, err error) (ctrl.Result, error) {
	changed := r.setCondition(rule, v1alpha1.NATPhaseFailed, "DeletionBlocked", err.Error(), nil)
	if changed && r.Recorder != nil {
		r.Recorder.Eventf(rule, corev1.EventTypeWarning, "DeletionBlocked", "DNAT policy cleanup failed: %v", err)
	}
	_ = r.updateStatus(ctx, rule)
	return ctrl.Result{RequeueAfter: time.Minute}, err
}

func isRouterNotFound(err error) bool {
	if apierrors.IsNotFound(err) {
		return true
	}
	var serverErr *unifi.ServerError
	if errors.As(err, &serverErr) {
		return serverErr.StatusCode == http.StatusNotFound ||
			strings.Contains(strings.ToLower(serverErr.Message), "not found")
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}

func findOwnedPolicy(policies []*routers.NATPolicy, rule *v1alpha1.NATPolicyRule) (*routers.NATPolicy, error) {
	namespace, name := rule.Namespace, rule.Name
	identityMatches := func(policy *routers.NATPolicy) bool {
		ns, n, ok := natpolicy.ParseMarker(policy.Description)
		return ok && ns == namespace && n == name
	}

	var marked []*routers.NATPolicy
	for _, policy := range policies {
		if identityMatches(policy) {
			marked = append(marked, policy)
		}
	}
	if len(marked) > 1 {
		return nil, fmt.Errorf("multiple router NAT policies carry the ownership marker for %s/%s", namespace, name)
	}

	if id := rule.Status.RouterRuleID; id != "" {
		for _, policy := range policies {
			if policy.ID != id {
				continue
			}
			ns, n, ok := natpolicy.ParseMarker(policy.Description)
			if ok && (ns != namespace || n != name) {
				return nil, fmt.Errorf("router policy %s is owned by %s/%s, not %s/%s", id, ns, n, namespace, name)
			}
			if len(marked) == 1 && marked[0].ID != id {
				return nil, fmt.Errorf("ownership marker also appears on router policy %s", marked[0].ID)
			}
			return policy, nil
		}
	}

	if len(marked) == 1 {
		return marked[0], nil
	}
	return nil, nil
}

func isDuplicateRuleIndexError(err error) bool {
	var serverErr *unifi.ServerError
	if !errors.As(err, &serverErr) {
		return false
	}
	const needle = "duplicate rule_index"
	if strings.Contains(strings.ToLower(serverErr.Message), needle) ||
		strings.Contains(strings.ToLower(serverErr.ErrorCode), needle) {
		return true
	}
	for _, detail := range serverErr.Details {
		if strings.Contains(strings.ToLower(detail.Message), needle) ||
			strings.Contains(strings.ToLower(detail.ValidationError.Field), needle) ||
			strings.Contains(strings.ToLower(detail.ValidationError.Pattern), needle) {
			return true
		}
	}
	return false
}

func nextRuleIndex(policies []*routers.NATPolicy, excludeID string) *int32 {
	next := int32(1)
	for _, policy := range policies {
		if excludeID != "" && policy.ID == excludeID {
			continue
		}
		if policy.RuleIndex != nil && *policy.RuleIndex >= next {
			if *policy.RuleIndex == int32(^uint32(0)>>1) {
				return nil
			}
			next = *policy.RuleIndex + 1
		}
	}
	return &next
}

func checkRuleIndexAvailable(policies []*routers.NATPolicy, owned *routers.NATPolicy, desired *int32) error {
	if desired == nil {
		return nil
	}
	for _, policy := range policies {
		if owned != nil && policy.ID == owned.ID {
			continue
		}
		if policy.RuleIndex == nil || *policy.RuleIndex != *desired {
			continue
		}
		_, name, marked := natpolicy.ParseMarker(policy.Description)
		displayName := policy.Description
		if marked {
			displayName = name
		}
		return &natConflictError{
			message: fmt.Sprintf("rule index %d is already used by NAT policy %q", *desired, policy.Description),
			conflicts: []v1alpha1.NATConflict{{
				Kind:        "NATPolicy",
				ID:          policy.ID,
				Name:        displayName,
				Interface:   policy.InInterface,
				Port:        policy.DestinationFilter.Port,
				Protocol:    policy.Protocol,
				Managed:     marked,
				Description: fmt.Sprintf("rule index %d is already used by another NAT policy", *desired),
			}},
		}
	}
	return nil
}

func needsAnyChange(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) bool {
	return needsRecreate(existing, desired) ||
		existing.Enabled != desired.Enabled ||
		existing.Logging != desired.Logging ||
		existing.Description != desired.Description ||
		(rule.Spec.RuleIndex != nil && (existing.RuleIndex == nil || *existing.RuleIndex != *rule.Spec.RuleIndex))
}

// needsRecreate reports changes to matching/translation fields. UniFi's
// in-place behaviour for these fields and their companion allow policy is not
// yet verified, so the conservative path is delete and recreate.
func needsRecreate(existing, desired *routers.NATPolicy) bool {
	return !strings.EqualFold(existing.Type, "DNAT") ||
		existing.InInterface != desired.InInterface ||
		existing.Protocol != desired.Protocol ||
		existing.IPAddress != desired.IPAddress ||
		existing.Port != desired.Port ||
		existing.DestinationFilter.FilterType != desired.DestinationFilter.FilterType ||
		existing.DestinationFilter.Port != desired.DestinationFilter.Port
}

func detectNATConflicts(all []*routers.NATPolicy, portForwards []*unifi.PortForward, rule *v1alpha1.NATPolicyRule, owned *routers.NATPolicy, desired *routers.NATPolicy) []v1alpha1.NATConflict {
	var conflicts []v1alpha1.NATConflict
	wanPort := int(rule.Spec.WANPort)

	for _, policy := range all {
		if owned != nil && policy.ID == owned.ID {
			continue
		}
		if policy.Type != "" && !strings.EqualFold(policy.Type, "DNAT") {
			continue
		}
		if policy.InInterface != "" && desired.InInterface != "" && policy.InInterface != desired.InInterface {
			continue
		}
		if !natPolicyMatchesPortSpec(policy, ports.FromPort(wanPort)) {
			continue
		}
		if !natpolicy.ProtocolsOverlap(policy.Protocol, desired.Protocol) {
			continue
		}
		_, name, marked := natpolicy.ParseMarker(policy.Description)
		displayName := policy.Description
		if marked {
			displayName = name
		}
		conflicts = append(conflicts, v1alpha1.NATConflict{
			Kind:        "NATPolicy",
			ID:          policy.ID,
			Name:        displayName,
			Interface:   policy.InInterface,
			Port:        policy.DestinationFilter.Port,
			Protocol:    policy.Protocol,
			Managed:     marked,
			Description: "existing NAT policy overlaps the desired WAN port and protocol",
		})
	}

	for _, pf := range portForwards {
		// Standard port-forward interface names are not directly comparable to
		// WAN network IDs. Stay conservative and treat same port/protocol as an
		// overlap. A filter that cannot be parsed is also treated as a possible
		// conflict rather than ignored.
		pfPorts, parseErr := ports.Parse(pf.DstPort)
		if parseErr == nil && !pfPorts.Contains(wanPort) {
			continue
		}
		if !natpolicy.ProtocolsOverlap(pf.Proto, desired.Protocol) {
			continue
		}
		description := "existing port forward overlaps the desired WAN port and protocol"
		if parseErr != nil {
			description = "existing port forward has an unparseable destination port and may overlap the desired WAN port and protocol"
		}
		conflicts = append(conflicts, v1alpha1.NATConflict{
			Kind:        "PortForward",
			ID:          pf.ID,
			Name:        pf.Name,
			Interface:   pf.PfwdInterface,
			Port:        pf.DstPort,
			Protocol:    pf.Proto,
			Description: description,
		})
	}

	return conflicts
}

func natPolicyMatchesPortSpec(policy *routers.NATPolicy, wanted ports.Spec) bool {
	filter := policy.DestinationFilter
	if filter.FilterType == "" || strings.EqualFold(filter.FilterType, "NONE") {
		// Without a destination-port constraint the policy may match any port.
		return true
	}
	if filter.Port == "" {
		return true
	}
	spec, err := ports.Parse(filter.Port)
	if err != nil {
		// An unparseable foreign filter is treated conservatively.
		return true
	}
	return spec.Overlaps(wanted)
}

// checkStandardPortForwardNATConflicts rejects a standard port forward that
// would overlap an active DNAT policy. The check is conservative about the WAN
// interface because standard port forwards and NAT policies identify interfaces
// differently. Routers without NAT support (or where the optional NAT endpoint
// is unavailable) fall back to UniFi's own overlap validation.
func checkStandardPortForwardNATConflicts(ctx context.Context, router routers.Router, configs ...routers.PortConfig) error {
	var desired []routers.PortConfig
	for _, cfg := range configs {
		if !cfg.DstPort.IsEmpty() {
			desired = append(desired, cfg)
		}
	}
	if len(desired) == 0 {
		return nil
	}
	natRouter, ok := router.(routers.NATRouter)
	if !ok {
		return nil
	}
	policies, err := natRouter.ListNATRules(ctx)
	if err != nil {
		ctrllog.FromContext(ctx).Error(err, "Failed to list NAT policies while checking standard port forward conflicts; continuing")
		return nil
	}
	for _, cfg := range desired {
		for _, policy := range policies {
			if policy.Type != "" && !strings.EqualFold(policy.Type, "DNAT") {
				continue
			}
			if !natpolicy.ProtocolsOverlap(policy.Protocol, cfg.Protocol) {
				continue
			}
			if !natPolicyMatchesPortSpec(policy, cfg.DstPort) {
				continue
			}
			return fmt.Errorf("%w: existing NAT policy %q overlaps port %s/%s",
				ErrPortForwardOverlaps, policy.Description, cfg.DstPort, cfg.Protocol)
		}
	}
	return nil
}

func (r *NATPolicyRuleReconciler) setCondition(rule *v1alpha1.NATPolicyRule, phase, reason, message string, conflicts []v1alpha1.NATConflict) bool {
	rule.Status.Phase = phase
	rule.Status.ObservedGeneration = rule.Generation
	rule.Status.Conflicts = conflicts
	conditionStatus := metav1.ConditionFalse
	if phase == v1alpha1.NATPhaseActive {
		conditionStatus = metav1.ConditionTrue
	}
	changed := meta.SetStatusCondition(&rule.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             conditionStatus,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: rule.Generation,
	})
	if phase == v1alpha1.NATPhaseFailed {
		if existing := rule.Status.ErrorInfo; existing != nil && existing.Code == reason && existing.Message == message && existing.LastFailureTime != nil {
			// Preserve the timestamp for an identical repeated failure so status
			// does not churn on periodic retries.
		} else {
			now := metav1.Now()
			rule.Status.ErrorInfo = &v1alpha1.ErrorInfo{
				Code:            reason,
				Message:         message,
				LastFailureTime: &now,
			}
		}
	} else {
		rule.Status.ErrorInfo = nil
	}
	return changed
}

func (r *NATPolicyRuleReconciler) updateStatus(ctx context.Context, rule *v1alpha1.NATPolicyRule) error {
	key := client.ObjectKeyFromObject(rule)
	status := *rule.Status.DeepCopy()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1alpha1.NATPolicyRule{}
		if err := r.Get(ctx, key, latest); err != nil {
			return err
		}
		latest.Status = *status.DeepCopy()
		if err := r.Status().Update(ctx, latest); err != nil {
			return err
		}
		*rule = *latest
		return nil
	})
}

// SetupWithManager registers the controller. It is optional when the CRD is
// not installed, just like PortForwardRule.
func (r *NATPolicyRuleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.RouterMutations.validate(); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.NATPolicyRule{}).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.rulesForService)).
		Watches(&gatewayv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.rulesForGateway)).
		Complete(r)
}

func (r *NATPolicyRuleReconciler) rulesForGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	gateway, ok := obj.(*gatewayv1.Gateway)
	if !ok {
		return nil
	}
	return matchingGatewayRequests(ctx, r.Client, &v1alpha1.NATPolicyRuleList{}, gateway)
}

func (r *NATPolicyRuleReconciler) rulesForService(ctx context.Context, obj client.Object) []reconcile.Request {
	svc, ok := obj.(*corev1.Service)
	if !ok {
		return nil
	}
	return matchingServiceRequests(ctx, r.Client, &v1alpha1.NATPolicyRuleList{}, svc)
}
