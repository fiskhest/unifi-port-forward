package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/filipowm/go-unifi/unifi"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/testutils"
)

func newPFRTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func TestPortForwardRuleDeletionSweepsOwnedRulesWithoutStatusID(t *testing.T) {
	scheme := newPFRTestScheme(t)
	now := metav1.Now()
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gone",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{config.FinalizerLabel},
		},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:    intstr.FromInt32(40000),
			DestinationPort: portStringPtr("40000"),
			Protocol:        protocolTCP,
			DestinationIP:   stringPtr("192.168.1.50"),
			Interface:       "wan",
			Enabled:         true,
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rule).
		WithStatusSubresource(&v1alpha1.PortForwardRule{}).
		Build()
	router := testutils.NewMockRouter()
	router.AddPortForwardRule(unifi.PortForward{ID: "owned-old-port", Name: "default/gone:39999/udp", DstPort: "39999", Proto: "udp"})
	router.AddPortForwardRule(unifi.PortForward{ID: "owned-old-range", Name: "default/gone:39000-39002", DstPort: "39000-39002", Proto: "tcp"})
	router.AddPortForwardRule(unifi.PortForward{ID: "other-rule", Name: "default/other:39999", DstPort: "39999", Proto: "udp"})

	reconciler := &PortForwardRuleReconciler{
		Client:          c,
		Scheme:          scheme,
		Router:          router,
		Config:          &config.Config{},
		Recorder:        &record.FakeRecorder{},
		RouterMutations: NewRouterMutationLock(),
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(rule),
	}); err != nil {
		t.Fatalf("deletion reconcile failed: %v", err)
	}

	rules := router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Name != "default/other:39999" {
		t.Fatalf("owned stale rules were not swept, remaining: %+v", rules)
	}
	got := &v1alpha1.PortForwardRule{}
	err := c.Get(context.Background(), client.ObjectKeyFromObject(rule), got)
	if err == nil && controllerutil.ContainsFinalizer(got, config.FinalizerLabel) {
		t.Fatalf("finalizer still present after successful deletion: %v", got.Finalizers)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get deleted rule: %v", err)
	}
}

type deletingRuleGetClient struct {
	client.Client
	rule *v1alpha1.PortForwardRule
}

func (c *deletingRuleGetClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	rule, ok := obj.(*v1alpha1.PortForwardRule)
	if !ok || key != client.ObjectKeyFromObject(c.rule) {
		return apierrors.NewNotFound(schema.GroupResource{Group: "unifi-port-forward.fiskhe.st", Resource: "portforwardrules"}, key.Name)
	}
	c.rule.DeepCopyInto(rule)
	return nil
}

func TestPortForwardRuleDeletingWithoutFinalizerIsNoop(t *testing.T) {
	scheme := newPFRTestScheme(t)
	now := metav1.Now()
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "deleting",
			Namespace:         "default",
			DeletionTimestamp: &now,
		},
	}
	c := &deletingRuleGetClient{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		rule:   rule,
	}
	reconciler := &PortForwardRuleReconciler{
		Client:          c,
		Scheme:          scheme,
		Router:          testutils.NewMockRouter(),
		Config:          &config.Config{},
		Recorder:        &record.FakeRecorder{},
		RouterMutations: NewRouterMutationLock(),
	}
	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(rule),
	})
	if err != nil {
		t.Fatalf("deleting rule without finalizer should be a noop, got %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Fatalf("unexpected result: %+v", result)
	}
}

type conflictOnceStatusClient struct {
	client.Client
	failNext bool
}

func (c *conflictOnceStatusClient) Status() client.SubResourceWriter {
	return &conflictOnceStatusWriter{SubResourceWriter: c.Client.Status(), failNext: &c.failNext}
}

type conflictOnceStatusWriter struct {
	client.SubResourceWriter
	failNext *bool
}

func (w *conflictOnceStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if *w.failNext {
		*w.failNext = false
		return apierrors.NewConflict(schema.GroupResource{Group: "unifi-port-forward.fiskhe.st", Resource: "portforwardrules"}, obj.GetName(), errors.New("conflict"))
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func TestPortForwardRuleStatusRetryPreservesAppliedFields(t *testing.T) {
	scheme := newPFRTestScheme(t)
	stored := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "status-retry", Namespace: "default"},
	}
	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(stored).
		WithStatusSubresource(&v1alpha1.PortForwardRule{}).
		Build()
	c := &conflictOnceStatusClient{Client: base, failNext: true}
	reconciler := &PortForwardRuleReconciler{
		Client:          c,
		Scheme:          scheme,
		Router:          testutils.NewMockRouter(),
		RouterMutations: NewRouterMutationLock(),
	}

	rule := &v1alpha1.PortForwardRule{}
	if err := base.Get(context.Background(), client.ObjectKeyFromObject(stored), rule); err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(time.Now())
	rule.Status.RouterRuleID = "rule-a,rule-b"
	rule.Status.ExternalPorts = "40000-40001"
	rule.Status.LastAppliedTime = &now
	_ = reconciler.updateRuleStatusWithRetry(context.Background(), rule, v1alpha1.PhaseActive, "")

	got := &v1alpha1.PortForwardRule{}
	if err := base.Get(context.Background(), client.ObjectKeyFromObject(stored), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("Phase = %q, want Active", got.Status.Phase)
	}
	if got.Status.RouterRuleID != "rule-a,rule-b" || got.Status.ExternalPorts != "40000-40001" {
		t.Fatalf("applied status fields were lost on conflict retry: %+v", got.Status)
	}
	if got.Status.LastAppliedTime == nil {
		t.Fatal("LastAppliedTime was lost on conflict retry")
	}
}

func TestReconcilePortForwardRuleAppliesUpdatesAndClearsSourceRestriction(t *testing.T) {
	reconciler, router := newRuleReconciler(t)
	restriction := "192.168.1.25"
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "source-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:        intstr.FromInt32(39300),
			DestinationPort:     portStringPtr("39300"),
			Protocol:            protocolTCP,
			DestinationIP:       stringPtr("192.168.1.50"),
			Interface:           "wan",
			Enabled:             true,
			SourceIPRestriction: &restriction,
		},
	}
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	rules := router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Src != restriction || !rules[0].SrcLimitingEnabled || rules[0].SrcLimitingType != "ip" {
		t.Fatalf("source restriction not applied: %+v", rules)
	}

	updated := "192.168.1.26"
	rule.Spec.SourceIPRestriction = &updated
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("update reconcile: %v", err)
	}
	rules = router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Src != updated || !rules[0].SrcLimitingEnabled || rules[0].SrcLimitingType != "ip" {
		t.Fatalf("source restriction not updated: %+v", rules)
	}

	rule.Spec.SourceIPRestriction = nil
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("clear reconcile: %v", err)
	}
	rules = router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Src != "any" || rules[0].SrcLimitingEnabled || rules[0].SrcLimitingType != "" {
		t.Fatalf("source restriction not cleared: %+v", rules)
	}
}
