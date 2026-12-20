package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/natpolicy"
	"unifi-port-forward/pkg/routers"
	"unifi-port-forward/testutils"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type natTestEnv struct {
	reconciler *NATPolicyRuleReconciler
	router     *testutils.MockNATRouter
	client     client.Client
	scheme     *runtime.Scheme
}

func newNATTestEnv(t *testing.T, objects ...client.Object) *natTestEnv {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.NATPolicyRule{}).
		Build()
	mockRouter := testutils.NewMockNATRouter()
	mockRouter.SetWANNetworks(routers.WANNetwork{ID: "wan-network-id", Name: "WAN"})
	return &natTestEnv{
		reconciler: &NATPolicyRuleReconciler{
			Client:          fakeClient,
			Scheme:          scheme,
			Router:          mockRouter,
			Config:          &config.Config{SyncInterval: 5 * 60 * 1e9},
			RouterMutations: NewRouterMutationLock(),
		},
		router: mockRouter,
		client: fakeClient,
		scheme: scheme,
	}
}

func newNATRule() *v1alpha1.NATPolicyRule {
	ip := "192.168.2.10"
	port := int32(8080)
	return &v1alpha1.NATPolicyRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "web",
			Namespace:  "demo",
			Finalizers: []string{natFinalizer},
			Generation: 1,
		},
		Spec: v1alpha1.NATPolicyRuleSpec{
			WANInterface:    "WAN",
			WANPort:         8080,
			Protocol:        "tcp",
			DestinationIP:   &ip,
			DestinationPort: &port,
			Enabled:         true,
			Description:     "Demo web",
		},
	}
}

func (e *natTestEnv) reconcile(rule *v1alpha1.NATPolicyRule) (*v1alpha1.NATPolicyRule, error) {
	_, err := e.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}})
	latest := &v1alpha1.NATPolicyRule{}
	getErr := e.client.Get(context.Background(), client.ObjectKeyFromObject(rule), latest)
	if getErr != nil {
		return nil, getErr
	}
	return latest, err
}

