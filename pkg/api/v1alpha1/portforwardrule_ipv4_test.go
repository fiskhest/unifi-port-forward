package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestPortForwardRuleRejectsIPv6Addresses(t *testing.T) {
	rule := func() *PortForwardRule {
		return &PortForwardRule{
			Spec: PortForwardRuleSpec{
				ExternalPort:    intstr.FromInt32(8080),
				Protocol:        "tcp",
				Priority:        100,
				ConflictPolicy:  "warn",
				DestinationIP:   stringPtr("192.168.2.10"),
				DestinationPort: portPtr(80),
			},
		}
	}
	for name, mutate := range map[string]func(*PortForwardRule){
		"destination IP": func(r *PortForwardRule) { r.Spec.DestinationIP = stringPtr("2001:db8::1") },
		"source IP":      func(r *PortForwardRule) { r.Spec.SourceIPRestriction = stringPtr("2001:db8::1") },
	} {
		t.Run(name, func(t *testing.T) {
			r := rule()
			mutate(r)
			if errs := r.ValidateCreate(); len(errs) == 0 {
				t.Fatal("expected IPv6 validation error")
			}
		})
	}
}
