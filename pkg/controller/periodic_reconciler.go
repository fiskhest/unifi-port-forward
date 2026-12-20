package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/routers"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// PeriodicReconciler handles periodic full reconciliation to detect and correct drift
// between Kubernetes Service state and UniFi router port forwarding rules.
type PeriodicReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Router routers.Router
	Config *config.Config

	RouterMutations *RouterMutationLock
	ops             *PortForwardReconciler

	// Periodic reconciliation specific
	ticker         *time.Ticker
	stopCh         chan struct{}
	eventPublisher *EventPublisher
	interval       time.Duration
}

// NewPeriodicReconciler creates a new periodic reconciler using the configured sync interval
func NewPeriodicReconciler(client client.Client, scheme *runtime.Scheme, router routers.Router, config *config.Config, eventPublisher *EventPublisher, routerMutations *RouterMutationLock) *PeriodicReconciler {
	return &PeriodicReconciler{
		Client:          client,
		Scheme:          scheme,
		Router:          router,
		Config:          config,
		RouterMutations: routerMutations,
		ops:             &PortForwardReconciler{Router: router, Config: config},
		eventPublisher:  eventPublisher,
		interval:        config.SyncInterval,
		stopCh:          make(chan struct{}),
	}
}

// Start begins the periodic reconciliation loop
func (r *PeriodicReconciler) Start(ctx context.Context) error {
	if err := r.RouterMutations.validate(); err != nil {
		return err
	}
	logger := ctrllog.FromContext(ctx).WithValues("component", "periodic-reconciler")
	logger.V(1).Info("Starting periodic reconciler", "interval", r.interval.String())

	r.ticker = time.NewTicker(r.interval)
	defer r.ticker.Stop()

	if err := r.performInitialReconciliation(ctx); err != nil {
		logger.Error(err, "Initial reconciliation failed")
	}

	for {
		select {
		case <-ctx.Done():
			logger.Info("Periodic reconciler stopped due to context cancellation")
			return ctx.Err()
		case <-r.stopCh:
			logger.Info("Periodic reconciler stopped via stop channel")
			return nil
		case <-r.ticker.C:
			if err := r.performPeriodicReconciliation(ctx); err != nil {
				logger.Error(err, "Periodic reconciliation cycle failed")
			}
		}
	}
}

// Stop gracefully shuts down the periodic reconciler
func (r *PeriodicReconciler) Stop() error {
	logger := ctrllog.FromContext(context.Background()).WithValues("component", "periodic-reconciler")

	close(r.stopCh)

	if r.ticker != nil {
		r.ticker.Stop()
	}

	logger.Info("Periodic reconciler stopped successfully")
	return nil
}

// performInitialReconciliation performs the first reconciliation when the controller starts
func (r *PeriodicReconciler) performInitialReconciliation(ctx context.Context) error {
	startTime := time.Now()
	return r.performFullReconciliation(ctx, startTime)
}

// performPeriodicReconciliation executes a full reconciliation cycle
func (r *PeriodicReconciler) performPeriodicReconciliation(ctx context.Context) error {
	startTime := time.Now()

	return r.performFullReconciliation(ctx, startTime)
}

