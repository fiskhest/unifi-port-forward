package controller

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/destination"
	"unifi-port-forward/testutils"
)

func TestGatewayReconcilerResolveGatewayAddressUsesSharedResolver(t *testing.T) {
	ipType := gatewayv1.IPAddressType
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "gw",
			Namespace:   "infra",
			Annotations: map[string]string{destination.IPAnnotation: "10.0.0.9"},
		},
		Status: gatewayv1.GatewayStatus{
			Addresses: []gatewayv1.GatewayStatusAddress{{Type: &ipType, Value: "192.168.1.50"}},
		},
	}
	got, err := (&GatewayReconciler{}).resolveGatewayAddress(context.Background(), gw)
	if err != nil {
		t.Fatal(err)
	}
	if got != "10.0.0.9" {
		t.Fatalf("got %q, want annotation address 10.0.0.9", got)
	}
}

func TestParseGatewayMappingAnnotation(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []string // "PROTOCOL:portspec" per mapping, in order
		wantErr bool
	}{
		{
			name:  "single mapping",
			input: "TCP:80",
			want:  []string{"TCP:80"},
		},
		{
			name:  "several mappings",
			input: "TCP:80,UDP:53",
			want:  []string{"TCP:80", "UDP:53"},
		},
		{
			name:  "range",
			input: "UDP:50000-50100",
			want:  []string{"UDP:50000-50100"},
		},
		{
			name:  "repeated protocol yields one mapping per entry",
			input: "TCP:80,TCP:443",
			want:  []string{"TCP:80", "TCP:443"},
		},
		{
			name:  "lowercase protocol is normalized",
			input: "tcp:8000-8100",
			want:  []string{"TCP:8000-8100"},
		},
		{
			name:  "whitespace tolerated",
			input: " TCP : 80 , UDP : 53 ",
			want:  []string{"TCP:80", "UDP:53"},
		},
		{
			name:  "TLS maps to TCP",
			input: "TLS:443",
			want:  []string{"TLS:443"},
		},

		{name: "empty", input: "", wantErr: true},
		{name: "unsupported protocol", input: "SCTP:80", wantErr: true},
		{name: "missing port", input: "TCP", wantErr: true},
		{name: "port out of range", input: "TCP:70000", wantErr: true},
		{name: "inverted range", input: "TCP:8100-8000", wantErr: true},
		{name: "not a port", input: "TCP:http", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mappings, err := parseGatewayMappingAnnotation(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseGatewayMappingAnnotation(%q) = %+v, want error", tt.input, mappings)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGatewayMappingAnnotation(%q) returned error: %v", tt.input, err)
			}

			if len(mappings) != len(tt.want) {
				t.Fatalf("got %d mappings, want %d: %+v", len(mappings), len(tt.want), mappings)
			}
			for i, mapping := range mappings {
				got := mapping.Protocol + ":" + mapping.Ports.String()
				if got != tt.want[i] {
					t.Errorf("mapping %d = %q, want %q", i, got, tt.want[i])
				}
			}
		})
	}
}

type gatewayTestEnv struct {
	client     client.Client
	reconciler *GatewayReconciler
	router     *testutils.MockRouter
}

func newGatewayTestEnv(t *testing.T, gw *gatewayv1.Gateway) *gatewayTestEnv {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).Build()
	router := testutils.NewMockRouter()
	return &gatewayTestEnv{
		client: fakeClient,
		reconciler: &GatewayReconciler{
			Client:          fakeClient,
			Scheme:          scheme,
			Router:          router,
			Recorder:        record.NewFakeRecorder(10),
			RouterMutations: NewRouterMutationLock(),
		},
		router: router,
	}
}

func (e *gatewayTestEnv) reconcile(t *testing.T, gw *gatewayv1.Gateway) {
	t.Helper()
	if _, err := e.reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name},
	}); err != nil {
		t.Fatalf("reconcile %s/%s: %v", gw.Namespace, gw.Name, err)
	}
}

func (e *gatewayTestEnv) reconcileCreated(t *testing.T, gw *gatewayv1.Gateway) {
	t.Helper()
	e.reconcile(t, gw) // finalizer
	e.reconcile(t, gw) // rules
}

func testGatewayForReconcile(name string, annotations map[string]string) *gatewayv1.Gateway {
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[destination.IPAnnotation] = "192.168.27.130"
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "e2e-noop",
		},
	}
}

func TestGatewayReconcilerDeleteRemovesRouterRules(t *testing.T) {
	gw := testGatewayForReconcile("e2e-gw", map[string]string{
		config.FilterAnnotation: "TCP:39110",
	})
	env := newGatewayTestEnv(t, gw)
	env.reconcileCreated(t, gw)

	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Name != "gateway/default/e2e-gw:tcp-39110" {
		t.Fatalf("unexpected router rules: %+v", rules)
	}

	ctx := context.Background()
	current := &gatewayv1.Gateway{}
	if err := env.client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "e2e-gw"}, current); err != nil {
		t.Fatal(err)
	}
	if err := env.client.Delete(ctx, current); err != nil {
		t.Fatal(err)
	}
	env.reconcile(t, gw)
	if got := env.router.GetPortForwardCount(); got != 0 {
		t.Fatalf("router rules left after Gateway deletion: %d", got)
	}
	if err := env.client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "e2e-gw"}, &gatewayv1.Gateway{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Gateway still exists after finalizer removal: %v", err)
	}
}