func TestNATPolicyRuleCreatesDNAT(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("phase = %q, want Active: %s", got.Status.Phase, got.Status.Conditions[0].Message)
	}
	if got.Status.RouterRuleID == "" || got.Status.RuleIndex == nil {
		t.Fatalf("missing router identity/index: %+v", got.Status)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatalf("NAT count = %d, want 1", env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	p := policies[0]
	if p.Type != "DNAT" || p.InInterface != "wan-network-id" || p.Protocol != "tcp" {
		t.Fatalf("unexpected policy: %+v", p)
	}
	if p.IPAddress != "192.168.2.10" || p.Port != "8080" || p.DestinationFilter.Port != "8080" || p.DestinationFilter.FilterType != "ADDRESS_AND_PORT" {
		t.Fatalf("unexpected translation/filter: %+v filter=%+v", p, p.DestinationFilter)
	}
	if ns, name, ok := natpolicy.ParseMarker(p.Description); !ok || ns != "demo" || name != "web" {
		t.Fatalf("description missing marker: %q", p.Description)
	}
}

func TestNATPolicyRuleServiceRefResolvesTarget(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.WANPort = 18080
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("phase = %q: %v", got.Status.Phase, got.Status.Conditions)
	}
	if got.Status.ResolvedDestinationIP != "192.168.2.20" || got.Status.ResolvedDestinationPort != 8080 || got.Status.ResolvedProtocol != "tcp" {
		t.Fatalf("unexpected target status: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].Port != "8080" || policies[0].DestinationFilter.Port != "18080" {
		t.Fatalf("unexpected ports: %+v", policies[0])
	}
}

func TestNATPolicyRuleDoesNotAdoptUnmarkedOverlap(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "manual", Type: "DNAT", Enabled: true, Description: "manual web",
		Protocol: "tcp", InInterface: "wan-network-id", IPAddress: "192.168.2.10", Port: "8080",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed || len(got.Status.Conflicts) == 0 {
		t.Fatalf("expected conflict failure, got %+v", got.Status)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatalf("manual rule was changed, count=%d", env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].ID != "manual" || policies[0].Description != "manual web" {
		t.Fatalf("manual policy modified: %+v", policies[0])
	}
}

func TestNATPolicyRuleRejectsPortForwardOverlap(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	env.router.PortForwards = append(env.router.PortForwards, testPortForward("pf-1", "old", "8080", "tcp"))

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed || len(got.Status.Conflicts) != 1 || got.Status.Conflicts[0].Kind != "PortForward" {
		t.Fatalf("expected port-forward conflict, got %+v", got.Status)
	}
	if env.router.NATRuleCount() != 0 {
		t.Fatalf("NAT rule created despite conflict")
	}
}

func TestNATPolicyRuleAdoptsMarkedOrphan(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	desc, _ := natpolicy.GenerateDescription("old", rule.Namespace, rule.Name)
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "orphan", Type: "DNAT", Enabled: true, Description: desc,
		Protocol: "tcp", InInterface: "wan-network-id", IPAddress: "192.168.2.10", Port: "8080",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID != "orphan" {
		t.Fatalf("orphan not adopted: %+v", got.Status)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatalf("duplicate created, count=%d", env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].Description != "Demo web [upf:demo/web]" {
		t.Fatalf("adopted policy not repaired: %q", policies[0].Description)
	}
}

func TestNATPolicyRuleUpdatesMetadataInPlace(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	firstID := first.Status.RouterRuleID
	latest, _ := env.getCR(rule)
	latest.Spec.Description = "New label"
	latest.Spec.Logging = true
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != firstID {
		t.Fatalf("metadata update changed ID: %s -> %s", firstID, got.Status.RouterRuleID)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if !policies[0].Logging || !strings.HasPrefix(policies[0].Description, "New label") {
		t.Fatalf("metadata not updated: %+v", policies[0])
	}
}

func TestNATPolicyRuleRecreatesForRoutingChange(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	oldID := first.Status.RouterRuleID
	latest, _ := env.getCR(rule)
	newIP := "192.168.2.11"
	latest.Spec.DestinationIP = &newIP
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID == oldID || env.router.NATRuleCount() != 1 {
		t.Fatalf("expected recreate: old=%s new=%s count=%d", oldID, got.Status.RouterRuleID, env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].IPAddress != newIP {
		t.Fatalf("new destination not applied: %+v", policies[0])
	}
}

func TestNATPolicyRuleExplicitIndexCollisionKeepsOldPolicy(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	oldID := first.Status.RouterRuleID
	oldIndex := *first.Status.RuleIndex
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "manual", Type: "DNAT", Enabled: true, Description: "manual",
		Protocol: "udp", InInterface: "wan-network-id", IPAddress: "192.168.2.13", Port: "9999",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "9999"},
		RuleIndex:         int32Ptr(42),
	})
	latest, _ := env.getCR(rule)
	latest.Spec.RuleIndex = int32Ptr(42)
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("expected failed collision, got %q", got.Status.Phase)
	}
	reason := ""
	for _, condition := range got.Status.Conditions {
		if condition.Type == "Ready" {
			reason = condition.Reason
		}
	}
	if reason != "Conflict" || len(got.Status.Conflicts) != 1 || got.Status.Conflicts[0].ID != "manual" {
		t.Fatalf("expected structured conflict for index collision: reason=%q conflicts=%+v", reason, got.Status.Conflicts)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	foundOld := false
	for _, p := range policies {
		if p.ID == oldID {
			foundOld = true
			if p.DestinationFilter.Port != "8080" || p.RuleIndex == nil || *p.RuleIndex != oldIndex {
				t.Fatalf("old policy was mutated: %+v", p)
			}
		}
	}
	if !foundOld {
		t.Fatalf("old policy %s was removed", oldID)
	}
}

func TestNATPolicyRuleWithdrawsWhenTargetDisappears(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}}},
		Status:     corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	got, _ := env.getCR(rule)
	if got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("not active: %+v", got.Status)
	}
	if err := env.client.Delete(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 0 {
		t.Fatalf("target disappearance did not withdraw policy: phase=%s count=%d", got.Status.Phase, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleDeletionCleansUpAndRemovesFinalizer(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	latest, _ := env.getCR(rule)
	if err := env.client.Delete(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	_, reconcileErr := env.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}})
	if reconcileErr != nil {
		t.Fatal(reconcileErr)
	}
	if env.router.NATRuleCount() != 0 {
		t.Fatalf("policy not deleted, count=%d", env.router.NATRuleCount())
	}
	check := &v1alpha1.NATPolicyRule{}
	err := env.client.Get(context.Background(), client.ObjectKeyFromObject(rule), check)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected object gone after finalizer removal, got err=%v", err)
	}
}

