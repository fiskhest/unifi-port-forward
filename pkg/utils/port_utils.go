package utils

import (
	"fmt"
	"strings"
	"sync"

	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"
)

// Port conflict detection and tracking.
//
// Tracking is per individual port and transport protocol rather than per spec:
// a rule claiming 8000-8100 marks all 101 ports for its protocol(s). That way
// a later rule asking for 8050 - or for an overlapping range - is caught by a
// plain map lookup, with no interval arithmetic at the call site.
var (
	usedExternalPorts = make(map[portClaim]string) // port+protocol -> serviceKey
	portMutex         sync.RWMutex
)

type portClaim struct {
	port     int
	protocol string
}

// claimProtocols returns the transport protocols a router protocol claims.
// Empty or combined values claim both transports conservatively.
func claimProtocols(protocol string) []string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "tcp":
		return []string{"tcp"}
	case "udp":
		return []string{"udp"}
	default:
		return []string{"tcp", "udp"}
	}
}

func configClaims(configs []routers.PortConfig) (map[portClaim]bool, error) {
	claims := make(map[portClaim]bool)
	for _, cfg := range configs {
		if cfg.DstPort.IsEmpty() {
			continue
		}
		for _, port := range cfg.DstPort.All() {
			for _, protocol := range claimProtocols(cfg.Protocol) {
				claims[portClaim{port: port, protocol: protocol}] = true
			}
		}
	}
	return claims, nil
}

// CheckPortConflict checks if any of the external ports are already used by another service.
// It is protocol-conservative: a conflict is reported if any protocol for the port is claimed.
func CheckPortConflict(externalPorts ports.Spec, serviceKey string) error {
	portMutex.RLock()
	defer portMutex.RUnlock()

	for _, port := range externalPorts.All() {
		for _, protocol := range []string{"tcp", "udp"} {
			if existingService, exists := usedExternalPorts[portClaim{port: port, protocol: protocol}]; exists && existingService != serviceKey {
				return fmt.Errorf("external port %d/%s already used by service %s", port, protocol, existingService)
			}
		}
	}
	return nil
}

// ClearPortConflictTracking clears all port tracking (for testing only)
// This function should NOT be used in production code
func ClearPortConflictTracking() {
	portMutex.Lock()
	defer portMutex.Unlock()
	usedExternalPorts = make(map[portClaim]string)
}

// UnmarkPortsForService removes all external ports used by a specific service.
// This is useful for bulk cleanup during service deletion.
func UnmarkPortsForService(serviceKey string) {
	portMutex.Lock()
	defer portMutex.Unlock()

	for claim, svc := range usedExternalPorts {
		if svc == serviceKey {
			delete(usedExternalPorts, claim)
		}
	}
}

// HasReservedPorts reports whether the service currently owns any reserved ports.
func HasReservedPorts(serviceKey string) bool {
	portMutex.RLock()
	defer portMutex.RUnlock()

	for _, svc := range usedExternalPorts {
		if svc == serviceKey {
			return true
		}
	}
	return false
}

// ReservePorts atomically checks and marks every external port/protocol claimed by
// configs for serviceKey. Either all claims are reserved or none are.
func ReservePorts(configs []routers.PortConfig, serviceKey string) error {
	portMutex.Lock()
	defer portMutex.Unlock()

	claims, err := configClaims(configs)
	if err != nil {
		return err
	}
	for claim := range claims {
		if existingService, exists := usedExternalPorts[claim]; exists && existingService != serviceKey {
			return fmt.Errorf("external port %d/%s already used by service %s", claim.port, claim.protocol, existingService)
		}
	}
	for claim := range claims {
		usedExternalPorts[claim] = serviceKey
	}
	return nil
}

// ReplacePortClaims atomically replaces all tracked port claims for serviceKey
// with the claims derived from configs.
func ReplacePortClaims(configs []routers.PortConfig, serviceKey string) error {
	portMutex.Lock()
	defer portMutex.Unlock()

	claims, err := configClaims(configs)
	if err != nil {
		return err
	}
	for claim := range claims {
		if existingService, exists := usedExternalPorts[claim]; exists && existingService != serviceKey {
			return fmt.Errorf("external port %d/%s already used by service %s", claim.port, claim.protocol, existingService)
		}
	}
	for claim, svc := range usedExternalPorts {
		if svc == serviceKey {
			delete(usedExternalPorts, claim)
		}
	}
	for claim := range claims {
		usedExternalPorts[claim] = serviceKey
	}
	return nil
}