func TestGatewayReconcilerRangeExpandsPerPort(t *testing.T) {
	gw := testGatewayForReconcile("range-gw", map[string]string{
		config.FilterAnnotation: "TCP:39120-39121",
	})
	env := newGatewayTestEnv(t, gw)
	env.reconcileCreated(t, gw)

	rules := env.router.GetPortForwardRules()
	if len(rules) != 2 {
		t.Fatalf("expected 2 per-port rules, got %d: %+v", len(rules), rules)
	}
	for i, port := range []string{"39120", "39121"} {
		if rules[i].DstPort != port || rules[i].FwdPort != port {
			t.Errorf("rule %d ports = %s -> %s, want %s -> %s", i, rules[i].DstPort, rules[i].FwdPort, port, port)
		}
		if want := "gateway/default/range-gw:tcp-" + port; rules[i].Name != want {
			t.Errorf("rule %d name = %q, want %q", i, rules[i].Name, want)
		}
	}
}

func TestGatewayReconcilerUpdateRemovesStaleRulesAndAnnotationRemovalCleansUp(t *testing.T) {
	gw := testGatewayForReconcile("update-gw", map[string]string{
		config.FilterAnnotation: "TCP:39130-39131",
	})
	env := newGatewayTestEnv(t, gw)
	env.reconcileCreated(t, gw)

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: "update-gw"}
	current := &gatewayv1.Gateway{}
	if err := env.client.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	current.Annotations[config.FilterAnnotation] = "TCP:39130"
	if err := env.client.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	env.reconcile(t, gw)

	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Name != "gateway/default/update-gw:tcp-39130" {
		t.Fatalf("stale rule not removed on mapping update: %+v", rules)
	}

	if err := env.client.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	delete(current.Annotations, config.FilterAnnotation)
	if err := env.client.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	env.reconcile(t, gw)
	if got := env.router.GetPortForwardCount(); got != 0 {
		t.Fatalf("router rules left after annotation removal: %d", got)
	}
	if err := env.client.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	if len(current.Finalizers) != 0 {
		t.Fatalf("finalizers left after annotation removal: %v", current.Finalizers)
	}
}

func TestGatewayReconcilerAllowsSamePortForTCPAndUDP(t *testing.T) {
	gw := testGatewayForReconcile("both-gw", map[string]string{
		config.FilterAnnotation: "TCP:39140,UDP:39140",
	})
	env := newGatewayTestEnv(t, gw)
	env.reconcileCreated(t, gw)

	rules := env.router.GetPortForwardRules()
	if len(rules) != 2 {
		t.Fatalf("expected tcp and udp rules on the same port, got %d: %+v", len(rules), rules)
	}
	byProtocol := map[string]string{}
	for _, rule := range rules {
		byProtocol[rule.Proto] = rule.Name
	}
	if byProtocol["tcp"] != "gateway/default/both-gw:tcp-39140" || byProtocol["udp"] != "gateway/default/both-gw:udp-39140" {
		t.Fatalf("unexpected protocol rules: %+v", rules)
	}
}

func TestGatewayReconcilerDedupesProtocolAliasesOnSamePort(t *testing.T) {
	gw := testGatewayForReconcile("alias-gw", map[string]string{
		config.FilterAnnotation: "TCP:39150,HTTP:39150",
	})
	env := newGatewayTestEnv(t, gw)
	env.reconcileCreated(t, gw)

	rules := env.router.GetPortForwardRules()
	if len(rules) != 1 || rules[0].Name != "gateway/default/alias-gw:tcp-39150" || rules[0].Proto != "tcp" {
		t.Fatalf("protocol aliases on the same port should produce one rule, got %+v", rules)
	}

	updates := env.router.GetCallCount("UpdatePort")
	env.reconcile(t, gw)
	if got := env.router.GetCallCount("UpdatePort"); got != updates {
		t.Fatalf("reconcile should be stable across protocol aliases, UpdatePort calls %d -> %d", updates, got)
	}
	if rules := env.router.GetPortForwardRules(); len(rules) != 1 || rules[0].Name != "gateway/default/alias-gw:tcp-39150" {
		t.Fatalf("rule churned across reconciles: %+v", rules)
	}
}

type deletingGatewayClient struct {
	client.Client
	gateway *gatewayv1.Gateway
}

func (c *deletingGatewayClient) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	c.gateway.DeepCopyInto(obj.(*gatewayv1.Gateway))
	return nil
}

func TestGatewayReconcilerDeletingWithoutFinalizerIsNoop(t *testing.T) {
	gw := testGatewayForReconcile("deleting-gw", map[string]string{
		config.FilterAnnotation: "TCP:39160",
	})
	env := newGatewayTestEnv(t, gw)
	deleting := gw.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	env.reconciler.Client = &deletingGatewayClient{Client: env.client, gateway: deleting}

	result, err := env.reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name},
	})
	if err != nil {
		t.Fatalf("deleting Gateway without finalizer should be a noop, got %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Fatalf("unexpected result: %+v", result)
	}
}
