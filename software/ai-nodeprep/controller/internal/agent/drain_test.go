package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfake "k8s.io/client-go/kubernetes/fake"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

func drainPod(ns, name, node string, owners ...metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, OwnerReferences: owners},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func drainAgent(t *testing.T, node *corev1.Node, pods []runtime.Object) (*Agent, *clientfake.Clientset) {
	t.Helper()
	objs := append([]runtime.Object{node}, pods...)
	client := clientfake.NewSimpleClientset(objs...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": v1alpha1.GroupName + "/" + v1alpha1.Version,
		"kind":       v1alpha1.NodePrepKind,
		"metadata":   map[string]interface{}{"name": node.Name},
		"status":     map[string]interface{}{},
	}}
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a := &Agent{client: client, dyn: dyn, nodeName: node.Name}
	a.evictPodFn = func(context.Context, string, string) error { return nil }
	return a, client
}

func TestDrainSkipsDaemonSetStaticAndBarePods(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	ds := drainPod("kube-system", "ds-pod", "node-1",
		metav1.OwnerReference{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ds"})
	static := drainPod("kube-system", "static-pod", "node-1",
		metav1.OwnerReference{APIVersion: "v1", Kind: "Node", Name: "node-1"})
	bare := drainPod("default", "bare-pod", "node-1")
	controlled := drainPod("default", "app-pod", "node-1",
		metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs"})
	other := drainPod("default", "other-pod", "node-2",
		metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs"})

	a, client := drainAgent(t, node, []runtime.Object{ds, static, bare, controlled, other})
	var evicted []string
	a.evictPodFn = func(_ context.Context, ns, name string) error {
		evicted = append(evicted, ns+"/"+name)
		return nil
	}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	done, msg, err := a.drainNodeForReboot(context.Background(), np, &v1alpha1.NodePrepProfile{})
	if err != nil || done {
		t.Fatalf("first pass = done=%v msg=%q err=%v", done, msg, err)
	}
	if len(evicted) != 1 || evicted[0] != "default/app-pod" {
		t.Fatalf("evicted = %v, want only the controlled pod on this node", evicted)
	}
	if !strings.Contains(msg, "bare pod default/bare-pod") {
		t.Fatalf("bare-pod warning missing: %q", msg)
	}
	gotNode, _ := client.CoreV1().Nodes().Get(context.Background(), "node-1", metav1.GetOptions{})
	if !gotNode.Spec.Unschedulable {
		t.Fatal("node must be cordoned during the drain")
	}
	if np.Annotations[v1alpha1.DrainStartedAnnotation] == "" || np.Annotations[v1alpha1.DrainCordonedAnnotation] != "true" {
		t.Fatalf("drain annotations = %v", np.Annotations)
	}

	// Simulate the eviction completing.
	if err := client.CoreV1().Pods("default").Delete(context.Background(), "app-pod", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	done, msg, err = a.drainNodeForReboot(context.Background(), np, &v1alpha1.NodePrepProfile{})
	if err != nil || !done {
		t.Fatalf("second pass = done=%v msg=%q err=%v", done, msg, err)
	}
	if !strings.Contains(msg, "node drain complete") {
		t.Fatalf("completion message = %q", msg)
	}
}

func TestDrainTimeoutProceedsWithWarning(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	controlled := drainPod("default", "app-pod", "node-1",
		metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs"})
	a, _ := drainAgent(t, node, []runtime.Object{controlled})
	a.evictPodFn = func(context.Context, string, string) error { return fmt.Errorf("poddisruptionbudget blocks eviction") }
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np.Annotations = map[string]string{v1alpha1.DrainStartedAnnotation: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		Policy: v1alpha1.PolicySpec{DrainTimeout: "1m"},
	}}

	done, msg, err := a.drainNodeForReboot(context.Background(), np, profile)
	if err != nil || !done {
		t.Fatalf("timed-out drain = done=%v msg=%q err=%v", done, msg, err)
	}
	if !strings.Contains(msg, "drain timed out") || !strings.Contains(msg, "proceeding") {
		t.Fatalf("timeout message = %q", msg)
	}
}

func TestUncordonAfterDrainOnlyWhenAgentCordoned(t *testing.T) {
	// Agent-cordoned node is uncordoned.
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Unschedulable: true}}
	a, client := drainAgent(t, node, nil)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np.Annotations = map[string]string{
		v1alpha1.DrainStartedAnnotation:  time.Now().UTC().Format(time.RFC3339),
		v1alpha1.DrainCordonedAnnotation: "true",
	}
	a.uncordonAfterDrain(context.Background(), np)
	got, _ := client.CoreV1().Nodes().Get(context.Background(), "node-1", metav1.GetOptions{})
	if got.Spec.Unschedulable {
		t.Fatal("agent-cordoned node must be uncordoned")
	}
	if len(np.Annotations) != 0 {
		t.Fatalf("drain annotations not cleared: %v", np.Annotations)
	}

	// Operator-cordoned node stays cordoned; annotations are still cleared.
	node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: corev1.NodeSpec{Unschedulable: true}}
	a2, client2 := drainAgent(t, node2, nil)
	np2 := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}
	np2.Annotations = map[string]string{v1alpha1.DrainStartedAnnotation: time.Now().UTC().Format(time.RFC3339)}
	a2.uncordonAfterDrain(context.Background(), np2)
	got2, _ := client2.CoreV1().Nodes().Get(context.Background(), "node-2", metav1.GetOptions{})
	if !got2.Spec.Unschedulable {
		t.Fatal("operator-cordoned node must stay cordoned")
	}
	if len(np2.Annotations) != 0 {
		t.Fatalf("drain annotations not cleared: %v", np2.Annotations)
	}
}
