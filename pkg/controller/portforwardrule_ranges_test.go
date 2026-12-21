package controller

import (
	"context"
	"strconv"
	"testing"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"
	"unifi-port-forward/testutils"
)

func newRuleReconciler(t *testing.T, services ...*corev1.Service) (*PortForwardRuleReconciler, *testutils.MockRouter) {
	t.Helper()

	mockRouter := testutils.NewMockRouter()
	mockRouter.ClearAllPortForwards()
	mockRouter.ResetOperationCounts()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("Failed to add core v1 to scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("Failed to add v1alpha1 to scheme: %v", err)
	}

	fakeClient := testutils.NewFakeKubernetesClient(t, scheme)
	for _, service := range services {
		if err := fakeClient.Create(context.Background(), service); err != nil {
			t.Fatalf("Failed to seed service %s/%s: %v", service.Namespace, service.Name, err)
		}
	}

	return &PortForwardRuleReconciler{
		Client:          fakeClient,
		Router:          mockRouter,
		Scheme:          scheme,
		Config:          &config.Config{Debug: true},
		Recorder:        &record.FakeRecorder{},
		RouterMutations: NewRouterMutationLock(),
	}, mockRouter
}

// loadBalancerService builds a LoadBalancer Service with a single named port.
func loadBalancerService(name, namespace, portName string, port int32, ip string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: portName, Port: port, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{
			LoadBalancer: corev1.LoadBalancerStatus{
				Ingress: []corev1.LoadBalancerIngress{{IP: ip}},
			},
		},
	}
}

func TestGetServiceDestinationDerivesInternalPorts(t *testing.T) {
	tests := []struct {
		name          string
		externalPorts string
		servicePort   int32
		wantPorts     string
	}{
		{
			name:          "single external port maps to the service port",
			externalPorts: "8080",
			servicePort:   1234,
			wantPorts:     "1234",
		},
		{
			name:          "range maps to a same-sized range at the service port",
			externalPorts: "8000-8002",
			servicePort:   30000,
			wantPorts:     "30000-30002",
		},
		{
			name:          "list collapses onto the service port",
			externalPorts: "80,443",
			servicePort:   8443,
			wantPorts:     "8443",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := loadBalancerService("web", "default", "http", tt.servicePort, "192.168.1.50")
			reconciler, _ := newRuleReconciler(t, service)

			rule := &v1alpha1.PortForwardRule{
				ObjectMeta: metav1.ObjectMeta{Name: "rule", Namespace: "default"},
				Spec: v1alpha1.PortForwardRuleSpec{
					ExternalPort: intstr.FromString(tt.externalPorts),
					Protocol:     "tcp",
					ServiceRef:   &v1alpha1.ServiceReference{Name: "web", Port: "http"},
				},
			}

			bindings, err := reconciler.getServiceDestinations(
				context.Background(), rule, ports.MustParse(tt.externalPorts))
			if err != nil {
				t.Fatalf("getServiceDestinations returned error: %v", err)
			}

			if len(bindings) != 1 {
				t.Fatalf("got %d bindings, want 1", len(bindings))
			}
			if bindings[0].IP != "192.168.1.50" {
				t.Errorf("destination IP = %q, want 192.168.1.50", bindings[0].IP)
			}
			if got := bindings[0].Ports.String(); got != tt.wantPorts {
				t.Errorf("destination ports = %q, want %q", got, tt.wantPorts)
			}
		})
	}
}

// nodePortService builds a NodePort Service with a single named port. It gets no
// LoadBalancer ingress, so the address has to come from the dst-ip annotation or
// node discovery.
func nodePortService(name, namespace, portName string, port, nodePort int32, dstIP string) *corev1.Service {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{
				{Name: portName, Port: port, NodePort: nodePort, Protocol: corev1.ProtocolTCP},
			},
		},
	}
	if dstIP != "" {
		service.Annotations = map[string]string{destination.IPAnnotation: dstIP}
	}
	return service
}

