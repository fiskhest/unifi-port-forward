package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/filipowm/go-unifi/unifi"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// DriftAnalysis contains the analysis of drift for a single service
type DriftAnalysis struct {
	ServiceName  string
	Service      *corev1.Service
	DesiredRules []routers.PortConfig
	CurrentRules []*unifi.PortForward

	// Drift categories
	MissingRules []routers.PortConfig // Need to be created
	WrongRules   []RuleMismatch       // Need to be updated (name wrong, IP wrong, etc.)
	ExtraRules   []*unifi.PortForward // Our rules that shouldn't exist
	HasDrift     bool
}

// RuleMismatch represents a rule that doesn't match desired configuration
type RuleMismatch struct {
	Current      *unifi.PortForward
	Desired      routers.PortConfig
	MismatchType string // "name", "source", "ip", "port", "protocol", "enabled", "ownership"
}

// DriftDetector analyzes drift between desired state and actual router state
type DriftDetector struct {
	client.Client
}

// AnalyzeAllServicesDrift performs drift analysis for all managed services
func (d *DriftDetector) AnalyzeAllServicesDrift(ctx context.Context, services []*corev1.Service, allRouterRules []*unifi.PortForward) ([]*DriftAnalysis, error) {
	logger := ctrllog.FromContext(ctx).WithValues("component", "drift-detector")

	var analyses []*DriftAnalysis

	for _, service := range services {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		logger.V(1).Info("Analyzing drift for service", "service", fmt.Sprintf("%s/%s", service.Namespace, service.Name))

		analysis, err := d.analyzeServiceDrift(ctx, service, allRouterRules)
		if err != nil {
			// One malformed or temporarily unresolvable Service must not disable
			// drift correction for every other Service.
			logger.Error(err, "Skipping drift analysis for service", "service", fmt.Sprintf("%s/%s", service.Namespace, service.Name))
			continue
		}

		analyses = append(analyses, analysis)
	}

	return analyses, nil
}

// analyzeServiceDrift performs drift analysis for a single service
func (d *DriftDetector) analyzeServiceDrift(ctx context.Context, service *corev1.Service, allRouterRules []*unifi.PortForward) (*DriftAnalysis, error) {
	desiredRules, err := desiredPortConfigs(ctx, d.Client, service)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate desired rules: %w", err)
	}
	return d.analyzeServiceDriftFromDesired(service, desiredRules, allRouterRules), nil
}

// analyzeServiceDriftFromDesired compares desired rules with a router snapshot.
// It performs no Kubernetes or router calls and can run inside a transaction.
func (d *DriftDetector) analyzeServiceDriftFromDesired(service *corev1.Service, desiredRules []routers.PortConfig, allRouterRules []*unifi.PortForward) *DriftAnalysis {
	analysis := &DriftAnalysis{
		ServiceName:  fmt.Sprintf("%s/%s", service.Namespace, service.Name),
		Service:      service,
		DesiredRules: desiredRules,
		CurrentRules: []*unifi.PortForward{},
		HasDrift:     false,
	}

	// Filter current router rules to only those belonging to this service
	for _, rule := range allRouterRules {
		if ruleBelongsToService(rule.Name, analysis.Service) {
			analysis.CurrentRules = append(analysis.CurrentRules, rule)
		}
	}

	// Find rules that match our desired port+protocol but have different names (aggressive ownership)
	processedRules := d.findMatchingRulesByPortAndProtocol(analysis, allRouterRules)

	// Analyze differences between desired and current rules
	// Skip rules already processed in findMatchingRulesByPortAndProtocol to avoid duplicate classifications
	d.analyzeDesiredVsCurrent(analysis, processedRules)

	return analysis
}

