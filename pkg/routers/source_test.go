package routers

import (
	"testing"

	"github.com/filipowm/go-unifi/unifi"
)

func TestSourceLimit(t *testing.T) {
	tests := []struct {
		input       string
		wantValue   string
		wantEnabled bool
		wantType    string
	}{
		{input: "", wantValue: "any"},
		{input: "any", wantValue: "any"},
		{input: "ANY", wantValue: "any"},
		{input: " 192.168.1.25 ", wantValue: "192.168.1.25", wantEnabled: true, wantType: "ip"},
	}
	for _, tt := range tests {
		value, enabled, limitType := SourceLimit(tt.input)
		if value != tt.wantValue || enabled != tt.wantEnabled || limitType != tt.wantType {
			t.Errorf("SourceLimit(%q) = (%q, %v, %q), want (%q, %v, %q)",
				tt.input, value, enabled, limitType, tt.wantValue, tt.wantEnabled, tt.wantType)
		}
	}
}

func TestPortForwardSourceIP(t *testing.T) {
	tests := []struct {
		name string
		rule *unifi.PortForward
		want string
	}{
		{name: "nil", rule: nil, want: "any"},
		{name: "unrestricted", rule: &unifi.PortForward{Src: "any"}, want: "any"},
		{name: "legacy source without limiting", rule: &unifi.PortForward{Src: "192.168.1.10"}, want: "any"},
		{name: "limited", rule: &unifi.PortForward{Src: "192.168.1.10", SrcLimitingEnabled: true, SrcLimitingType: "ip"}, want: "192.168.1.10"},
		{name: "limited without type", rule: &unifi.PortForward{Src: "192.168.1.10", SrcLimitingEnabled: true}, want: "192.168.1.10"},
		{name: "firewall group limit", rule: &unifi.PortForward{Src: "192.168.1.10", SrcLimitingEnabled: true, SrcLimitingType: "firewall_group"}, want: ""},
		{name: "limited without source", rule: &unifi.PortForward{SrcLimitingEnabled: true}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PortForwardSourceIP(tt.rule); got != tt.want {
				t.Fatalf("PortForwardSourceIP() = %q, want %q", got, tt.want)
			}
		})
	}
}
