package controller

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	"github.com/filipowm/go-unifi/unifi"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	MaxCleanupRetries         = 5
	CleanupRetryStartInterval = 30 * time.Second
	CleanupRetryMaxInterval   = 10 * time.Minute
	CleanupDeadline           = 2 * time.Hour
)

// PortForwardReconciler reconciles Service resources
type PortForwardReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Router          routers.Router
	Config          *config.Config
	EventPublisher  *EventPublisher
	Recorder        record.EventRecorder
	RouterMutations *RouterMutationLock

	PeriodicReconciler *PeriodicReconciler

	// Duplicate event detection
	recentCleanups map[string]time.Time // serviceKey -> cleanup timestamp
	cleanupMutex   sync.RWMutex         // protects recentCleanups
	cleanupWindow  time.Duration        // how long to consider a cleanup "recent"

	// Cleanup retry tracking
	cleanupRetryCount map[string]int // serviceKey -> retry count
}

// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile implements the reconciliation logic for Service resources
func (r *PortForwardReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx)
	serviceKey := fmt.Sprintf("%s/%s", req.Namespace, req.Name)
	unlockService, err := r.RouterMutations.lockService(ctx, serviceKey)
	if err != nil {
		return ctrl.Result{}, err
	}
	defer unlockService()

	if r.isRecentlyCleaned(serviceKey) {
		logger.V(1).Info("Skipping duplicate reconcile",
			"service_key", serviceKey,
			"cleanup_window", r.cleanupWindow)
		return ctrl.Result{}, nil
	}

	service := &corev1.Service{}
	if err := r.Get(ctx, req.NamespacedName, service); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("Service not found - checking if cleanup needed",
				"namespace", req.Namespace, "name", req.Name)

			// CRITICAL FIX: Attempt cleanup even when service is not found
			// This handles the race condition where service is deleted before reconciliation runs
			return r.handleMissingServiceCleanup(ctx, req.NamespacedName)
		}
		logger.Error(err, "failed to get service")
		return ctrl.Result{}, err
	}

	logger.V(1).Info("Checking deletion status",
		"namespace", service.Namespace,
		"name", service.Name,
		"deletion_timestamp", service.DeletionTimestamp,
		"deletion_timestamp_is_zero", service.DeletionTimestamp.IsZero(),
		"has_finalizer", controllerutil.ContainsFinalizer(service, config.FinalizerLabel),
		"finalizers", service.Finalizers)

	if !service.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(service, config.FinalizerLabel) {
			result, err := r.handleFinalizerCleanup(ctx, service)
			return result, err
		}
		logger.Info("NO FINALIZER - allowing deletion")
		return ctrl.Result{}, nil
	}

	dest, destErr := resolveServiceDestination(ctx, r.Client, service)
	lbIP := ""
	shouldManage := false
	if destErr != nil {
		// An unsupported type is a permanent misconfiguration: report it, then
		// fall through so any existing finalizer and rules are cleaned up.
		// Anything else - no LB IP yet, no Ready node - is transient and
		// resolves on a later event or the periodic pass.
		if !destination.IsUnsupportedType(destErr) {
			logger.V(1).Info("No destination address for service yet, skipping",
				"service_type", service.Spec.Type, "reason", destErr.Error())
			return ctrl.Result{}, nil
		}
		if hasPortForwardAnnotation(service) {
			logger.Info("Service type cannot be port forwarded, cleaning up",
				"service_type", service.Spec.Type, "reason", destErr.Error())
			if r.Recorder != nil {
				r.Recorder.Event(service, corev1.EventTypeWarning, "UnsupportedServiceType", destErr.Error())
			}
		}
	} else {
		lbIP = dest.IP
		shouldManage = r.shouldProcessService(ctx, service, lbIP)
	}

	// Add finalizer if service needs management and doesn't have it
	if shouldManage && !controllerutil.ContainsFinalizer(service, config.FinalizerLabel) {
		logger.V(1).Info("Adding finalizer to managed service", "has_finalizer", false, "should_manage", shouldManage, "ip", lbIP)

		serviceKey := req.NamespacedName
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latest := &corev1.Service{}
			if err := r.Get(ctx, serviceKey, latest); err != nil {
				return err
			}
			if controllerutil.ContainsFinalizer(latest, config.FinalizerLabel) {
				*service = *latest
				return nil
			}
			controllerutil.AddFinalizer(latest, config.FinalizerLabel)
			if err := r.Update(ctx, latest); err != nil {
				return err
			}
			*service = *latest
			return nil
		})
		if err != nil {
			logger.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}

		// Re-fetch service to get latest state after finalizer addition
		if err := r.Get(ctx, req.NamespacedName, service); err != nil {
			logger.Error(err, "Failed to re-fetch service after finalizer addition")
			return ctrl.Result{}, err
		}

		return ctrl.Result{Requeue: true}, nil // Requeue to continue processing
	}

	// Remove finalizer if service no longer needs management
	if !shouldManage && controllerutil.ContainsFinalizer(service, config.FinalizerLabel) {
		logger.Info("Removing finalizer from non-managed service", "should_manage", shouldManage, "has_finalizer", controllerutil.ContainsFinalizer(service, config.FinalizerLabel))

		// Clean up port forward rules before removing finalizer
		if err := r.finalizeService(ctx, service); err != nil {
			logger.Error(err, "Failed to cleanup port forward rules during finalizer removal")
			return ctrl.Result{}, err
		}

		controllerutil.RemoveFinalizer(service, config.FinalizerLabel)
		if err := r.Update(ctx, service); err != nil {
			logger.Error(err, "Failed to remove finalizer")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Early return for services that don't need management and don't have finalizers
	if !shouldManage && !controllerutil.ContainsFinalizer(service, config.FinalizerLabel) {
		logger.V(1).Info("Service does not meet processing criteria", "should_manage", shouldManage, "has_finalizer", controllerutil.ContainsFinalizer(service, config.FinalizerLabel))
		return ctrl.Result{}, nil
	}

	desiredConfigs, err := helpers.BuildPortConfigs(service, lbIP, config.FilterAnnotation)
	if err != nil {
		logger.Error(err, "Failed to calculate desired state for service")
		return ctrl.Result{}, err
	}

	state, err := r.reconcileRouterState(ctx, service, serviceKey, lbIP, desiredConfigs)
	if err != nil {
		if state.result != nil && len(state.result.Failed) > 0 {
			logger.Error(err, "Failed to execute operations",
				"failed_count", len(state.result.Failed))
			r.publishFailedOperationEvents(ctx, service, state.result)
		} else {
			logger.Error(err, "Failed to reconcile service")
		}
		return ctrl.Result{}, err
	}

	if state.result != nil {
		logger.V(1).Info("Successfully processed service changes",
			"created_count", len(state.result.Created),
			"updated_count", len(state.result.Updated),
			"deleted_count", len(state.result.Deleted))

		r.publishSuccessfulOperationEvents(ctx, service, state.result)

		// Publish ownership-taking events
		if r.EventPublisher != nil {
			for _, op := range state.operations {
				if op.Reason == "ownership_takeover" {
					oldRuleName := op.ExistingRule.Name
					newRuleName := op.Config.Name
					r.EventPublisher.PublishPortForwardTakenOwnershipEvent(ctx, service,
						oldRuleName, newRuleName, op.Config.DstPort, op.Config.Protocol)
				}
			}
		}
	} else {
		logger.V(1).Info("No relevant changes detected")
	}

	return ctrl.Result{}, nil
}

type serviceRouterReconcileResult struct {
	operations []PortOperation
	result     *OperationResult
}

// reconcileRouterState runs the router read/check/write sequence for a
// Service inside one router mutation transaction.
func (r *PortForwardReconciler) reconcileRouterState(ctx context.Context, service *corev1.Service, serviceKey, lbIP string, desiredConfigs []routers.PortConfig) (serviceRouterReconcileResult, error) {
	logger := ctrllog.FromContext(ctx)
	var state serviceRouterReconcileResult

	err := r.RouterMutations.Do(ctx, func() error {
		// Get current router state once per reconcile to ensure data consistency
		allCurrentRules, err := r.Router.ListAllPortForwards(ctx)
		if err != nil {
			return fmt.Errorf("failed to list current port forwards: %w", err)
		}

		if err := checkForeignManagedRuleConflicts(allCurrentRules, desiredConfigs, func(rule *unifi.PortForward) bool {
			return ruleBelongsToService(rule.Name, service)
		}); err != nil {
			return err
		}
		if err := helpers.ReservePorts(desiredConfigs, serviceKey); err != nil {
			return err
		}

		currentRules := filterRulesForService(allCurrentRules, service)
		logger.V(1).Info("Filtered router rules for service",
			"service", serviceKey,
			"matched_rules", len(currentRules),
			"total_rules", len(allCurrentRules))
		logServiceVsRouterStateDifferences(ctx, lbIP, currentRules, service.Name, service.Namespace)

		// Create change context for this reconciliation using fresh router state
		changeContext := r.detectChanges(ctx, service, serviceKey, currentRules, lbIP, desiredConfigs)

		if !changeContext.HasRelevantChanges() {
			return helpers.ReplacePortClaims(desiredConfigs, serviceKey)
		}

		logger.V(1).Info("Processing service changes",
			"has_relevant", changeContext.HasRelevantChanges(),
			"ip_changed", changeContext.IPChanged,
			"annotation_changed", changeContext.AnnotationChanged,
			"spec_changed", changeContext.SpecChanged)

		// Pass every router rule so manual/other-service conflicts are detected;
		// calculateDelta filters for this service's own rules itself.
		state.operations = r.calculateDelta(allCurrentRules, desiredConfigs, changeContext, service)
		logger.V(1).Info("Calculated port operations", "total_operations", len(state.operations))

		result, err := r.executeOperationsLocked(ctx, state.operations)
		state.result = result
		if err != nil {
			return err
		}
		return helpers.ReplacePortClaims(desiredConfigs, serviceKey)
	})

	return state, err
}

func (r *PortForwardReconciler) publishFailedOperationEvents(ctx context.Context, service *corev1.Service, result *OperationResult) {
	if r.EventPublisher == nil || result == nil {
		return
	}
	for _, failedErr := range result.Failed {
		r.EventPublisher.PublishPortForwardFailedEvent(ctx, service,
			"", "", "", ports.Spec{}, "", "OperationFailed", failedErr)
	}
}

func (r *PortForwardReconciler) publishSuccessfulOperationEvents(ctx context.Context, service *corev1.Service, result *OperationResult) {
	if r.EventPublisher == nil || result == nil {
		return
	}
	if len(result.Created)+len(result.Updated)+len(result.Deleted) == 0 {
		return
	}

	lbIP := serviceDestinationIP(ctx, r.Client, service)
	for _, created := range result.Created {
		portName := helpers.GetPortNameByNumber(service, created.FwdPort.Low())
		r.EventPublisher.PublishPortForwardCreatedEvent(ctx, service,
			portName, fmt.Sprintf("%s:%s", created.DstPort, created.FwdPort),
			lbIP, created.DstIP, created.FwdPort, created.DstPort, created.Protocol, "RulesCreatedSuccessfully")
	}

	for _, updated := range result.Updated {
		r.EventPublisher.PublishPortForwardUpdatedEvent(ctx, service, updated.Name,
			fmt.Sprintf("%s:%s", updated.DstPort, updated.FwdPort),
			lbIP, updated.DstIP, updated.DstPort, updated.Protocol, "RulesUpdatedSuccessfully")
	}

	for _, deleted := range result.Deleted {
		portName := helpers.GetPortNameByNumber(service, deleted.FwdPort.Low())
		r.EventPublisher.PublishPortForwardDeletedEvent(ctx, service,
			portName, fmt.Sprintf("%s:%s", deleted.DstPort, deleted.FwdPort),
			deleted.DstPort, deleted.Protocol, "RulesDeletedSuccessfully",
		)
	}
}

// shouldProcessService checks if a service needs port forwarding processing
func (r *PortForwardReconciler) shouldProcessService(ctx context.Context, service *corev1.Service, lbIP string) bool {
	annotations := service.GetAnnotations()
	if annotations == nil {
		return false
	}

	// Check for required annotations
	_, hasPortAnnotation := annotations[config.FilterAnnotation]
	if !hasPortAnnotation {
		// Note: Using Info with V(1) instead of Debug since logr doesn't have Debug
		ctrllog.FromContext(ctx).V(1).Info(
			fmt.Sprintf("Service %s/%s does not contain FilterAnnotation %s", service.Namespace, service.Name, config.FilterAnnotation),
		)
		return false
	}

	if lbIP == "" {
		ctrllog.FromContext(ctx).V(1).Info(
			fmt.Sprintf("Service %s/%s has no LoadBalancer IP assigned", service.Namespace, service.Name),
		)
		return false
	}

	// Service should be managed if it has annotations and IP, regardless of finalizer state
	// Finalizer addition/removal is handled in the main reconcile logic
	return true
}

// handleFinalizerCleanup performs cleanup when service is being deleted with finalizer
// New behavior: Only remove finalizer on successful cleanup, implement retry logic
func (r *PortForwardReconciler) handleFinalizerCleanup(ctx context.Context, service *corev1.Service) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx)
	serviceKey := fmt.Sprintf("%s/%s", service.Namespace, service.Name)

	// Check if we should give up on cleanup (5 retries + 2-hour deadline)
	if r.shouldGiveUpOnCleanup(serviceKey) {
		logger.Error(nil, "CLEANUP FAILED PERMANENTLY - manual intervention required",
			"service", serviceKey,
			"retry_count", r.getCleanupRetryCount(serviceKey),
			"finalizer_status", "WILL_REMAIN_FOREVER",
			"action", "service deletion is blocked until manual cleanup")
		return ctrl.Result{}, nil // Don't requeue, but don't remove finalizer
	}

	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := r.finalizeService(cleanupCtx, service); err != nil {
		r.recordCleanupRetry(serviceKey)
		interval := r.calculateRetryInterval(serviceKey)

		logger.Error(err, "CLEANUP FAILED, will retry",
			"service", serviceKey,
			"retry_count", r.getCleanupRetryCount(serviceKey),
			"retry_interval", interval,
			"max_retries", MaxCleanupRetries,
			"total_deadline", CleanupDeadline)

		return ctrl.Result{RequeueAfter: interval}, err
	}

	// Only remove finalizer on successful cleanup
	r.clearCleanupRetries(serviceKey)

	// Mark service as recently cleaned up to prevent duplicate processing
	r.markServiceCleanup(serviceKey)

	controllerutil.RemoveFinalizer(service, config.FinalizerLabel)

	if err := r.Update(ctx, service); err != nil {
		logger.Error(err, "removing finalizer after successful cleanup",
			"service", serviceKey)
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// finalizeService handles cleanup logic when a service with our finalizer is deleted
func (r *PortForwardReconciler) finalizeService(ctx context.Context, service *corev1.Service) error {
	logger := ctrllog.FromContext(ctx)
	serviceKey := fmt.Sprintf("%s/%s", service.Namespace, service.Name)
	var deleted []routers.PortConfig

	err := r.RouterMutations.Do(ctx, func() error {
		var err error
		_, deleted, err = r.cleanupServiceRulesLocked(ctx, service, "ServiceCleanup")
		return err
	})
	if err != nil {
		logger.Error(err, "cleanup operations failed", "service", serviceKey)
		return err
	}

	// Publish deletion events for successfully removed ports
	if r.EventPublisher != nil {
		for _, deletedConfig := range deleted {
			portName := helpers.GetPortNameByNumber(service, deletedConfig.FwdPort.Low())
			r.EventPublisher.PublishPortForwardDeletedEvent(ctx, service,
				portName, fmt.Sprintf("%s:%s", deletedConfig.DstPort, deletedConfig.FwdPort),
				deletedConfig.DstPort, deletedConfig.Protocol, "ServiceCleanup")
		}
	}

	logger.V(1).Info("service cleanup completed successfully",
		"service", serviceKey,
		"rules_removed", len(deleted))

	return nil
}

// cleanupServiceRulesLocked removes every router rule owned by the service and
// releases its tracked ports. The caller must hold the router mutation
// transaction.
func (r *PortForwardReconciler) cleanupServiceRulesLocked(ctx context.Context, service *corev1.Service, reason string) (int, []routers.PortConfig, error) {
	if service == nil {
		return 0, nil, nil
	}
	serviceKey := fmt.Sprintf("%s/%s", service.Namespace, service.Name)
	return r.cleanupServiceRulesWithMatcherLocked(ctx, serviceKey, func(rule *unifi.PortForward) bool {
		return ruleBelongsToService(rule.Name, service)
	}, reason)
}

func (r *PortForwardReconciler) cleanupServiceRulesForMissing(ctx context.Context, namespace, name, reason string) (int, []routers.PortConfig, error) {
	serviceKey := fmt.Sprintf("%s/%s", namespace, name)
	return r.cleanupServiceRulesWithMatcherLocked(ctx, serviceKey, func(rule *unifi.PortForward) bool {
		return ruleBelongsToServiceForMissing(rule.Name, serviceKey)
	}, reason)
}

func (r *PortForwardReconciler) cleanupServiceRulesWithMatcherLocked(ctx context.Context, serviceKey string, belongs func(*unifi.PortForward) bool, reason string) (int, []routers.PortConfig, error) {
	currentRules, err := r.Router.ListAllPortForwards(ctx)
	if err != nil {
		return 0, nil, err
	}

	var operations []PortOperation
	for _, rule := range currentRules {
		if belongs(rule) {
			operations = append(operations, PortOperation{
				Type:         OpDelete,
				Config:       configFromRule(rule),
				ExistingRule: rule,
				Reason:       reason,
			})
		}
	}

	result, err := r.executeCleanupOperations(ctx, operations, reason)
	if err != nil {
		return len(currentRules), nil, err
	}
	// Clear ports tracked for this Service whose router rules were already
	// gone, so a stale entry cannot block reuse forever.
	helpers.UnmarkPortsForService(serviceKey)
	return len(currentRules), result.Deleted, nil
}

// filterRulesForService returns router rules whose names belong to service.
func filterRulesForService(allCurrentRules []*unifi.PortForward, service *corev1.Service) []*unifi.PortForward {
	var currentRules []*unifi.PortForward
	for _, rule := range allCurrentRules {
		if ruleBelongsToService(rule.Name, service) {
			currentRules = append(currentRules, rule)
		}
	}
	return currentRules
}

// detectChanges determines what changes are needed using fresh router state
func (r *PortForwardReconciler) detectChanges(ctx context.Context, service *corev1.Service, serviceKey string, currentRules []*unifi.PortForward, lbIP string, desiredConfigs []routers.PortConfig) *ChangeContext {
	changeContext := &ChangeContext{
		ServiceKey:       serviceKey,
		ServiceNamespace: service.Namespace,
		ServiceName:      service.Name,
	}
	if r.portConfigsMatch(ctx, currentRules, desiredConfigs, lbIP) {
		return changeContext
	}

	r.fallbackToIPChangeDetection(currentRules, lbIP, changeContext)
	changeContext.SpecChanged = true
	return changeContext
}

// PerformInitialReconciliationSync verifies router connectivity on startup
// Legacy map synchronization removed - now using fresh router state on every reconciliation
func (r *PortForwardReconciler) PerformInitialReconciliationSync(ctx context.Context) error {
	logger := ctrllog.FromContext(ctx).WithValues("operation", "initial_reconciliation_sync")

	// Verify router connectivity and get initial state
	_, err := r.Router.ListAllPortForwards(ctx)
	if err != nil {
		return fmt.Errorf("failed to verify router connectivity: %w", err)
	}

	logger.Info("Initial reconciliation sync completed - router connectivity verified")
	return nil
}

// handleMissingServiceCleanup handles cleanup when service object is already deleted from Kubernetes
// This is critical race condition recovery path
func (r *PortForwardReconciler) handleMissingServiceCleanup(ctx context.Context, namespacedName client.ObjectKey) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx)
	serviceKey := fmt.Sprintf("%s/%s", namespacedName.Namespace, namespacedName.Name)
	var (
		totalRules      int
		rulesRemoved    int
		hadTrackedPorts bool
	)

	err := r.RouterMutations.Do(ctx, func() error {
		var deleted []routers.PortConfig
		hadTrackedPorts = helpers.HasReservedPorts(serviceKey)
		var cleanupErr error
		totalRules, deleted, cleanupErr = r.cleanupServiceRulesForMissing(ctx, namespacedName.Namespace, namespacedName.Name, "MissingServiceCleanup")
		rulesRemoved = len(deleted)
		return cleanupErr
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	if rulesRemoved > 0 || hadTrackedPorts {
		// Mark service as recently cleaned up if any rules or tracked ports were cleaned.
		r.markServiceCleanup(serviceKey)

		logger.Info("missing service cleanup completed successfully",
			"service_key", serviceKey,
			"total_rules", totalRules,
			"rules_removed", rulesRemoved)
	}

	// Return success - service is already deleted, no need to requeue
	return ctrl.Result{}, nil
}

// markServiceCleanup records that a service was recently cleaned up
func (r *PortForwardReconciler) markServiceCleanup(serviceKey string) {
	r.cleanupMutex.Lock()
	defer r.cleanupMutex.Unlock()
	if r.recentCleanups == nil {
		r.recentCleanups = make(map[string]time.Time)
	}
	r.recentCleanups[serviceKey] = time.Now()

	// Clean up old entries periodically
	r.cleanupOldEntries()
}

// isRecentlyCleaned checks if service was cleaned up within cleanup window
func (r *PortForwardReconciler) isRecentlyCleaned(serviceKey string) bool {
	r.cleanupMutex.RLock()
	defer r.cleanupMutex.RUnlock()

	if cleanupTime, exists := r.recentCleanups[serviceKey]; exists {
		return time.Since(cleanupTime) < r.cleanupWindow
	}
	return false
}

// cleanupOldEntries removes cleanup entries older than window
func (r *PortForwardReconciler) cleanupOldEntries() {
	cutoff := time.Now().Add(-r.cleanupWindow)
	for serviceKey, cleanupTime := range r.recentCleanups {
		if cleanupTime.Before(cutoff) {
			delete(r.recentCleanups, serviceKey)
		}
	}
}

// recordCleanupRetry increments the retry count for a service
func (r *PortForwardReconciler) recordCleanupRetry(serviceKey string) {
	r.cleanupMutex.Lock()
	defer r.cleanupMutex.Unlock()
	if r.cleanupRetryCount == nil {
		r.cleanupRetryCount = make(map[string]int)
	}
	r.cleanupRetryCount[serviceKey]++
}

// getCleanupRetryCount gets the current retry count for a service
func (r *PortForwardReconciler) getCleanupRetryCount(serviceKey string) int {
	r.cleanupMutex.RLock()
	defer r.cleanupMutex.RUnlock()
	return r.cleanupRetryCount[serviceKey]
}

// clearCleanupRetries removes retry tracking for a service
func (r *PortForwardReconciler) clearCleanupRetries(serviceKey string) {
	r.cleanupMutex.Lock()
	defer r.cleanupMutex.Unlock()
	delete(r.cleanupRetryCount, serviceKey)
}

// calculateRetryInterval calculates exponential backoff interval
func (r *PortForwardReconciler) calculateRetryInterval(serviceKey string) time.Duration {
	retryCount := r.getCleanupRetryCount(serviceKey)
	// Exponential backoff: 30s * 2^retryCount, capped at 10 minutes
	backoff := time.Duration(float64(CleanupRetryStartInterval) * math.Pow(2, float64(retryCount)))
	if backoff > CleanupRetryMaxInterval {
		backoff = CleanupRetryMaxInterval
	}
	return backoff
}

// shouldGiveUpOnCleanup checks if we should give up on cleanup due to retry limits and deadline
func (r *PortForwardReconciler) shouldGiveUpOnCleanup(serviceKey string) bool {
	retryCount := r.getCleanupRetryCount(serviceKey)

	// Give up if we've exceeded max retries
	if retryCount >= MaxCleanupRetries {
		return true
	}

	// Check if total retry time exceeds deadline (approximate calculation)
	var totalRetryTime time.Duration
	for i := 0; i <= retryCount; i++ {
		interval := time.Duration(float64(CleanupRetryStartInterval) * math.Pow(2, float64(i)))
		if interval > CleanupRetryMaxInterval {
			interval = CleanupRetryMaxInterval
		}
		totalRetryTime += interval
	}

	return totalRetryTime > CleanupDeadline
}

// SetupWithManager sets up the controller with a manager
func (r *PortForwardReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.RouterMutations.validate(); err != nil {
		return err
	}
	r.Recorder = mgr.GetEventRecorderFor("unifi-port-forward")
	r.EventPublisher = NewEventPublisher(r.Client, r.Recorder, r.Scheme)

	// Legacy map initialization removed - now using fresh router state on every reconciliation

	// Initialize duplicate event detection
	r.recentCleanups = make(map[string]time.Time)
	r.cleanupWindow = 2 * time.Second

	// Initialize cleanup retry tracking
	r.cleanupRetryCount = make(map[string]int)

	eventFilter := ServiceChangePredicate{}

	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Service{}).
		WithEventFilter(eventFilter).
		Named("port-forward-controller").
		Complete(r)
}

