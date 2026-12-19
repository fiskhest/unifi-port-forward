package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"unifi-port-forward/pkg/destination"
)

func TestGatewayReconcilerResolveGatewayAddressUsesSharedResolver(t *testing.T) {
	address := func(value string, typ gatewayv1.AddressType) gatewayv1.GatewayStatusAddress {
		return gatewayv1.GatewayStatusAddress{Type: &typ, Value: value}
	}
	gateway := func(addresses ...gatewayv1.GatewayStatusAddress) *gatewayv1.Gateway {
		return &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
			Status:     gatewayv1.GatewayStatus{Addresses: addresses},
		}
	}
	reconciler := &GatewayReconciler{}

	t.Run("first IPv4 in status order", func(t *testing.T) {
		gw := gateway(
			address("2001:db8::1", gatewayv1.IPAddressType),
			address("192.168.1.50", gatewayv1.IPAddressType),
			address("192.168.1.51", gatewayv1.IPAddressType),
		)
		got, err := reconciler.resolveGatewayAddress(context.Background(), gw)
		if err != nil {
			t.Fatal(err)
		}
		if got != "192.168.1.50" {
			t.Fatalf("got %q, want 192.168.1.50", got)
		}
	})

	t.Run("dst-ip annotation wins", func(t *testing.T) {
		gw := gateway(address("192.168.1.50", gatewayv1.IPAddressType))
		gw.Annotations = map[string]string{destination.IPAnnotation: "10.0.0.9"}
		got, err := reconciler.resolveGatewayAddress(context.Background(), gw)
		if err != nil {
			t.Fatal(err)
		}
		if got != "10.0.0.9" {
			t.Fatalf("got %q, want 10.0.0.9", got)
		}
	})

	for _, tc := range []struct {
		name string
		gw   *gatewayv1.Gateway
	}{
		{"hostname only", gateway(address("gw.example.com", gatewayv1.HostnameAddressType))},
		{"ipv6 only", gateway(address("2001:db8::1", gatewayv1.IPAddressType))},
		{"no addresses", gateway()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := reconciler.resolveGatewayAddress(context.Background(), tc.gw); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestParseGatewayMappingAnnotation(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []string // "PROTOCOL:portspec" per mapping, in order
		wantErr bool
	}{
		{
			name:  "single mapping",
			input: "TCP:80",
			want:  []string{"TCP:80"},
		},
		{
			name:  "several mappings",
			input: "TCP:80,UDP:53",
			want:  []string{"TCP:80", "UDP:53"},
		},
		{
			name:  "range",
			input: "UDP:50000-50100",
			want:  []string{"UDP:50000-50100"},
		},
		{
			name:  "repeated protocol yields one mapping per entry",
			input: "TCP:80,TCP:443",
			want:  []string{"TCP:80", "TCP:443"},
		},
		{
			name:  "lowercase protocol is normalized",
			input: "tcp:8000-8100",
			want:  []string{"TCP:8000-8100"},
		},
		{
			name:  "whitespace tolerated",
			input: " TCP : 80 , UDP : 53 ",
			want:  []string{"TCP:80", "UDP:53"},
		},

		{name: "empty", input: "", wantErr: true},
		{name: "missing port", input: "TCP", wantErr: true},
		{name: "port out of range", input: "TCP:70000", wantErr: true},
		{name: "inverted range", input: "TCP:8100-8000", wantErr: true},
		{name: "not a port", input: "TCP:http", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mappings, err := parseGatewayMappingAnnotation(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseGatewayMappingAnnotation(%q) = %+v, want error", tt.input, mappings)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGatewayMappingAnnotation(%q) returned error: %v", tt.input, err)
			}

			if len(mappings) != len(tt.want) {
				t.Fatalf("got %d mappings, want %d: %+v", len(mappings), len(tt.want), mappings)
			}
			for i, mapping := range mappings {
				got := mapping.Protocol + ":" + mapping.Ports.String()
				if got != tt.want[i] {
					t.Errorf("mapping %d = %q, want %q", i, got, tt.want[i])
				}
			}
		})
	}
}
