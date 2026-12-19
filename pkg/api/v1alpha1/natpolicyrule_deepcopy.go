package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeepCopyInto is a manually maintained deepcopy for NATPolicyRule.
func (in *NATPolicyRule) DeepCopyInto(out *NATPolicyRule) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

func (in *NATPolicyRule) DeepCopy() *NATPolicyRule {
	if in == nil {
		return nil
	}
	out := new(NATPolicyRule)
	in.DeepCopyInto(out)
	return out
}

func (in *NATPolicyRule) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

func (in *NATPolicyRuleList) DeepCopyInto(out *NATPolicyRuleList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]NATPolicyRule, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

func (in *NATPolicyRuleList) DeepCopy() *NATPolicyRuleList {
	if in == nil {
		return nil
	}
	out := new(NATPolicyRuleList)
	in.DeepCopyInto(out)
	return out
}

func (in *NATPolicyRuleList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

func (in *NATPolicyRuleSpec) DeepCopyInto(out *NATPolicyRuleSpec) {
	*out = *in
	if in.ServiceRef != nil {
		out.ServiceRef = new(ServiceReference)
		*out.ServiceRef = *in.ServiceRef
		if in.ServiceRef.Namespace != nil {
			ns := *in.ServiceRef.Namespace
			out.ServiceRef.Namespace = &ns
		}
	}
	if in.DestinationIP != nil {
		ip := *in.DestinationIP
		out.DestinationIP = &ip
	}
	if in.DestinationPort != nil {
		port := *in.DestinationPort
		out.DestinationPort = &port
	}
	if in.RuleIndex != nil {
		index := *in.RuleIndex
		out.RuleIndex = &index
	}
}

func (in *NATPolicyRuleStatus) DeepCopyInto(out *NATPolicyRuleStatus) {
	*out = *in
	if in.LastAppliedTime != nil {
		t := *in.LastAppliedTime
		out.LastAppliedTime = &t
	}
	if in.RuleIndex != nil {
		index := *in.RuleIndex
		out.RuleIndex = &index
	}
	if in.ServiceStatus != nil {
		ss := *in.ServiceStatus
		out.ServiceStatus = &ss
	}
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		copy(out.Conditions, in.Conditions)
	}
	if in.Conflicts != nil {
		out.Conflicts = make([]NATConflict, len(in.Conflicts))
		copy(out.Conflicts, in.Conflicts)
	}
	if in.ErrorInfo != nil {
		ei := *in.ErrorInfo
		out.ErrorInfo = &ei
		if in.ErrorInfo.LastFailureTime != nil {
			t := *in.ErrorInfo.LastFailureTime
			out.ErrorInfo.LastFailureTime = &t
		}
	}
}
