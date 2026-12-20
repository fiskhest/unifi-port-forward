package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateGatewayReference(t *testing.T) {
	ns := "infra"
	valid := &GatewayReference{Name: "eg-shared", Namespace: &ns, Address: "192.168.1.70"}
	if errs := validateGatewayReference(valid, field.NewPath("spec", "gatewayRef")); len(errs) != 0 {
		t.Fatalf("valid gatewayRef rejected: %v", errs)
	}

	cases := []struct {
		name string
		edit func(*GatewayReference)
	}{
		{"invalid gateway name", func(r *GatewayReference) { r.Name = "Bad_Name" }},
		{"invalid gateway namespace", func(r *GatewayReference) { bad := "Bad_NS"; r.Namespace = &bad }},
		{"invalid gateway address", func(r *GatewayReference) { r.Address = "not-an-ip" }},
		{"ipv6 gateway address", func(r *GatewayReference) { r.Address = "2001:db8::1" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := *valid
			tc.edit(&ref)
			if errs := validateGatewayReference(&ref, field.NewPath("spec", "gatewayRef")); len(errs) == 0 {
				t.Fatal("expected validation error")
			}
		})
	}
}
