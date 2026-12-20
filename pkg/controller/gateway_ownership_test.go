package controller

import (
	"testing"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/ports"

	"github.com/filipowm/go-unifi/unifi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestGatewayOwnershipIsNamespaceQualifiedAndTight(t *testing.T) {
	a := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "a"}}
	b := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "b"}}
	nameA := gatewayPortForwardName(a, "TCP", ports.MustParse("443"))
	nameB := gatewayPortForwardName(b, "TCP", ports.MustParse("443"))
	if nameA == nameB {
		t.Fatalf("gateway rule names collide across namespaces: %q", nameA)
	}
	if gatewayOwnsRule(b, nameA) || !gatewayOwnsRule(a, nameA) {
		t.Fatalf("ownership not scoped to namespace: nameA=%q ownsB=%v ownsA=%v", nameA, gatewayOwnsRule(b, nameA), gatewayOwnsRule(a, nameA))
	}
	for _, lookalike := range []string{"edge/foo", "edge/tcp", "edge/tcp-notaport", "edge/sctp-80"} {
		if gatewayOwnsRule(a, lookalike) {
			t.Errorf("gatewayOwnsRule accepted lookalike %q", lookalike)
		}
	}
	if !gatewayOwnsRule(a, "edge/tcp-443") {
		t.Fatal("gatewayOwnsRule should retain legacy recognition for cleanup")
	}
}

func TestGatewayRefusesForeignPortForwardRuleConflict(t *testing.T) {
	gw := testGatewayForReconcile("conflict-gw", map[string]string{config.FilterAnnotation: "TCP:39410"})
	env := newGatewayTestEnv(t, gw)
	env.router.AddPortForwardRule(unifi.PortForward{
		ID: "pfr-rule", Name: "portforwardrule/default/rule:39410", DstPort: "39410", FwdPort: "80",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true, PfwdInterface: "wan", Src: "any",
	})
	env.reconcileCreated(t, gw)
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "pfr-rule" || rules[0].Name != "portforwardrule/default/rule:39410" {
		t.Fatalf("PortForwardRule rule was taken over: %+v", rules)
	}
}

func TestGatewayProtectsLegacyGatewayRule(t *testing.T) {
	gw := testGatewayForReconcile("gw1", map[string]string{config.FilterAnnotation: "TCP:39610"})
	env := newGatewayTestEnv(t, gw)
	env.router.AddPortForwardRule(unifi.PortForward{
		ID: "legacy-gw-rule", Name: "other-gw/tcp-39610", DstPort: "39610", FwdPort: "80",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true, PfwdInterface: "wan", Src: "any",
	})
	env.reconcileCreated(t, gw)
	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "legacy-gw-rule" || rules[0].Name != "other-gw/tcp-39610" {
		t.Fatalf("legacy gateway rule was taken over: %+v", rules)
	}
}
