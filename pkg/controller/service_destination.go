package controller

import (
	"context"
	"fmt"
	"strings"

	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/routers"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// servicePortCandidates finds Service ports matching a port name or number.
func servicePortCandidates(service *corev1.Service, selector string) ([]*corev1.ServicePort, bool, error) {
	numeric, numericErr := parseNumericPort(selector)

	var candidates []*corev1.ServicePort
	for i := range service.Spec.Ports {
		sp := &service.Spec.Ports[i]
		if numericErr == nil {
			if int32(sp.Port) == numeric {
				candidates = append(candidates, sp)
			}
		} else if sp.Name == selector {
			candidates = append(candidates, sp)
		}
	}
	if len(candidates) == 0 {
		return nil, numericErr == nil, fmt.Errorf("port %s not found in service %s/%s", selector, service.Namespace, service.Name)
	}
	return candidates, numericErr == nil, nil
}

// selectServicePort resolves a named or numeric Service port using the requested
// forwarding protocol. Numeric selectors may match both TCP and UDP entries on
// the same port; the protocol disambiguates them.
func selectServicePort(service *corev1.Service, selector, requestedProtocol string) (*corev1.ServicePort, error) {
	candidates, _, err := servicePortCandidates(service, selector)
	if err != nil {
		return nil, err
	}

	requested := strings.ToLower(strings.TrimSpace(requestedProtocol))
	if requested == "" {
		requested = protocolTCP
	}

	var preferred []corev1.Protocol
	switch requested {
	case protocolTCP:
		preferred = []corev1.Protocol{corev1.ProtocolTCP}
	case protocolUDP:
		preferred = []corev1.Protocol{corev1.ProtocolUDP}
	case protocolBoth:
		preferred = []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolUDP}
	default:
		return nil, fmt.Errorf("unsupported protocol %q", requestedProtocol)
	}
	for _, protocol := range preferred {
		for _, sp := range candidates {
			if sp.Protocol == protocol {
				return sp, nil
			}
		}
	}
	return nil, fmt.Errorf("service %s/%s has no %s port %s", service.Namespace, service.Name, requested, selector)
}

// resolveServiceDestination resolves the address router rules for a Service
// should forward to.
//
// LoadBalancer services resolve to their ingress IP; NodePort services resolve
// to a node's LAN address, which needs a cluster read, so this is a function on
// the client rather than a pure lookup on the Service object.
//
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
func resolveServiceDestination(ctx context.Context, c client.Client, service *corev1.Service) (destination.Destination, error) {
	resolver := destination.Resolver{Client: c}
	return resolver.ForService(ctx, service)
}

// serviceDestinationIP resolves just the address, yielding "" when none is
// available yet. It suits call sites that already treat a missing address as
// "nothing to do".
func serviceDestinationIP(ctx context.Context, c client.Client, service *corev1.Service) string {
	dest, err := resolveServiceDestination(ctx, c, service)
	if err != nil {
		return ""
	}
	return dest.IP
}

// desiredPortConfigs resolves the forwarding address and builds the desired
// port configurations for a Service without reserving ports.
func desiredPortConfigs(ctx context.Context, c client.Client, service *corev1.Service) ([]routers.PortConfig, error) {
	dest, err := resolveServiceDestination(ctx, c, service)
	if err != nil {
		return nil, err
	}

	portConfigs, err := helpers.BuildPortConfigs(service, dest.IP, config.FilterAnnotation)
	if err != nil {
		return nil, fmt.Errorf("failed to get port configurations: %w", err)
	}
	return portConfigs, nil
}
