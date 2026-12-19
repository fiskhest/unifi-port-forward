package controller

import (
	"context"
	"strings"
	"testing"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/testutils"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func gatewayWithStatus(name, namespace, ip string, listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	addrType := gatewayv1.IPAddressType
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       gatewayv1.GatewaySpec{Listeners: listeners},
		Status: gatewayv1.GatewayStatus{
			Addresses: []gatewayv1.GatewayStatusAddress{{Type: &addrType, Value: ip}},
		},
	}
}

func newNATGatewayRule(name, namespace, gatewayName, gatewayNamespace string, wanPort int32) *v1alpha1.NATPolicyRule {
	rule := newNATRule()
	rule.Name = name
	rule.Namespace = namespace
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.WANPort = wanPort
	rule.Spec.GatewayRef = &v1alpha1.GatewayReference{Name: gatewayName}
	if gatewayNamespace != "" {
		ns := gatewayNamespace
		rule.Spec.GatewayRef.Namespace = &ns
	}
	return rule
}

func TestNATPolicyRuleGatewayRefResolvesAndRecreatesOnAddressChange(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("phase = %q: %+v", got.Status.Phase, got.Status.Conditions)
	}
	if got.Status.ResolvedDestinationIP != "192.168.2.50" || got.Status.ResolvedDestinationPort != 443 || got.Status.ResolvedProtocol != "tcp" {
		t.Fatalf("unexpected resolved target: %+v", got.Status)
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Name != "eg-shared" || got.Status.GatewayStatus.Address != "192.168.2.50" {
		t.Fatalf("missing gateway status: %+v", got.Status.GatewayStatus)
	}
	oldID := got.Status.RouterRuleID

	gw.Status.Addresses[0].Value = "192.168.2.51"
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ResolvedDestinationIP != "192.168.2.51" {
		t.Fatalf("address change not applied: %+v", got.Status)
	}
	if got.Status.RouterRuleID == oldID || env.router.NATRuleCount() != 1 {
		t.Fatalf("expected recreate: old=%s new=%s count=%d", oldID, got.Status.RouterRuleID, env.router.NATRuleCount())
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if policies[0].IPAddress != "192.168.2.51" {
		t.Fatalf("new gateway address not applied: %+v", policies[0])
	}
}

func TestNATPolicyRuleGatewayRefHoldsPolicyWhenGatewayMissing(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	env := newNATTestEnv(t, rule, gw)

	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status.Phase != v1alpha1.NATPhaseActive {
		t.Fatalf("not active: %+v", first.Status)
	}
	if err := env.client.Delete(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending {
		t.Fatalf("phase = %q, want Pending", got.Status.Phase)
	}
	if env.router.NATRuleCount() != 1 || got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("policy was not held: count=%d id=%q", env.router.NATRuleCount(), got.Status.RouterRuleID)
	}
	if got.Status.GatewayStatus == nil || !strings.Contains(got.Status.GatewayStatus.Message, "not found") {
		t.Fatalf("missing gateway error status: %+v", got.Status.GatewayStatus)
	}

	gw.ResourceVersion = ""
	if err := env.client.Create(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("policy not restored: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleGatewayRefWatcherEnqueuesMatchingRules(t *testing.T) {
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	other := newNATGatewayRule("other", "demo", "other-gw", "infra", 443)
	env := newNATTestEnv(t, rule, other)
	requests := env.reconciler.rulesForGateway(context.Background(), gatewayWithStatus("eg-shared", "infra", "192.168.2.50"))
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "web"}) {
		t.Fatalf("unexpected requests: %+v", requests)
	}
}

type pfrGatewayTestEnv struct {
	reconciler *PortForwardRuleReconciler
	router     *testutils.MockRouter
	client     client.Client
}

func newPFRGatewayTestEnv(t *testing.T, objects ...client.Object) *pfrGatewayTestEnv {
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
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.PortForwardRule{}).
		Build()
	router := testutils.NewMockRouter()
	return &pfrGatewayTestEnv{
		reconciler: &PortForwardRuleReconciler{
			Client:   c,
			Scheme:   scheme,
			Router:   router,
			Config:   &config.Config{SyncInterval: 5 * 60 * 1e9},
			Recorder: &record.FakeRecorder{},
		},
		router: router,
		client: c,
	}
}

