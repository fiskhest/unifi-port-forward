package helpers

import (
	"context"

	"unifi-port-forward/pkg/routers"
	"unifi-port-forward/pkg/utils"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

// BuildPortConfigs creates desired PortConfigs without reserving external ports
func BuildPortConfigs(service *v1.Service, destIP string, annotationKey string) ([]routers.PortConfig, error) {
	return utils.BuildPortConfigs(service, destIP, annotationKey)
}

// ReservePorts atomically checks and marks external ports for a service
func ReservePorts(configs []routers.PortConfig, serviceKey string) error {
	return utils.ReservePorts(configs, serviceKey)
}

// ReplacePortClaims atomically replaces the tracked port claims for a service.
func ReplacePortClaims(configs []routers.PortConfig, serviceKey string) error {
	return utils.ReplacePortClaims(configs, serviceKey)
}

// HasReservedPorts reports whether a service currently owns tracked port claims.
func HasReservedPorts(serviceKey string) bool {
	return utils.HasReservedPorts(serviceKey)
}

// ClearPortConflictTracking clears all port tracking using utils package.
// This function should NOT be used in production code.
func ClearPortConflictTracking() {
	utils.ClearPortConflictTracking()
}

// GetPortNameByNumber returns the port name for a given port number using utils package.
func GetPortNameByNumber(service *v1.Service, portNumber int) string {
	return utils.GetPortNameByNumber(service, portNumber)
}

// ExtractServiceKeyFromRuleName extracts service key from rule name using utils package.
func ExtractServiceKeyFromRuleName(ruleName string) string {
	return utils.ExtractServiceKeyFromRuleName(ruleName)
}

// UnmarkPortsForService removes all port tracking for a specific service using utils package.
func UnmarkPortsForService(serviceKey string) {
	utils.UnmarkPortsForService(serviceKey)
}

// IsPortForwardRuleCRDAvailable checks if a PortForwardRule CRD is available using utils package.
func IsPortForwardRuleCRDAvailable(ctx context.Context, restConfig *rest.Config, scheme *runtime.Scheme) bool {
	return utils.IsPortForwardRuleCRDAvailable(ctx, restConfig, scheme)
}

// IsNATPolicyRuleCRDAvailable checks if the NATPolicyRule CRD is established.
func IsNATPolicyRuleCRDAvailable(ctx context.Context, restConfig *rest.Config, scheme *runtime.Scheme) bool {
	return utils.IsNATPolicyRuleCRDAvailable(ctx, restConfig, scheme)
}
