package controller

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"
	"unifi-port-forward/pkg/utils"
	"unifi-port-forward/testutils"
)

type testGate struct {
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func newTestGate(t *testing.T) *testGate {
	t.Helper()
	g := &testGate{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(g.Release)
	return g
}

func (g *testGate) Enter() {
	g.enterOnce.Do(func() {
		close(g.entered)
		<-g.release
	})
}

func (g *testGate) Release() {
	g.releaseOnce.Do(func() { close(g.release) })
}

func (g *testGate) WaitEntered(t *testing.T, what string) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s was not reached", what)
	}
}

func waitResult(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

func waitServiceRefs(t *testing.T, lock *RouterMutationLock, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		lock.serviceMu.Lock()
		entry := lock.serviceLocks[key]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		lock.serviceMu.Unlock()
		if refs == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("service lock refs for %s = %d, want %d", key, refs, want)
		}
		time.Sleep(time.Millisecond)
	}
}

type hookClient struct {
	client.Client
	beforeUpdate       func()
	beforeStatusUpdate func()
}

func (c *hookClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.beforeUpdate != nil {
		c.beforeUpdate()
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *hookClient) Status() client.SubResourceWriter {
	return &hookStatusWriter{SubResourceWriter: c.Client.Status(), beforeUpdate: c.beforeStatusUpdate}
}

type hookStatusWriter struct {
	client.SubResourceWriter
	beforeUpdate func()
}

func (w *hookStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if w.beforeUpdate != nil {
		w.beforeUpdate()
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func assertRouterLockFree(t *testing.T, lock *RouterMutationLock) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := lock.Do(ctx, func() error { return nil }); err != nil {
		t.Fatalf("router mutation lock was held: %v", err)
	}
}

func newServiceTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func TestRouterMutationLockZeroValueRejected(t *testing.T) {
	var lock RouterMutationLock
	if err := lock.Do(context.Background(), func() error { return nil }); err == nil {
		t.Fatal("zero-value RouterMutationLock should be rejected")
	}
	if _, err := lock.lockService(context.Background(), "default/web"); err == nil {
		t.Fatal("zero-value RouterMutationLock lockService should be rejected")
	}

	var nilLock *RouterMutationLock
	if _, err := nilLock.lockService(context.Background(), "default/web"); err == nil {
		t.Fatal("nil RouterMutationLock lockService should be rejected")
	}
}

func TestPublishSuccessfulOperationEventsWithoutCreates(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	reconciler := &PortForwardReconciler{
		EventPublisher: NewEventPublisher(nil, recorder, nil),
	}
	service := testManagedLBService("events", 18080)
	result := &OperationResult{
		Updated: []routers.PortConfig{{
			Name:     "default/events:http",
			DstPort:  ports.FromPort(18080),
			FwdPort:  ports.FromPort(80),
			DstIP:    "192.168.1.100",
			Protocol: "tcp",
		}},
		Deleted: []routers.PortConfig{{
			Name:     "default/events:old",
			DstPort:  ports.FromPort(18081),
			FwdPort:  ports.FromPort(80),
			DstIP:    "192.168.1.100",
			Protocol: "tcp",
		}},
	}

	reconciler.publishSuccessfulOperationEvents(context.Background(), service, result)

	for _, want := range []string{EventPortForwardUpdated, EventPortForwardDeleted} {
		select {
		case event := <-recorder.Events:
			if !strings.Contains(event, want) {
				t.Fatalf("event = %q, want reason %q", event, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing %s event", want)
		}
	}
}

func TestRouterMutationLockServiceKeysAreIndependent(t *testing.T) {
	lock := NewRouterMutationLock()

	unlockA, err := lock.lockService(context.Background(), "default/a")
	if err != nil {
		t.Fatalf("lock default/a: %v", err)
	}

	otherKeyDone := make(chan error, 1)
	go func() {
		unlock, err := lock.lockService(context.Background(), "default/b")
		if err != nil {
			otherKeyDone <- err
			return
		}
		unlock()
		otherKeyDone <- nil
	}()
	if err := waitResult(t, otherKeyDone, "other-key service lock"); err != nil {
		t.Fatalf("service lock for another key failed: %v", err)
	}

	sameKeyDone := make(chan error, 1)
	go func() {
		unlock, err := lock.lockService(context.Background(), "default/a")
		if err != nil {
			sameKeyDone <- err
			return
		}
		unlock()
		sameKeyDone <- nil
	}()
	waitServiceRefs(t, lock, "default/a", 2)
	select {
	case err := <-sameKeyDone:
		t.Fatalf("service lock for same key was not held: %v", err)
	default:
	}

	unlockA()
	if err := waitResult(t, sameKeyDone, "same-key service lock"); err != nil {
		t.Fatalf("service lock did not release: %v", err)
	}
}

func TestRouterMutationLockServiceWaitHonorsContextAndCleansUp(t *testing.T) {
	lock := NewRouterMutationLock()
	unlock, err := lock.lockService(context.Background(), "default/wait")
	if err != nil {
		t.Fatalf("lock default/wait: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan error, 1)
	go func() {
		waiterUnlock, err := lock.lockService(ctx, "default/wait")
		if err != nil {
			waitDone <- err
			return
		}
		waiterUnlock()
		waitDone <- nil
	}()

	waitServiceRefs(t, lock, "default/wait", 2)

	cancel()
	if err := waitResult(t, waitDone, "context-canceled service lock"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lockService error = %v, want context.Canceled", err)
	}

	unlock()
	lock.serviceMu.Lock()
	entries := len(lock.serviceLocks)
	lock.serviceMu.Unlock()
	if entries != 0 {
		t.Fatalf("serviceLocks entries = %d, want 0 after release", entries)
	}
}

func TestRouterMutationLockNotHeldDuringFinalizerUpdate(t *testing.T) {
	env := NewControllerTestEnv(t)
	defer env.Cleanup()

	gate := newTestGate(t)
	env.Controller.Client = &hookClient{
		Client:       env.Controller.Client,
		beforeUpdate: gate.Enter,
	}

	ctx := context.Background()
	service := env.CreateTestService("default", "blocked-finalizer",
		map[string]string{config.FilterAnnotation: "18080:http"},
		[]corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		"192.168.1.100")
	if err := env.CreateService(ctx, service); err != nil {
		t.Fatalf("create service: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := env.Controller.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: "default", Name: "blocked-finalizer"},
		})
		done <- err
	}()

	gate.WaitEntered(t, "finalizer update")
	assertRouterLockFree(t, env.Controller.RouterMutations)
	gate.Release()
	if err := waitResult(t, done, "reconcile"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
}

func TestRouterMutationLockNotHeldDuringNATStatusUpdate(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)

	gate := newTestGate(t)
	env.reconciler.Client = &hookClient{
		Client:             env.reconciler.Client,
		beforeStatusUpdate: gate.Enter,
	}

	done := make(chan error, 1)
	go func() {
		_, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name},
		})
		done <- err
	}()

	gate.WaitEntered(t, "status update")
	assertRouterLockFree(t, env.reconciler.RouterMutations)
	gate.Release()
	if err := waitResult(t, done, "reconcile"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
}

type blockingRecorder struct {
	reason string
	gate   *testGate
}

func (r *blockingRecorder) maybeBlock(reason string) {
	if reason == r.reason {
		r.gate.Enter()
	}
}

func (r *blockingRecorder) Event(_ runtime.Object, _, reason, _ string) {
	r.maybeBlock(reason)
}

func (r *blockingRecorder) Eventf(_ runtime.Object, _, reason, _ string, _ ...interface{}) {
	r.maybeBlock(reason)
}

func (r *blockingRecorder) AnnotatedEventf(_ runtime.Object, _ map[string]string, _, reason, _ string, _ ...interface{}) {
	r.maybeBlock(reason)
}

func TestPeriodicReconciliationReleasesLockBetweenServices(t *testing.T) {
	helpers.ClearPortConflictTracking()

	scheme := newServiceTestScheme(t)

	services := []client.Object{
		testManagedLBService("svc-a", 18080),
		testManagedLBService("svc-b", 18081),
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(services...).Build()

	router := testutils.NewMockRouter()
	gate := newTestGate(t)
	recorder := &blockingRecorder{reason: EventDriftCorrected, gate: gate}

	lock := NewRouterMutationLock()
	publisher := NewEventPublisher(nil, recorder, scheme)
	periodic := NewPeriodicReconciler(fakeClient, scheme, router, &config.Config{SyncInterval: time.Minute}, publisher, lock)

	done := make(chan error, 1)
	go func() {
		done <- periodic.performFullReconciliation(context.Background(), time.Now())
	}()

	gate.WaitEntered(t, "drift corrected event")

	// The event is published after a service correction has released the
	// transaction, while the pass still has another service to process.
	assertRouterLockFree(t, lock)
	gate.Release()

	if err := waitResult(t, done, "periodic reconciliation"); err != nil {
		t.Fatalf("periodic reconciliation failed: %v", err)
	}
	if got := router.GetPortForwardCount(); got != 2 {
		t.Fatalf("port forward count = %d, want 2", got)
	}
}

func testManagedLBService(name string, externalPort int) *corev1.Service {
	service := loadBalancerService(name, "default", "http", 80, "192.168.1.100")
	service.Annotations = map[string]string{config.FilterAnnotation: strconv.Itoa(externalPort) + ":http"}
	return service
}

type getErrorClient struct {
	client.Client
	err error
}

func (c *getErrorClient) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return c.err
}

func TestReserveServicePortsDistinguishesTransientAndMissingServices(t *testing.T) {
	helpers.ClearPortConflictTracking()

	scheme := newServiceTestScheme(t)
	service := testManagedLBService("refresh", 18080)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service).Build()
	analysis := &DriftAnalysis{ServiceName: "default/refresh", Service: service}

	transientErr := errors.New("apiserver unavailable")
	transient := NewPeriodicReconciler(
		&getErrorClient{Client: fakeClient, err: transientErr},
		scheme,
		testutils.NewMockRouter(),
		&config.Config{SyncInterval: time.Minute},
		nil,
		NewRouterMutationLock(),
	)
	if err := transient.reserveServicePorts(context.Background(), analysis); !errors.Is(err, transientErr) {
		t.Fatalf("transient refresh error = %v, want %v", err, transientErr)
	}

	missing := NewPeriodicReconciler(
		fake.NewClientBuilder().WithScheme(scheme).Build(),
		scheme,
		testutils.NewMockRouter(),
		&config.Config{SyncInterval: time.Minute},
		nil,
		NewRouterMutationLock(),
	)
	if err := missing.reserveServicePorts(context.Background(), analysis); err != nil {
		t.Fatalf("missing service should be skipped, got %v", err)
	}
}

type snapshotListRouter struct {
	*testutils.MockRouter
	calls atomic.Int32
}

func (r *snapshotListRouter) ListAllPortForwards(ctx context.Context) ([]*unifi.PortForward, error) {
	if r.calls.Add(1) == 1 {
		return nil, nil
	}
	return r.MockRouter.ListAllPortForwards(ctx)
}

func TestPeriodicReconciliationRevalidatesFreshRouterState(t *testing.T) {
	helpers.ClearPortConflictTracking()

	scheme := newServiceTestScheme(t)

	service := testManagedLBService("drifted", 18082)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service).Build()

	baseRouter := testutils.NewMockRouter()
	baseRouter.AddPortForwardRule(unifi.PortForward{
		ID:            "existing-rule",
		Name:          "default/drifted:http",
		DstPort:       "18082",
		FwdPort:       "80",
		Fwd:           "192.168.1.100",
		Proto:         "tcp",
		Enabled:       true,
		PfwdInterface: "wan",
		Src:           "any",
	})
	router := &snapshotListRouter{MockRouter: baseRouter}

	periodic := NewPeriodicReconciler(fakeClient, scheme, router, &config.Config{SyncInterval: time.Minute}, nil, NewRouterMutationLock())
	if err := periodic.performFullReconciliation(context.Background(), time.Now()); err != nil {
		t.Fatalf("periodic reconciliation failed: %v", err)
	}

	if got := router.GetCallCount("AddPort"); got != 0 {
		t.Fatalf("AddPort called %d times; fresh state should have prevented correction", got)
	}
	if got := router.GetCallCount("UpdatePort"); got != 0 {
		t.Fatalf("UpdatePort called %d times; fresh state should have prevented correction", got)
	}
	if got := router.GetPortForwardCount(); got != 1 {
		t.Fatalf("port forward count = %d, want 1", got)
	}
	if router.calls.Load() < 2 {
		t.Fatalf("expected snapshot and fresh router list, got %d calls", router.calls.Load())
	}
}

type overrideServiceClient struct {
	client.Client
	annotations map[string]string
}

func (c *overrideServiceClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if service, ok := obj.(*corev1.Service); ok {
		service.Annotations = c.annotations
	}
	return nil
}

func TestPeriodicReconciliationRefreshesServiceBeforeCorrection(t *testing.T) {
	helpers.ClearPortConflictTracking()

	scheme := newServiceTestScheme(t)

	service := testManagedLBService("changing", 19000)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service).Build()
	clientWithOverride := &overrideServiceClient{
		Client:      fakeClient,
		annotations: map[string]string{config.FilterAnnotation: "19001:http"},
	}
	router := testutils.NewMockRouter()

	periodic := NewPeriodicReconciler(clientWithOverride, scheme, router, &config.Config{SyncInterval: time.Minute}, nil, NewRouterMutationLock())
	if err := periodic.performFullReconciliation(context.Background(), time.Now()); err != nil {
		t.Fatalf("periodic reconciliation failed: %v", err)
	}

	rules := router.GetPortForwardRules()
	if len(rules) != 1 {
		t.Fatalf("port forward count = %d, want 1: %+v", len(rules), rules)
	}
	if rules[0].DstPort != "19001" {
		t.Fatalf("DstPort = %q, want refreshed port 19001", rules[0].DstPort)
	}
}

