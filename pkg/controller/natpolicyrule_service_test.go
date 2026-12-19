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
