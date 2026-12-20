// Package v1alpha1 contains API Schema definitions for the unifi-port-forward v1alpha1 API group
// +kubebuilder:object:generate=true
// +groupName=unifi-port-forward.fiskhe.st
package v1alpha1

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"unifi-port-forward/pkg/ports"
)

// PortForwardRuleSpec defines the desired state of PortForwardRule
type PortForwardRuleSpec struct {
	// ExternalPort is the WAN port, port range or port list to forward.
	// Accepts a bare number (8080), an inclusive range ("8000-8100"), or a
	// comma-separated list of either ("80,443,8000-8100"). UniFi accepts at
	// most 15 comma-separated elements.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:required
	ExternalPort intstr.IntOrString `json:"externalPort"`

	// Protocol specifies the forwarding protocol
	// +kubebuilder:validation:Enum=tcp;udp;both
	// +kubebuilder:default=tcp
	Protocol string `json:"protocol,omitempty"`

	// ServiceRef references a Service for destination (mutually exclusive with DestinationIP).
	// The destination IP and port are both resolved from the Service, so
	// DestinationPort is neither needed nor used alongside it.
	ServiceRef *ServiceReference `json:"serviceRef,omitempty"`

	// GatewayRef references a Gateway API Gateway for destination address
	// resolution. Mutually exclusive with ServiceRef and DestinationIP.
	GatewayRef *GatewayReference `json:"gatewayRef,omitempty"`

	// DestinationIP is the target IP address (mutually exclusive with ServiceRef
	// and GatewayRef)
	// +kubebuilder:validation:Format=ipv4
	DestinationIP *string `json:"destinationIP,omitempty"`

	// DestinationPort is the target port, range or list (required if DestinationIP is set).
	// It must cover either exactly one port - in which case every external port
	// is forwarded to it - or exactly as many ports as ExternalPort, which are
	// then mapped in ascending order.
	// +kubebuilder:validation:XIntOrString
	DestinationPort *intstr.IntOrString `json:"destinationPort,omitempty"`

	// Enabled controls whether this rule is active
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`

	// Description provides a human-readable description
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`

	// SourceIPRestriction limits source IP access (empty means no restriction)
	// +kubebuilder:validation:Format=ipv4
	SourceIPRestriction *string `json:"sourceIPRestriction,omitempty"`

	// Interface specifies the network interface
	// +kubebuilder:default=wan
	Interface string `json:"interface,omitempty"`

	// Priority determines rule precedence (higher number = higher priority)
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=100
	Priority int `json:"priority,omitempty"`

	// ConflictPolicy determines how to handle port conflicts.
	// warn records conflicts, emits a warning event and refuses to apply;
	// error records conflicts and fails without an event;
	// ignore skips the pre-check and lets router reconciliation decide.
	// +kubebuilder:validation:Enum=warn;error;ignore
	// +kubebuilder:default=warn
	ConflictPolicy string `json:"conflictPolicy,omitempty"`

	// LogEnabled enables logging for this rule
	// +kubebuilder:default=false
	LogEnabled bool `json:"logEnabled,omitempty"`
}

// ExternalPortSpec parses ExternalPort into a normalized port spec.
func (s *PortForwardRuleSpec) ExternalPortSpec() (ports.Spec, error) {
	return portSpecFromIntOrString(s.ExternalPort)
}

// DestinationPortSpec parses DestinationPort into a normalized port spec,
// returning the empty spec when it is unset.
func (s *PortForwardRuleSpec) DestinationPortSpec() (ports.Spec, error) {
	if s.DestinationPort == nil {
		return ports.Spec{}, nil
	}
	return portSpecFromIntOrString(*s.DestinationPort)
}

// portSpecFromIntOrString accepts either form the API allows: a bare number, or
// a string holding a port, range or list.
func portSpecFromIntOrString(value intstr.IntOrString) (ports.Spec, error) {
	if value.Type == intstr.Int {
		port := int(value.IntVal)
		if port < ports.MinPort || port > ports.MaxPort {
			return ports.Spec{}, fmt.Errorf("port %d out of range (%d-%d)", port, ports.MinPort, ports.MaxPort)
		}
		return ports.FromPort(port), nil
	}
	return ports.Parse(value.StrVal)
}

// Phase constants
const (
	PhasePending = "Pending"
	PhaseActive  = "Active"
	PhaseFailed  = "Failed"
	PhaseUnknown = "Unknown"
)

// ServiceReference references a Kubernetes Service
type ServiceReference struct {
	// Name is the Service name (required)
	// +kubebuilder:required
	Name string `json:"name"`

	// Namespace is the Service namespace (defaults to rule namespace)
	Namespace *string `json:"namespace,omitempty"`

	// Port is the service port name or number (required)
	// +kubebuilder:required
	Port string `json:"port"`
}

