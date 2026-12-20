package controller

import (
	"context"
	"errors"
	"testing"
	"unifi-port-forward/pkg/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type statusUpdateCounter struct {
	client.Client
	updates int
}

type countingStatusWriter struct {
	client.SubResourceWriter
	updates *int
}

type failingStatusClient struct {
	client.Client
}

type failingStatusWriter struct {
	client.SubResourceWriter
}

func (c *statusUpdateCounter) Status() client.SubResourceWriter {
	return &countingStatusWriter{SubResourceWriter: c.Client.Status(), updates: &c.updates}
}

func (w *countingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	*w.updates++
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (c *failingStatusClient) Status() client.SubResourceWriter {
	return failingStatusWriter{SubResourceWriter: c.Client.Status()}
}

func (w failingStatusWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("simulated status update failure")
}

func TestNATPolicyRuleWithdrawClearsBoundWANStatus(t *testing.T) {
	rule := newNATRule()
	rule.Spec.DestinationIP = nil
	rule.Spec.DestinationPort = nil
	rule.Spec.Protocol = ""
	rule.Spec.ServiceRef = &v1alpha1.ServiceReference{Name: "web-front", Port: "web"}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-front", Namespace: "demo"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080, Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.168.2.20"}}}},
	}
	env := newNATTestEnv(t, rule, svc)
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	if err := env.client.Delete(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	got, err := env.reconcile(rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.NATPhasePending || got.Status.ResolvedWANInterfaceID != "" || got.Status.BoundWANInterfaceName != "" {
		t.Fatalf("bound WAN status not cleared on withdraw: %+v", got.Status)
	}
}

func TestNATPolicyRuleNoOpReconcileSkipsStatusWrite(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	counter := &statusUpdateCounter{Client: env.client}
	env.reconciler.Client = counter

	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	if counter.updates == 0 {
		t.Fatal("expected initial status update")
	}
	afterFirst := counter.updates
	if _, err := env.reconcile(rule); err != nil {
		t.Fatal(err)
	}
	if counter.updates != afterFirst {
		t.Fatalf("unchanged NAT reconcile wrote status again: %d -> %d", afterFirst, counter.updates)
	}
}

func TestNATPolicyRuleRepeatedFailureDoesNotChurnStatus(t *testing.T) {
	rule := newNATRule()
	rule.Spec.WANInterface = "MISSING"
	env := newNATTestEnv(t, rule)
	counter := &statusUpdateCounter{Client: env.client}
	env.reconciler.Client = counter

	first, err := env.reconcile(rule)
	if err != nil || first.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("first reconcile phase=%q err=%v", first.Status.Phase, err)
	}
	if first.Status.ErrorInfo == nil || first.Status.ErrorInfo.LastFailureTime == nil {
		t.Fatal("missing failure info")
	}
	firstUpdateCount := counter.updates
	firstTimestamp := *first.Status.ErrorInfo.LastFailureTime
	second, err := env.reconcile(rule)
	if err != nil || second.Status.Phase != v1alpha1.NATPhaseFailed {
		t.Fatalf("second reconcile phase=%q err=%v", second.Status.Phase, err)
	}
	if counter.updates != firstUpdateCount {
		t.Fatalf("identical failure wrote status again: %d -> %d", firstUpdateCount, counter.updates)
	}
	if second.Status.ErrorInfo == nil || !second.Status.ErrorInfo.LastFailureTime.Equal(&firstTimestamp) {
		t.Fatal("identical failure changed LastFailureTime")
	}
}

func TestNATPolicyRuleStatusUpdateErrorReturned(t *testing.T) {
	rule := newNATRule()
	env := newNATTestEnv(t, rule)
	env.reconciler.Client = &failingStatusClient{Client: env.client}
	if _, err := env.reconcile(rule); err == nil {
		t.Fatal("expected NAT status update error to be returned")
	}
}