func TestNATPolicyRuleInterfaceAmbiguousFailsWithoutCreating(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	env.router.SetWANNetworks(
		routers.WANNetwork{ID: "a", Name: "WAN"},
		routers.WANNetwork{ID: "b", Name: "WAN"},
	)
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed || env.router.NATRuleCount() != 0 {
		t.Fatalf("ambiguous WAN did not fail cleanly: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleRespectsManualAutoIndexChange(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetNATPolicyIndex(first.Status.RouterRuleID, 777)
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("auto index change caused recreate")
	}
	if got.Status.RuleIndex == nil || *got.Status.RuleIndex != 777 {
		t.Fatalf("observed auto index not recorded: %v", got.Status.RuleIndex)
	}
}

func (e *natTestEnv) getCR(rule *v1alpha1.NATPolicyRule) (*v1alpha1.NATPolicyRule, error) {
	got := &v1alpha1.NATPolicyRule{}
	err := e.client.Get(context.Background(), client.ObjectKeyFromObject(rule), got)
	return got, err
}

func testPortForward(id, name, port, protocol string) unifi.PortForward {
	return unifi.PortForward{ID: id, Name: name, DstPort: port, Proto: protocol, PfwdInterface: "wan"}
}

func int32Ptr(v int32) *int32 { return &v }

func TestNATPolicyRuleDisabledKeepsPolicy(t *testing.T) {
	rule := newNATRule()
	rule.Spec.Enabled = false
	env := newNATTestEnv(t, rule)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("disabled rule was not kept: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].Enabled {
		t.Fatal("policy should be disabled on router")
	}
}

func TestNATPolicyRuleFollowsBoundWANIDAfterRename(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	firstID := first.Status.RouterRuleID
	env.router.SetWANNetworks(routers.WANNetwork{ID: "wan-network-id", Name: "Renamed WAN"})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != firstID || env.router.NATRuleCount() != 1 {
		t.Fatalf("rename churned policy: %s -> %s count=%d", firstID, got.Status.RouterRuleID, env.router.NATRuleCount())
	}
	if got.Status.BoundWANInterfaceName != "WAN" || got.Status.ResolvedWANInterfaceID != "wan-network-id" {
		t.Fatalf("rename lost WAN binding: %+v", got.Status)
	}
	found := false
	for _, c := range got.Status.Conditions {
		if c.Type == "InterfaceNameChanged" && c.Status == metav1.ConditionTrue {
			found = true
		}
	}
	if !found {
		t.Fatalf("rename warning condition missing: %+v", got.Status.Conditions)
	}
}

func TestNATPolicyRuleLegacyStatusWithoutBoundNameFollowsRename(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	latest, _ := env.getCR(rule)
	latest.Status.BoundWANInterfaceName = ""
	if err := env.client.Status().Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	env.router.SetWANNetworks(routers.WANNetwork{ID: "wan-network-id", Name: "Renamed WAN"})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID || got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("legacy bound ID was not followed across rename: %+v", got.Status)
	}
	if got.Status.BoundWANInterfaceName != "WAN" {
		t.Fatalf("legacy status did not record bound name: %+v", got.Status)
	}
}

func TestNATPolicyRuleCollidingEditKeepsWorkingPolicy(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "manual-8081", Type: "DNAT", Enabled: true, Description: "manual 8081",
		Protocol: "tcp", InInterface: "wan-network-id", IPAddress: "192.168.2.12", Port: "8081",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8081"},
	})
	latest, _ := env.getCR(rule)
	latest.Spec.WANPort = 8081
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed || len(got.Status.Conflicts) == 0 {
		t.Fatalf("expected conflict: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	working := false
	for _, p := range policies {
		if p.DestinationFilter.Port == "8080" && p.ID == got.Status.RouterRuleID {
			working = true
		}
	}
	if !working {
		t.Fatalf("working policy was withdrawn or replaced on a rejected edit: %+v", policies)
	}
}

func TestNATPolicyRuleRecoversMissingCreateID(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	env.router.SetOmitCreateID(true)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID == "" {
		t.Fatalf("created policy ID not recovered: %+v", got.Status)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatalf("duplicate created, count=%d", env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleDeleteFailureKeepsFinalizer(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	recorder := record.NewFakeRecorder(10)
	env.reconciler.Recorder = recorder
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	drainEvents(recorder)
	latest, _ := env.getCR(rule)
	if err := env.client.Delete(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	env.router.SetDeleteFailure(true)
	_, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}})
	if err == nil {
		t.Fatal("expected delete failure")
	}
	stillThere, getErr := env.getCR(rule)
	if getErr != nil {
		t.Fatalf("object should remain while cleanup is blocked: %v", getErr)
	}
	if len(stillThere.Finalizers) == 0 {
		t.Fatal("finalizer removed despite failed cleanup")
	}
	if stillThere.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("phase = %q, want Failed", stillThere.Status.Phase)
	}
	blocked := false
	for _, c := range stillThere.Status.Conditions {
		if c.Type == "Ready" && c.Reason == "DeletionBlocked" {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("deletion blocked condition missing: %+v", stillThere.Status.Conditions)
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "DeletionBlocked") {
		t.Fatalf("expected DeletionBlocked event, got %v", events)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatal("router policy unexpectedly removed")
	}

	if _, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}}); err == nil {
		t.Fatal("expected repeated delete failure")
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("persistent deletion failure repeated events: %v", events)
	}
}

