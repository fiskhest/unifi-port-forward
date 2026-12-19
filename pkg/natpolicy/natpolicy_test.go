package natpolicy

import (
	"strings"
	"testing"
)

func TestMarkerRoundTrip(t *testing.T) {
	desc, err := GenerateDescription("Demo web", "demo", "web")
	if err != nil {
		t.Fatal(err)
	}
	if desc != "Demo web [upf:demo/web]" {
		t.Fatalf("unexpected description %q", desc)
	}
	ns, name, ok := ParseMarker(desc)
	if !ok || ns != "demo" || name != "web" {
		t.Fatalf("marker parse failed: %q %q %v", ns, name, ok)
	}
}

func TestGenerateDescriptionRejectsReservedTextAndOverflow(t *testing.T) {
	if _, err := GenerateDescription("fake [upf:other/rule]", "a", "b"); err == nil {
		t.Fatal("expected reserved marker rejection")
	}
	if _, err := GenerateDescription(strings.Repeat("x", MaxDescriptionLength), "a", "b"); err == nil {
		t.Fatal("expected length rejection")
	}
}

func TestProtocolOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"tcp", "tcp", true},
		{"tcp", "udp", false},
		{"tcp", "tcp_udp", true},
		{"tcp_udp", "udp", true},
		{"all", "udp", true},
		{"sctp", "tcp", false},
		{"unknown", "udp", true},
	}
	for _, tc := range cases {
		if got := ProtocolsOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("ProtocolsOverlap(%q,%q)=%v want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestUniFiProtocol(t *testing.T) {
	for in, want := range map[string]string{"tcp": "tcp", "udp": "udp", "both": "tcp_udp"} {
		got, err := UniFiProtocol(in)
		if err != nil || got != want {
			t.Errorf("UniFiProtocol(%q)=%q,%v want %q", in, got, err, want)
		}
	}
	if _, err := UniFiProtocol("all"); err == nil {
		t.Fatal("all must not be exposed as a CRD protocol")
	}
}
