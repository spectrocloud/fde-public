package agent

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

func TestRebootCondition(t *testing.T) {
	np := &v1alpha1.NodePrep{}
	np.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionRebootRequired, Status: metav1.ConditionTrue,
		Reason: v1alpha1.RebootGrubChanged, Message: "grub cmdline updated",
		LastTransitionTime: metav1.Now(),
	}}
	reason, msg := rebootCondition(np)
	if reason != v1alpha1.RebootGrubChanged || msg != "grub cmdline updated" {
		t.Fatalf("rebootCondition = %q/%q", reason, msg)
	}

	np.Status.Conditions[0].Status = metav1.ConditionFalse
	reason, msg = rebootCondition(np)
	if reason != "RebootRequired" || msg == "" {
		t.Fatalf("false condition fallback = %q/%q", reason, msg)
	}
}
