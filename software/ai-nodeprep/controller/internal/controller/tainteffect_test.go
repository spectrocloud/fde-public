package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfake "k8s.io/client-go/kubernetes/fake"

	"spectrocloud.com/nodeprep/api/v1alpha1"
	"spectrocloud.com/nodeprep/internal/k8sutil"
)

func lifecycleTaintEffect(t *testing.T, phase v1alpha1.Phase, annotations map[string]string, conds []metav1.Condition, initial []corev1.Taint) (corev1.TaintEffect, int) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Taints: initial}}
	node.Status.NodeInfo.BootID = "boot-1"
	client := clientfake.NewSimpleClientset(node)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	c := New(client, dyn, "nodeprep-system")
	taint := true
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		Policy: v1alpha1.PolicySpec{TaintEnabled: &taint, WorkerRoleLabel: "ignore"},
	}}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Annotations: annotations}}
	np.Status.Phase = phase
	np.Status.BootID = "boot-1"
	np.Status.Conditions = conds

	c.lifecycle(context.Background(), node, profile, np, false)
	got, err := client.CoreV1().Nodes().Get(context.Background(), "node-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ta := range got.Spec.Taints {
		if ta.Key == v1alpha1.TaintKey {
			n++
		}
	}
	return k8sutil.TaintEffectFor(got, v1alpha1.TaintKey), n
}

func TestLifecycleTaintEffectHeldForReboot(t *testing.T) {
	// Normal prep: blocking taint.
	if effect, _ := lifecycleTaintEffect(t, v1alpha1.PhaseProvisioning, nil, nil, nil); effect != corev1.TaintEffectNoSchedule {
		t.Fatalf("normal prep effect = %q, want NoSchedule", effect)
	}

	// Ready-origin serialized reboot queue: non-blocking taint.
	effect, n := lifecycleTaintEffect(t, v1alpha1.PhaseProvisioning,
		map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"}, nil, nil)
	if effect != corev1.TaintEffectPreferNoSchedule || n != 1 {
		t.Fatalf("serialized hold = %q/%d, want PreferNoSchedule/1", effect, n)
	}

	// Pending reboot condition: non-blocking taint.
	cond := metav1.Condition{
		Type: v1alpha1.ConditionRebootRequired, Status: metav1.ConditionTrue,
		Reason: v1alpha1.RebootDocaInstalled, LastTransitionTime: metav1.Now(),
	}
	if effect, _ := lifecycleTaintEffect(t, v1alpha1.PhaseProvisioning, nil, []metav1.Condition{cond}, nil); effect != corev1.TaintEffectPreferNoSchedule {
		t.Fatalf("RebootRequired effect = %q, want PreferNoSchedule", effect)
	}

	// An existing NoSchedule taint is replaced, not duplicated.
	existing := []corev1.Taint{{Key: v1alpha1.TaintKey, Effect: corev1.TaintEffectNoSchedule}}
	effect, n = lifecycleTaintEffect(t, v1alpha1.PhaseProvisioning,
		map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"}, nil, existing)
	if effect != corev1.TaintEffectPreferNoSchedule || n != 1 {
		t.Fatalf("existing taint replace = %q/%d, want PreferNoSchedule/1", effect, n)
	}

	// Ready and verified: no taint.
	verified := metav1.Condition{
		Type: v1alpha1.ConditionBootVerified, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonVerified, LastTransitionTime: metav1.Now(),
	}
	if effect, n := lifecycleTaintEffect(t, v1alpha1.PhaseReady, nil, []metav1.Condition{verified}, nil); effect != "" || n != 0 {
		t.Fatalf("verified Ready node = %q/%d, want no taint", effect, n)
	}
}
