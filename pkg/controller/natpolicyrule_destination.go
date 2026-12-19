package controller

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/pkg/natpolicy"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type natResolutionError struct {
	definitive bool
	err        error
}

func (e *natResolutionError) Error() string { return e.err.Error() }
func (e *natResolutionError) Unwrap() error { return e.err }

func definitiveResolutionError(format string, args ...any) error {
	return &natResolutionError{definitive: true, err: fmt.Errorf(format, args...)}
}

func transientResolutionError(err error) error {
	return &natResolutionError{definitive: false, err: err}
}

func isDefinitiveResolutionError(err error) bool {
	if resErr, ok := err.(*natResolutionError); ok {
		return resErr.definitive
	}
	return false
}

type resolvedNATTarget struct {
	IP            string
	Port          int32
	Protocol      string
	ServiceStatus *v1alpha1.ServiceStatus
	GatewayStatus *v1alpha1.GatewayStatus
}

func (r *NATPolicyRuleReconciler) resolveNATTarget(ctx context.Context, rule *v1alpha1.NATPolicyRule) (resolvedNATTarget, error) {
	if rule.Spec.GatewayRef != nil {
		gateway, dest, err := resolveGatewayRef(ctx, r.Client, rule.Spec.GatewayRef, rule.Namespace)
		if err != nil {
			return resolvedNATTarget{}, err
		}
		port, protocol, err := resolveGatewayNATTarget(gateway, rule)
		if err != nil {
			return resolvedNATTarget{}, gatewayTargetUnavailable("%v", err)
		}
		return resolvedNATTarget{
			IP:       dest.IP,
			Port:     port,
			Protocol: protocol,
			GatewayStatus: &v1alpha1.GatewayStatus{
				Name:             gateway.Name,
				Namespace:        gateway.Namespace,
				Address:          dest.IP,
				DestinationPorts: strconv.Itoa(int(port)),
				Message:          dest.Warning,
			},
		}, nil
	}

	if rule.Spec.ServiceRef == nil {
		if rule.Spec.DestinationIP == nil || rule.Spec.DestinationPort == nil || rule.Spec.Protocol == "" {
			return resolvedNATTarget{}, definitiveResolutionError("explicit destination requires destinationIP, destinationPort and protocol")
		}
		return resolvedNATTarget{
			IP:       *rule.Spec.DestinationIP,
			Port:     *rule.Spec.DestinationPort,
			Protocol: rule.Spec.Protocol,
		}, nil
	}

	namespace := rule.Namespace
	if rule.Spec.ServiceRef.Namespace != nil {
		namespace = *rule.Spec.ServiceRef.Namespace
	}

	var service corev1.Service
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: rule.Spec.ServiceRef.Name}, &service); err != nil {
		if apierrors.IsNotFound(err) {
			return resolvedNATTarget{}, definitiveResolutionError("service %s/%s not found", namespace, rule.Spec.ServiceRef.Name)
		}
		return resolvedNATTarget{}, transientResolutionError(fmt.Errorf("reading service %s/%s: %w", namespace, rule.Spec.ServiceRef.Name, err))
	}

	resolver := destination.Resolver{Client: r.Client}
	dest, err := resolver.ForService(ctx, &service)
	if err != nil {
		if destination.IsClientError(err) {
			return resolvedNATTarget{}, transientResolutionError(err)
		}
		return resolvedNATTarget{}, &natResolutionError{definitive: true, err: err}
	}
	if ip := net.ParseIP(dest.IP); ip == nil || ip.To4() == nil {
		return resolvedNATTarget{}, definitiveResolutionError("service %s/%s resolved to non-IPv4 address %q", service.Namespace, service.Name, dest.IP)
	}

	port, protocol, err := resolveServiceTarget(&service, rule.Spec.ServiceRef.Port, rule.Spec.Protocol)
	if err != nil {
		return resolvedNATTarget{}, err
	}

	return resolvedNATTarget{
		IP:       dest.IP,
		Port:     port,
		Protocol: protocol,
		ServiceStatus: &v1alpha1.ServiceStatus{
			Name:           service.Name,
			Namespace:      service.Namespace,
			LoadBalancerIP: dest.IP,
			ServicePort:    port,
			ServicePorts:   strconv.Itoa(int(port)),
		},
	}, nil
}