func TestGetServiceDestinationNodePort(t *testing.T) {
	tests := []struct {
		name          string
		externalPorts string
		wantPorts     string
	}{
		{
			name:          "single external port forwards to the nodePort",
			externalPorts: "8080",
			wantPorts:     "31234",
		},
		{
			// nodePorts are not contiguous, so a range cannot be offset onto them.
			name:          "range collapses onto the single nodePort",
			externalPorts: "27015-27020",
			wantPorts:     "31234",
		},
		{
			name:          "list collapses onto the single nodePort",
			externalPorts: "80,443",
			wantPorts:     "31234",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := nodePortService("web", "default", "http", 80, 31234, "192.168.1.21")
			reconciler, _ := newRuleReconciler(t, service)

			rule := &v1alpha1.PortForwardRule{
				ObjectMeta: metav1.ObjectMeta{Name: "rule", Namespace: "default"},
				Spec: v1alpha1.PortForwardRuleSpec{
					ExternalPort: intstr.FromString(tt.externalPorts),
					Protocol:     "tcp",
					ServiceRef:   &v1alpha1.ServiceReference{Name: "web", Port: "http"},
				},
			}

			bindings, err := reconciler.getServiceDestinations(
				context.Background(), rule, ports.MustParse(tt.externalPorts))
			if err != nil {
				t.Fatalf("getServiceDestinations returned error: %v", err)
			}

			if len(bindings) != 1 {
				t.Fatalf("got %d bindings, want 1", len(bindings))
			}
			if bindings[0].IP != "192.168.1.21" {
				t.Errorf("destination IP = %q, want the annotated node address 192.168.1.21", bindings[0].IP)
			}
			if got := bindings[0].Ports.String(); got != tt.wantPorts {
				t.Errorf("destination ports = %q, want %q", got, tt.wantPorts)
			}
		})
	}
}

func TestGetServiceDestinationNodePortWithoutAllocatedNodePort(t *testing.T) {
	service := nodePortService("web", "default", "http", 80, 0, "192.168.1.21")
	reconciler, _ := newRuleReconciler(t, service)

	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort: intstr.FromInt32(8080),
			Protocol:     "tcp",
			ServiceRef:   &v1alpha1.ServiceReference{Name: "web", Port: "http"},
		},
	}

	if _, err := reconciler.getServiceDestinations(
		context.Background(), rule, ports.FromPort(8080)); err == nil {
		t.Error("expected an error when the nodePort has not been allocated yet")
	}
}

func TestGetServiceDestinationRejectsRangePastMaxPort(t *testing.T) {
	service := loadBalancerService("web", "default", "http", 65530, "192.168.1.50")
	reconciler, _ := newRuleReconciler(t, service)

	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort: intstr.FromString("8000-8009"),
			Protocol:     "tcp",
			ServiceRef:   &v1alpha1.ServiceReference{Name: "web", Port: "http"},
		},
	}

	if _, err := reconciler.getServiceDestinations(
		context.Background(), rule, ports.MustParse("8000-8009")); err == nil {
		t.Error("expected an error when the derived internal range runs past the maximum port")
	}
}

