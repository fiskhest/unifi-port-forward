package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"
	"unifi-port-forward/testutils"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestPortForwardRuleInterfaceUpdatesInPlace(t *testing.T) {
	reconciler, router := newRuleReconciler(t)
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "iface-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:    intstr.FromInt32(39310),
			DestinationPort: portStringPtr("39310"),
			Protocol:        protocolTCP,
			DestinationIP:   stringPtr("192.168.1.50"),
			Interface:       "wan",
			Enabled:         true,
		},
	}
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	first := router.GetPortForwardRules()
	if len(first) != 1 || first[0].PfwdInterface != "wan" {
		t.Fatalf("unexpected initial rule: %+v", first)
	}
	rule.Spec.Interface = "wan2"
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	second := router.GetPortForwardRules()
	if len(second) != 1 || second[0].ID != first[0].ID || second[0].PfwdInterface != "wan2" {
		t.Fatalf("interface change was not applied in place: %+v", second)
	}
}

func TestInterfaceMismatchIsSafeUpdate(t *testing.T) {
	existing := &unifi.PortForward{
		Name: "default/web:http", DstPort: "8080", FwdPort: "80", Fwd: "192.168.1.100",
		Proto: "tcp", Enabled: true, Src: "any", PfwdInterface: "lan",
	}
	desired := routers.PortConfig{
		Name: "default/web:http", DstPort: ports.MustParse("8080"), FwdPort: ports.MustParse("80"),
		DstIP: "192.168.1.100", Protocol: "tcp", Enabled: true, SrcIP: "any", Interface: "wan",
	}
	mismatch := determineMismatchType(existing, desired, &ChangeContext{})
	if mismatch != "interface" || !isSafeUpdate(mismatch) {
		t.Fatalf("mismatch=%q safe=%v, want safe interface update", mismatch, isSafeUpdate(mismatch))
	}
}

func TestCleanupDeletesByIDWhenSamePortProtocolExists(t *testing.T) {
	router := testutils.NewMockRouter()
	router.AddPortForwardRule(unifi.PortForward{
		ID: "other-id", Name: "default/other:http", DstPort: "30080", FwdPort: "80",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true,
	})
	router.AddPortForwardRule(unifi.PortForward{
		ID: "target-id", Name: "default/target:http", DstPort: "30080", FwdPort: "8080",
		Fwd: "192.168.1.100", Proto: "tcp", Enabled: true,
	})
	reconciler := &PortForwardReconciler{Router: router, Config: &config.Config{}, RouterMutations: NewRouterMutationLock()}
	if err := reconciler.RouterMutations.Do(context.Background(), func() error {
		_, _, err := reconciler.cleanupServiceRulesLocked(context.Background(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "default"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http"}}}}, "test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	remaining := router.GetPortForwardRules()
	if len(remaining) != 1 || remaining[0].ID != "other-id" {
		t.Fatalf("cleanup deleted wrong rule(s): %+v", remaining)
	}
}

func TestPortForwardRuleStaleGatewayStatusClearedOnFailure(t *testing.T) {
	rule := newPFRGatewayRule("web", "demo", "unused", "", "8080")
	rule.Spec.GatewayRef = nil
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "missing", Port: "http"}
	rule.Status.GatewayStatus = &v1alpha1.GatewayStatus{Name: "old", Namespace: "infra", Address: "192.168.2.50"}
	env := newPFRGatewayTestEnv(t, rule)

	got, _ := env.reconcile(rule)
	if got.Status.Phase != v1alpha1.PhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if got.Status.GatewayStatus != nil {
		t.Fatalf("stale gateway status survived mode switch failure: %+v", got.Status.GatewayStatus)
	}
}

func TestPortForwardRuleConflictPolicies(t *testing.T) {
	existing := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort: intstr.FromString("8080"), Protocol: "tcp",
			DestinationIP: stringPtr("192.168.1.20"), DestinationPort: portStringPtr("80"),
		},
	}
	for _, tc := range []struct {
		policy       string
		wantErr      bool
		wantConflict bool
	}{
		{"warn", true, true},
		{"error", true, true},
		{"ignore", false, false},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			rule := &v1alpha1.PortForwardRule{
				ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "default"},
				Spec: v1alpha1.PortForwardRuleSpec{
					ExternalPort: intstr.FromString("8080"), Protocol: "tcp", ConflictPolicy: tc.policy,
					DestinationIP: stringPtr("192.168.1.30"), DestinationPort: portStringPtr("80"),
				},
			}
			recorder := record.NewFakeRecorder(10)
			env := newNATTestEnv(t, existing)
			reconciler := &PortForwardRuleReconciler{Client: env.client, Recorder: recorder}
			err := reconciler.validateRule(context.Background(), rule)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateRule error=%v, wantErr=%v", err, tc.wantErr)
			}
			if (len(rule.Status.Conflicts) > 0) != tc.wantConflict {
				t.Fatalf("conflicts=%+v, wantConflict=%v", rule.Status.Conflicts, tc.wantConflict)
			}
			if tc.wantConflict {
				wantSeverity := "Warning"
				if tc.policy == "error" {
					wantSeverity = "Error"
				}
				if rule.Status.Conflicts[0].Severity != wantSeverity {
					t.Fatalf("severity = %q, want %q", rule.Status.Conflicts[0].Severity, wantSeverity)
				}
			}
		})
	}
}

