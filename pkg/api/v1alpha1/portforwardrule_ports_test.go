package v1alpha1

import (
	"context"
	"testing"

	"unifi-port-forward/pkg/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestExternalPortSpec(t *testing.T) {
	tests := []struct {
		name    string
		value   intstr.IntOrString
		want    string
		wantErr bool
	}{
		{name: "bare number", value: intstr.FromInt32(8080), want: "8080"},
		{name: "numeric string", value: intstr.FromString("8080"), want: "8080"},
		{name: "range", value: intstr.FromString("8000-8100"), want: "8000-8100"},
		{name: "list", value: intstr.FromString("80,443,8000-8100"), want: "80,443,8000-8100"},
		{name: "normalized list", value: intstr.FromString("443,80"), want: "80,443"},

		{name: "zero", value: intstr.FromInt32(0), wantErr: true},
		{name: "above maximum", value: intstr.FromInt32(65536), wantErr: true},
		{name: "empty string", value: intstr.FromString(""), wantErr: true},
		{name: "not a port", value: intstr.FromString("http"), wantErr: true},
		{name: "inverted range", value: intstr.FromString("8100-8000"), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := PortForwardRuleSpec{ExternalPort: tt.value}
			got, err := spec.ExternalPortSpec()

			if tt.wantErr {
				if err == nil {
					t.Fatalf("ExternalPortSpec() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ExternalPortSpec() returned error: %v", err)
			}
			if got.String() != tt.want {
				t.Errorf("ExternalPortSpec() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDestinationPortSpecUnsetIsEmpty(t *testing.T) {
	spec := PortForwardRuleSpec{ExternalPort: intstr.FromInt32(8080)}

	got, err := spec.DestinationPortSpec()
	if err != nil {
		t.Fatalf("DestinationPortSpec() returned error: %v", err)
	}
	if !got.IsEmpty() {
		t.Errorf("DestinationPortSpec() = %q, want empty", got)
	}
}

func TestValidateCreateWithPortRanges(t *testing.T) {
	tests := []struct {
		name            string
		externalPort    intstr.IntOrString
		destinationPort *intstr.IntOrString
		expectError     bool
	}{
		{
			name:            "range forwarded to a matching range",
			externalPort:    intstr.FromString("8000-8100"),
			destinationPort: strPortPtr("9000-9100"),
		},
		{
			name:            "range collapsed onto a single port",
			externalPort:    intstr.FromString("8000-8100"),
			destinationPort: portPtr(9000),
		},
		{
			name:            "list collapsed onto a single port",
			externalPort:    intstr.FromString("80,443"),
			destinationPort: portPtr(8443),
		},
		{
			name:            "counts must line up",
			externalPort:    intstr.FromString("8000-8100"),
			destinationPort: strPortPtr("9000-9050"),
			expectError:     true,
		},
		{
			name:            "external range with a smaller destination list",
			externalPort:    intstr.FromString("8000-8002"),
			destinationPort: strPortPtr("9000,9001"),
			expectError:     true,
		},
		{
			name:            "unparseable external port",
			externalPort:    intstr.FromString("8000-"),
			destinationPort: portPtr(9000),
			expectError:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule := &PortForwardRule{
				Spec: PortForwardRuleSpec{
					ExternalPort:    tt.externalPort,
					Protocol:        "tcp",
					Priority:        100,
					ConflictPolicy:  "warn",
					DestinationIP:   stringPtr("192.168.1.100"),
					DestinationPort: tt.destinationPort,
				},
			}

			errs := rule.ValidateCreate()
			hasError := len(errs) > 0

			if hasError != tt.expectError {
				t.Errorf("ValidateCreate() errors = %v, expected error: %v", errs, tt.expectError)
			}
			if tt.expectError && hasError && errs[0].Type != field.ErrorTypeInvalid {
				t.Errorf("expected an Invalid error, got %s", errs[0].Type)
			}
		})
	}
}

func strPortPtr(spec string) *intstr.IntOrString {
	value := intstr.FromString(spec)
	return &value
}

func TestValidateCrossNamespaceConflictChecksRulesAndServices(t *testing.T) {
	ctx := context.Background()
	rule := func(name, namespace, externalPort, protocol string) *PortForwardRule {
		r := &PortForwardRule{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: PortForwardRuleSpec{
				ExternalPort: intstr.FromString(externalPort),
				Protocol:     protocol,
			},
		}
		return r
	}
	service := func(name, namespace, annotation, protocol string, port int32) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   namespace,
				Annotations: map[string]string{config.FilterAnnotation: annotation},
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Name: "port", Port: port, Protocol: corev1.Protocol(protocol)}},
			},
		}
	}

	tests := []struct {
		name       string
		rule       *PortForwardRule
		objects    []client.Object
		wantErrors int
	}{
		{
			name:       "annotated service conflicts with no port forward rules present",
			rule:       rule("new", "default", "8080", "tcp"),
			objects:    []client.Object{service("web", "default", "8080:port", "TCP", 80)},
			wantErrors: 1,
		},
		{
			name:       "service range overlaps rule port",
			rule:       rule("new", "default", "8050", "tcp"),
			objects:    []client.Object{service("game", "default", "8000-8100:port", "TCP", 8000)},
			wantErrors: 1,
		},
		{
			name:       "service UDP does not conflict with TCP rule",
			rule:       rule("new", "default", "53", "tcp"),
			objects:    []client.Object{service("dns", "default", "53:port", "UDP", 53)},
			wantErrors: 0,
		},
		{
			name:       "protocol both overlaps service transport",
			rule:       rule("new", "default", "53", "both"),
			objects:    []client.Object{service("dns", "default", "53:port", "UDP", 53)},
			wantErrors: 1,
		},
		{
			name:       "cross namespace service conflicts",
			rule:       rule("new", "default", "8080", "tcp"),
			objects:    []client.Object{service("web", "other", "8080:port", "TCP", 80)},
			wantErrors: 1,
		},
		{
			name:       "legacy annotation is ignored",
			rule:       rule("new", "default", "8080", "tcp"),
			objects:    []client.Object{&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "default", Annotations: map[string]string{"port-forwarder.unifi.com/external-port": "8080"}}}},
			wantErrors: 0,
		},
		{
			name:       "existing port forward rule overlaps",
			rule:       rule("new", "default", "8080", "tcp"),
			objects:    []client.Object{rule("existing", "default", "8080", "tcp")},
			wantErrors: 1,
		},
		{
			name: "one service with two conflicting mappings reports once",
			rule: rule("new", "default", "8080,9090", "tcp"),
			objects: []client.Object{&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: "multi", Namespace: "default",
					Annotations: map[string]string{config.FilterAnnotation: "8080:http,9090:https"},
				},
				Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
					{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP},
					{Name: "https", Port: 443, Protocol: corev1.ProtocolTCP},
				}},
			}},
			wantErrors: 1,
		},
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()
			errs := tt.rule.ValidateCrossNamespacePortConflict(ctx, c)
			if len(errs) != tt.wantErrors {
				t.Fatalf("got %d errors, want %d: %v", len(errs), tt.wantErrors, errs)
			}
			for _, err := range errs {
				if err.Type != field.ErrorTypeForbidden {
					t.Errorf("error type = %s, want Forbidden", err.Type)
				}
			}
		})
	}
}