func TestReconcilePortForwardRuleCreatesRangeRule(t *testing.T) {
	service := loadBalancerService("game", "default", "udp", 27015, "192.168.1.60")
	service.Spec.Ports[0].Protocol = corev1.ProtocolUDP
	reconciler, mockRouter := newRuleReconciler(t, service)

	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "game-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort: intstr.FromString("27015-27020"),
			Protocol:     "udp",
			Interface:    "wan",
			Enabled:      true,
			ServiceRef:   &v1alpha1.ServiceReference{Name: "game", Port: "udp"},
		},
	}

	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("reconcilePortForwardRule returned error: %v", err)
	}

	created := mockRouter.GetPortForwardRules()
	if len(created) != 6 {
		t.Fatalf("expected 6 per-port router rules, got %d: %+v", len(created), created)
	}
	for i, pf := range created {
		port := strconv.Itoa(27015 + i)
		if pf.DstPort != port || pf.FwdPort != port {
			t.Errorf("rule %d ports = %s -> %s, want %s -> %s", i, pf.DstPort, pf.FwdPort, port, port)
		}
		if want := "portforwardrule/default/game-rule:" + port; pf.Name != want {
			t.Errorf("rule %d name = %q, want %q", i, pf.Name, want)
		}
		if pf.Proto != "udp" {
			t.Errorf("rule %d proto = %q, want udp", i, pf.Proto)
		}
	}

	// The print column reads status.externalPorts, so it must always be a string
	// spec regardless of how the user wrote spec.externalPort.
	if rule.Status.ExternalPorts != "27015-27020" {
		t.Errorf("status ExternalPorts = %q, want 27015-27020", rule.Status.ExternalPorts)
	}

	if rule.Status.ServiceStatus == nil {
		t.Fatal("expected service status to be populated")
	}
	if rule.Status.ServiceStatus.ServicePorts != "27015-27020" {
		t.Errorf("status ServicePorts = %q, want 27015-27020", rule.Status.ServiceStatus.ServicePorts)
	}
	if rule.Status.ServiceStatus.ServicePort != 27015 {
		t.Errorf("status ServicePort = %d, want 27015", rule.Status.ServiceStatus.ServicePort)
	}
}

func TestReconcileStandaloneRangeRuleExpandsPerDestinationPort(t *testing.T) {
	reconciler, mockRouter := newRuleReconciler(t)

	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "range-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:    intstr.FromString("39120-39121"),
			DestinationPort: portStringPtr("39122-39123"),
			Protocol:        "tcp",
			DestinationIP:   stringPtr("192.168.1.50"),
			Interface:       "wan",
			Enabled:         true,
		},
	}

	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("reconcilePortForwardRule returned error: %v", err)
	}

	created := mockRouter.GetPortForwardRules()
	if len(created) != 2 {
		t.Fatalf("expected 2 expanded rules, got %d: %+v", len(created), created)
	}
	for i, want := range []struct{ dst, fwd, name string }{
		{"39120", "39122", "portforwardrule/default/range-rule:39120"},
		{"39121", "39123", "portforwardrule/default/range-rule:39121"},
	} {
		if created[i].DstPort != want.dst || created[i].FwdPort != want.fwd || created[i].Name != want.name {
			t.Errorf("rule %d = %+v, want %+v", i, created[i], want)
		}
	}
	if rule.Status.RouterRuleID != "portforwardrule/default/range-rule:39120,portforwardrule/default/range-rule:39121" {
		t.Errorf("RouterRuleID = %q", rule.Status.RouterRuleID)
	}

	if err := reconciler.deleteRouterRuleByID(context.Background(), rule); err != nil {
		t.Fatalf("deleteRouterRuleByID returned error: %v", err)
	}
	if remaining := mockRouter.GetPortForwardRules(); len(remaining) != 0 {
		t.Fatalf("expanded rules were not deleted: %+v", remaining)
	}
}

func TestReconcileRangeRuleWithSingleDestinationPortStaysOneRule(t *testing.T) {
	reconciler, mockRouter := newRuleReconciler(t)

	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "range-single-fwd", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:    intstr.FromString("39120-39121"),
			DestinationPort: portStringPtr("39122"),
			Protocol:        "tcp",
			DestinationIP:   stringPtr("192.168.1.50"),
			Interface:       "wan",
			Enabled:         true,
		},
	}

	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("reconcilePortForwardRule returned error: %v", err)
	}
	created := mockRouter.GetPortForwardRules()
	if len(created) != 1 || created[0].DstPort != "39120-39121" || created[0].FwdPort != "39122" {
		t.Fatalf("expected one range rule with single destination, got %+v", created)
	}
	if err := reconciler.deleteRouterRuleByID(context.Background(), rule); err != nil {
		t.Fatalf("deleteRouterRuleByID returned error: %v", err)
	}
	if remaining := mockRouter.GetPortForwardRules(); len(remaining) != 0 {
		t.Fatalf("range rule was not deleted: %+v", remaining)
	}
}