func (e *pfrGatewayTestEnv) reconcile(rule *v1alpha1.PortForwardRule) (*v1alpha1.PortForwardRule, error) {
	_, err := e.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rule)})
	got := &v1alpha1.PortForwardRule{}
	if getErr := e.client.Get(context.Background(), client.ObjectKeyFromObject(rule), got); getErr != nil {
		return nil, getErr
	}
	return got, err
}

func newPFRGatewayRule(name, namespace, gatewayName, gatewayNamespace string, externalPort string) *v1alpha1.PortForwardRule {
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Finalizers: []string{config.FinalizerLabel},
			Generation: 1,
		},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:   intstr.FromString(externalPort),
			Protocol:       "tcp",
			Enabled:        true,
			Interface:      "wan",
			Priority:       100,
			ConflictPolicy: "warn",
			GatewayRef:     &v1alpha1.GatewayReference{Name: gatewayName},
		},
	}
	if gatewayNamespace != "" {
		ns := gatewayNamespace
		rule.Spec.GatewayRef.Namespace = &ns
	}
	return rule
}

func TestPortForwardRuleGatewayRefDerivesAndUpdatesAddress(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("phase = %q: %+v", got.Status.Phase, got.Status.Conditions)
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Address != "192.168.2.60" || got.Status.GatewayStatus.DestinationPorts != "8080" {
		t.Fatalf("unexpected gateway status: %+v", got.Status.GatewayStatus)
	}
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Fwd != "192.168.2.60" || rules[0].FwdPort != "8080" || rules[0].DstPort != "8080" {
		t.Fatalf("unexpected router rules: %+v", rules)
	}
	oldID := rules[0].ID

	gw.Status.Addresses[0].Value = "192.168.2.61"
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("phase = %q", got.Status.Phase)
	}
	rules = env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Fwd != "192.168.2.61" || rules[0].ID != oldID {
		t.Fatalf("address update did not happen in place: %+v", rules)
	}
}

func TestPortForwardRuleGatewayRefExplicitPortMappingUpdates(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("alt", 8080, gatewayv1.TCPProtocolType))
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8443")
	dp := intstr.FromInt32(8080)
	rule.Spec.DestinationPort = &dp
	env := newPFRGatewayTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("phase = %q: %+v", got.Status.Phase, got.Status.Conditions)
	}
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].DstPort != "8443" || rules[0].FwdPort != "8080" {
		t.Fatalf("explicit mapping not applied: %+v", rules)
	}
	oldID := rules[0].ID

	latest := &v1alpha1.PortForwardRule{}
	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(rule), latest); err != nil {
		t.Fatal(err)
	}
	newDP := intstr.FromInt32(8081)
	latest.Spec.DestinationPort = &newDP
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners[0].Port = 8081
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("phase = %q", got.Status.Phase)
	}
	rules = env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].FwdPort != "8081" || rules[0].ID != oldID {
		t.Fatalf("fwd port update not detected: %+v", rules)
	}
}

func TestPortForwardRuleGatewayRefHoldsRuleWhenGatewayUnavailable(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, gw)

	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("not active: %+v", first.Status)
	}
	if err := env.client.Delete(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhasePending {
		t.Fatalf("phase = %q, want Pending", got.Status.Phase)
	}
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Fwd != "192.168.2.60" {
		t.Fatalf("router rule was not held: %+v", rules)
	}
	if got.Status.GatewayStatus == nil || !strings.Contains(got.Status.GatewayStatus.Message, "not found") {
		t.Fatalf("missing gateway error status: %+v", got.Status.GatewayStatus)
	}

	gw.ResourceVersion = ""
	if err := env.client.Create(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive || len(env.router.GetPortForwardRules()) != 1 {
		t.Fatalf("rule not restored: %+v", got.Status)
	}
}

func TestPortForwardRuleGatewayRefWatcherEnqueuesMatchingRules(t *testing.T) {
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	other := newPFRGatewayRule("other", "demo", "other-gw", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, other)
	requests := env.reconciler.rulesForGateway(context.Background(), gatewayWithStatus("eg-shared", "infra", "192.168.2.60"))
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "web"}) {
		t.Fatalf("unexpected requests: %+v", requests)
	}
}
