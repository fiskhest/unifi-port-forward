package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func validNATRule() *NATPolicyRule {
	ip := "192.168.2.10"
	port := int32(8080)
	return &NATPolicyRule{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "demo"},
		Spec: NATPolicyRuleSpec{
			WANInterface:    "WAN",
			WANPort:         8080,
			Protocol:        "tcp",
			DestinationIP:   &ip,
			DestinationPort: &port,
		},
	}
}

func TestValidateNATPolicyRule(t *testing.T) {
	if errs := ValidateNATPolicyRule(validNATRule()); len(errs) != 0 {
		t.Fatalf("valid rule rejected: %v", errs)
	}

	cases := []struct {
		name string
		edit func(*NATPolicyRule)
	}{
		{"missing wan interface", func(r *NATPolicyRule) { r.Spec.WANInterface = "" }},
		{"port range", func(r *NATPolicyRule) { r.Spec.WANPort = 70000 }},
		{"mixed sources", func(r *NATPolicyRule) {
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Port: "web"}
		}},
		{"missing source", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
		}},
		{"destination without ip", func(r *NATPolicyRule) { r.Spec.DestinationIP = nil }},
		{"explicit protocol missing", func(r *NATPolicyRule) { r.Spec.Protocol = "" }},
		{"ipv6", func(r *NATPolicyRule) { ip := "2001:db8::1"; r.Spec.DestinationIP = &ip }},
		{"reserved description", func(r *NATPolicyRule) { r.Spec.Description = "[upf:other/rule]" }},
		{"long description", func(r *NATPolicyRule) { r.Spec.Description = strings.Repeat("x", 129) }},
		{"named port with both", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
			r.Spec.Protocol = "both"
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Port: "dns"}
		}},
		{"negative index", func(r *NATPolicyRule) { v := int32(-1); r.Spec.RuleIndex = &v }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validNATRule()
			tc.edit(r)
			if errs := ValidateNATPolicyRule(r); len(errs) == 0 {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestNATPolicyRuleEnabledFalseSerializes(t *testing.T) {
	rule := validNATRule()
	rule.Spec.Enabled = false
	encoded, err := json.Marshal(rule)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"enabled":false`) {
		t.Fatalf("enabled=false omitted from JSON; CRD default would flip it back to true: %s", encoded)
	}
}
