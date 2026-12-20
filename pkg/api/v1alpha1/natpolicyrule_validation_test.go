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

	serviceRefRule := func(port, protocol string) *NATPolicyRule {
		r := validNATRule()
		r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
		r.Spec.Protocol = protocol
		r.Spec.ServiceRef = &ServiceReference{Name: "web-front", Port: port}
		return r
	}
	validServiceRefCases := []struct {
		name string
		rule *NATPolicyRule
	}{
		{"named service port", serviceRefRule("web", "")},
		{"numeric service port", serviceRefRule("8080", "tcp")},
		{"both numeric service port", serviceRefRule("53", "both")},
		{"cross namespace service", func() *NATPolicyRule {
			r := serviceRefRule("web", "")
			ns := "other"
			r.Spec.ServiceRef.Namespace = &ns
			return r
		}()},
		{"zero rule index", func() *NATPolicyRule {
			r := validNATRule()
			index := int32(0)
			r.Spec.RuleIndex = &index
			return r
		}()},
	}
	for _, tc := range validServiceRefCases {
		t.Run("valid "+tc.name, func(t *testing.T) {
			if errs := ValidateNATPolicyRule(tc.rule); len(errs) != 0 {
				t.Fatalf("valid rule rejected: %v", errs)
			}
		})
	}

	gatewayRule := func() *NATPolicyRule {
		r := validNATRule()
		r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
		r.Spec.Protocol = ""
		ns, address := "infra", "192.168.1.70"
		r.Spec.GatewayRef = &GatewayReference{Name: "eg-shared", Namespace: &ns, Address: address}
		return r
	}
	validGatewayCases := []struct {
		name string
		rule *NATPolicyRule
	}{
		{"gateway ref", gatewayRule()},
		{"gateway ref with destination port", func() *NATPolicyRule {
			r := gatewayRule()
			port := int32(8080)
			r.Spec.DestinationPort = &port
			return r
		}()},
		{"gateway ref with protocol", func() *NATPolicyRule {
			r := gatewayRule()
			r.Spec.Protocol = "tcp"
			return r
		}()},
	}
	for _, tc := range validGatewayCases {
		t.Run("valid "+tc.name, func(t *testing.T) {
			if errs := ValidateNATPolicyRule(tc.rule); len(errs) != 0 {
				t.Fatalf("valid rule rejected: %v", errs)
			}
		})
	}

	cases := []struct {
		name string
		edit func(*NATPolicyRule)
	}{
		{"missing wan interface", func(r *NATPolicyRule) { r.Spec.WANInterface = "" }},
		{"wan port range", func(r *NATPolicyRule) { r.Spec.WANPort = 70000 }},
		{"wan port zero", func(r *NATPolicyRule) { r.Spec.WANPort = 0 }},
		{"mixed sources", func(r *NATPolicyRule) {
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Port: "web"}
		}},
		{"missing source", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
		}},
		{"destination without ip", func(r *NATPolicyRule) { r.Spec.DestinationIP = nil }},
		{"destination port zero", func(r *NATPolicyRule) { port := int32(0); r.Spec.DestinationPort = &port }},
		{"destination port range", func(r *NATPolicyRule) { port := int32(65536); r.Spec.DestinationPort = &port }},
		{"explicit protocol missing", func(r *NATPolicyRule) { r.Spec.Protocol = "" }},
		{"unsupported protocol", func(r *NATPolicyRule) { r.Spec.Protocol = "sctp" }},
		{"ipv6", func(r *NATPolicyRule) { ip := "2001:db8::1"; r.Spec.DestinationIP = &ip }},
		{"reserved description", func(r *NATPolicyRule) { r.Spec.Description = "[upf:other/rule]" }},
		{"long description", func(r *NATPolicyRule) { r.Spec.Description = strings.Repeat("x", 129) }},
		{"named port with both", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
			r.Spec.Protocol = "both"
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Port: "dns"}
		}},
		{"empty service name", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
			r.Spec.ServiceRef = &ServiceReference{Name: "", Port: "web"}
		}},
		{"invalid service namespace", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
			ns := "INVALID_NS"
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Namespace: &ns, Port: "web"}
		}},
		{"empty service port", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Port: ""}
		}},
		{"both out of range service port", func(r *NATPolicyRule) {
			r.Spec.DestinationIP, r.Spec.DestinationPort = nil, nil
			r.Spec.Protocol = "both"
			r.Spec.ServiceRef = &ServiceReference{Name: "svc", Port: "65536"}
		}},
		{"negative index", func(r *NATPolicyRule) { v := int32(-1); r.Spec.RuleIndex = &v }},
		{"gateway and service", func(r *NATPolicyRule) {
			*r = *gatewayRule()
			r.Spec.ServiceRef = &ServiceReference{Name: "web", Port: "http"}
		}},
		{"gateway and destination IP", func(r *NATPolicyRule) {
			*r = *gatewayRule()
			ip := "192.168.1.50"
			r.Spec.DestinationIP = &ip
		}},
	}
	wantErrorCounts := map[string]int{
		"gateway and service":        1,
		"gateway and destination IP": 1,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validNATRule()
			tc.edit(r)
			errs := ValidateNATPolicyRule(r)
			if len(errs) == 0 {
				t.Fatal("expected validation error")
			}
			if want := wantErrorCounts[tc.name]; want > 0 && len(errs) != want {
				t.Fatalf("got %d validation errors, want %d: %v", len(errs), want, errs)
			}
		})
	}
}

func TestNATPolicyRuleDeepCopy(t *testing.T) {
	rule := validNATRule()
	rule.Spec.RuleIndex = int32ptr(7)
	rule.Status.BoundWANInterfaceName = "WAN"
	rule.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	copied := rule.DeepCopy()
	*copied.Spec.DestinationIP = "192.168.2.99"
	*copied.Spec.DestinationPort = 9999
	*copied.Spec.RuleIndex = 8
	copied.Status.Conditions[0].Type = "Changed"

	if *rule.Spec.DestinationIP != "192.168.2.10" || *rule.Spec.DestinationPort != 8080 || *rule.Spec.RuleIndex != 7 {
		t.Fatalf("spec pointer fields shared with copy: %+v", rule.Spec)
	}
	if rule.Status.Conditions[0].Type != "Ready" || rule.Status.BoundWANInterfaceName != "WAN" {
		t.Fatalf("status fields shared with copy: %+v", rule.Status)
	}
}

func int32ptr(v int32) *int32 { return &v }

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
