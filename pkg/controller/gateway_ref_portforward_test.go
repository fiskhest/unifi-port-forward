package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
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

func TestPortForwardRuleGatewayRefDerivedRangeAndList(t *testing.T) {
	cases := []struct {
		name      string
		external  string
		listeners []gatewayv1.Listener
		wantPorts string
	}{
		{
			name:     "list",
			external: "80,443",
			listeners: []gatewayv1.Listener{
				testListener("http", 80, gatewayv1.HTTPProtocolType),
				testListener("https", 443, gatewayv1.HTTPSProtocolType),
			},
			wantPorts: "80,443",
		},
		{
			name:     "range",
			external: "8000-8001",
			listeners: []gatewayv1.Listener{
				testListener("a", 8000, gatewayv1.TCPProtocolType),
				testListener("b", 8001, gatewayv1.TCPProtocolType),
			},
			wantPorts: "8000-8001",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60", tc.listeners...)
			rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", tc.external)
			env := newPFRGatewayTestEnv(t, rule, gw)

			got, err := env.reconcile(rule)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != v1alpha1.PhaseActive {
				t.Fatalf("phase = %q: %+v", got.Status.Phase, got.Status.Conditions)
			}
			rules := env.router.GetPortForwardRules()
			if len(rules) != 1 ||
				rules[0].DstPort != tc.external ||
				rules[0].FwdPort != tc.wantPorts ||
				rules[0].Fwd != "192.168.2.60" {
				t.Fatalf("unexpected derived range/list rule: %+v", rules)
			}
		})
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

func TestPortForwardRuleGatewayRefListenerRemovalAndRestore(t *testing.T) {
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
	oldRouterID := first.Status.RouterRuleID

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners = nil
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	held, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if held.Status.Phase != v1alpha1.PhasePending || held.Status.RouterRuleID != oldRouterID || len(env.router.GetPortForwardRules()) != 1 {
		t.Fatalf("listener removal did not hold rule: %+v rules=%+v", held.Status, env.router.GetPortForwardRules())
	}
	if held.Status.GatewayStatus == nil || held.Status.GatewayStatus.Address != "192.168.2.60" || !strings.Contains(held.Status.GatewayStatus.Message, "covering") {
		t.Fatalf("expected preserved address and listener error: %+v", held.Status.GatewayStatus)
	}

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners = []gatewayv1.Listener{testListener("http", 8080, gatewayv1.HTTPProtocolType)}
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	restored, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Status.Phase != v1alpha1.PhaseActive || restored.Status.GatewayStatus == nil || restored.Status.GatewayStatus.Message != "" {
		t.Fatalf("rule not restored cleanly: %+v", restored.Status)
	}
}

func TestPortForwardRuleGatewayRefNoUsableAddress(t *testing.T) {
	hostname := gatewayv1.HostnameAddressType
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Type: &hostname, Value: "gw.example.com"}}
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhasePending || len(env.router.GetPortForwardRules()) != 0 {
		t.Fatalf("expected Pending with no router rule: %+v", got.Status)
	}
	if got.Status.GatewayStatus == nil || !strings.Contains(got.Status.GatewayStatus.Message, "IPv4") {
		t.Fatalf("missing IPv4 error status: %+v", got.Status.GatewayStatus)
	}

	ipType := gatewayv1.IPAddressType
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Type: &ipType, Value: "192.168.2.60"}}
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive || len(env.router.GetPortForwardRules()) != 1 {
		t.Fatalf("rule not applied after address available: %+v", got.Status)
	}
}