func TestNATPolicyRuleConflictEventOnlyOnChange(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	recorder := record.NewFakeRecorder(10)
	env.reconciler.Recorder = recorder
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "manual", Type: "DNAT", Enabled: true, Description: "manual web",
		Protocol: "tcp", InInterface: "wan-network-id", IPAddress: "192.168.2.13", Port: "9999",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("expected conflict failure, got %q", got.Status.Phase)
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "Conflict") {
		t.Fatalf("expected one Conflict event, got %v", events)
	}
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("persistent conflict repeated events: %v", events)
	}
}

func TestNATPolicyRuleClassifiesRouterErrors(t *testing.T) {
	if !isRouterNotFound(&unifi.ServerError{StatusCode: 404, Message: "gone"}) {
		t.Fatal("404 ServerError should be treated as not found")
	}
	if isRouterNotFound(&unifi.ServerError{StatusCode: 500, Message: "boom"}) {
		t.Fatal("500 ServerError must not be treated as not found")
	}
	if !isRouterNotFound(errors.New("policy not found")) {
		t.Fatal("plain not-found error should remain supported")
	}

	duplicate := &unifi.ServerError{
		StatusCode: 400,
		Message:    "invalid parameters",
		Details: []unifi.ServerErrorDetails{{
			Message: "duplicate rule_index",
		}},
	}
	if !isDuplicateRuleIndexError(duplicate) {
		t.Fatal("duplicate rule_index in details was not recognized")
	}
	if isDuplicateRuleIndexError(errors.New("duplicate rule_index")) {
		t.Fatal("non-ServerError must not be classified as duplicate rule_index")
	}
}

func TestNATPolicyRuleAddsFinalizerBeforeManaging(t *testing.T) {
	rule := newNATRule()
	rule.Finalizers = nil
	env := newNATTestEnv(t, rule)

	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	got, err := env.getCR(rule)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) != 1 || got.Finalizers[0] != natFinalizer {
		t.Fatalf("finalizer not added: %+v", got.Finalizers)
	}
	if env.router.NATRuleCount() != 0 {
		t.Fatalf("router policy created before finalizer was persisted")
	}

	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("rule not applied after finalizer was added: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleDeletionAfterWithdrawRemovesFinalizer(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	if err := env.client.Delete(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 0 {
		t.Fatalf("target disappearance did not withdraw policy: %+v count=%d", got.Status, env.router.NATRuleCount())
	}

	latest, _ := env.getCR(rule)
	if err := env.client.Delete(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if _, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}}); err != nil {
		t.Fatal(err)
	}
	check := &v1alpha1.NATPolicyRule{}
	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(rule), check); !apierrors.IsNotFound(err) {
		t.Fatalf("expected object gone after finalizer removal, got err=%v", err)
	}
}

type statusConflictOnceClient struct {
	client.Client
	failed bool
}

type statusConflictOnceWriter struct {
	client.SubResourceWriter
	failed *bool
}

func (w *statusConflictOnceWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if !*w.failed {
		*w.failed = true
		return apierrors.NewConflict(schema.GroupResource{
			Group:    "unifi-port-forward.fiskhe.st",
			Resource: "natpolicyrules",
		}, obj.GetName(), errors.New("simulated status conflict"))
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (c *statusConflictOnceClient) Status() client.SubResourceWriter {
	return &statusConflictOnceWriter{SubResourceWriter: c.Client.Status(), failed: &c.failed}
}

func TestNATPolicyRuleStatusUpdateRetriesOnConflict(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	conflictClient := &statusConflictOnceClient{Client: env.client}
	env.reconciler.Client = conflictClient

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if !conflictClient.failed {
		t.Fatal("status conflict was not exercised")
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("status update did not recover from conflict: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleMissingCRDoesNotDeleteOrphan(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t)
	desc, _ := natpolicy.GenerateDescription("orphan", rule.Namespace, rule.Name)
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "orphan", Type: "DNAT", Enabled: true, Description: desc,
		Protocol: "tcp", InInterface: "wan-network-id", IPAddress: "192.168.2.10", Port: "8080",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	})
	_, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatal("orphan was garbage collected")
	}
}

func TestNATPolicyRuleBoundWANDisappearanceKeepsPolicy(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetWANNetworks()

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("expected failed interface resolution, got %q", got.Status.Phase)
	}
	if env.router.NATRuleCount() != 1 || got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("policy was removed or replaced: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleExplicitIndexChangeInPlace(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	latest, _ := env.getCR(rule)
	latest.Spec.RuleIndex = int32Ptr(33)
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID || got.Status.RuleIndex == nil || *got.Status.RuleIndex != 33 {
		t.Fatalf("explicit index not updated in place: %+v", got.Status)
	}
}

func TestNATPolicyRuleEventsOnlyOnChanges(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	recorder := record.NewFakeRecorder(10)
	env.reconciler.Recorder = recorder

	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "PolicyCreated") {
		t.Fatalf("expected one PolicyCreated event, got %v", events)
	}

	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("unchanged periodic reconcile emitted events: %v", events)
	}

	latest, _ := env.getCR(rule)
	latest.Spec.Logging = true
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	events = drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "PolicyUpdated") {
		t.Fatalf("expected one PolicyUpdated event, got %v", events)
	}
}