// performFullReconciliation performs the complete reconciliation process
func (r *PeriodicReconciler) performFullReconciliation(ctx context.Context, startTime time.Time) error {
	logger := ctrllog.FromContext(ctx).WithValues("component", "periodic-reconciler")

	allRouterRules, err := r.Router.ListAllPortForwards(ctx)
	if err != nil {
		return fmt.Errorf("failed to list router rules: %w", err)
	}
	logger.V(1).Info("Retrieved router rules", "count", len(allRouterRules))

	managedServices, err := r.getAllManagedServices(ctx)
	if err != nil {
		return fmt.Errorf("failed to get managed services: %w", err)
	}
	logger.V(1).Info("Retrieved managed services", "count", len(managedServices))

	driftDetector := &DriftDetector{Client: r.Client}
	driftAnalyses, err := driftDetector.AnalyzeAllServicesDrift(ctx, managedServices, allRouterRules)
	if err != nil {
		return fmt.Errorf("failed to analyze drift: %w", err)
	}

	servicesWithDrift := 0
	correctedRules := 0
	failedOperations := 0

	// Keep the process-wide port tracker seeded for services that need no
	// correction. Drifting services reserve refreshed desired ports inside
	// their mutation transaction instead of from this snapshot.
	for _, analysis := range driftAnalyses {
		if analysis.HasDrift {
			continue
		}
		if err := r.reserveServicePorts(ctx, analysis); err != nil {
			logger.Error(err, "Failed to reserve ports for service", "service", analysis.ServiceName)
			failedOperations++
		}
	}

	logger.V(1).Info("Starting periodic reconciliation cycle", "total_services", len(driftAnalyses))

	for _, analysis := range driftAnalyses {
		if !analysis.HasDrift {
			continue
		}

		result := r.reconcileServiceDrift(ctx, driftDetector, analysis)
		if result.skipped {
			logger.V(1).Info("Skipping drift correction; service state changed or is no longer manageable",
				"service", analysis.ServiceName, "reason", result.err.Error())
			continue
		}

		service := result.service
		hasDrift := result.analysis != nil && result.analysis.HasDrift
		if result.err != nil {
			logger.Error(result.err, "Failed to correct drift for service", "service", analysis.ServiceName)
			failedOperations++

			if hasDrift {
				servicesWithDrift++
				if r.eventPublisher != nil {
					r.eventPublisher.PublishDriftDetectedEvent(ctx, service, result.analysis)
				}
			}
			if r.eventPublisher != nil {
				r.eventPublisher.PublishDriftCorrectionFailedEvent(ctx, service, result.analysis, result.err)
				r.eventPublisher.PublishServicePeriodicReconciliationCompletedEvent(ctx, service, hasDrift, 0, 1)
			}
			continue
		}

		if !hasDrift {
			logger.V(1).Info("Drift no longer present after refresh", "service", analysis.ServiceName)
			continue
		}

		servicesWithDrift++
		logger.Info("Drift detected for service",
			"service", analysis.ServiceName,
			"missing_rules", len(result.analysis.MissingRules),
			"wrong_rules", len(result.analysis.WrongRules),
			"extra_rules", len(result.analysis.ExtraRules))

		correctedRules += result.rulesCorrected
		if r.eventPublisher != nil {
			r.eventPublisher.PublishDriftDetectedEvent(ctx, service, result.analysis)
			r.eventPublisher.PublishDriftCorrectedEvent(ctx, service, result.analysis)
			r.eventPublisher.PublishServicePeriodicReconciliationCompletedEvent(ctx, service, true, result.rulesCorrected, 0)
		}
	}

	duration := time.Since(startTime)
	logger.Info("Synced router and control plane state",
		"total_services", len(managedServices),
		"services_with_drift", servicesWithDrift,
		"corrected_rules", correctedRules,
		"failed_operations", failedOperations,
		"duration", duration.String())

	return nil
}

// serviceStateSkipError marks a Service that no longer needs periodic work
// (deleted, unannotated, unsupported, or without a resolvable address), as
// opposed to a transient cluster or router failure.
type serviceStateSkipError struct {
	reason error
}

func (e *serviceStateSkipError) Error() string { return e.reason.Error() }
func (e *serviceStateSkipError) Unwrap() error { return e.reason }

func skipServiceState(err error) error { return &serviceStateSkipError{reason: err} }

func isServiceStateSkip(err error) bool {
	var skip *serviceStateSkipError
	return errors.As(err, &skip)
}

// refreshDesiredState re-reads the Service and recomputes desired rules
// outside the router mutation transaction so a correction cannot act on a
// snapshot that predates a Service update.
func (r *PeriodicReconciler) refreshDesiredState(ctx context.Context, service *corev1.Service) (*corev1.Service, []routers.PortConfig, error) {
	latest := &corev1.Service{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(service), latest); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, skipServiceState(err)
		}
		return nil, nil, err
	}
	desired, err := desiredPortConfigs(ctx, r.Client, latest)
	if err != nil {
		if destination.IsClientError(err) {
			return nil, nil, err
		}
		return nil, nil, skipServiceState(err)
	}
	return latest, desired, nil
}

