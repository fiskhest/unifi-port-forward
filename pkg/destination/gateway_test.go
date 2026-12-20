package destination

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func gatewayWithAddresses(addresses ...gatewayv1.GatewayStatusAddress) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Status:     gatewayv1.GatewayStatus{Addresses: addresses},
	}
}

func addr(value string, typ gatewayv1.AddressType) gatewayv1.GatewayStatusAddress {
	return gatewayv1.GatewayStatusAddress{Type: &typ, Value: value}
}

func TestForGatewayUsesFirstIPv4InStatusOrder(t *testing.T) {
	gw := gatewayWithAddresses(
		addr("2001:db8::1", gatewayv1.IPAddressType),
		addr("192.168.1.50", gatewayv1.IPAddressType),
		addr("192.168.1.40", gatewayv1.IPAddressType),
		addr("gw.example.com", gatewayv1.HostnameAddressType),
	)
	dest, err := (&Resolver{}).ForGateway(gw)
	if err != nil {
		t.Fatal(err)
	}
	if dest.IP != "192.168.1.50" || dest.Source != SourceGateway {
		t.Fatalf("got %q from %q, want 192.168.1.50 from gateway", dest.IP, dest.Source)
	}
	if !strings.Contains(dest.Warning, "multiple IPv4") {
		t.Fatalf("expected multiple-address warning, got %q", dest.Warning)
	}
}

func TestForGatewayAnnotationWins(t *testing.T) {
	gw := gatewayWithAddresses(addr("192.168.1.50", gatewayv1.IPAddressType))
	gw.Annotations = map[string]string{IPAnnotation: "10.0.0.9"}
	dest, err := (&Resolver{}).ForGateway(gw)
	if err != nil {
		t.Fatal(err)
	}
	if dest.IP != "10.0.0.9" || dest.Source != SourceAnnotation {
		t.Fatalf("got %q from %q, want annotation", dest.IP, dest.Source)
	}
}

func TestForGatewayRejectsInvalidAnnotation(t *testing.T) {
	gw := gatewayWithAddresses(addr("192.168.1.50", gatewayv1.IPAddressType))
	gw.Annotations = map[string]string{IPAnnotation: "2001:db8::1"}
	if _, err := (&Resolver{}).ForGateway(gw); err == nil {
		t.Fatal("expected invalid IPv4 annotation error")
	}
}

func TestForGatewayWithAddressPin(t *testing.T) {
	gw := gatewayWithAddresses(addr("192.168.1.50", gatewayv1.IPAddressType))
	gw.Annotations = map[string]string{IPAnnotation: "10.0.0.9"}

	dest, err := (&Resolver{}).ForGatewayWithAddress(gw, "192.168.1.70")
	if err != nil {
		t.Fatal(err)
	}
	if dest.IP != "192.168.1.70" || dest.Source != SourceGatewayPin {
		t.Fatalf("got %q from %q, want pinned address", dest.IP, dest.Source)
	}
	if dest.Warning != "" {
		t.Fatalf("pinned address should not warn: %q", dest.Warning)
	}

	for _, bad := range []string{"not-an-ip", "2001:db8::1"} {
		if _, err := (&Resolver{}).ForGatewayWithAddress(gw, bad); err == nil {
			t.Fatalf("expected error for pinned address %q", bad)
		}
	}
}

func TestForGatewayAddressErrors(t *testing.T) {
	cases := []struct {
		name string
		gw   *gatewayv1.Gateway
	}{
		{"no addresses", gatewayWithAddresses()},
		{"ipv6 only", gatewayWithAddresses(addr("2001:db8::1", gatewayv1.IPAddressType))},
		{"hostname only", gatewayWithAddresses(addr("gw.example.com", gatewayv1.HostnameAddressType))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (&Resolver{}).ForGateway(tc.gw); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