func TestNATPolicyRuleRejectsIPv6ServiceTarget(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "2001:db8::20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 0 {
		t.Fatalf("IPv6 target was not rejected: phase=%q count=%d", got.Status.Phase, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleRecoversLostCreateResponse(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	env.router.SetFailCreateAfterCreate(true)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID == "" || env.router.NATRuleCount() != 1 {
		t.Fatalf("lost create response was not recovered immediately: phase=%q id=%q count=%d", got.Status.Phase, got.Status.RouterRuleID, env.router.NATRuleCount())
	}

	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("recovered policy was duplicated on next reconcile: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleRepairsRouterDrift(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	id := first.Status.RouterRuleID
	env.router.MutateNATPolicy(id, func(policy *routers.NATPolicy) {
		policy.Enabled = false
		policy.Logging = true
		policy.Description = "manual edit"
	})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != id {
		t.Fatalf("metadata drift changed ID: %s -> %s", id, got.Status.RouterRuleID)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if !policies[0].Enabled || policies[0].Logging || policies[0].Description != "Demo web [upf:demo/web]" {
		t.Fatalf("metadata drift not repaired: %+v", policies[0])
	}

	if err := env.router.DeleteNATRule(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID == "" || got.Status.RouterRuleID == id || env.router.NATRuleCount() != 1 {
		t.Fatalf("deleted router policy not recreated: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleRebindsWANWhenIDDisappears(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetWANNetworks(routers.WANNetwork{ID: "new-wan-id", Name: "WAN"})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ResolvedWANInterfaceID != "new-wan-id" {
		t.Fatalf("WAN was not rebound: %+v", got.Status)
	}
	if got.Status.RouterRuleID == first.Status.RouterRuleID || env.router.NATRuleCount() != 1 {
		t.Fatalf("policy was not recreated for new WAN ID: old=%s new=%s count=%d", first.Status.RouterRuleID, got.Status.RouterRuleID, env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].InInterface != "new-wan-id" {
		t.Fatalf("new WAN ID not applied: %+v", policies[0])
	}
}

func TestNATPolicyRuleDeletionNeverDeletesAnotherOwnersPolicy(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.MutateNATPolicy(first.Status.RouterRuleID, func(policy *routers.NATPolicy) {
		policy.Description = "other rule [upf:other/rule]"
	})
	latest, _ := env.getCR(rule)
	if err := env.client.Delete(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if _, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}}); err == nil {
		t.Fatal("expected ownership conflict during deletion")
	}
	stillThere, getErr := env.getCR(rule)
	if getErr != nil {
		t.Fatalf("object should remain while ownership is ambiguous: %v", getErr)
	}
	if len(stillThere.Finalizers) == 0 {
		t.Fatal("finalizer removed despite ownership conflict")
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatal("another owner's router policy was deleted")
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].Description != "other rule [upf:other/rule]" {
		t.Fatalf("another owner's policy was modified: %+v", policies[0])
	}
}

type serviceGetErrorClient struct {
	client.Client
}

func (c *serviceGetErrorClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Service); ok {
		return errors.New("simulated Kubernetes API failure")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestNATPolicyRuleTransientServiceErrorKeepsPolicy(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.reconciler.Client = &serviceGetErrorClient{Client: env.client}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if env.router.NATRuleCount() != 1 || got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("transient error mutated router policy: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleNodePortEndToEnd(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.WANPort = 18080
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-nodeport", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-nodeport", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, NodePort: 30080, Protocol: corev1.ProtocolTCP}},
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.2.10"}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	env := newNATTestEnv(t, rule, svc, node)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("phase = %q: %+v", got.Status.Phase, got.Status.Conditions)
	}
	if got.Status.ResolvedDestinationIP != "192.168.2.10" || got.Status.ResolvedDestinationPort != 30080 {
		t.Fatalf("unexpected NodePort target status: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].IPAddress != "192.168.2.10" || policies[0].Port != "30080" || policies[0].DestinationFilter.Port != "18080" {
		t.Fatalf("unexpected NodePort policy: %+v", policies[0])
	}
}

type nodeListErrorClient struct {
	client.Client
}

func (c *nodeListErrorClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.NodeList); ok {
		return errors.New("simulated node list failure")
	}
	return c.Client.List(ctx, list, opts...)
}

func TestNATPolicyRuleNodeListFailureKeepsPolicy(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-nodeport", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-nodeport", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, NodePort: 30080, Protocol: corev1.ProtocolTCP}},
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.2.10"}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	env := newNATTestEnv(t, rule, svc, node)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.reconciler.Client = &nodeListErrorClient{Client: env.client}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if env.router.NATRuleCount() != 1 || got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("node list failure mutated router policy: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleRulesForService(t *testing.T) {
	matching := newNATRule()
	matching.Name = "matching"
	matching.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web", Port: "http"}
	crossNamespace := newNATRule()
	crossNamespace.Name = "cross"
	otherNamespace := "other"
	crossNamespace.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web", Namespace: &otherNamespace, Port: "http"}
	explicit := newNATRule()
	explicit.Name = "explicit"
	unrelated := newNATRule()
	unrelated.Name = "unrelated"
	unrelated.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "other", Port: "http"}
	env := newNATTestEnv(t, matching, crossNamespace, explicit, unrelated)

	requests := env.reconciler.rulesForService(context.Background(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "demo"},
	})
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "matching"}) {
		t.Fatalf("unexpected requests for demo/web: %+v", requests)
	}

	requests = env.reconciler.rulesForService(context.Background(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "other"},
	})
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "cross"}) {
		t.Fatalf("unexpected requests for other/web: %+v", requests)
	}
}

