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
)

func lifecycleVGPULabelCase(t *testing.T, configured bool) *corev1.Node {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	node.Status.NodeInfo.BootID = "boot-1"
	client := clientfake.NewSimpleClientset(node)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	c := New(client, dyn, "nodeprep-system")
	taint := false
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		Policy: v1alpha1.PolicySpec{TaintEnabled: &taint, WorkerRoleLabel: "ignore"},
	}}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np.Status.Phase = v1alpha1.PhaseReady
	np.Status.BootID = "boot-1"
	status := metav1.ConditionFalse
	if configured {
		status = metav1.ConditionTrue
	}
	np.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionBootVerified, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonVerified, LastTransitionTime: metav1.Now()},
		{Type: v1alpha1.ConditionVGPUConfigured, Status: status, Reason: v1alpha1.ReasonVGPUConfigured, LastTransitionTime: metav1.Now()},
	}
	c.lifecycle(context.Background(), node, profile, np, false)
	got, err := client.CoreV1().Nodes().Get(context.Background(), "node-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestLifecycleSetsVGPULabels(t *testing.T) {
	node := lifecycleVGPULabelCase(t, true)
	for _, key := range []string{
		v1alpha1.VGPUSandboxDevicePluginLabel,
		v1alpha1.VGPUSandboxValidatorLabel,
		v1alpha1.VGPUVGPUDeviceManagerLabel,
	} {
		if node.Labels[key] != v1alpha1.VGPULabelValue {
			t.Fatalf("%s = %q, want %q (labels=%v)", key, node.Labels[key], v1alpha1.VGPULabelValue, node.Labels)
		}
	}
}

func TestLifecycleLeavesVGPULabelsOffBeforeConfigured(t *testing.T) {
	node := lifecycleVGPULabelCase(t, false)
	for _, key := range []string{
		v1alpha1.VGPUSandboxDevicePluginLabel,
		v1alpha1.VGPUSandboxValidatorLabel,
		v1alpha1.VGPUVGPUDeviceManagerLabel,
	} {
		if _, ok := node.Labels[key]; ok {
			t.Fatalf("%s must not be set before vGPU success: %v", key, node.Labels)
		}
	}
}
