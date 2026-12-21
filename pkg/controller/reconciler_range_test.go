package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"unifi-port-forward/pkg/config"
)

func TestReconcileServiceRangeExpandsPerPort(t *testing.T) {
	env := NewControllerTestEnv(t)
	defer env.Cleanup()

	service := env.CreateTestService("default", "range-svc",
		map[string]string{config.FilterAnnotation: "28000-28002:game"},
		[]corev1.ServicePort{{Name: "game", Port: 28000, Protocol: corev1.ProtocolTCP}},
		"192.168.1.100")
	if err := env.CreateService(context.Background(), service); err != nil {
		t.Fatalf("create service: %v", err)
	}
	if _, err := env.ReconcileServiceWithFinalizer(t, service); err != nil {
		t.Fatalf("reconcile service: %v", err)
	}

	rules := env.MockRouter.GetPortForwardRules()
	if len(rules) != 3 {
		t.Fatalf("expected 3 per-port rules, got %d: %+v", len(rules), rules)
	}
	for i, port := range []string{"28000", "28001", "28002"} {
		if rules[i].DstPort != port || rules[i].FwdPort != port {
			t.Errorf("rule %d ports = %s -> %s, want %s -> %s", i, rules[i].DstPort, rules[i].FwdPort, port, port)
		}
		if want := "default/range-svc:game:" + port; rules[i].Name != want {
			t.Errorf("rule %d name = %q, want %q", i, rules[i].Name, want)
		}
	}
}