func addIndexedManualPolicy(env *natTestEnv) {
	env.router.AddManualNATPolicy(&routers.NATPolicy{
		ID: "manual-indexed", Type: "DNAT", Enabled: true, Description: "manual indexed",
		Protocol: "udp", InInterface: "wan-network-id", IPAddress: "192.168.2.13", Port: "9999",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "9999"},
		RuleIndex:         int32Ptr(5),
	})
}

func TestNATPolicyRuleFallsBackWhenAutoIndexRejected(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	addIndexedManualPolicy(env)
	env.router.SetRequireCreateIndex(true)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RuleIndex == nil || *got.Status.RuleIndex != 6 {
		t.Fatalf("fallback index was not applied: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	for _, policy := range policies {
		if policy.ID == got.Status.RouterRuleID && (policy.RuleIndex == nil || *policy.RuleIndex != 6) {
			t.Fatalf("router policy has wrong fallback index: %+v", policy)
		}
	}
}

func TestNATPolicyRuleRecreateReusesFallbackIndex(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	addIndexedManualPolicy(env)
	env.router.SetRequireCreateIndex(true)

	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status.RuleIndex == nil || *first.Status.RuleIndex != 6 {
		t.Fatalf("initial fallback index = %v, want 6", first.Status.RuleIndex)
	}
	oldID := first.Status.RouterRuleID
	latest, _ := env.getCR(rule)
	newIP := "192.168.2.11"
	latest.Spec.DestinationIP = &newIP
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID == oldID {
		t.Fatalf("policy was not recreated: %+v oldID=%s", got.Status, oldID)
	}
	if got.Status.RuleIndex == nil || *got.Status.RuleIndex != 6 {
		t.Fatalf("recreated fallback index grew or changed: %v, want 6", got.Status.RuleIndex)
	}
	if env.router.NATRuleCount() != 2 {
		t.Fatalf("router policies = %d, want manual + recreated = 2", env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	found := false
	for _, policy := range policies {
		if policy.ID == oldID {
			t.Fatalf("old policy %s was not deleted", oldID)
		}
		if policy.ID == got.Status.RouterRuleID {
			found = true
			if policy.RuleIndex == nil || *policy.RuleIndex != 6 {
				t.Fatalf("recreated policy index = %v, want 6", policy.RuleIndex)
			}
		}
	}
	if !found {
		t.Fatalf("recreated policy %s not found", got.Status.RouterRuleID)
	}
}

func TestNATPolicyRuleRemovingExplicitIndexLeavesIndex(t *testing.T) {
	rule := newNATRule()
	rule.Spec.RuleIndex = int32Ptr(33)
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	latest, _ := env.getCR(rule)
	latest.Spec.RuleIndex = nil
	latest.Spec.Logging = true
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("removing index changed policy ID: %s -> %s", first.Status.RouterRuleID, got.Status.RouterRuleID)
	}
	if got.Status.RuleIndex == nil || *got.Status.RuleIndex != 33 {
		t.Fatalf("index was changed after removal from spec: %v", got.Status.RuleIndex)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if !policies[0].Logging || policies[0].RuleIndex == nil || *policies[0].RuleIndex != 33 {
		t.Fatalf("unexpected policy after removing explicit index: %+v", policies[0])
	}
}

func TestNATPolicyRuleRepairsExplicitIndexDrift(t *testing.T) {
	rule := newNATRule()
	rule.Spec.RuleIndex = int32Ptr(33)
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetNATPolicyIndex(first.Status.RouterRuleID, 99)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID || got.Status.RuleIndex == nil || *got.Status.RuleIndex != 33 {
		t.Fatalf("explicit index drift not repaired in place: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].RuleIndex == nil || *policies[0].RuleIndex != 33 {
		t.Fatalf("router index not repaired: %+v", policies[0])
	}
}

func TestNATPolicyRuleRestoresMarkerFromRecordedID(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.MutateNATPolicy(first.Status.RouterRuleID, func(policy *routers.NATPolicy) {
		policy.Description = "marker removed manually"
	})

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID || got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("recorded policy was not retained: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].Description != "Demo web [upf:demo/web]" {
		t.Fatalf("marker was not restored: %q", policies[0].Description)
	}
}

func TestNATPolicyRuleDuplicateMarkersFailWithoutChangingPolicies(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	description, _ := natpolicy.GenerateDescription("duplicate", rule.Namespace, rule.Name)
	for _, id := range []string{"dup-1", "dup-2"} {
		env.router.AddManualNATPolicy(&routers.NATPolicy{
			ID: id, Type: "DNAT", Enabled: true, Description: description,
			Protocol: "tcp", InInterface: "wan-network-id", IPAddress: "192.168.2.10", Port: "8080",
			DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
		})
	}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("duplicate markers did not fail: %+v", got.Status)
	}
	if env.router.NATRuleCount() != 2 {
		t.Fatalf("duplicate marker policies were modified: count=%d", env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	for _, policy := range policies {
		if policy.Description != description {
			t.Fatalf("duplicate marker policy was changed: %+v", policy)
		}
	}
}

func TestNATPolicyRuleUpdateClassification(t *testing.T) {
	base := routers.NATPolicy{
		Type: "DNAT", Enabled: true, Logging: false, Description: "desc",
		Protocol: "tcp", InInterface: "wan-id", IPAddress: "192.168.2.2", Port: "8080",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "8080"},
	}
	index33 := int32(33)
	index99 := int32(99)

	tests := []struct {
		name         string
		mutate       func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule)
		wantRecreate bool
		wantChange   bool
	}{
		{name: "unchanged"},
		{
			name: "enabled changes in place",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.Enabled = false
			},
			wantChange: true,
		},
		{
			name: "logging changes in place",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.Logging = true
			},
			wantChange: true,
		},
		{
			name: "description changes in place",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.Description = "new desc"
			},
			wantChange: true,
		},
		{
			name: "explicit index changes in place",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				existing.RuleIndex = &index33
				desired.RuleIndex = &index99
				rule.Spec.RuleIndex = &index99
			},
			wantChange: true,
		},
		{
			name: "removed explicit index is left alone",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				existing.RuleIndex = &index33
				desired.RuleIndex = nil
				rule.Spec.RuleIndex = nil
			},
		},
		{
			name: "wan interface recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.InInterface = "other-wan-id"
			},
			wantRecreate: true, wantChange: true,
		},
		{
			name: "protocol recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.Protocol = "udp"
			},
			wantRecreate: true, wantChange: true,
		},
		{
			name: "destination IP recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.IPAddress = "192.168.2.3"
			},
			wantRecreate: true, wantChange: true,
		},
		{
			name: "destination port recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.Port = "8081"
			},
			wantRecreate: true, wantChange: true,
		},
		{
			name: "wan port filter recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.DestinationFilter.Port = "8081"
			},
			wantRecreate: true, wantChange: true,
		},
		{
			name: "filter type recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				desired.DestinationFilter.FilterType = "NONE"
			},
			wantRecreate: true, wantChange: true,
		},
		{
			name: "different NAT type recreates",
			mutate: func(existing, desired *routers.NATPolicy, rule *v1alpha1.NATPolicyRule) {
				existing.Type = "SNAT"
			},
			wantRecreate: true, wantChange: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			existing := base
			desired := base
			rule := &v1alpha1.NATPolicyRule{}
			if tc.mutate != nil {
				tc.mutate(&existing, &desired, rule)
			}
			if got := needsRecreate(&existing, &desired); got != tc.wantRecreate {
				t.Errorf("needsRecreate = %v, want %v", got, tc.wantRecreate)
			}
			if got := needsAnyChange(&existing, &desired, rule); got != tc.wantChange {
				t.Errorf("needsAnyChange = %v, want %v", got, tc.wantChange)
			}
		})
	}
}

