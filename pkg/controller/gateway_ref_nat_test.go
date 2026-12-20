package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"unifi-port-forward/pkg/api/v1alpha1"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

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

func TestNATPolicyRuleGatewayRefListenerChangesAndRemoval(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	env := newNATTestEnv(t, rule, gw)

	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status.Phase != v1alpha1.NATPhaseActive || first.Status.ResolvedProtocol != "tcp" {
		t.Fatalf("unexpected initial state: %+v", first.Status)
	}
	oldID := first.Status.RouterRuleID

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners[0].Protocol = gatewayv1.UDPProtocolType
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	changed, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Status.Phase != v1alpha1.NATPhaseActive || changed.Status.ResolvedProtocol != "udp" {
		t.Fatalf("listener protocol change not applied: %+v", changed.Status)
	}
	if changed.Status.RouterRuleID == oldID || env.router.NATRuleCount() != 1 {
		t.Fatalf("expected recreate on protocol change: old=%s new=%s count=%d", oldID, changed.Status.RouterRuleID, env.router.NATRuleCount())
	}
	heldID := changed.Status.RouterRuleID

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
	if held.Status.Phase != v1alpha1.NATPhasePending || held.Status.RouterRuleID != heldID || env.router.NATRuleCount() != 1 {
		t.Fatalf("listener removal did not hold policy: %+v count=%d", held.Status, env.router.NATRuleCount())
	}
	if held.Status.GatewayStatus == nil || held.Status.GatewayStatus.Address != "192.168.2.50" || !strings.Contains(held.Status.GatewayStatus.Message, "listener") {
		t.Fatalf("expected preserved address and listener error: %+v", held.Status.GatewayStatus)
	}

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners = []gatewayv1.Listener{testListener("https", 443, gatewayv1.HTTPSProtocolType)}
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	restored, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Status.Phase != v1alpha1.NATPhaseActive || restored.Status.ResolvedProtocol != "tcp" || env.router.NATRuleCount() != 1 {
		t.Fatalf("policy not restored: %+v count=%d", restored.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleGatewayRefNoUsableAddress(t *testing.T) {
	hostname := gatewayv1.HostnameAddressType
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Type: &hostname, Value: "gw.example.com"}}
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 0 {
		t.Fatalf("expected Pending with no policy: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
	if got.Status.GatewayStatus == nil || !strings.Contains(got.Status.GatewayStatus.Message, "IPv4") {
		t.Fatalf("missing IPv4 error status: %+v", got.Status.GatewayStatus)
	}

	ipType := gatewayv1.IPAddressType
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Type: &ipType, Value: "192.168.2.50"}}
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("policy not applied after address available: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleGatewayRefMultipleIPv4Warning(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	addrType := gatewayv1.IPAddressType
	gw.Status.Addresses = append(gw.Status.Addresses, gatewayv1.GatewayStatusAddress{Type: &addrType, Value: "192.168.2.51"})
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ResolvedDestinationIP != "192.168.2.50" {
		t.Fatalf("unexpected resolved target: %+v", got.Status)
	}
	if got.Status.GatewayStatus == nil || !strings.Contains(got.Status.GatewayStatus.Message, "multiple IPv4") {
		t.Fatalf("missing multiple IPv4 warning: %+v", got.Status.GatewayStatus)
	}
}

func TestNATPolicyRuleGatewayRefAddressPin(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	addrType := gatewayv1.IPAddressType
	gw.Status.Addresses = append(gw.Status.Addresses, gatewayv1.GatewayStatusAddress{Type: &addrType, Value: "192.168.2.51"})
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	rule.Spec.GatewayRef.Address = "192.168.2.51"
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ResolvedDestinationIP != "192.168.2.51" {
		t.Fatalf("pinned address not applied: %+v", got.Status)
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Address != "192.168.2.51" || got.Status.GatewayStatus.Message != "" {
		t.Fatalf("unexpected pinned gateway status: %+v", got.Status.GatewayStatus)
	}
}

func TestNATPolicyRuleGatewayRefClearsStaleStatusAcrossModeSwitch(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.WANPort = 18080
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web", Port: "http"}
	svc := loadBalancerService("web", "demo", "http", 8080, "192.168.2.20")
	gw := gatewayWithStatus("eg-shared", "demo", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	env := newNATTestEnv(t, rule, svc, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ServiceStatus == nil || got.Status.GatewayStatus != nil {
		t.Fatalf("unexpected serviceRef status: %+v", got.Status)
	}

	latest, _ := env.getCR(rule)
	latest.Spec.ServiceRef = nil
	latest.Spec.WANPort = 443
	latest.Spec.GatewayRef = &v1alpha1.GatewayReference{Name: "eg-shared"}
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ServiceStatus != nil || got.Status.GatewayStatus == nil {
		t.Fatalf("stale service status after gatewayRef switch: %+v", got.Status)
	}

	latest, _ = env.getCR(rule)
	ip := "192.168.2.90"
	port := int32(443)
	latest.Spec.GatewayRef = nil
	latest.Spec.DestinationIP = &ip
	latest.Spec.DestinationPort = &port
	latest.Spec.Protocol = "tcp"
	if err := env.client.Update(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.GatewayStatus != nil {
		t.Fatalf("stale gateway status after explicit switch: %+v", got.Status)
	}
}

func TestNATPolicyRuleGatewayRefHoldsPolicyOnReadError(t *testing.T) {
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
	env.reconciler.Client = &gatewayReadErrorClient{Client: env.client, err: errors.New("apiserver unavailable")}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 1 || got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("policy not held on read error: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Address != "192.168.2.50" || !strings.Contains(got.Status.GatewayStatus.Message, "apiserver unavailable") {
		t.Fatalf("unexpected read error status: %+v", got.Status.GatewayStatus)
	}
}

func TestNATPolicyRuleGatewayRefExplicitOverride(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.50",
		testListener("alt", 8443, gatewayv1.TCPProtocolType))
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	rule.Spec.DestinationPort = int32Ptr(8443)
	rule.Spec.Protocol = "tcp"
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive ||
		got.Status.ResolvedDestinationPort != 8443 ||
		got.Status.ResolvedProtocol != "tcp" {
		t.Fatalf("unexpected explicit override result: %+v", got.Status)
	}
	policies, _ := env.router.ListNATRules(context.Background())
	if len(policies) != 1 || policies[0].Port != "8443" || policies[0].DestinationFilter.Port != "443" {
		t.Fatalf("unexpected router policy: %+v", policies)
	}

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners[0].Protocol = gatewayv1.UDPProtocolType
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	held, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if held.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 1 {
		t.Fatalf("explicit override did not require matching listener: %+v count=%d", held.Status, env.router.NATRuleCount())
	}
	if held.Status.GatewayStatus == nil || !strings.Contains(held.Status.GatewayStatus.Message, "listener") {
		t.Fatalf("missing listener error status: %+v", held.Status.GatewayStatus)
	}
}

func TestNATPolicyRuleGatewayRefDefaultsNamespace(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "demo", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	rule := newNATGatewayRule("web", "demo", "eg-shared", "", 443)
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 {
		t.Fatalf("default namespace resolution failed: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Namespace != "demo" || got.Status.GatewayStatus.Address != "192.168.2.50" {
		t.Fatalf("unexpected gateway status: %+v", got.Status.GatewayStatus)
	}
}

func TestNATPolicyRuleGatewayRefWatcherEnqueuesMatchingRules(t *testing.T) {
	rule := newNATGatewayRule("web", "demo", "eg-shared", "infra", 443)
	defaultNSRule := newNATGatewayRule("default-ns", "demo", "eg-shared", "", 443)
	other := newNATGatewayRule("other", "demo", "other-gw", "infra", 443)
	env := newNATTestEnv(t, rule, defaultNSRule, other)

	requests := env.reconciler.rulesForGateway(context.Background(), gatewayWithStatus("eg-shared", "infra", "192.168.2.50"))
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "web"}) {
		t.Fatalf("unexpected requests for infra gateway: %+v", requests)
	}
	requests = env.reconciler.rulesForGateway(context.Background(), gatewayWithStatus("eg-shared", "demo", "192.168.2.50"))
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "default-ns"}) {
		t.Fatalf("unexpected requests for defaulted-namespace gateway: %+v", requests)
	}
}
