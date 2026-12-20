package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/ports"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch

// gatewayTargetUnavailableError reports a Gateway target that cannot currently
// be resolved. Callers hold any applied router state and report Pending.
type gatewayTargetUnavailableError struct {
	err error
}

func (e *gatewayTargetUnavailableError) Error() string { return e.err.Error() }
func (e *gatewayTargetUnavailableError) Unwrap() error { return e.err }

func gatewayTargetUnavailable(format string, args ...any) error {
	return &gatewayTargetUnavailableError{err: fmt.Errorf(format, args...)}
}

func isGatewayTargetUnavailable(err error) bool {
	var targetErr *gatewayTargetUnavailableError
	return errors.As(err, &targetErr)
}

func gatewayNamespace(ruleNamespace string, ref *v1alpha1.GatewayReference) string {
	if ref != nil && ref.Namespace != nil {
		return *ref.Namespace
	}
	return ruleNamespace
}

func gatewayObjectKey(ruleNamespace string, ref *v1alpha1.GatewayReference) client.ObjectKey {
	return client.ObjectKey{Namespace: gatewayNamespace(ruleNamespace, ref), Name: ref.Name}
}

func gatewayStatusForError(ruleNamespace string, ref *v1alpha1.GatewayReference, existing *v1alpha1.GatewayStatus, message string) *v1alpha1.GatewayStatus {
	status := &v1alpha1.GatewayStatus{
		Name:      ref.Name,
		Namespace: gatewayNamespace(ruleNamespace, ref),
		Message:   message,
	}
	if existing != nil && existing.Name == status.Name && existing.Namespace == status.Namespace {
		status.Address = existing.Address
		status.DestinationPorts = existing.DestinationPorts
	}
	return status
}

func matchesGatewayRef(ruleNamespace string, ref *v1alpha1.GatewayReference, gateway *gatewayv1.Gateway) bool {
	return ref != nil && ref.Name == gateway.Name && gatewayNamespace(ruleNamespace, ref) == gateway.Namespace
}

func resolveGatewayRef(ctx context.Context, c client.Client, ref *v1alpha1.GatewayReference, ruleNamespace string) (*gatewayv1.Gateway, destination.Destination, error) {
	key := gatewayObjectKey(ruleNamespace, ref)
	gateway := &gatewayv1.Gateway{}
	if err := c.Get(ctx, key, gateway); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, destination.Destination{}, gatewayTargetUnavailable("gateway %s/%s not found", key.Namespace, key.Name)
		}
		return nil, destination.Destination{}, gatewayTargetUnavailable("reading gateway %s/%s: %v", key.Namespace, key.Name, err)
	}

	dest, err := (&destination.Resolver{}).ForGatewayWithAddress(gateway, ref.Address)
	if err != nil {
		return nil, destination.Destination{}, gatewayTargetUnavailable("%v", err)
	}
	return gateway, dest, nil
}

func listenerTransport(protocol gatewayv1.ProtocolType) (string, bool) {
	switch strings.ToUpper(string(protocol)) {
	case "HTTP", "HTTPS", "TLS", "TCP":
		return protocolTCP, true
	case "UDP":
		return protocolUDP, true
	default:
		return "", false
	}
}

// gatewayListenerCoverage returns, per supported transport, which requested
// ports have a Gateway listener. Listeners sharing a port and transport are
// equivalent for forwarding, regardless of hostname.
func gatewayListenerCoverage(gateway *gatewayv1.Gateway, wanted ports.Spec) map[string]map[int]bool {
	coverage := make(map[string]map[int]bool)
	for _, listener := range gateway.Spec.Listeners {
		transport, ok := listenerTransport(listener.Protocol)
		if !ok {
			continue
		}
		port := int(listener.Port)
		if !wanted.Contains(port) {
			continue
		}
		if coverage[transport] == nil {
			coverage[transport] = make(map[int]bool)
		}
		coverage[transport][port] = true
	}
	return coverage
}

// gatewayTransportsAt returns the supported transports (tcp/udp) of Gateway
// listeners on the given port.
func gatewayTransportsAt(gateway *gatewayv1.Gateway, port int) map[string]bool {
	coverage := gatewayListenerCoverage(gateway, ports.FromPort(port))
	transports := make(map[string]bool, len(coverage))
	for transport := range coverage {
		transports[transport] = true
	}
	return transports
}

func inferGatewayProtocol(transports map[string]bool) string {
	switch {
	case transports[protocolTCP] && transports[protocolUDP]:
		return protocolBoth
	case transports[protocolUDP]:
		return protocolUDP
	case transports[protocolTCP]:
		return protocolTCP
	default:
		return ""
	}
}

func resolveGatewayNATTarget(gateway *gatewayv1.Gateway, rule *v1alpha1.NATPolicyRule) (int32, string, error) {
	targetPort := int(rule.Spec.WANPort)
	if rule.Spec.DestinationPort != nil {
		targetPort = int(*rule.Spec.DestinationPort)
	}
	key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
	transports := gatewayTransportsAt(gateway, targetPort)
	if len(transports) == 0 {
		return 0, "", fmt.Errorf("gateway %s has no supported listener on port %d", key, targetPort)
	}

	switch rule.Spec.Protocol {
	case "":
		return int32(targetPort), inferGatewayProtocol(transports), nil
	case protocolTCP, protocolUDP:
		if !transports[rule.Spec.Protocol] {
			return 0, "", fmt.Errorf("gateway %s has no %s listener on port %d", key, rule.Spec.Protocol, targetPort)
		}
		return int32(targetPort), rule.Spec.Protocol, nil
	case protocolBoth:
		if !transports[protocolTCP] || !transports[protocolUDP] {
			return 0, "", fmt.Errorf("gateway %s does not have both TCP and UDP listeners on port %d", key, targetPort)
		}
		return int32(targetPort), protocolBoth, nil
	default:
		return 0, "", fmt.Errorf("unsupported protocol %q", rule.Spec.Protocol)
	}
}

func validateGatewayListenerCoverage(gateway *gatewayv1.Gateway, wanted ports.Spec, protocol string) error {
	protocols := []string{protocol}
	if protocol == protocolBoth {
		protocols = []string{protocolTCP, protocolUDP}
	}
	coverage := gatewayListenerCoverage(gateway, wanted)
	key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
	for _, proto := range protocols {
		if len(coverage[proto]) != wanted.Count() {
			return fmt.Errorf("gateway %s has no %s listener covering ports %s", key, proto, wanted)
		}
	}
	return nil
}

func resolveGatewayPFPorts(gateway *gatewayv1.Gateway, rule *v1alpha1.PortForwardRule, externalPorts ports.Spec) (ports.Spec, error) {
	protocol := rule.Spec.Protocol
	if protocol == "" {
		protocol = protocolTCP
	}
	if rule.Spec.DestinationPort != nil {
		destPorts, err := rule.Spec.DestinationPortSpec()
		if err != nil {
			return ports.Spec{}, err
		}
		if err := validateGatewayListenerCoverage(gateway, destPorts, protocol); err != nil {
			return ports.Spec{}, err
		}
		return destPorts, nil
	}
	if err := validateGatewayListenerCoverage(gateway, externalPorts, protocol); err != nil {
		return ports.Spec{}, fmt.Errorf("%v; set spec.destinationPort to map explicitly", err)
	}
	return externalPorts, nil
}