func resolveServiceTarget(service *corev1.Service, selector, requestedProtocol string) (int32, string, error) {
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
		return 0, "", definitiveResolutionError("port %s not found in service %s/%s", selector, service.Namespace, service.Name)
	}

	for _, sp := range candidates {
		if sp.Protocol != corev1.ProtocolTCP && sp.Protocol != corev1.ProtocolUDP {
			return 0, "", definitiveResolutionError("service port %s uses unsupported protocol %s", selector, sp.Protocol)
		}
	}

	if numericErr != nil {
		// A named port identifies one protocol.
		sp := candidates[0]
		proto := strings.ToLower(string(sp.Protocol))
		if requestedProtocol != "" && requestedProtocol != proto {
			return 0, "", definitiveResolutionError("protocol %s does not match service port %s (%s)", requestedProtocol, selector, proto)
		}
		port, err := internalServicePort(service, sp)
		if err != nil {
			return 0, "", err
		}
		return port, proto, nil
	}

	if requestedProtocol == natpolicy.ProtocolTCP || requestedProtocol == natpolicy.ProtocolUDP {
		for _, sp := range candidates {
			if strings.ToLower(string(sp.Protocol)) == requestedProtocol {
				port, err := internalServicePort(service, sp)
				if err != nil {
					return 0, "", err
				}
				return port, requestedProtocol, nil
			}
		}
		return 0, "", definitiveResolutionError("service %s/%s has no %s port %s", service.Namespace, service.Name, requestedProtocol, selector)
	}

	var tcpPort, udpPort *corev1.ServicePort
	for _, sp := range candidates {
		switch sp.Protocol {
		case corev1.ProtocolTCP:
			tcpPort = sp
		case corev1.ProtocolUDP:
			udpPort = sp
		}
	}

	if requestedProtocol == natpolicy.ProtocolBoth {
		if tcpPort == nil || udpPort == nil {
			return 0, "", definitiveResolutionError("protocol both requires TCP and UDP entries for service port %s", selector)
		}
		tcpTarget, err := internalServicePort(service, tcpPort)
		if err != nil {
			return 0, "", err
		}
		udpTarget, err := internalServicePort(service, udpPort)
		if err != nil {
			return 0, "", err
		}
		if tcpTarget != udpTarget {
			return 0, "", definitiveResolutionError("protocol both requires identical TCP and UDP targets; TCP targets %d and UDP targets %d", tcpTarget, udpTarget)
		}
		return tcpTarget, natpolicy.ProtocolBoth, nil
	}

	if tcpPort != nil && udpPort == nil {
		port, err := internalServicePort(service, tcpPort)
		return port, natpolicy.ProtocolTCP, err
	}
	if udpPort != nil && tcpPort == nil {
		port, err := internalServicePort(service, udpPort)
		return port, natpolicy.ProtocolUDP, err
	}

	tcpTarget, err := internalServicePort(service, tcpPort)
	if err != nil {
		return 0, "", err
	}
	udpTarget, err := internalServicePort(service, udpPort)
	if err != nil {
		return 0, "", err
	}
	if tcpTarget == udpTarget {
		return tcpTarget, natpolicy.ProtocolBoth, nil
	}
	return 0, "", definitiveResolutionError("service port %s is exposed for both TCP and UDP with different targets; specify protocol tcp or udp", selector)
}

func internalServicePort(service *corev1.Service, sp *corev1.ServicePort) (int32, error) {
	if service.Spec.Type == corev1.ServiceTypeNodePort {
		if sp.NodePort == 0 {
			return 0, definitiveResolutionError("port %s of NodePort service %s/%s has no nodePort allocated yet", sp.Name, service.Namespace, service.Name)
		}
		return sp.NodePort, nil
	}
	return sp.Port, nil
}

func parseNumericPort(value string) (int32, error) {
	port, err := strconv.ParseInt(value, 10, 32)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("not a numeric port")
	}
	return int32(port), nil
}
