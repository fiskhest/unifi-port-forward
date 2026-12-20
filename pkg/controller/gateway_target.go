package controller

import (
	"context"
	"fmt"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/ports"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch;update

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

func matchingGatewayRequests(ctx context.Context, c client.Client, list client.ObjectList, gateway *gatewayv1.Gateway) []reconcile.Request {
	if err := c.List(ctx, list); err != nil {
		return nil
	}
	objects, err := meta.ExtractList(list)
	if err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, obj := range objects {
		var (
			namespace string
			ref       *v1alpha1.GatewayReference
			key       client.ObjectKey
		)
		switch rule := obj.(type) {
		case *v1alpha1.NATPolicyRule:
			namespace, ref, key = rule.Namespace, rule.Spec.GatewayRef, client.ObjectKeyFromObject(rule)
		case *v1alpha1.PortForwardRule:
			namespace, ref, key = rule.Namespace, rule.Spec.GatewayRef, client.ObjectKeyFromObject(rule)
		default:
			continue
		}
		if matchesGatewayRef(namespace, ref, gateway) {
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}

func matchingServiceRequests(ctx context.Context, c client.Client, list client.ObjectList, service *corev1.Service) []reconcile.Request {
	if err := c.List(ctx, list); err != nil {
		return nil
	}
	objects, err := meta.ExtractList(list)
	if err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, obj := range objects {
		var (
			namespace string
			ref       *v1alpha1.ServiceReference
			key       client.ObjectKey
		)
		switch rule := obj.(type) {
		case *v1alpha1.NATPolicyRule:
			namespace, ref, key = rule.Namespace, rule.Spec.ServiceRef, client.ObjectKeyFromObject(rule)
		case *v1alpha1.PortForwardRule:
			namespace, ref, key = rule.Namespace, rule.Spec.ServiceRef, client.ObjectKeyFromObject(rule)
		default:
			continue
		}
		if ref == nil {
			continue
		}
		refNamespace := namespace
		if ref.Namespace != nil {
			refNamespace = *ref.Namespace
		}
		if ref.Name == service.Name && refNamespace == service.Namespace {
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}

func resolveGatewayRef(ctx context.Context, c client.Client, ref *v1alpha1.GatewayReference, ruleNamespace string) (*gatewayv1.Gateway, destination.Destination, error) {
	key := gatewayObjectKey(ruleNamespace, ref)
	gateway := &gatewayv1.Gateway{}
	if err := c.Get(ctx, key, gateway); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, destination.Destination{}, definitiveResolutionError("gateway %s/%s not found", key.Namespace, key.Name)
		}
		return nil, destination.Destination{}, fmt.Errorf("reading gateway %s/%s: %w", key.Namespace, key.Name, err)
	}

	dest, err := (&destination.Resolver{}).ForGatewayWithAddress(gateway, ref.Address)
	if err != nil {
		return nil, destination.Destination{}, definitiveResolutionError("%w", err)
	}
	return gateway, dest, nil
}

// gatewayCoversPort reports whether the Gateway has a listener for transport
// on port. Listeners sharing a port and transport are equivalent for
// forwarding, regardless of hostname.
func gatewayCoversPort(gateway *gatewayv1.Gateway, transport string, port int) bool {
	return gatewayCoversPorts(gateway, transport, ports.FromPort(port))
}

func gatewayCoversPorts(gateway *gatewayv1.Gateway, transport string, wanted ports.Spec) bool {
	covered := make(map[int]bool)
	for _, listener := range gateway.Spec.Listeners {
		mapped, ok := gatewayTransport(string(listener.Protocol))
		if !ok || mapped != transport {
			continue
		}
		port := int(listener.Port)
		if wanted.Contains(port) {
			covered[port] = true
		}
	}
	return len(covered) == wanted.Count()
}

func protocolTransports(protocol string) ([]string, bool) {
	switch protocol {
	case protocolTCP:
		return []string{protocolTCP}, true
	case protocolUDP:
		return []string{protocolUDP}, true
	case protocolBoth:
		return []string{protocolTCP, protocolUDP}, true
	default:
		return nil, false
	}
}

func resolveGatewayNATTarget(gateway *gatewayv1.Gateway, rule *v1alpha1.NATPolicyRule) (int32, string, error) {
	targetPort := int(rule.Spec.WANPort)
	if rule.Spec.DestinationPort != nil {
		targetPort = int(*rule.Spec.DestinationPort)
	}
	key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
	tcp := gatewayCoversPort(gateway, protocolTCP, targetPort)
	udp := gatewayCoversPort(gateway, protocolUDP, targetPort)
	if !tcp && !udp {
		return 0, "", fmt.Errorf("gateway %s has no supported listener on port %d", key, targetPort)
	}

	switch rule.Spec.Protocol {
	case "":
		switch {
		case tcp && udp:
			return int32(targetPort), protocolBoth, nil
		case udp:
			return int32(targetPort), protocolUDP, nil
		default:
			return int32(targetPort), protocolTCP, nil
		}
	case protocolTCP, protocolUDP:
		if !gatewayCoversPort(gateway, rule.Spec.Protocol, targetPort) {
			return 0, "", fmt.Errorf("gateway %s has no %s listener on port %d", key, rule.Spec.Protocol, targetPort)
		}
		return int32(targetPort), rule.Spec.Protocol, nil
	case protocolBoth:
		if !tcp || !udp {
			return 0, "", fmt.Errorf("gateway %s does not have both TCP and UDP listeners on port %d", key, targetPort)
		}
		return int32(targetPort), protocolBoth, nil
	default:
		return 0, "", fmt.Errorf("unsupported protocol %q", rule.Spec.Protocol)
	}
}

func validateGatewayListenerCoverage(gateway *gatewayv1.Gateway, wanted ports.Spec, protocol string) error {
	transports, ok := protocolTransports(protocol)
	if !ok {
		return fmt.Errorf("unsupported protocol %q", protocol)
	}
	key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
	for _, transport := range transports {
		if !gatewayCoversPorts(gateway, transport, wanted) {
			return fmt.Errorf("gateway %s has no %s listener covering ports %s", key, transport, wanted)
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