// portConfigsMach returns true if the states are identical, false if changes are needed
func (r *PortForwardReconciler) portConfigsMatch(ctx context.Context, currentRules []*unifi.PortForward, desiredConfigs []routers.PortConfig, expectedIP string) bool {
	if len(currentRules) != len(desiredConfigs) {
		return false
	}

	// Build maps for efficient comparison
	currentMap := make(map[string]*unifi.PortForward)
	for _, rule := range currentRules {
		currentMap[rulePortKey(rule)] = rule
	}

	// Check each desired config against current state
	for _, desired := range desiredConfigs {
		current, exists := currentMap[portKey(desired.DstPort, desired.FwdPort, desired.Protocol)]
		if !exists {
			return false // Rule doesn't exist
		}

		if current.Fwd != expectedIP {
			ctrllog.FromContext(ctx).Info("IP mismatch detected in portConfigsMatch",
				"rule_name", current.Name,
				"current_fwd_ip", current.Fwd,
				"desired_fwd_ip", desired.DstIP,
				"expected_service_ip", expectedIP)
			return false // IP changed
		}

		if routerRuleMismatch(current, desired) != "" {
			return false
		}
	}

	return true // All configurations match
}

// fallbackToIPChangeDetection provides fallback when desired state calculation fails
func (r *PortForwardReconciler) fallbackToIPChangeDetection(currentRules []*unifi.PortForward, lbIP string, changeContext *ChangeContext) *ChangeContext {
	ipChanged, oldIP, newIP := compareIPsWithRouterState(lbIP, currentRules)
	if ipChanged {
		changeContext.IPChanged = true
		changeContext.OldIP = oldIP
		changeContext.NewIP = newIP
	}
	return changeContext
}