func TestExpandRouterRuleBindingsRejectsMismatchedCounts(t *testing.T) {
	_, err := expandRouterRuleBindings(
		ports.MustParse("8000-8001"),
		[]destinationBinding{{Protocol: "tcp", IP: "192.168.1.50", Ports: ports.MustParse("9000-9002")}},
	)
	if err == nil {
		t.Fatal("expected count mismatch error")
	}
}

func portStringPtr(value string) *intstr.IntOrString {
	v := intstr.FromString(value)
	return &v
}

// TestRulePortKeyNormalizesRouterFormatting guards the drift comparison: a rule
// the router reports as "80,81" is the same rule we asked for as "80-81", and
// must not read as drift.
func TestRulePortKeyNormalizesRouterFormatting(t *testing.T) {
	routerRule := &unifi.PortForward{DstPort: "80,81", FwdPort: "8080,8081", Proto: "tcp"}

	desired := routers.PortConfig{
		DstPort:  ports.MustParse("80-81"),
		FwdPort:  ports.MustParse("8080-8081"),
		Protocol: "tcp",
	}

	got := rulePortKey(routerRule)
	want := portKey(desired.DstPort, desired.FwdPort, desired.Protocol)
	if got != want {
		t.Errorf("rulePortKey = %q, want %q", got, want)
	}

	if mismatch := determineMismatchType(routerRule, desired, &ChangeContext{}); mismatch == "port" || mismatch == "fwdport" {
		t.Errorf("equivalent port specs should not report a port mismatch, got %q", mismatch)
	}
}

func TestReconcileUpdateRemovesStaleRangeRules(t *testing.T) {
	reconciler, mockRouter := newRuleReconciler(t)
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "shrinking-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:    intstr.FromString("39200-39202"),
			DestinationPort: portStringPtr("39200-39202"),
			Protocol:        "tcp",
			DestinationIP:   stringPtr("192.168.1.50"),
			Interface:       "wan",
			Enabled:         true,
		},
	}
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if got := len(mockRouter.GetPortForwardRules()); got != 3 {
		t.Fatalf("initial rule count = %d, want 3", got)
	}

	rule.Spec.ExternalPort = intstr.FromString("39200-39201")
	rule.Spec.DestinationPort = portStringPtr("39200-39201")
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("update reconcile: %v", err)
	}
	rules := mockRouter.GetPortForwardRules()
	if len(rules) != 2 {
		t.Fatalf("rule count after shrink = %d, want 2: %+v", len(rules), rules)
	}
	for _, pf := range rules {
		if pf.DstPort == "39202" {
			t.Fatalf("stale rule for removed port remains: %+v", rules)
		}
	}
}

func TestReconcileProtocolChangeReplacesStaleProtocolRule(t *testing.T) {
	reconciler, mockRouter := newRuleReconciler(t)
	rule := &v1alpha1.PortForwardRule{
		ObjectMeta: metav1.ObjectMeta{Name: "protocol-rule", Namespace: "default"},
		Spec: v1alpha1.PortForwardRuleSpec{
			ExternalPort:    intstr.FromString("39210"),
			DestinationPort: portStringPtr("39210"),
			Protocol:        protocolBoth,
			DestinationIP:   stringPtr("192.168.1.50"),
			Interface:       "wan",
			Enabled:         true,
		},
	}
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if rules := mockRouter.GetPortForwardRules(); len(rules) != 1 || rules[0].Proto != routerProtocolBoth {
		t.Fatalf("unexpected initial rules: %+v", rules)
	}

	rule.Spec.Protocol = protocolTCP
	if err := reconciler.reconcilePortForwardRule(context.Background(), rule); err != nil {
		t.Fatalf("update reconcile: %v", err)
	}
	rules := mockRouter.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Proto != protocolTCP {
		t.Fatalf("stale protocol rule not replaced: %+v", rules)
	}
}
