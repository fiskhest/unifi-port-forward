package controller

import (
	"context"
	"errors"
	"testing"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/utils"
	"unifi-port-forward/testutils"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestServiceRulesDoNotOwnPortForwardRuleNames(t *testing.T) {
	serviceForMatch := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}}
	if ruleBelongsToService("portforwardrule/default/web:8080", serviceForMatch) {
		t.Fatal("kind-qualified PortForwardRule name must not look Service-owned")
	}
	router := testutils.NewMockRouter()
	router.AddPortForwardRule(unifi.PortForward{ID: "pf-rule", Name: "portforwardrule/default/web:8080", DstPort: "8080", Proto: "tcp"})
	reconciler := &PortForwardReconciler{Router: router, Config: &config.Config{}, RouterMutations: NewRouterMutationLock()}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}},
	}
	if err := reconciler.RouterMutations.Do(context.Background(), func() error {
		_, _, err := reconciler.cleanupServiceRulesLocked(context.Background(), service, "test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := router.GetPortForwardRules(); len(got) != 1 || got[0].ID != "pf-rule" {
		t.Fatalf("Service cleanup removed PortForwardRule rules: %+v", got)
	}
}

func TestServiceRefusesForeignGatewayRuleConflict(t *testing.T) {
	helpers.ClearPortConflictTracking()
	env := NewControllerTestEnv(t)
	defer env.Cleanup()
	ctx := context.Background()
	env.MockRouter.AddPortForwardRule(unifi.PortForward{
		ID: "gw-rule", Name: "gateway/default/edge:tcp-18080", DstPort: "18080", FwdPort: "18080",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true, PfwdInterface: "wan", Src: "any",
	})
	service := env.CreateTestService("default", "foreign-service",
		map[string]string{config.FilterAnnotation: "18080:http"},
		[]corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		"192.168.1.100")
	if err := env.CreateService(ctx, service); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ReconcileService(service); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}
	if _, err := env.ReconcileService(service); err == nil {
		t.Fatal("expected Service reconcile to refuse conflicting Gateway rule")
	}
	rules := env.MockRouter.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "gw-rule" || rules[0].Name != "gateway/default/edge:tcp-18080" {
		t.Fatalf("Gateway rule was taken over: %+v", rules)
	}
}

func TestLegacyPortForwardRuleNotClaimedByService(t *testing.T) {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}},
	}
	if ruleBelongsToService("default/web:8080", service) {
		t.Fatal("legacy PortForwardRule name was claimed by Service with named port")
	}
	if ruleBelongsToService("default/web:8000-8002", service) {
		t.Fatal("legacy PortForwardRule range name was claimed by Service")
	}
	if !ruleBelongsToService("default/web:http", service) {
		t.Fatal("Service rule with named port was not recognized")
	}
	if !ruleBelongsToService("default/web:http:8080", service) {
		t.Fatal("expanded Service rule was not recognized")
	}
	numericService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "8080", Port: 8080}}},
	}
	if !ruleBelongsToService("default/web:8080", numericService) {
		t.Fatal("numeric Service port name should still be recognized when present on Service")
	}
}

func TestMissingServiceCleanupSkipsAmbiguousLegacyNames(t *testing.T) {
	router := testutils.NewMockRouter()
	router.AddPortForwardRule(unifi.PortForward{
		ID: "legacy-pfr", Name: "default/gone:8080", DstPort: "8080", FwdPort: "80",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true,
	})
	router.AddPortForwardRule(unifi.PortForward{
		ID: "service-rule", Name: "default/gone:http", DstPort: "18081", FwdPort: "80",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true,
	})
	reconciler := &PortForwardReconciler{Router: router, Config: &config.Config{}, RouterMutations: NewRouterMutationLock()}
	if err := reconciler.RouterMutations.Do(context.Background(), func() error {
		_, _, err := reconciler.cleanupServiceRulesForMissing(context.Background(), "default", "gone", "MissingServiceCleanup")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rules := router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "legacy-pfr" {
		t.Fatalf("missing cleanup touched ambiguous legacy PFR name: %+v", rules)
	}
}

func TestServicePortReallocationKeepsPortReserved(t *testing.T) {
	helpers.ClearPortConflictTracking()
	env := NewControllerTestEnv(t)
	defer env.Cleanup()
	ctx := context.Background()
	service := env.CreateTestService("default", "recreate-service",
		map[string]string{config.FilterAnnotation: "28080:http"},
		[]corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		"192.168.1.100")
	if err := env.CreateService(ctx, service); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ReconcileServiceWithFinalizer(t, service); err != nil {
		t.Fatal(err)
	}
	first := env.MockRouter.GetPortForwardRules()
	if len(first) != 1 {
		t.Fatalf("initial rules = %+v", first)
	}
	if err := env.FakeClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "recreate-service"}, service); err != nil {
		t.Fatal(err)
	}
	service.Spec.Ports[0].Port = 81
	if err := env.UpdateService(ctx, service); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ReconcileService(service); err != nil {
		t.Fatal(err)
	}
	rules := env.MockRouter.GetPortForwardRules()
	if len(rules) != 1 || rules[0].DstPort != "28080" || rules[0].FwdPort != "81" {
		t.Fatalf("recreated rule = %+v", rules)
	}
	if err := utils.CheckPortConflict(ports.FromPort(28080), "default/other"); err == nil {
		t.Fatal("port reservation was cleared when deleting the old rule")
	}
}

func TestServiceDoesNotStealLegacyPortForwardRule(t *testing.T) {
	helpers.ClearPortConflictTracking()
	env := NewControllerTestEnv(t)
	defer env.Cleanup()
	ctx := context.Background()
	env.MockRouter.AddPortForwardRule(unifi.PortForward{
		ID: "legacy-pfr", Name: "default/web:39600", DstPort: "39600", FwdPort: "80",
		Fwd: "192.168.1.50", Proto: "tcp", Enabled: true, PfwdInterface: "wan", Src: "any",
	})
	service := env.CreateTestService("default", "web",
		map[string]string{config.FilterAnnotation: "39600:http"},
		[]corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		"192.168.1.100")
	if err := env.CreateService(ctx, service); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ReconcileService(service); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}
	if _, err := env.ReconcileService(service); !errors.Is(err, ErrPortForwardOverlaps) {
		t.Fatalf("expected overlap error, got %v", err)
	}
	rules := env.MockRouter.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "legacy-pfr" || rules[0].Name != "default/web:39600" || rules[0].Fwd != "192.168.1.50" {
		t.Fatalf("legacy PortForwardRule was taken over: %+v", rules)
	}
}