func TestPortForwardRuleEventsAndLastAppliedOnlyOnChange(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, gw)
	recorder := record.NewFakeRecorder(10)
	env.reconciler.Recorder = recorder

	first, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status.LastAppliedTime == nil {
		t.Fatal("missing LastAppliedTime")
	}
	lastApplied := *first.Status.LastAppliedTime
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "RuleApplied") {
			t.Fatalf("unexpected event: %q", event)
		}
	default:
		t.Fatal("expected RuleApplied event on initial apply")
	}

	second, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(second.Status.LastAppliedTime, &lastApplied) {
		t.Fatalf("LastAppliedTime changed on no-op reconcile: %v -> %v", lastApplied, second.Status.LastAppliedTime)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event on no-op reconcile: %q", event)
	default:
	}
}

func TestPortForwardRuleRulesForService(t *testing.T) {
	matching := newPFRGatewayRule("matching", "demo", "", "", "8080")
	matching.Spec.GatewayRef = nil
	matching.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web", Port: "http"}
	otherNamespace := "other"
	cross := newPFRGatewayRule("cross", "demo", "", "", "8080")
	cross.Spec.GatewayRef = nil
	cross.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web", Namespace: &otherNamespace, Port: "http"}
	other := newPFRGatewayRule("other", "demo", "", "", "8080")
	other.Spec.GatewayRef = nil
	other.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "other", Port: "http"}
	env := newNATTestEnv(t, matching, cross, other)
	reconciler := &PortForwardRuleReconciler{Client: env.client}

	requests := reconciler.rulesForService(context.Background(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "demo"}})
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "matching"}) {
		t.Fatalf("unexpected demo/web requests: %+v", requests)
	}
	requests = reconciler.rulesForService(context.Background(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "other"}})
	if len(requests) != 1 || requests[0].NamespacedName != (types.NamespacedName{Namespace: "demo", Name: "cross"}) {
		t.Fatalf("unexpected other/web requests: %+v", requests)
	}
}

func TestPortForwardRuleNodePortProtocolSelectsMatchingNodePort(t *testing.T) {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "dns", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{
				{Name: "dns-tcp", Port: 53, NodePort: 30053, Protocol: corev1.ProtocolTCP},
				{Name: "dns-udp", Port: 53, NodePort: 30054, Protocol: corev1.ProtocolUDP},
			},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.1.50"}}}},
	}
	reconciler, _ := newRuleReconciler(t, service)
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "dns-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort: intstr.FromInt32(5353), Protocol: protocolUDP,
			ServiceRef: &v1alpha1.ServiceReference{Name: "dns", Port: "53"},
		},
	}
	bindings, err := reconciler.getServiceDestinations(context.Background(), rule, ports.MustParse("5353"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].Ports.String() != "30054" {
		t.Fatalf("selected bindings = %+v, want nodePort 30054", bindings)
	}
}

