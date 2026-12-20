package destination

import (
	"fmt"
	"net"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ForGateway resolves the address to forward to for a Gateway API Gateway.
//
// The dst-ip annotation wins. Otherwise the first valid IPv4 IPAddress in
// Gateway.status.addresses is used, matching the order reported by the Gateway
// controller. IPv6 and hostname entries are ignored.
func (r *Resolver) ForGateway(gateway *gatewayv1.Gateway) (Destination, error) {
	return r.ForGatewayWithAddress(gateway, "")
}

// ForGatewayWithAddress resolves the Gateway address with an optional rule-level
// pin. A non-empty address overrides both the Gateway annotation and status.
func (r *Resolver) ForGatewayWithAddress(gateway *gatewayv1.Gateway, address string) (Destination, error) {
	if gateway == nil {
		return Destination{}, fmt.Errorf("gateway is nil")
	}
	key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)

	if address != "" {
		if !isIPv4(address) {
			return Destination{}, fmt.Errorf("gateway %s pinned address %q is not a valid IPv4 address", key, address)
		}
		return Destination{IP: address, Source: SourceGatewayPin}, nil
	}

	if ip, ok := gateway.Annotations[IPAnnotation]; ok && ip != "" {
		if !isIPv4(ip) {
			return Destination{}, fmt.Errorf("gateway %s annotation %s=%q is not a valid IPv4 address", key, IPAnnotation, ip)
		}
		return Destination{IP: ip, Source: SourceAnnotation}, nil
	}

	if len(gateway.Status.Addresses) == 0 {
		return Destination{}, fmt.Errorf("gateway %s has no addresses in status", key)
	}

	var ipv4s []string
	var other []string
	seen := make(map[string]bool)
	for _, addr := range gateway.Status.Addresses {
		typ := gatewayv1.IPAddressType
		if addr.Type != nil {
			typ = *addr.Type
		}
		if typ != gatewayv1.IPAddressType {
			other = append(other, fmt.Sprintf("%s=%q", typ, addr.Value))
			continue
		}
		if isIPv4(addr.Value) {
			if !seen[addr.Value] {
				seen[addr.Value] = true
				ipv4s = append(ipv4s, addr.Value)
			}
			continue
		}
		other = append(other, fmt.Sprintf("%s=%q", typ, addr.Value))
	}

	if len(ipv4s) == 0 {
		if len(other) > 0 {
			return Destination{}, fmt.Errorf("gateway %s has no usable IPv4 status address (found %s)", key, strings.Join(other, ", "))
		}
		return Destination{}, fmt.Errorf("gateway %s has no usable IPv4 status address", key)
	}

	dest := Destination{IP: ipv4s[0], Source: SourceGateway}
	if len(ipv4s) > 1 {
		dest.Warning = fmt.Sprintf("gateway %s has multiple IPv4 addresses (%s); using %s (first in status order)",
			key, strings.Join(ipv4s, ", "), ipv4s[0])
	}
	return dest, nil
}

func isIPv4(value string) bool {
	ip := net.ParseIP(value)
	return ip != nil && ip.To4() != nil
}