func (r *PeriodicReconciler) lockAndRefreshService(ctx context.Context, analysis *DriftAnalysis) (*corev1.Service, []routers.PortConfig, func(), error) {
	unlock, err := r.RouterMutations.lockService(ctx, analysis.ServiceName)
	if err != nil {
		return nil, nil, nil, err
	}
	service, desired, err := r.refreshDesiredState(ctx, analysis.Service)
	if err != nil {
		unlock()
		return nil, nil, nil, err
	}
	return service, desired, unlock, nil
}

// reserveServicePorts refreshes a non-drifting Service under its per-Service
// lock and reserves its desired ports so the tracker is not seeded from a
// stale snapshot.
func (r *PeriodicReconciler) reserveServicePorts(ctx context.Context, analysis *DriftAnalysis) error {
	service, desired, unlock, err := r.lockAndRefreshService(ctx, analysis)
	if err != nil {
		if isServiceStateSkip(err) {
			ctrllog.FromContext(ctx).V(1).Info("Skipping port reservation; service state changed or is no longer manageable",
				"service", analysis.ServiceName, "reason", err.Error())
			return nil
		}
		return fmt.Errorf("refreshing service %s: %w", analysis.ServiceName, err)
	}
	defer unlock()

	serviceKey := fmt.Sprintf("%s/%s", service.Namespace, service.Name)
	// Replace claims inside the router mutation transaction so port tracker
	// ordering matches the router mutations that claim those ports.
	return r.RouterMutations.Do(ctx, func() error {
		if err := helpers.ReplacePortClaims(desired, serviceKey); err != nil {
			return fmt.Errorf("failed to reserve ports for %s: %w", serviceKey, err)
		}
		return nil
	})
}

type serviceDriftResult struct {
	service        *corev1.Service
	analysis       *DriftAnalysis
	rulesCorrected int
	err            error
	skipped        bool
}

// reconcileServiceDrift refreshes one Service and, if drift remains against
// fresh router state, corrects it inside one router mutation transaction.
func (r *PeriodicReconciler) reconcileServiceDrift(ctx context.Context, detector *DriftDetector, analysis *DriftAnalysis) serviceDriftResult {
	service, desiredRules, unlock, err := r.lockAndRefreshService(ctx, analysis)
	if err != nil {
		if isServiceStateSkip(err) {
			return serviceDriftResult{skipped: true, err: err}
		}
		return serviceDriftResult{
			service:  analysis.Service,
			analysis: analysis,
			err:      fmt.Errorf("refreshing service %s: %w", analysis.ServiceName, err),
		}
	}
	defer unlock()

	var fresh *DriftAnalysis
	err = r.RouterMutations.Do(ctx, func() error {
		freshRules, err := r.Router.ListAllPortForwards(ctx)
		if err != nil {
			return fmt.Errorf("failed to list router rules: %w", err)
		}

		fresh = detector.analyzeServiceDriftFromDesired(service, desiredRules, freshRules)
		if err := helpers.ReservePorts(fresh.DesiredRules, fresh.ServiceName); err != nil {
			return err
		}
		if !fresh.HasDrift {
			return helpers.ReplacePortClaims(fresh.DesiredRules, fresh.ServiceName)
		}
		if err := r.applyServiceDriftCorrectionLocked(ctx, fresh); err != nil {
			return err
		}
		return helpers.ReplacePortClaims(fresh.DesiredRules, fresh.ServiceName)
	})
	if err != nil {
		failureAnalysis := analysis
		if fresh != nil {
			failureAnalysis = fresh
		}
		return serviceDriftResult{service: service, analysis: failureAnalysis, err: err}
	}

	corrected := 0
	if fresh.HasDrift {
		corrected = len(fresh.MissingRules) + len(fresh.WrongRules) + len(fresh.ExtraRules)
	}
	return serviceDriftResult{service: service, analysis: fresh, rulesCorrected: corrected}
}

