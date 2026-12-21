package routers

import (
	"context"
	"strings"

	"unifi-port-forward/pkg/ports"

	"github.com/filipowm/go-unifi/unifi"
)

type Router interface {
	AddPort(ctx context.Context, config PortConfig) error
	CheckPort(ctx context.Context, port ports.Spec, protocol string) (*unifi.PortForward, bool, error)
	RemovePort(ctx context.Context, config PortConfig) error
	UpdatePort(ctx context.Context, port ports.Spec, config PortConfig) error
	DeletePortForwardByID(ctx context.Context, ruleID string) error
	ListAllPortForwards(ctx context.Context) ([]*unifi.PortForward, error)
}

type PortConfig struct {
	Name      string
	Enabled   bool
	Interface string
	DstPort   ports.Spec // External port(s) (what users connect to)
	FwdPort   ports.Spec // Internal port(s) (what the service listens on)
	SrcIP     string
	DstIP     string
	Protocol  string
}

// NormalizeSourceIP maps an unset source restriction to UniFi's "any" value.
func NormalizeSourceIP(source string) string {
	source = strings.TrimSpace(source)
	if source == "" || strings.EqualFold(source, "any") {
		return "any"
	}
	return source
}

// SourceLimit turns a PortConfig source IP into the fields UniFi expects on a
// port-forward rule.
func SourceLimit(source string) (value string, enabled bool, limitType string) {
	value = NormalizeSourceIP(source)
	if value == "any" {
		return value, false, ""
	}
	return value, true, "ip"
}

// PortForwardSourceIP returns the effective source restriction of a router
// rule, using "any" for unrestricted rules.
func PortForwardSourceIP(rule *unifi.PortForward) string {
	if rule == nil || !rule.SrcLimitingEnabled {
		return "any"
	}
	if rule.SrcLimitingType != "" && !strings.EqualFold(rule.SrcLimitingType, "ip") {
		return ""
	}
	if rule.Src == "" {
		return ""
	}
	return NormalizeSourceIP(rule.Src)
}