type blockFirstNATListRouter struct {
	*testutils.MockNATRouter
	gate *testGate
}

func (r *blockFirstNATListRouter) ListNATRules(ctx context.Context) ([]*routers.NATPolicy, error) {
	r.gate.Enter()
	return r.MockNATRouter.ListNATRules(ctx)
}

func TestServiceAndNATPolicyMutationsAreSerialized(t *testing.T) {
	helpers.ClearPortConflictTracking()

	scheme := newServiceTestScheme(t)
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	service := testManagedLBService("web", 18083)
	service.Finalizers = []string{config.FinalizerLabel}
	rule := newNATRule()
	rule.Spec.WANPort = 18083

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(service, rule).
		WithStatusSubresource(&v1alpha1.NATPolicyRule{}).
		Build()

	gate := newTestGate(t)
	baseRouter := testutils.NewMockNATRouter()
	baseRouter.SetWANNetworks(routers.WANNetwork{ID: "wan-network-id", Name: "WAN"})
	router := &blockFirstNATListRouter{MockNATRouter: baseRouter, gate: gate}

	lock := NewRouterMutationLock()
	natReconciler := &NATPolicyRuleReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		Router:          router,
		Config:          &config.Config{SyncInterval: time.Minute},
		RouterMutations: lock,
	}
	pfReconciler := &PortForwardReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		Router:          router,
		Config:          &config.Config{},
		RouterMutations: lock,
	}

	natDone := make(chan error, 1)
	go func() {
		_, err := natReconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name},
		})
		natDone <- err
	}()

	gate.WaitEntered(t, "NAT router list")

	serviceDone := make(chan error, 1)
	go func() {
		_, err := pfReconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: service.Namespace, Name: service.Name},
		})
		serviceDone <- err
	}()

	select {
	case err := <-serviceDone:
		t.Fatalf("service reconcile completed while NAT transaction held the lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	gate.Release()

	if err := waitResult(t, natDone, "NAT reconcile"); err != nil {
		t.Fatalf("NAT reconcile failed: %v", err)
	}

	if err := waitResult(t, serviceDone, "service reconcile"); err == nil {
		t.Fatal("service reconcile unexpectedly succeeded despite NAT policy conflict")
	}

	if got := baseRouter.NATRuleCount(); got != 1 {
		t.Fatalf("NAT rule count = %d, want 1", got)
	}
	if got := baseRouter.GetPortForwardCount(); got != 0 {
		t.Fatalf("port forward count = %d, want 0", got)
	}
}

func TestMissingServiceCleanupReleasesTrackedPorts(t *testing.T) {
	helpers.ClearPortConflictTracking()
	scheme := newServiceTestScheme(t)
	router := testutils.NewMockRouter()
	router.AddPortForwardRule(unifi.PortForward{
		ID:      "gone-rule",
		Name:    "default/gone:http",
		DstPort: "18090",
		FwdPort: "80",
		Fwd:     "192.168.1.100",
		Proto:   "tcp",
	})
	if err := helpers.ReservePorts([]routers.PortConfig{
		{DstPort: ports.MustParse("18090")},
		{DstPort: ports.MustParse("18091")},
	}, "default/gone"); err != nil {
		t.Fatalf("seed port tracking: %v", err)
	}

	reconciler := &PortForwardReconciler{
		Client:          fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme:          scheme,
		Router:          router,
		Config:          &config.Config{},
		RouterMutations: NewRouterMutationLock(),
		recentCleanups:  make(map[string]time.Time),
		cleanupWindow:   2 * time.Second,
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "gone"},
	}); err != nil {
		t.Fatalf("missing service cleanup: %v", err)
	}
	if got := router.GetPortForwardCount(); got != 0 {
		t.Fatalf("router rules left after cleanup: %d", got)
	}
	for _, port := range []string{"18090", "18091"} {
		if err := utils.CheckPortConflict(ports.MustParse(port), "default/new"); err != nil {
			t.Fatalf("tracked port %s was not released: %v", port, err)
		}
	}
}