// applyServiceDriftCorrectionLocked applies corrections for a service that has
// drift. The caller must hold the router mutation transaction.
func (r *PeriodicReconciler) applyServiceDriftCorrectionLocked(ctx context.Context, analysis *DriftAnalysis) error {
	var operations []PortOperation
	var createOperations []PortOperation

	// Process DELETE operations first to free up ports for CREATE operations
	for _, wrongRule := range analysis.WrongRules {
		// Classify mismatch type for smart operation selection
		if isSafeUpdate(wrongRule.MismatchType) {
			// Safe change: direct update (can be processed immediately)
			operations = append(operations, PortOperation{
				Type:         OpUpdate,
				Config:       wrongRule.Desired,
				ExistingRule: wrongRule.Current,
				Reason:       "drift_wrong_rule_safe",
			})
		} else {
			// Risky change: delete then recreate
			operations = append(operations, PortOperation{
				Type:         OpDelete,
				Config:       configFromRule(wrongRule.Current), // Copy from current rule for deletion
				ExistingRule: wrongRule.Current,
				Reason:       "drift_wrong_rule_delete",
			})

			// Defer CREATE operation until after all DELETEs
			createOperations = append(createOperations, PortOperation{
				Type:   OpCreate,
				Config: wrongRule.Desired,
				Reason: "drift_wrong_rule_create",
			})
		}
	}

	for _, extraRule := range analysis.ExtraRules {
		operations = append(operations, PortOperation{
			Type:         OpDelete,
			Config:       configFromRule(extraRule),
			ExistingRule: extraRule,
			Reason:       "drift_extra_rule",
		})
	}

	// Process CREATE operations last (after all DELETEs to avoid conflicts)
	for _, missingRule := range analysis.MissingRules {
		createOperations = append(createOperations, PortOperation{
			Type:   OpCreate,
			Config: missingRule,
			Reason: "drift_missing_rule",
		})
	}

	// Add all CREATE operations to the end of the operations list
	operations = append(operations, createOperations...)

	result, err := r.executeOperations(ctx, operations)
	if err != nil {
		return fmt.Errorf("failed to execute drift correction operations: %w", err)
	}

	if len(result.Failed) > 0 {
		return fmt.Errorf("%d operations failed during drift correction", len(result.Failed))
	}

	return nil
}

// executeOperations executes port operations while the router mutation
// transaction is already held. This reuses the existing operation execution
// logic from unified_operations.go.
func (r *PeriodicReconciler) executeOperations(ctx context.Context, operations []PortOperation) (*OperationResult, error) {
	return r.ops.executeOperationsLocked(ctx, operations)
}

// getAllManagedServices retrieves all Kubernetes services that should be managed by the controller
func (r *PeriodicReconciler) getAllManagedServices(ctx context.Context) ([]*corev1.Service, error) {
	logger := ctrllog.FromContext(ctx).WithValues("component", "periodic-reconciler")

	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace("")); err != nil {
		return nil, fmt.Errorf("failed to list services: %w", err)
	}

	var managedServices []*corev1.Service
	for i := range services.Items {
		service := &services.Items[i]

		if r.shouldManageService(ctx, service) {
			managedServices = append(managedServices, service)
		}
	}

	logger.V(1).Info("Filtered managed services",
		"total", len(services.Items),
		"managed", len(managedServices))

	return managedServices, nil
}

// shouldManageService checks if a service should be managed by the periodic reconciler
func (r *PeriodicReconciler) shouldManageService(ctx context.Context, service *corev1.Service) bool {
	annotations := service.GetAnnotations()
	if annotations == nil {
		return false
	}

	_, hasPortAnnotation := annotations[config.FilterAnnotation]
	if !hasPortAnnotation {
		return false
	}

	// A service is only manageable once we can say where its traffic should go.
	// For NodePort that means resolving a node, so this needs the cluster.
	return serviceDestinationIP(ctx, r.Client, service) != ""
}