func TestPortForwardRuleGatewayRefHoldsRuleOnReadError(t *testing.T) {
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
	env.reconciler.Client = &gatewayReadErrorClient{Client: env.client, err: errors.New("apiserver unavailable")}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhasePending || len(env.router.GetPortForwardRules()) != 1 {
		t.Fatalf("rule not held on read error: %+v rules=%+v", got.Status, env.router.GetPortForwardRules())
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Address != "192.168.2.60" || !strings.Contains(got.Status.GatewayStatus.Message, "apiserver unavailable") {
		t.Fatalf("unexpected read error status: %+v", got.Status.GatewayStatus)
	}
}

func TestPortForwardRuleGatewayRefMultipleIPv4WarningAndDefaultNamespace(t *testing.T) {
	ipType := gatewayv1.IPAddressType
	gw := gatewayWithStatus("eg-shared", "demo", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	gw.Status.Addresses = append(gw.Status.Addresses, gatewayv1.GatewayStatusAddress{Type: &ipType, Value: "192.168.2.61"})
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "", "8080")
	env := newPFRGatewayTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive {
		t.Fatalf("not active: %+v", got.Status)
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Namespace != "demo" || !strings.Contains(got.Status.GatewayStatus.Message, "multiple IPv4") {
		t.Fatalf("expected default namespace resolution and warning: %+v", got.Status.GatewayStatus)
	}
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Fwd != "192.168.2.60" {
		t.Fatalf("expected first IPv4 selected: %+v", rules)
	}
}

func TestPortForwardRuleGatewayRefAddressPin(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	addrType := gatewayv1.IPAddressType
	gw.Status.Addresses = append(gw.Status.Addresses, gatewayv1.GatewayStatusAddress{Type: &addrType, Value: "192.168.2.61"})
	gw.Annotations = map[string]string{destination.IPAnnotation: "10.0.0.9"}
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	rule.Spec.GatewayRef.Address = "192.168.2.61"
	env := newPFRGatewayTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive || got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Message != "" {
		t.Fatalf("unexpected pinned status: %+v", got.Status)
	}
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Fwd != "192.168.2.61" {
		t.Fatalf("pinned address did not override annotation/status: %+v", rules)
	}
}

func TestPortForwardRuleGatewayRefClearsStaleStatusAcrossModeSwitch(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	svc := loadBalancerService("web", "demo", "http", 80, "192.168.2.80")
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "web",
			Namespace:  "demo",
			Finalizers: []string{config.FinalizerLabel},
			Generation: 1,
		},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:   intstr.FromString("8080"),
			Protocol:       "tcp",
			Enabled:        true,
			Interface:      "wan",
			Priority:       100,
			ConflictPolicy: "warn",
			ServiceRef:     &v1alpha1.ServiceReference{Name: "web", Port: "http"},
		},
	}
	env := newPFRGatewayTestEnv(t, rule, gw, svc)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive || got.Status.ServiceStatus == nil || got.Status.GatewayStatus != nil {
		t.Fatalf("unexpected serviceRef status: %+v", got.Status)
	}

	latest := &v1alpha1.PortForwardRule{}
	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(rule), latest); err != nil {
		t.Fatal(err)
	}
	ns := "infra"
	latest.Spec.ServiceRef = nil
	latest.Spec.GatewayRef = &v1alpha1.GatewayReference{Name: "eg-shared", Namespace: &ns}
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive || got.Status.ServiceStatus != nil || got.Status.GatewayStatus == nil {
		t.Fatalf("stale service status after gatewayRef switch: %+v", got.Status)
	}

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(rule), latest); err != nil {
		t.Fatal(err)
	}
	dp := intstr.FromInt32(80)
	latest.Spec.GatewayRef = nil
	latest.Spec.DestinationIP = stringPtr("192.168.2.90")
	latest.Spec.DestinationPort = &dp
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseActive || got.Status.GatewayStatus != nil {
		t.Fatalf("stale gateway status after explicit switch: %+v", got.Status)
	}
}

func TestPortForwardRuleGatewayRefWatcherEnqueuesMatchingRules(t *testing.T) {
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	defaultNSRule := newPFRGatewayRule("default-ns", "demo", "eg-shared", "", "8080")
	other := newPFRGatewayRule("other", "demo", "other-gw", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, defaultNSRule, other)

	requests := env.reconciler.rulesForGateway(context.Background(), gatewayWithStatus("eg-shared", "infra", "192.168.2.60"))
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "web"}) {
		t.Fatalf("unexpected requests for infra gateway: %+v", requests)
	}
	requests = env.reconciler.rulesForGateway(context.Background(), gatewayWithStatus("eg-shared", "demo", "192.168.2.60"))
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "default-ns"}) {
		t.Fatalf("unexpected requests for defaulted-namespace gateway: %+v", requests)
	}
}
