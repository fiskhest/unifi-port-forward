package utils

import (
	"context"
	"strings"

	"unifi-port-forward/pkg/config"

	ctrlruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/controller-runtime/pkg/client"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// ExtractServiceKeyFromRuleName extracts the namespace/name prefix of a
// controller-managed rule name ("namespace/service:port").
func ExtractServiceKeyFromRuleName(ruleName string) string {
	servicePart, _, _ := strings.Cut(ruleName, ":")
	return strings.TrimSpace(servicePart)
}

// createUncachedClient creates a new uncached client to overcome CRD discovery issues
func createUncachedClient(restConfig *rest.Config, scheme *ctrlruntime.Scheme) (client.Client, error) {
	return client.New(restConfig, client.Options{Scheme: scheme})
}

// IsPortForwardRuleCRDAvailable checks if a PortForwardRule CRD is available for the given service
func IsPortForwardRuleCRDAvailable(ctx context.Context, restConfig *rest.Config, scheme *ctrlruntime.Scheme) bool {
	return isCRDAvailable(ctx, restConfig, scheme, "IsPortForwardRuleCRDAvailable", config.PortForwardRulesCRDName)
}

// IsNATPolicyRuleCRDAvailable checks if the NATPolicyRule CRD is established.
func IsNATPolicyRuleCRDAvailable(ctx context.Context, restConfig *rest.Config, scheme *ctrlruntime.Scheme) bool {
	return isCRDAvailable(ctx, restConfig, scheme, "IsNATPolicyRuleCRDAvailable", config.NATPolicyRulesCRDName)
}

func isCRDAvailable(ctx context.Context, restConfig *rest.Config, scheme *ctrlruntime.Scheme, functionName, crdName string) bool {
	logger := ctrllog.FromContext(ctx).WithValues("function", functionName)

	logger.V(1).Info("Checking CRD availability", "crd_name", crdName)

	uncachedClient, err := createUncachedClient(restConfig, scheme)
	if err != nil {
		logger.Error(err, "failed to create uncached client", "crd_name", crdName)
		return false
	}

	// We need to check if the CRD exists and is established
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err = uncachedClient.Get(ctx, client.ObjectKey{Name: crdName}, crd)
	if err != nil {
		return false
	}

	// Check if CRD is established and has accepted names
	return len(crd.Status.AcceptedNames.Kind) > 0
}