// GatewayReference references a Gateway API Gateway
type GatewayReference struct {
	// Name is the Gateway name (required)
	// +kubebuilder:required
	Name string `json:"name"`

	// Namespace is the Gateway namespace (defaults to rule namespace)
	Namespace *string `json:"namespace,omitempty"`

	// Address optionally pins the destination IPv4 address, overriding the
	// Gateway status address and the Gateway dst-ip annotation.
	// +kubebuilder:validation:Format=ipv4
	Address string `json:"address,omitempty"`
}

// GatewayStatus contains status information about the referenced Gateway
type GatewayStatus struct {
	// Name is the Gateway name
	Name string `json:"name,omitempty"`

	// Namespace is the Gateway namespace
	Namespace string `json:"namespace,omitempty"`

	// Address is the resolved IPv4 destination address
	Address string `json:"address,omitempty"`

	// DestinationPorts is the resolved internal destination port spec
	DestinationPorts string `json:"destinationPorts,omitempty"`

	// Message contains resolution warnings or errors
	Message string `json:"message,omitempty"`
}

// PortForwardRuleStatus defines the observed state of PortForwardRule
type PortForwardRuleStatus struct {
	// Phase is the current phase of the rule
	// +kubebuilder:validation:Enum=Pending;Active;Failed;Unknown
	Phase string `json:"phase,omitempty"`

	// ObservedGeneration is the generation observed by the controller
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastAppliedTime is when the rule was last applied
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`

	// RouterRuleID is the ID of the rule on the router
	RouterRuleID string `json:"routerRuleID,omitempty"`

	// ExternalPorts is the normalized external port spec that was applied.
	// The print column reads this rather than spec.externalPort, which may hold
	// either a number or a string and so cannot be rendered by a single column.
	ExternalPorts string `json:"externalPorts,omitempty"`

	// ServiceStatus contains service-specific status
	ServiceStatus *ServiceStatus `json:"serviceStatus,omitempty"`

	// GatewayStatus contains Gateway resolution status when gatewayRef is used
	GatewayStatus *GatewayStatus `json:"gatewayStatus,omitempty"`

	// Conditions represent the latest available observations of the rule's state
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Conflicts with other port forwarding rules
	Conflicts []PortConflict `json:"conflicts,omitempty"`

	// ErrorInfo contains error details when phase is Failed
	ErrorInfo *ErrorInfo `json:"errorInfo,omitempty"`
}

// ServiceStatus contains status information about the referenced service
type ServiceStatus struct {
	// Name is the service name
	Name string `json:"name,omitempty"`

	// Namespace is the service namespace
	Namespace string `json:"namespace,omitempty"`

	// LoadBalancerIP is the service's LoadBalancer IP
	LoadBalancerIP string `json:"loadBalancerIP,omitempty"`

	// ServicePort is the lowest resolved service port number
	ServicePort int32 `json:"servicePort,omitempty"`

	// ServicePorts is the full resolved internal port spec, which may be a
	// range or list when ExternalPort covers more than one port
	ServicePorts string `json:"servicePorts,omitempty"`

	// ServicePortName is the resolved service port name
	ServicePortName string `json:"servicePortName,omitempty"`
}

// PortConflict represents a conflict with another port forwarding rule
type PortConflict struct {
	// ConflictingNamespace is the namespace of the conflicting rule
	ConflictingNamespace string `json:"conflictingNamespace,omitempty"`

	// ConflictingResource is the name of the conflicting resource
	ConflictingResource string `json:"conflictingResource,omitempty"`

	// ConflictType is the type of conflict
	// +kubebuilder:validation:Enum=PortConflict;ServiceConflict;IPConflict
	ConflictType string `json:"conflictType,omitempty"`

	// Description describes the conflict
	Description string `json:"description,omitempty"`

	// Severity is the conflict severity
	// +kubebuilder:validation:Enum=Warning;Error
	Severity string `json:"severity,omitempty"`

	// Timestamp when the conflict was detected
	Timestamp *metav1.Time `json:"timestamp,omitempty"`
}

// ErrorInfo contains error details
type ErrorInfo struct {
	// Code is the error code
	Code string `json:"code,omitempty"`

	// Message is the error message
	Message string `json:"message,omitempty"`

	// LastFailureTime is when the error occurred
	LastFailureTime *metav1.Time `json:"lastFailureTime,omitempty"`

	// RetryCount is the number of retry attempts
	RetryCount int `json:"retryCount,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Namespaced
//+kubebuilder:printcolumn:name="External Port",type="string",JSONPath=".status.externalPorts"
//+kubebuilder:printcolumn:name="Protocol",type="string",JSONPath=".spec.protocol"
//+kubebuilder:printcolumn:name="Service",type="string",JSONPath=".spec.serviceRef.name"
//+kubebuilder:printcolumn:name="Enabled",type="boolean",JSONPath=".spec.enabled"
//+kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
//+k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// PortForwardRule is the Schema for the portforwardrules API
type PortForwardRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PortForwardRuleSpec   `json:"spec,omitempty"`
	Status PortForwardRuleStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true
//+k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// PortForwardRuleList contains a list of PortForwardRule
type PortForwardRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PortForwardRule `json:"items"`
}
