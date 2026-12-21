package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestResolveServiceTargetBothProtocols(t *testing.T) {
	lb := &corev1.Service{
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{
				{Name: "dns-tcp", Port: 53, Protocol: corev1.ProtocolTCP},
				{Name: "dns-udp", Port: 53, Protocol: corev1.ProtocolUDP},
			},
		},
	}
	port, proto, err := resolveServiceTarget(lb, "53", "")
	if err != nil {
		t.Fatal(err)
	}
	if port != 53 || proto != "both" {
		t.Fatalf("got %d/%s, want 53/both", port, proto)
	}

	nodePort := &corev1.Service{
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{
				{Name: "dns-tcp", Port: 53, NodePort: 30053, Protocol: corev1.ProtocolTCP},
				{Name: "dns-udp", Port: 53, NodePort: 30054, Protocol: corev1.ProtocolUDP},
			},
		},
	}
	if _, _, err := resolveServiceTarget(nodePort, "53", ""); err == nil {
		t.Fatal("expected ambiguity error when TCP and UDP targets differ")
	}
	if _, _, err := resolveServiceTarget(nodePort, "53", "both"); err == nil {
		t.Fatal("expected both rejection when targets differ")
	}
	port, proto, err = resolveServiceTarget(nodePort, "53", "tcp")
	if err != nil || port != 30053 || proto != "tcp" {
		t.Fatalf("explicit tcp: got %d/%s err=%v", port, proto, err)
	}
	port, proto, err = resolveServiceTarget(nodePort, "53", "udp")
	if err != nil || port != 30054 || proto != "udp" {
		t.Fatalf("explicit udp: got %d/%s err=%v", port, proto, err)
	}
}

func TestResolveServiceTargetNamedPortInfersProtocol(t *testing.T) {
	svc := &corev1.Service{
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
	}
	port, proto, err := resolveServiceTarget(svc, "web", "")
	if err != nil || port != 8080 || proto != "tcp" {
		t.Fatalf("got %d/%s err=%v", port, proto, err)
	}
	if _, _, err := resolveServiceTarget(svc, "web", "udp"); err == nil {
		t.Fatal("expected protocol mismatch")
	}
	if _, _, err := resolveServiceTarget(svc, "web", "both"); err == nil {
		t.Fatal("expected both rejection for named port")
	}
}

func TestResolveServiceTargetSelectionAndErrors(t *testing.T) {
	lb := &corev1.Service{
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{
				{Name: "dns-tcp", Port: 53, Protocol: corev1.ProtocolTCP},
				{Name: "dns-udp", Port: 53, Protocol: corev1.ProtocolUDP},
				{Name: "web", Port: 80, Protocol: corev1.ProtocolTCP},
				{Name: "weird", Port: 9999, Protocol: corev1.Protocol("SCTP")},
			},
		},
	}
	cases := []struct {
		name       string
		service    *corev1.Service
		selector   string
		protocol   string
		wantPort   int32
		wantProto  string
		wantErr    bool
		definitive bool
	}{
		{name: "numeric explicit udp", service: lb, selector: "53", protocol: "udp", wantPort: 53, wantProto: "udp"},
		{name: "numeric explicit tcp", service: lb, selector: "53", protocol: "tcp", wantPort: 53, wantProto: "tcp"},
		{name: "numeric explicit both", service: lb, selector: "53", protocol: "both", wantPort: 53, wantProto: "both"},
		{name: "named udp", service: lb, selector: "dns-udp", wantPort: 53, wantProto: "udp"},
		{name: "named protocol mismatch", service: lb, selector: "dns-tcp", protocol: "udp", wantErr: true, definitive: true},
		{name: "numeric missing port", service: lb, selector: "1234", wantErr: true, definitive: true},
		{name: "numeric missing requested protocol", service: lb, selector: "80", protocol: "udp", wantErr: true, definitive: true},
		{name: "numeric both missing udp", service: lb, selector: "80", protocol: "both", wantErr: true, definitive: true},
		{name: "unsupported service protocol", service: lb, selector: "9999", wantErr: true, definitive: true},
		{name: "nodeport unallocated", service: &corev1.Service{Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "web", Port: 80, NodePort: 0, Protocol: corev1.ProtocolTCP}},
		}}, selector: "web", wantErr: true, definitive: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port, proto, err := resolveServiceTarget(tc.service, tc.selector, tc.protocol)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %d/%s", port, proto)
				}
				if tc.definitive && !isDefinitiveResolutionError(err) {
					t.Fatalf("error should be definitive: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if port != tc.wantPort || proto != tc.wantProto {
				t.Fatalf("got %d/%s, want %d/%s", port, proto, tc.wantPort, tc.wantProto)
			}
		})
	}
}
