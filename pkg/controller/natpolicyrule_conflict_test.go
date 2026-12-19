package controller

import (
	"testing"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/routers"

	"github.com/filipowm/go-unifi/unifi"
)

func TestDetectNATConflicts(t *testing.T) {
	rule := &v1alpha1.NATPolicyRule{Spec: v1alpha1.NATPolicyRuleSpec{WANPort: 443}}
	desired := &routers.NATPolicy{
		Protocol: "tcp_udp", InInterface: "wan-id",
		DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"},
	}

	tests := []struct {
		name            string
		desiredProtocol string
		nat             *routers.NATPolicy
		pf              *unifi.PortForward
		want            bool
	}{
		{
			name: "same interface overlapping protocol and range",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "440-450"}},
			want: true,
		},
		{
			name: "different WAN interface",
			nat: &routers.NATPolicy{ID: "n", InInterface: "other-wan", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: false,
		},
		{
			name:            "disjoint protocol",
			desiredProtocol: "tcp",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "udp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: false,
		},
		{
			name: "unconstrained destination filter is conservative overlap",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "all",
				DestinationFilter: routers.NATFilter{FilterType: "NONE"}},
			want: true,
		},
		{
			name: "existing tcp overlaps desired tcp_udp",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: true,
		},
		{
			name: "existing udp overlaps desired tcp_udp",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "udp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: true,
		},
		{
			name: "disjoint NAT filter range",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "100-110"}},
			want: false,
		},
		{
			name: "empty NAT interface is conservative overlap",
			nat: &routers.NATPolicy{ID: "n", InInterface: "", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: true,
		},
		{
			name: "non-DNAT NAT policy is ignored",
			nat: &routers.NATPolicy{ID: "n", Type: "SNAT", InInterface: "wan-id", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: false,
		},
		{
			name: "unknown protocol is conservative overlap",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "custom",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "443"}},
			want: true,
		},
		{
			name: "unparseable NAT filter is conservative overlap",
			nat: &routers.NATPolicy{ID: "n", InInterface: "wan-id", Protocol: "tcp",
				DestinationFilter: routers.NATFilter{FilterType: "ADDRESS_AND_PORT", Port: "not-a-port"}},
			want: true,
		},
		{
			name: "port forward range and protocol overlap",
			pf:   &unifi.PortForward{ID: "pf", DstPort: "440-450", Proto: "tcp"},
			want: true,
		},
		{
			name: "port forward disjoint range",
			pf:   &unifi.PortForward{ID: "pf", DstPort: "100-110", Proto: "tcp"},
			want: false,
		},
		{
			name:            "port forward disjoint protocol",
			desiredProtocol: "tcp",
			pf:              &unifi.PortForward{ID: "pf", DstPort: "443", Proto: "udp"},
			want:            false,
		},
		{
			name: "port forward unparseable destination port is conservative overlap",
			pf:   &unifi.PortForward{ID: "pf", DstPort: "not-a-port", Proto: "tcp"},
			want: true,
		},
		{
			name: "port forward empty destination port is conservative overlap",
			pf:   &unifi.PortForward{ID: "pf", DstPort: "", Proto: "tcp"},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var policies []*routers.NATPolicy
			if tc.nat != nil {
				policies = append(policies, tc.nat)
			}
			var pfs []*unifi.PortForward
			if tc.pf != nil {
				pfs = append(pfs, tc.pf)
			}
			testDesired := *desired
			if tc.desiredProtocol != "" {
				testDesired.Protocol = tc.desiredProtocol
			}
			got := detectNATConflicts(policies, pfs, rule, nil, &testDesired)
			if (len(got) > 0) != tc.want {
				t.Fatalf("conflicts=%+v want conflict=%v", got, tc.want)
			}
		})
	}
}
