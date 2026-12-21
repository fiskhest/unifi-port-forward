package controller

import (
	"context"
	"fmt"
	"reflect"

	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"

	"github.com/filipowm/go-unifi/unifi"
	corev1 "k8s.io/api/core/v1"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// ChangeContext captures what changed and how
type ChangeContext struct {
	IPChanged bool   `json:"ip_changed"`
	OldIP     string `json:"old_ip,omitempty"`
	NewIP     string `json:"new_ip,omitempty"`

	AnnotationChanged bool   `json:"annotation_changed"`
	OldAnnotation     string `json:"old_annotation,omitempty"`
	NewAnnotation     string `json:"new_annotation,omitempty"`

	SpecChanged bool               `json:"spec_changed"`
	PortChanges []PortChangeDetail `json:"port_changes,omitempty"`

	DeletionChanged bool `json:"deletion_changed"`

	ServiceKey       string `json:"service_key"`
	ServiceNamespace string `json:"-"` // Not serialized, derived from ServiceKey
	ServiceName      string `json:"-"` // Not serialized, derived from ServiceKey
}

// PortChangeDetail describes specific port changes
type PortChangeDetail struct {
	ChangeType   string              `json:"change_type"` // "added", "removed", "modified"
	OldPort      *corev1.ServicePort `json:"old_port,omitempty"`
	NewPort      *corev1.ServicePort `json:"new_port,omitempty"`
	ExternalPort int                 `json:"external_port,omitempty"`
}

// HasRelevantChanges returns true if any relevant changes occurred
func (c *ChangeContext) HasRelevantChanges() bool {
	return c.IPChanged || c.AnnotationChanged || c.SpecChanged || c.DeletionChanged
}

// analyzeChanges performs granular analysis of what changed between old and new service
func analyzeChanges(oldSvc, newSvc *corev1.Service) *ChangeContext {
	context := &ChangeContext{
		ServiceKey:       fmt.Sprintf("%s/%s", newSvc.Namespace, newSvc.Name),
		ServiceNamespace: newSvc.Namespace,
		ServiceName:      newSvc.Name,
	}

	oldDeletionTimestamp := oldSvc.GetDeletionTimestamp()
	newDeletionTimestamp := newSvc.GetDeletionTimestamp()

	if oldDeletionTimestamp.IsZero() && !newDeletionTimestamp.IsZero() {
		context.DeletionChanged = true
		return context // Early return - deletion is most critical
	}

	// IP changes. This runs inside an event predicate, which has no cluster
	// access, so it can only see addresses the Service itself declares. A
	// NodePort service whose node address changed is caught by the periodic
	// drift pass instead.
	oldIP := destination.DeclaredIP(oldSvc)
	newIP := destination.DeclaredIP(newSvc)
	if oldIP != newIP {
		context.IPChanged = true
		context.OldIP = oldIP
		context.NewIP = newIP
	}

	// Annotation changes
	oldAnn := oldSvc.GetAnnotations()
	newAnn := newSvc.GetAnnotations()
	if oldAnn != nil && newAnn != nil {
		oldPortAnn := oldAnn[config.FilterAnnotation]
		newPortAnn := newAnn[config.FilterAnnotation]
		if oldPortAnn != newPortAnn {
			context.AnnotationChanged = true
			context.OldAnnotation = oldPortAnn
			context.NewAnnotation = newPortAnn
		}
	}

	// Port spec changes - detect changes in service port specifications
	oldPorts := oldSvc.Spec.Ports
	newPorts := newSvc.Spec.Ports
	if !reflect.DeepEqual(oldPorts, newPorts) {
		context.SpecChanged = true
		context.PortChanges = analyzePortChanges(oldPorts, newPorts)
	}

	return context
}

// analyzePortChanges performs detailed analysis of port spec changes
func analyzePortChanges(oldPorts, newPorts []corev1.ServicePort) []PortChangeDetail {
	var changes []PortChangeDetail

	// Create maps for comparison - use name+protocol as key to detect port number changes
	// This allows detection when port numbers change but name/protocol remain the same
	oldPortMap := make(map[string]corev1.ServicePort)
	newPortMap := make(map[string]corev1.ServicePort)

	for _, port := range oldPorts {
		key := portKeyByName(port)
		oldPortMap[key] = port
	}

	for _, port := range newPorts {
		key := portKeyByName(port)
		newPortMap[key] = port
	}

	// Find removed ports (by name+protocol)
	for key, oldPort := range oldPortMap {
		if _, exists := newPortMap[key]; !exists {
			changes = append(changes, PortChangeDetail{
				ChangeType: "removed",
				OldPort:    &oldPort,
			})
		}
	}

	// Find added ports (by name+protocol)
	for key, newPort := range newPortMap {
		if _, exists := oldPortMap[key]; !exists {
			changes = append(changes, PortChangeDetail{
				ChangeType: "added",
				NewPort:    &newPort,
			})
		}
	}

	// Find modified ports (by name+protocol)
	for key, oldPort := range oldPortMap {
		if newPort, exists := newPortMap[key]; exists {
			if !reflect.DeepEqual(oldPort, newPort) {
				changes = append(changes, PortChangeDetail{
					ChangeType: "modified",
					OldPort:    &oldPort,
					NewPort:    &newPort,
				})
			}
		}
	}

	return changes
}

// portKeyByName creates a key for a service port using only name and protocol (to detect port number changes)
// This excludes the port number to detect when port numbers change across service updates
func portKeyByName(port corev1.ServicePort) string {
	return fmt.Sprintf("%s-%s", port.Name, port.Protocol)
}

// compareIPsWithRouterState compares desired IP against actual router state to detect real IP changes
// This prevents false positives when service status is empty or inconsistent
func compareIPsWithRouterState(desiredIP string, currentRules []*unifi.PortForward) (ipChanged bool, oldIP, newIP string) {
	// If desired IP is empty, we can't determine if there's a real change
	if desiredIP == "" {
		return false, "", ""
	}

	// If no current rules exist, this is a new service (no IP change to detect)
	if len(currentRules) == 0 {
		return false, "", ""
	}

	// Check if any existing rule has a different IP than desired
	for _, rule := range currentRules {
		if rule.Fwd != desiredIP {
			// Real IP change detected - router has different IP than desired
			return true, rule.Fwd, desiredIP
		}
	}

	// All existing rules have the correct IP - no change needed
	return false, "", ""
}

// logServiceVsRouterStateDifferences logs when service status differs from router state
// This helps debug issues where service LoadBalancer IP is empty/inconsistent but router has correct IP
func logServiceVsRouterStateDifferences(ctx context.Context, serviceIP string, currentRules []*unifi.PortForward, serviceName, serviceNamespace string) {
	if len(currentRules) == 0 {
		return // No rules to compare against
	}

	// Get the IP from the first service-specific rule (currentRules are already filtered for this service)
	routerIP := currentRules[0].Fwd

	// Check for differences between service status and router state
	if serviceIP != routerIP {
		ctrllog.FromContext(ctx).Info("Service IP differs from router state",
			"service", fmt.Sprintf("%s/%s", serviceNamespace, serviceName),
			"service_ip", serviceIP,
			"router_ip", routerIP)
	}
}
