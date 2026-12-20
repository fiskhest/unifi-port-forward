package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NATPolicyRuleSpec defines the desired state of a UniFi DNAT policy.
type NATPolicyRuleSpec struct {
	// WANInterface is the exact name of a UniFi WAN network.
	// +kubebuilder:validation:MinLength=1
	WANInterface string `json:"wanInterface"`

	// WANPort is the single external port matched by this policy.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	WANPort int32 `json:"wanPort"`

	// Protocol is tcp, udp or both. Explicit destinations require it.
	// With serviceRef or gatewayRef it may be inferred from the selected
	// Service port or Gateway listener.
	// +kubebuilder:validation:Enum=tcp;udp;both
	Protocol string `json:"protocol,omitempty"`

	// ServiceRef resolves both destination address and port.
	// Mutually exclusive with GatewayRef, DestinationIP and DestinationPort.
	ServiceRef *ServiceReference `json:"serviceRef,omitempty"`

	// GatewayRef resolves the destination address from a Gateway API Gateway.
	// DestinationPort and Protocol may be derived from the matching Gateway
	// listener or given explicitly. Mutually exclusive with ServiceRef and
	// DestinationIP.
	GatewayRef *GatewayReference `json:"gatewayRef,omitempty"`

	// DestinationIP is the IPv4 destination address.
	// +kubebuilder:validation:Format=ipv4
	DestinationIP *string `json:"destinationIP,omitempty"`

	// DestinationPort is the internal port the DNAT policy translates to.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	DestinationPort *int32 `json:"destinationPort,omitempty"`

	// Enabled controls whether the policy is active. It is never deleted just
	// because it is disabled.
	// +optional
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`

	// Logging enables logging of traffic matched by the policy.
	// +kubebuilder:default=false
	Logging bool `json:"logging,omitempty"`

	// Description is a human-readable label. The controller appends its
	// ownership marker to this value.
	// +kubebuilder:validation:MaxLength=128
	Description string `json:"description,omitempty"`

	// RuleIndex optionally pins the policy's position in the NAT rule set.
	// When omitted the controller does not manage ordering.
	// +kubebuilder:validation:Minimum=0
	RuleIndex *int32 `json:"ruleIndex,omitempty"`
}

const (
	NATPhasePending = "Pending"
	NATPhaseActive  = "Active"
	NATPhaseFailed  = "Failed"
	NATPhaseUnknown = "Unknown"
)

// NATPolicyRuleStatus defines the observed state of a NATPolicyRule.
type NATPolicyRuleStatus struct {
	// Phase is the current phase of the rule.
	// +kubebuilder:validation:Enum=Pending;Active;Failed;Unknown
	Phase string `json:"phase,omitempty"`

	// ObservedGeneration is the generation observed by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastAppliedTime is when the rule was last applied.
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`

	// RouterRuleID is the ID of the NAT policy on the router.
	RouterRuleID string `json:"routerRuleID,omitempty"`

	// RuleIndex is the index observed on the router, including an index
	// assigned by UniFi when spec.ruleIndex is omitted.
	RuleIndex *int32 `json:"ruleIndex,omitempty"`

	// ResolvedWANInterfaceID is the UniFi network ID bound to this rule.
	ResolvedWANInterfaceID string `json:"resolvedWANInterfaceID,omitempty"`

	// BoundWANInterfaceName is the spec.wanInterface name that was resolved
	// when the bound WAN network ID was recorded. This lets a UniFi-side rename
	// follow the bound ID while an intentional spec change rebinds to the new
	// name.
	BoundWANInterfaceName string `json:"boundWANInterfaceName,omitempty"`

	// ResolvedDestinationIP is the address traffic is translated to.
	ResolvedDestinationIP string `json:"resolvedDestinationIP,omitempty"`

	// ResolvedDestinationPort is the port traffic is translated to.
	ResolvedDestinationPort int32 `json:"resolvedDestinationPort,omitempty"`

	// ResolvedProtocol is the protocol actually applied.
	ResolvedProtocol string `json:"resolvedProtocol,omitempty"`

	// ServiceStatus contains Service resolution details when serviceRef is used.
	ServiceStatus *ServiceStatus `json:"serviceStatus,omitempty"`

	// GatewayStatus contains Gateway resolution details when gatewayRef is used.
	GatewayStatus *GatewayStatus `json:"gatewayStatus,omitempty"`

	// Conditions represent the latest available observations of the rule's state.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Conflicts describes any router policies blocking this rule.
	Conflicts []NATConflict `json:"conflicts,omitempty"`

	// ErrorInfo contains error details when phase is Failed.
	ErrorInfo *ErrorInfo `json:"errorInfo,omitempty"`
}

// NATConflict describes a policy that overlaps the desired DNAT rule.
type NATConflict struct {
	// Kind is the router resource kind, for example NATPolicy or PortForward.
	Kind string `json:"kind,omitempty"`

	// ID is the router resource ID.
	ID string `json:"id,omitempty"`

	// Name is a human-readable name or description of the conflicting policy.
	Name string `json:"name,omitempty"`

	// Interface is the conflicting policy's interface identifier.
	Interface string `json:"interface,omitempty"`

	// Port is the conflicting port or port range.
	Port string `json:"port,omitempty"`

	// Protocol is the conflicting protocol expression.
	Protocol string `json:"protocol,omitempty"`

	// Managed reports whether another NATPolicyRule appears to own the policy.
	Managed bool `json:"managed,omitempty"`

	// Description explains the conflict.
	Description string `json:"description,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Namespaced
//+kubebuilder:printcolumn:name="WAN Port",type="integer",JSONPath=".spec.wanPort"
//+kubebuilder:printcolumn:name="Protocol",type="string",JSONPath=".spec.protocol"
//+kubebuilder:printcolumn:name="Interface",type="string",JSONPath=".spec.wanInterface"
//+kubebuilder:printcolumn:name="Destination",type="string",JSONPath=".status.resolvedDestinationIP"
//+kubebuilder:printcolumn:name="Enabled",type="boolean",JSONPath=".spec.enabled"
//+kubebuilder:printcolumn:name="Index",type="integer",JSONPath=".status.ruleIndex"
//+kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
//+k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// NATPolicyRule is the Schema for DNAT policy rules.
type NATPolicyRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NATPolicyRuleSpec   `json:"spec,omitempty"`
	Status NATPolicyRuleStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true
//+k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// NATPolicyRuleList contains a list of NATPolicyRule.
type NATPolicyRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NATPolicyRule `json:"items"`
}
