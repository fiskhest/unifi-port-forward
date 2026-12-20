package controller

import (
	"fmt"
	"strings"

	"unifi-port-forward/pkg/natpolicy"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
)

const (
	ruleKindManual       = "manual"
	ruleKindGateway      = "gateway"
	ruleKindPortForward  = "portforwardrule"
	ruleKindServiceOrPFR = "service-or-portforwardrule"
)

// controllerRuleKind classifies an unqualified router rule name by the
// controller kind that may own it. Legacy Service and PortForwardRule names are
// ambiguous, so they share a conservative kind that is protected from takeover.
func controllerRuleKind(ruleName string) string {
	switch {
	case strings.HasPrefix(ruleName, "gateway/"):
		return ruleKindGateway
	case strings.HasPrefix(ruleName, "portforwardrule/"):
		return ruleKindPortForward
	}
	if looksLikeLegacyGatewayRuleName(ruleName) {
		return ruleKindGateway
	}
	if looksLikeServiceRuleName(ruleName) || looksLikeLegacyPortForwardRuleName(ruleName) {
		return ruleKindServiceOrPFR
	}
	return ruleKindManual
}

func looksLikeLegacyGatewayRuleName(ruleName string) bool {
	if strings.Contains(ruleName, ":") {
		return false
	}
	name, rest, ok := strings.Cut(ruleName, "/")
	return ok && name != "" && !strings.Contains(rest, "/") && validGatewayRuleRest(rest)
}

func looksLikeLegacyPortForwardRuleName(ruleName string) bool {
	colon := strings.Index(ruleName, ":")
	if colon <= 0 {
		return false
	}
	if !validServiceKey(ruleName[:colon]) {
		return false
	}
	return validRouterRuleSuffix(ruleName[colon+1:])
}

// looksLikeServiceRuleName recognizes Service-format names broadly. Numeric
// port names overlap with legacy PortForwardRule names, so live Service
// ownership (ruleBelongsToService) should be used when the Service is known.
func looksLikeServiceRuleName(ruleName string) bool {
	colon := strings.Index(ruleName, ":")
	if colon <= 0 || !validServiceKey(ruleName[:colon]) {
		return false
	}
	rest := ruleName[colon+1:]
	return rest != "" && !strings.Contains(rest, "/")
}

func validServiceKey(key string) bool {
	namespace, name, ok := strings.Cut(key, "/")
	return ok && namespace != "" && name != "" && !strings.Contains(name, "/")
}

// ruleBelongsToService reports whether ruleName follows the naming scheme of a
// rule created for service. When service is available its actual port names are
// used to disambiguate legacy PortForwardRule names ("namespace/name:8080")
// from Service rules with numeric port names.
func ruleBelongsToService(ruleName string, service *corev1.Service) bool {
	if service == nil {
		return false
	}
	return ruleBelongsToServiceIdentity(ruleName, service.Namespace+"/"+service.Name, servicePortNames(service))
}

func ruleBelongsToServiceIdentity(ruleName, serviceKey string, portNames map[string]bool) bool {
	rest, ok := strings.CutPrefix(ruleName, serviceKey+":")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return false
	}
	if portName, portValue, hasPort := strings.Cut(rest, ":"); hasPort {
		if portName == "" || strings.Contains(portValue, ":") {
			return false
		}
		_, err := ports.Parse(portValue)
		return err == nil
	}
	if _, err := ports.Parse(rest); err == nil {
		// Numeric/range-shaped suffix: only claim it when the Service really has
		// a port with that name. Otherwise it may be a legacy PortForwardRule.
		return portNames[rest]
	}
	return true
}

func servicePortNames(service *corev1.Service) map[string]bool {
	names := make(map[string]bool, len(service.Spec.Ports))
	for _, port := range service.Spec.Ports {
		if port.Name != "" {
			names[port.Name] = true
		}
	}
	return names
}

// ruleBelongsToServiceForMissing is the conservative matcher used when the
// Service object is already gone. Non-ambiguous Service-format names are swept;
// names that could be a legacy PortForwardRule are left untouched.
func ruleBelongsToServiceForMissing(ruleName, serviceKey string) bool {
	rest, ok := strings.CutPrefix(ruleName, serviceKey+":")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return false
	}
	if portName, portValue, hasPort := strings.Cut(rest, ":"); hasPort {
		if portName == "" || strings.Contains(portValue, ":") {
			return false
		}
		_, err := ports.Parse(portValue)
		return err == nil
	}
	if _, err := ports.Parse(rest); err == nil {
		return false
	}
	return true
}

func ruleConflictsWithConfig(rule *unifi.PortForward, config routers.PortConfig) bool {
	if rule == nil {
		return false
	}
	rulePorts := ports.ParseOrEmpty(rule.DstPort)
	if rulePorts.IsEmpty() {
		return false
	}
	return rulePorts.Overlaps(config.DstPort) &&
		natpolicy.ProtocolsOverlap(rule.Proto, config.Protocol)
}

// checkForeignManagedRuleConflicts refuses to claim or overwrite rules owned by
// another controller kind. Manual rules keep the existing ownership-takeover
// behavior. isOwn identifies rules already owned by the caller.
func checkForeignManagedRuleConflicts(rules []*unifi.PortForward, desired []routers.PortConfig, isOwn func(*unifi.PortForward) bool) error {
	for _, rule := range rules {
		if isOwn(rule) {
			continue
		}
		kind := controllerRuleKind(rule.Name)
		if kind == ruleKindManual {
			continue
		}
		for _, cfg := range desired {
			if ruleConflictsWithConfig(rule, cfg) {
				return fmt.Errorf("%w: existing %s rule %q overlaps port %s/%s",
					ErrPortForwardOverlaps, kind, rule.Name, cfg.DstPort, cfg.Protocol)
			}
		}
	}
	return nil
}
