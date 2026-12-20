package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/ports"
)

func testGateway(listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "eg-shared", Namespace: "infra"},
		Spec:       gatewayv1.GatewaySpec{Listeners: listeners},
	}
}

func testListener(name string, port int32, protocol gatewayv1.ProtocolType) gatewayv1.Listener {
	return gatewayv1.Listener{Name: gatewayv1.SectionName(name), Port: gatewayv1.PortNumber(port), Protocol: protocol}
}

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

type gatewayReadErrorClient struct {
	client.Client
	err error
}

func (c *gatewayReadErrorClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*gatewayv1.Gateway); ok {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestResolveGatewayNATTarget(t *testing.T) {
	gw := testGateway(
		testListener("http", 80, gatewayv1.HTTPProtocolType),
		testListener("https", 443, gatewayv1.HTTPSProtocolType),
		testListener("https-alt", 443, gatewayv1.TLSProtocolType),
		testListener("dns-tcp", 53, gatewayv1.TCPProtocolType),
		testListener("dns-udp", 53, gatewayv1.UDPProtocolType),
		testListener("alt-udp", 9443, gatewayv1.UDPProtocolType),
	)
	cases := []struct {
		name     string
		view     gatewayv1.Gateway
		rule     v1alpha1.NATPolicyRuleSpec
		wantPort int32
		wantProt string
		wantErr  bool
	}{
		{"derives tcp from https", *gw, v1alpha1.NATPolicyRuleSpec{WANPort: 443}, 443, "tcp", false},
		{"missing listener errors", *gw, v1alpha1.NATPolicyRuleSpec{WANPort: 1}, 0, "", true},
		{"duplicate hostnames are equivalent", *gw, v1alpha1.NATPolicyRuleSpec{WANPort: 443, Protocol: "tcp"}, 443, "tcp", false},
		{"infers both", *gw, v1alpha1.NATPolicyRuleSpec{WANPort: 53}, 53, "both", false},
		{"protocol both requires both listeners", *gw, v1alpha1.NATPolicyRuleSpec{WANPort: 80, Protocol: "both"}, 0, "", true},
		{"explicit override with matching listener", *gw, v1alpha1.NATPolicyRuleSpec{
			WANPort: 8443, DestinationPort: int32Ptr(9443), Protocol: "udp",
		}, 9443, "udp", false},
		{"explicit override requires listener", *gw, v1alpha1.NATPolicyRuleSpec{
			WANPort: 8443, DestinationPort: int32Ptr(9999), Protocol: "udp",
		}, 0, "", true},
		{"explicit override requires matching protocol", *gw, v1alpha1.NATPolicyRuleSpec{
			WANPort: 8443, DestinationPort: int32Ptr(443), Protocol: "udp",
		}, 0, "", true},
		{"explicit port infers protocol from listener", *gw, v1alpha1.NATPolicyRuleSpec{
			WANPort: 8443, DestinationPort: int32Ptr(53),
		}, 53, "both", false},
		{"explicit protocol requires listener", *gw, v1alpha1.NATPolicyRuleSpec{
			WANPort: 843, Protocol: "tcp",
		}, 0, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := &v1alpha1.NATPolicyRule{Spec: tc.rule}
			port, proto, err := resolveGatewayNATTarget(&tc.view, rule)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %d/%s", port, proto)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if port != tc.wantPort || proto != tc.wantProt {
				t.Fatalf("got %d/%s, want %d/%s", port, proto, tc.wantPort, tc.wantProt)
			}
		})
	}
}

func TestRulesForGatewayEnqueuesMatchingRules(t *testing.T) {
	env := newNATTestEnv(t,
		newNATGatewayRule("nat-web", "demo", "eg-shared", "infra", 443),
		newNATGatewayRule("nat-default", "demo", "eg-shared", "", 443),
		newNATGatewayRule("nat-other", "demo", "other-gw", "infra", 443),
		newPFRGatewayRule("pf-web", "demo", "eg-shared", "infra", "8080"),
		newPFRGatewayRule("pf-default", "demo", "eg-shared", "", "8080"),
		newPFRGatewayRule("pf-other", "demo", "other-gw", "infra", "8080"),
	)
	pfReconciler := &PortForwardRuleReconciler{Client: env.client}

	check := func(name string, requests []reconcile.Request, want ...client.ObjectKey) {
		t.Helper()
		if len(requests) != len(want) {
			t.Fatalf("%s: got %d requests, want %d: %+v", name, len(requests), len(want), requests)
		}
		seen := make(map[client.ObjectKey]bool, len(requests))
		for _, request := range requests {
			seen[request.NamespacedName] = true
		}
		for _, key := range want {
			if !seen[key] {
				t.Errorf("%s: missing request for %s: %+v", name, key, requests)
			}
		}
	}

	infraGateway := gatewayWithStatus("eg-shared", "infra", "192.168.2.50")
	demoGateway := gatewayWithStatus("eg-shared", "demo", "192.168.2.50")
	check("nat infra gateway",
		env.reconciler.rulesForGateway(context.Background(), infraGateway),
		client.ObjectKey{Namespace: "demo", Name: "nat-web"})
	check("port-forward infra gateway",
		pfReconciler.rulesForGateway(context.Background(), infraGateway),
		client.ObjectKey{Namespace: "demo", Name: "pf-web"})
	check("nat defaulted gateway namespace",
		env.reconciler.rulesForGateway(context.Background(), demoGateway),
		client.ObjectKey{Namespace: "demo", Name: "nat-default"})
	check("port-forward defaulted gateway namespace",
		pfReconciler.rulesForGateway(context.Background(), demoGateway),
		client.ObjectKey{Namespace: "demo", Name: "pf-default"})
}

