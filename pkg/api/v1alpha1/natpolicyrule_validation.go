package v1alpha1

import (
	"fmt"
	"net"

	"unifi-port-forward/pkg/natpolicy"

	"k8s.io/apimachinery/pkg/util/validation/field"
)

// ValidateNATPolicyRule validates the locally checkable fields of a NAT policy.
// Service existence and target resolution require a client and are done by the
// reconciler.
func ValidateNATPolicyRule(rule *NATPolicyRule) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	if rule.Spec.WANInterface == "" {
		allErrs = append(allErrs, field.Required(specPath.Child("wanInterface"), "WAN interface name must be specified"))
	}
	if rule.Spec.WANPort < 1 || rule.Spec.WANPort > 65535 {
		allErrs = append(allErrs, field.Invalid(specPath.Child("wanPort"), rule.Spec.WANPort, "must be between 1 and 65535"))
	}

	hasServiceRef := rule.Spec.ServiceRef != nil
	hasGatewayRef := rule.Spec.GatewayRef != nil
	hasDestinationIP := rule.Spec.DestinationIP != nil
	hasDestinationPort := rule.Spec.DestinationPort != nil
	hasExplicitDestination := hasDestinationIP && hasDestinationPort

	if hasServiceRef && (hasGatewayRef || hasDestinationIP || hasDestinationPort) {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("serviceRef"), "serviceRef cannot be combined with gatewayRef, destinationIP or destinationPort"))
	}
	if hasGatewayRef && hasDestinationIP {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("destinationIP"), "destinationIP cannot be specified when gatewayRef is specified"))
	}
	if hasGatewayRef && hasServiceRef {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("gatewayRef"), "gatewayRef cannot be combined with serviceRef"))
	}
	if !hasServiceRef && !hasGatewayRef && !hasExplicitDestination {
		allErrs = append(allErrs, field.Required(specPath, "either serviceRef, gatewayRef or both destinationIP and destinationPort must be specified"))
	}
	if !hasServiceRef && !hasGatewayRef && hasDestinationIP != hasDestinationPort {
		allErrs = append(allErrs, field.Required(specPath, "destinationIP and destinationPort must be specified together"))
	}

	if rule.Spec.Protocol != "" {
		switch rule.Spec.Protocol {
		case natpolicy.ProtocolTCP, natpolicy.ProtocolUDP, natpolicy.ProtocolBoth:
		default:
			allErrs = append(allErrs, field.NotSupported(specPath.Child("protocol"), rule.Spec.Protocol,
				[]string{natpolicy.ProtocolTCP, natpolicy.ProtocolUDP, natpolicy.ProtocolBoth}))
		}
	}

	if hasGatewayRef {
		allErrs = append(allErrs, validateGatewayReference(rule.Spec.GatewayRef, specPath.Child("gatewayRef"))...)
	}
	if hasDestinationPort && (*rule.Spec.DestinationPort < 1 || *rule.Spec.DestinationPort > 65535) {
		allErrs = append(allErrs, field.Invalid(specPath.Child("destinationPort"), *rule.Spec.DestinationPort, "must be between 1 and 65535"))
	}

	if !hasServiceRef && !hasGatewayRef && hasExplicitDestination {
		if rule.Spec.Protocol == "" {
			allErrs = append(allErrs, field.Required(specPath.Child("protocol"), "protocol is required with an explicit destination"))
		}
		if ip := net.ParseIP(*rule.Spec.DestinationIP); ip == nil || ip.To4() == nil {
			allErrs = append(allErrs, field.Invalid(specPath.Child("destinationIP"), *rule.Spec.DestinationIP, "must be a valid IPv4 address"))
		}
	}

	if hasServiceRef {
		ref := rule.Spec.ServiceRef
		if !isValidDNSName(ref.Name) {
			allErrs = append(allErrs, field.Invalid(specPath.Child("serviceRef", "name"), ref.Name, "service name must be a valid DNS name"))
		}
		if ref.Namespace != nil && !isValidDNSName(*ref.Namespace) {
			allErrs = append(allErrs, field.Invalid(specPath.Child("serviceRef", "namespace"), *ref.Namespace, "namespace must be a valid DNS name"))
		}
		if ref.Port == "" {
			allErrs = append(allErrs, field.Required(specPath.Child("serviceRef", "port"), "service port must be specified"))
		}
		if rule.Spec.Protocol == natpolicy.ProtocolBoth && ref.Port != "" {
			// A named port identifies one protocol. Numeric ports can address
			// both protocol entries, which is checked at resolution time.
			if _, err := parseServicePortNumber(ref.Port); err != nil {
				allErrs = append(allErrs, field.Invalid(specPath.Child("protocol"), rule.Spec.Protocol,
					fmt.Sprintf("protocol both requires a numeric serviceRef.port: %v", err)))
			}
		}
	}

	if rule.Spec.Description != "" && len(rule.Spec.Description) > 128 {
		allErrs = append(allErrs, field.TooLong(specPath.Child("description"), rule.Spec.Description, 128))
	}
	if _, err := natpolicy.GenerateDescription(rule.Spec.Description, rule.Namespace, rule.Name); err != nil {
		allErrs = append(allErrs, field.Invalid(specPath.Child("description"), rule.Spec.Description, err.Error()))
	}

	if rule.Spec.RuleIndex != nil && *rule.Spec.RuleIndex < 0 {
		allErrs = append(allErrs, field.Invalid(specPath.Child("ruleIndex"), *rule.Spec.RuleIndex, "must not be negative"))
	}

	return allErrs
}

func parseServicePortNumber(value string) (int32, error) {
	var port int32
	if _, err := fmt.Sscanf(value, "%d", &port); err != nil || fmt.Sprintf("%d", port) != value {
		return 0, fmt.Errorf("%q is not a numeric port", value)
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("port %d out of range", port)
	}
	return port, nil
}
