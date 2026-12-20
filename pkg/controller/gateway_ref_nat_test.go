package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"unifi-port-forward/pkg/api/v1alpha1"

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

func TestNATPolicyRuleGatewayRefWithdrawsPolicyWhenGatewayMissing(t *testing.T) {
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
	if env.router.NATRuleCount() != 0 || got.Status.RouterRuleID != "" {
		t.Fatalf("policy was not withdrawn: count=%d id=%q", env.router.NATRuleCount(), got.Status.RouterRuleID)
	}
	if len(got.Status.Conditions) == 0 || !strings.Contains(got.Status.Conditions[0].Message, "not found") {
		t.Fatalf("missing gateway error condition: %+v", got.Status.Conditions)
	}

	gw.ResourceVersion = ""
	if err := env.client.Create(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	got, err = env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || env.router.NATRuleCount() != 1 || got.Status.ResolvedDestinationIP != "192.168.2.50" {
		t.Fatalf("policy not reapplied: %+v count=%d", got.Status, env.router.NATRuleCount())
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
	if env.router.NATRuleCount() != 1 {
		t.Fatalf("expected recreate on protocol change: old=%s new=%s count=%d", oldID, changed.Status.RouterRuleID, env.router.NATRuleCount())
	}

	if err := env.client.Get(context.Background(), client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Spec.Listeners = nil
	if err := env.client.Update(context.Background(), gw); err != nil {
		t.Fatal(err)
	}
	withdrawn, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawn.Status.Phase != v1alpha1.NATPhasePending || withdrawn.Status.RouterRuleID != "" || env.router.NATRuleCount() != 0 {
		t.Fatalf("listener removal did not withdraw policy: %+v count=%d", withdrawn.Status, env.router.NATRuleCount())
	}
	if len(withdrawn.Status.Conditions) == 0 || !strings.Contains(withdrawn.Status.Conditions[0].Message, "listener") {
		t.Fatalf("missing listener error condition: %+v", withdrawn.Status.Conditions)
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
		t.Fatalf("policy not reapplied: %+v count=%d", restored.Status, env.router.NATRuleCount())
	}
}

func TestNATPolicyRuleGatewayRefAddressPinAndDefaultNamespace(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "demo", "192.168.2.50",
		testListener("https", 443, gatewayv1.HTTPSProtocolType))
	addrType := gatewayv1.IPAddressType
	gw.Status.Addresses = append(gw.Status.Addresses, gatewayv1.GatewayStatusAddress{Type: &addrType, Value: "192.168.2.51"})
	rule := newNATGatewayRule("web", "demo", "eg-shared", "", 443)
	rule.Spec.GatewayRef.Address = "192.168.2.51"
	env := newNATTestEnv(t, rule, gw)

	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhaseActive || got.Status.ResolvedDestinationIP != "192.168.2.51" {
		t.Fatalf("pinned address not applied: %+v", got.Status)
	}
	if got.Status.GatewayStatus == nil || got.Status.GatewayStatus.Namespace != "demo" || got.Status.GatewayStatus.Address != "192.168.2.51" || got.Status.GatewayStatus.Message != "" {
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

	latest, err := env.getCR(rule)
	if err != nil {
		t.Fatal(err)
	}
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

	latest, err = env.getCR(rule)
	if err != nil {
		t.Fatal(err)
	}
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

func TestNATPolicyRuleGatewayRefTransientReadErrorKeepsPolicy(t *testing.T) {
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
	if got.Status.Phase != v1alpha1.NATPhaseFailed || env.router.NATRuleCount() != 1 || got.Status.RouterRuleID != first.Status.RouterRuleID {
		t.Fatalf("policy not kept on read error: %+v count=%d", got.Status, env.router.NATRuleCount())
	}
	if len(got.Status.Conditions) == 0 || !strings.Contains(got.Status.Conditions[0].Message, "apiserver unavailable") {
		t.Fatalf("missing transient error condition: %+v", got.Status.Conditions)
	}
}

func TestNATPolicyRuleGatewayRefExplicitOverrideWithdrawsWithoutListener(t *testing.T) {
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
	withdrawn, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawn.Status.Phase != v1alpha1.NATPhasePending || env.router.NATRuleCount() != 0 || withdrawn.Status.RouterRuleID != "" {
		t.Fatalf("explicit override did not require matching listener: %+v count=%d", withdrawn.Status, env.router.NATRuleCount())
	}
	if len(withdrawn.Status.Conditions) == 0 || !strings.Contains(withdrawn.Status.Conditions[0].Message, "listener") {
		t.Fatalf("missing listener error condition: %+v", withdrawn.Status.Conditions)
	}
}