func intOrStringPtr(v intstr.IntOrString) *intstr.IntOrString {
	return &v
}

func TestResolveGatewayPFPorts(t *testing.T) {
	dp := intstr.FromInt32(8080)
	cases := []struct {
		name      string
		listeners []gatewayv1.Listener
		spec      v1alpha1.PortForwardRuleSpec
		want      string
		wantErr   bool
		external  string
	}{
		{
			name: "list covered by listeners with duplicate hostnames",
			listeners: []gatewayv1.Listener{
				testListener("http", 80, "HTTP"),
				testListener("http-alt", 80, "HTTP"),
				testListener("https", 443, "HTTPS"),
			},
			spec:     v1alpha1.PortForwardRuleSpec{Protocol: "tcp"},
			external: "80,443",
			want:     "80,443",
		},
		{
			name:      "range covered by listeners",
			listeners: []gatewayv1.Listener{testListener("a", 8000, "TCP"), testListener("b", 8001, "TCP")},
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "tcp"},
			external:  "8000-8001",
			want:      "8000-8001",
		},
		{
			name:      "missing listener",
			listeners: []gatewayv1.Listener{testListener("http", 80, "HTTP")},
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "tcp"},
			external:  "80,443",
			wantErr:   true,
		},
		{
			name:      "both requires tcp and udp",
			listeners: []gatewayv1.Listener{testListener("dns-tcp", 53, "TCP"), testListener("dns-udp", 53, "UDP")},
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "both"},
			external:  "53",
			want:      "53",
		},
		{
			name:      "both missing udp",
			listeners: []gatewayv1.Listener{testListener("dns-tcp", 53, "TCP")},
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "both"},
			external:  "53",
			wantErr:   true,
		},
		{
			name:      "explicit destinationPort with matching listener",
			listeners: []gatewayv1.Listener{testListener("alt", 8080, "TCP")},
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "tcp", DestinationPort: &dp},
			external:  "8443",
			want:      "8080",
		},
		{
			name:      "explicit destinationPort requires listener",
			listeners: nil,
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "tcp", DestinationPort: &dp},
			external:  "8443",
			wantErr:   true,
		},
		{
			name:      "explicit destinationPort requires matching protocol",
			listeners: []gatewayv1.Listener{testListener("udp-alt", 8080, "UDP")},
			spec:      v1alpha1.PortForwardRuleSpec{Protocol: "tcp", DestinationPort: &dp},
			external:  "8443",
			wantErr:   true,
		},
		{
			name:      "explicit destination range covered by listeners",
			listeners: []gatewayv1.Listener{testListener("a", 8080, "TCP"), testListener("b", 8081, "TCP")},
			spec: v1alpha1.PortForwardRuleSpec{
				Protocol:        "tcp",
				DestinationPort: intOrStringPtr(intstr.FromString("8080-8081")),
			},
			external: "8443-8444",
			want:     "8080-8081",
		},
		{
			name:      "explicit destination range missing one listener",
			listeners: []gatewayv1.Listener{testListener("a", 8080, "TCP")},
			spec: v1alpha1.PortForwardRuleSpec{
				Protocol:        "tcp",
				DestinationPort: intOrStringPtr(intstr.FromString("8080-8081")),
			},
			external: "8443-8444",
			wantErr:  true,
		},
		{
			name:      "explicit destination list covered by listeners",
			listeners: []gatewayv1.Listener{testListener("a", 8080, "TCP"), testListener("b", 8443, "TCP")},
			spec: v1alpha1.PortForwardRuleSpec{
				Protocol:        "tcp",
				DestinationPort: intOrStringPtr(intstr.FromString("8080,8443")),
			},
			external: "9000,9443",
			want:     "8080,8443",
		},
		{
			name:      "explicit destination list missing one listener",
			listeners: []gatewayv1.Listener{testListener("a", 8080, "TCP")},
			spec: v1alpha1.PortForwardRuleSpec{
				Protocol:        "tcp",
				DestinationPort: intOrStringPtr(intstr.FromString("8080,8443")),
			},
			external: "9000,9443",
			wantErr:  true,
		},
		{
			name: "explicit destination both requires both listeners",
			listeners: []gatewayv1.Listener{
				testListener("dns-tcp", 53, "TCP"),
				testListener("dns-udp", 53, "UDP"),
			},
			spec: v1alpha1.PortForwardRuleSpec{
				Protocol:        "both",
				DestinationPort: intOrStringPtr(intstr.FromInt32(53)),
			},
			external: "8443",
			want:     "53",
		},
		{
			name:      "explicit destination both missing udp",
			listeners: []gatewayv1.Listener{testListener("dns-tcp", 53, "TCP")},
			spec: v1alpha1.PortForwardRuleSpec{
				Protocol:        "both",
				DestinationPort: intOrStringPtr(intstr.FromInt32(53)),
			},
			external: "8443",
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := testGateway(tc.listeners...)
			rule := &v1alpha1.PortForwardRule{Spec: tc.spec}
			got, err := resolveGatewayPFPorts(gw, rule, ports.MustParse(tc.external))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != tc.want {
				t.Fatalf("got %q, want %q", got.String(), tc.want)
			}
		})
	}
}