func TestNATPolicyRuleWithdrawsWhenServicePortDisappears(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	latestSvc := &corev1.Service{}
	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(svc), latestSvc); err != nil {
		t.Fatal(err)
	}
	latestSvc.Spec.Ports = []corev1.ServicePort{{Name: "other", Port: 8081, Protocol: corev1.ProtocolTCP}}
	if err := env.client.Update(context.Background(), latestSvc); err != nil {
		t.Fatal(err)
	}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 0 {
		t.Fatalf("removed service port did not withdraw policy: phase=%q count=%d", got.Status.Phase, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleRecreateCreateFailureRetries(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	oldID := first.Status.RouterRuleID
	latest, _ := env.getCR(rule)
	newIP := "192.168.2.11"
	latest.Spec.DestinationIP = &newIP
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	env.router.SetCreateFailure(true)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed || env.router.NATRuleCount() != 0 || got.Status.RouterRuleID != "" || got.Status.ResolvedDestinationIP != "" {
		t.Fatalf("expected failed recreate with no applied status: %+v count=%d", got.Status, env.router.NATRuleCount())
	}

	env.router.SetCreateFailure(false)
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID == "" || got.Status.RouterRuleID == oldID {
		t.Fatalf("recreate did not recover on retry: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if len(policies) != 1 || policies[0].IPAddress != newIP {
		t.Fatalf("unexpected recovered policy: %+v", policies)
	}
}

func TestNATPolicyRuleChangingWANSpecRebinds(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetWANNetworks(
		routers.WANNetwork{ID: "wan-network-id", Name: "WAN"},
		routers.WANNetwork{ID: "wan2-network-id", Name: "WAN2"},
	)
	latest, _ := env.getCR(rule)
	latest.Spec.WANInterface = "WAN2"
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.RouterRuleID == first.Status.RouterRuleID {
		t.Fatalf("changing wanInterface did not recreate the policy: old=%s status=%+v", first.Status.RouterRuleID, got.Status)
	}
	if got.Status.ResolvedWANInterfaceID != "wan2-network-id" || got.Status.BoundWANInterfaceName != "WAN2" {
		t.Fatalf("new WAN binding not recorded: %+v", got.Status)
	}
	if env.router.NATRuleCount() != 1 {
		t.Fatalf("policy count = %d, want 1", env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].InInterface != "wan2-network-id" {
		t.Fatalf("new WAN ID not applied: %+v", policies[0])
	}
	for _, condition := range got.Status.Conditions {
		if condition.Type == "InterfaceNameChanged" {
			t.Fatalf("unexpected interface rename warning after intentional rebind: %+v", condition)
		}
	}
}

func TestNATPolicyRuleChangingWANSpecToUnknownKeepsPolicy(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetWANNetworks(
		routers.WANNetwork{ID: "wan-network-id", Name: "WAN"},
		routers.WANNetwork{ID: "wan2-network-id", Name: "WAN2"},
	)
	latest, _ := env.getCR(rule)
	latest.Spec.WANInterface = "WAN3"
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("unknown WAN interface did not fail: %+v", got.Status)
	}
	if got.Status.RouterRuleID != first.Status.RouterRuleID || env.router.NATRuleCount() != 1 {
		t.Fatalf("working policy changed on unresolved spec edit: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
	if got.Status.ResolvedWANInterfaceID != "wan-network-id" || got.Status.BoundWANInterfaceName != "WAN" {
		t.Fatalf("working WAN binding was overwritten: %+v", got.Status)
	}
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func TestNATPolicyRuleServiceRefBothIdenticalTargets(t *testing.T) {
	rule := newNATRule()
	rule.Name = "dns"
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.WANPort = 53
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "dns", Port: "53"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "dns", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{
				{Name: "dns-tcp", Port: 53, Protocol: corev1.ProtocolTCP},
				{Name: "dns-udp", Port: 53, Protocol: corev1.ProtocolUDP},
			},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.53"}}}},
	}
	env := newNATTestEnv(t, rule, svc)
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("phase = %q: %+v", got.Status.Phase, got.Status.Conditions)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].Protocol != "tcp_udp" || got.Status.ResolvedProtocol != "both" {
		t.Fatalf("expected tcp_udp policy, got %+v status=%s", policies[0], got.Status.ResolvedProtocol)
	}
}