// findMatchingRulesByPortAndProtocol finds router rules that match desired port+protocol
// This implements the aggressive ownership strategy - take ownership of any matching rule regardless of name
// Returns list of processed rule IDs to avoid duplicate classifications in analyzeDesiredVsCurrent
func (d *DriftDetector) findMatchingRulesByPortAndProtocol(analysis *DriftAnalysis, allRouterRules []*unifi.PortForward) map[string]bool {
	processedRules := make(map[string]bool)

	exactMatchMap := make(map[string]*unifi.PortForward)
	dstPortOnlyMap := make(map[string][]*unifi.PortForward)

	for _, rule := range allRouterRules {
		exactMatchMap[rulePortKey(rule)] = rule

		dstPortOnlyKey := fmt.Sprintf("%s-%s", ports.ParseOrEmpty(rule.DstPort), strings.ToLower(rule.Proto))
		dstPortOnlyMap[dstPortOnlyKey] = append(dstPortOnlyMap[dstPortOnlyKey], rule)
	}

	recordMismatch := func(existingRule *unifi.PortForward, desiredRule routers.PortConfig, mismatchType string) {
		analysis.WrongRules = append(analysis.WrongRules, RuleMismatch{
			Current:      existingRule,
			Desired:      desiredRule,
			MismatchType: mismatchType,
		})
		analysis.HasDrift = true
		if existingRule.ID != "" {
			processedRules[existingRule.ID] = true
		}
	}

	mismatchType := func(existingRule *unifi.PortForward, desiredRule routers.PortConfig) string {
		if !ruleBelongsToService(existingRule.Name, analysis.Service) {
			return "ownership"
		}
		return routerRuleMismatch(existingRule, desiredRule)
	}

	for _, desiredRule := range analysis.DesiredRules {
		exactKey := portKey(desiredRule.DstPort, desiredRule.FwdPort, desiredRule.Protocol)
		dstPortOnlyKey := fmt.Sprintf("%s-%s", desiredRule.DstPort, strings.ToLower(desiredRule.Protocol))

		if existingRule, exists := exactMatchMap[exactKey]; exists {
			if mismatch := mismatchType(existingRule, desiredRule); mismatch != "" {
				recordMismatch(existingRule, desiredRule, mismatch)
			}
			continue
		}

		for _, existingRule := range dstPortOnlyMap[dstPortOnlyKey] {
			mismatch := mismatchType(existingRule, desiredRule)
			if mismatch == "fwdport" {
				// A different FwdPort is handled as Delete + Create rather than
				// an in-place update.
				continue
			}
			if mismatch != "" {
				recordMismatch(existingRule, desiredRule, mismatch)
			}
		}
	}

	return processedRules
}

// analyzeDesiredVsCurrent analyzes differences between desired and current service rules
func (d *DriftDetector) analyzeDesiredVsCurrent(analysis *DriftAnalysis, processedRules map[string]bool) {
	// Build map of desired rules by port+forwardport+protocol
	// UniFi port forward rules are uniquely identified by DstPort+FwdPort+Protocol combination
	desiredMap := make(map[string]routers.PortConfig)
	for _, rule := range analysis.DesiredRules {
		desiredMap[portKey(rule.DstPort, rule.FwdPort, rule.Protocol)] = rule
	}

	// Build map of current rules by port+forwardport+protocol (only those belonging to this service)
	// Skip rules already processed in findMatchingRulesByPortAndProtocol to avoid duplicate classifications
	// Note: analysis.CurrentRules already filtered by service name in analyzeServiceDrift step 2
	currentMap := make(map[string]*unifi.PortForward)
	for _, rule := range analysis.CurrentRules {
		// Skip rules that were already processed by findMatchingRulesByPortAndProtocol
		if rule.ID != "" && processedRules[rule.ID] {
			continue
		}

		currentMap[rulePortKey(rule)] = rule
	}

	// Find missing rules (exist in desired but not current)
	for key, desiredRule := range desiredMap {
		if _, exists := currentMap[key]; !exists {
			analysis.MissingRules = append(analysis.MissingRules, desiredRule)
			analysis.HasDrift = true
		}
	}

	// Find extra rules (exist in current but not desired)
	for key, currentRule := range currentMap {
		if _, exists := desiredMap[key]; !exists {
			analysis.ExtraRules = append(analysis.ExtraRules, currentRule)
			analysis.HasDrift = true
		}
	}
}
