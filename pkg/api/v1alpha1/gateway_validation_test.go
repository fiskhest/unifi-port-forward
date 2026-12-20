package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestPortForwardRuleGatewayRefValidation(t *testing.T) {
	ns := "infra"
	dp := intstr.FromInt32(8080)
	valid := func() *PortForwardRule {
		return &PortForwardRule{Spec: PortForwardRuleSpec{
			ExternalPort:   intstr.FromInt32(8443),
			Protocol:       "tcp",
			Priority:       100,
			ConflictPolicy: "warn",
			GatewayRef:     &GatewayReference{Name: "eg-shared", Namespace: &ns, Address: "192.168.1.70"},
		}}
	}
	if errs := valid().ValidateCreate(); len(errs) != 0 {
		t.Fatalf("valid gatewayRef rejected: %v", errs)
	}
	withDestPort := valid()
	withDestPort.Spec.DestinationPort = &dp
	if errs := withDestPort.ValidateCreate(); len(errs) != 0 {
		t.Fatalf("gatewayRef with destinationPort rejected: %v", errs)
	}

	cases := []struct {
		name string
		edit func(*PortForwardRule)
	}{
		{"invalid gateway name", func(r *PortForwardRule) { r.Spec.GatewayRef.Name = "Bad_Name" }},
		{"invalid gateway namespace", func(r *PortForwardRule) { bad := "Bad_NS"; r.Spec.GatewayRef.Namespace = &bad }},
		{"invalid gateway address", func(r *PortForwardRule) { r.Spec.GatewayRef.Address = "not-an-ip" }},
		{"ipv6 gateway address", func(r *PortForwardRule) { r.Spec.GatewayRef.Address = "2001:db8::1" }},
		{"gateway and service", func(r *PortForwardRule) {
			r.Spec.ServiceRef = &ServiceReference{Name: "web", Port: "http"}
		}},
		{"gateway and destination IP", func(r *PortForwardRule) {
			r.Spec.DestinationIP = stringPtr("192.168.1.50")
			r.Spec.DestinationPort = &dp
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := valid()
			tc.edit(r)
			if errs := r.ValidateCreate(); len(errs) == 0 {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestNATPolicyRuleGatewayRefValidation(t *testing.T) {
	ns := "infra"
	dp := int32(8080)
	base := func() *NATPolicyRule {
		r := validNATRule()
		r.Spec.DestinationIP = nil
		r.Spec.DestinationPort = nil
		r.Spec.Protocol = ""
		r.Spec.GatewayRef = &GatewayReference{Name: "eg-shared", Namespace: &ns, Address: "192.168.1.70"}
		return r
	}
	if errs := ValidateNATPolicyRule(base()); len(errs) != 0 {
		t.Fatalf("valid gatewayRef rejected: %v", errs)
	}
	withPort := base()
	withPort.Spec.DestinationPort = &dp
	if errs := ValidateNATPolicyRule(withPort); len(errs) != 0 {
		t.Fatalf("gatewayRef with destinationPort rejected: %v", errs)
	}
	withProto := base()
	withProto.Spec.Protocol = "tcp"
	if errs := ValidateNATPolicyRule(withProto); len(errs) != 0 {
		t.Fatalf("gatewayRef with protocol rejected: %v", errs)
	}

	cases := []struct {
		name string
		edit func(*NATPolicyRule)
	}{
		{"invalid gateway name", func(r *NATPolicyRule) { r.Spec.GatewayRef.Name = "Bad_Name" }},
		{"invalid gateway namespace", func(r *NATPolicyRule) { bad := "Bad_NS"; r.Spec.GatewayRef.Namespace = &bad }},
		{"invalid gateway address", func(r *NATPolicyRule) { r.Spec.GatewayRef.Address = "not-an-ip" }},
		{"ipv6 gateway address", func(r *NATPolicyRule) { r.Spec.GatewayRef.Address = "2001:db8::1" }},
		{"gateway and service", func(r *NATPolicyRule) {
			r.Spec.ServiceRef = &ServiceReference{Name: "web", Port: "http"}
		}},
		{"gateway and destination IP", func(r *NATPolicyRule) {
			ip := "192.168.1.50"
			r.Spec.DestinationIP = &ip
			r.Spec.DestinationPort = &dp
		}},
		{"destination port range", func(r *NATPolicyRule) {
			bad := int32(70000)
			r.Spec.DestinationPort = &bad
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := base()
			tc.edit(r)
			if errs := ValidateNATPolicyRule(r); len(errs) == 0 {
				t.Fatal("expected validation error")
			}
		})
	}
}
