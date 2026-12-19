// Package natpolicy contains pure helpers for NAT policy identity, protocol
// matching and overlap analysis.
package natpolicy

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	ProtocolTCP  = "tcp"
	ProtocolUDP  = "udp"
	ProtocolBoth = "both"

	// MarkerPrefix starts the ownership marker appended to descriptions.
	MarkerPrefix = "[upf:"

	// MaxDescriptionLength is the conservative limit for a generated
	// description. It is kept below common controller field limits so the
	// ownership marker is never truncated.
	MaxDescriptionLength = 200
)

var (
	markerRE  = regexp.MustCompile(`\[upf:([a-z0-9]([-a-z0-9]*[a-z0-9])?)/([a-z0-9]([-a-z0-9.]*[a-z0-9])?)\]$`)
	anyMarker = regexp.MustCompile(`\[upf:`)
)

// UniFiProtocol maps the CRD's protocol vocabulary to the UniFi NAT value.
func UniFiProtocol(protocol string) (string, error) {
	switch strings.ToLower(protocol) {
	case ProtocolTCP:
		return "tcp", nil
	case ProtocolUDP:
		return "udp", nil
	case ProtocolBoth:
		return "tcp_udp", nil
	default:
		return "", fmt.Errorf("unsupported protocol %q", protocol)
	}
}

// Marker returns the stable ownership marker for a namespaced name.
func Marker(namespace, name string) string {
	return fmt.Sprintf("%s%s/%s]", MarkerPrefix, namespace, name)
}

// GenerateDescription appends the ownership marker to the human description.
func GenerateDescription(human, namespace, name string) (string, error) {
	human = strings.TrimSpace(human)
	if anyMarker.MatchString(human) {
		return "", fmt.Errorf("description must not contain the reserved marker prefix %q", MarkerPrefix)
	}

	description := Marker(namespace, name)
	if human != "" {
		description = human + " " + description
	}
	if len(description) > MaxDescriptionLength {
		return "", fmt.Errorf("generated description is %d bytes; limit is %d", len(description), MaxDescriptionLength)
	}
	return description, nil
}

// ParseMarker extracts the owner identity from a generated description.
func ParseMarker(description string) (namespace, name string, ok bool) {
	matches := markerRE.FindStringSubmatch(description)
	if matches == nil {
		return "", "", false
	}
	return matches[1], matches[3], true
}

// ProtocolSets returns the transport protocols matched by a router value.
// Unknown or unconstrained values conservatively match both TCP and UDP.
func ProtocolSets(protocol string) (tcp, udp bool) {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "icmp", "icmpv6", "gre", "esp", "ah", "sctp":
		return false, false
	case "tcp":
		return true, false
	case "udp":
		return false, true
	case "tcp_udp", "tcpudp", "both", "tcp+udp":
		return true, true
	case "all", "", "any":
		return true, true
	default:
		// Unknown protocols are treated as overlapping to stay safe.
		return true, true
	}
}

// ProtocolsOverlap reports whether two router protocol expressions share at
// least one transport protocol.
func ProtocolsOverlap(a, b string) bool {
	atcp, audp := ProtocolSets(a)
	btcp, budp := ProtocolSets(b)
	return (atcp && btcp) || (audp && budp)
}