func TestExpansionLimitRejectsHugeRange(t *testing.T) {
	_, err := expandRouterRuleBindings(
		ports.MustParse("1000-1257"),
		[]destinationBinding{{Protocol: "tcp", IP: "192.168.1.50", Ports: ports.MustParse("1000-1257")}},
	)
	if err == nil || !strings.Contains(err.Error(), "256") {
		t.Fatalf("expected expansion limit error, got %v", err)
	}

	service := loadBalancerService("web", "default", "http", 1000, "192.168.1.50")
	service.Annotations = map[string]string{config.FilterAnnotation: "1000-1257:http"}
	if _, err := helpers.BuildPortConfigs(service, "192.168.1.50", config.FilterAnnotation); err == nil {
		t.Fatal("expected BuildPortConfigs to reject range over expansion limit")
	}
}

func TestPortForwardRuleRefusesServiceRuleConflict(t *testing.T) {
	reconciler, router := newRuleReconciler(t)
	router.AddPortForwardRule(unifi.PortForward{
		ID: "svc-rule", Name: "default/other:http", DstPort: "39400", FwdPort: "80",
		Fwd: "192.168.1.90", Proto: "tcp", Enabled: true, PfwdInterface: "wan", Src: "any",
	})
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "conflict-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort: intstr.FromInt32(39400), DestinationPort: portStringPtr("39401"),
			Protocol: protocolTCP, DestinationIP: stringPtr("192.168.1.50"), Interface: "wan", Enabled: true,
		},
	}
	err := reconciler.reconcilePortForwardRule(context.Background(), rule)
	if !errors.Is(err, ErrPortForwardOverlaps) {
		t.Fatalf("expected overlap error, got %v", err)
	}
	rules := router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "svc-rule" || rules[0].Name != "default/other:http" {
		t.Fatalf("Service rule was taken over: %+v", rules)
	}
}

func TestPortForwardRuleApplyAllowsOwnLegacyRule(t *testing.T) {
	reconciler, router := newRuleReconciler(t)
	router.AddPortForwardRule(unifi.PortForward{
		ID: "legacy-id", Name: "default/web:39500", DstPort: "39500", FwdPort: "39510",
		Fwd: "192.168.1.50", Proto: "tcp", Enabled: true, PfwdInterface: "wan", Src: "any",
	})
	rule := &v1alpha1.PortForwardRule{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}}
	desired := routers.PortConfig{
		Name: "portforwardrule/default/web:39500", DstPort: ports.MustParse("39500"),
		FwdPort: ports.MustParse("39510"), DstIP: "192.168.1.50", Protocol: "tcp",
		Enabled: true, Interface: "wan", SrcIP: "any",
	}
	if err := reconciler.RouterMutations.Do(context.Background(), func() error {
		return reconciler.applyRouterRuleLocked(context.Background(), rule, desired.DstPort, desired)
	}); err != nil {
		t.Fatalf("own legacy rule should be updateable: %v", err)
	}
	rules := router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].ID != "legacy-id" || rules[0].Name != desired.Name {
		t.Fatalf("legacy rule was not updated in place: %+v", rules)
	}
}

func TestPortForwardRuleStatusUpdateErrorReturned(t *testing.T) {
	gw := gatewayWithStatus("eg-shared", "infra", "192.168.2.60",
		testListener("http", 8080, gatewayv1.HTTPProtocolType))
	rule := newPFRGatewayRule("web", "demo", "eg-shared", "infra", "8080")
	env := newPFRGatewayTestEnv(t, rule, gw)
	env.reconciler.Client = &failingStatusClient{Client: env.client}
	if _, err := env.reconcile(rule); err == nil {
		t.Fatal("expected PortForwardRule status update error to be returned")
	}
}
