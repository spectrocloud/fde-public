package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfake "k8s.io/client-go/kubernetes/fake"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

func nodeprepObject(name, phase string, annotated, rebooting bool, conds ...metav1.Condition) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": v1alpha1.GroupName + "/" + v1alpha1.Version,
		"kind":       v1alpha1.NodePrepKind,
		"metadata":   map[string]interface{}{"name": name},
		"status":     map[string]interface{}{"phase": phase},
	}}
	if annotated {
		u.SetAnnotations(map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"})
	}
	var list []interface{}
	for _, c := range conds {
		m := map[string]interface{}{
			"type":               c.Type,
			"status":             string(c.Status),
			"reason":             c.Reason,
			"lastTransitionTime": c.LastTransitionTime.Format("2006-01-02T15:04:05Z"),
		}
		list = append(list, m)
	}
	if rebooting {
		list = append(list, map[string]interface{}{
			"type":               v1alpha1.ConditionRebootRequired,
			"status":             "True",
			"reason":             v1alpha1.RebootGrubChanged,
			"lastTransitionTime": metav1.Now().Format("2006-01-02T15:04:05Z"),
		})
	}
	if len(list) > 0 {
		_ = unstructured.SetNestedSlice(u.Object, list, "status", "conditions")
	}
	return u
}

func rebootAdmissionController(objs ...runtime.Object) *Controller {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"},
		objs...)
	return New(clientfake.NewSimpleClientset(), dyn, "nodeprep-system")
}

func TestReadyRebootHolder(t *testing.T) {
	ctx := context.Background()

	// No annotations: no holder.
	c := rebootAdmissionController(
		nodeprepObject("a", string(v1alpha1.PhaseProvisioning), false, false),
	)
	if h, _, err := c.readyRebootHolder(ctx); err != nil || h != "" {
		t.Fatalf("no annotation: holder=%q err=%v", h, err)
	}

	// Two mid-walk annotated nodes: lexicographically first.
	c = rebootAdmissionController(
		nodeprepObject("node-b", string(v1alpha1.PhaseProvisioning), true, false),
		nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, false),
	)
	if h, _, err := c.readyRebootHolder(ctx); err != nil || h != "node-a" {
		t.Fatalf("first candidate: holder=%q err=%v", h, err)
	}

	// An already-rebooting node keeps the slot even if it sorts later.
	c = rebootAdmissionController(
		nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, false),
		nodeprepObject("node-z", string(v1alpha1.PhaseProvisioning), true, true),
	)
	if h, rebooting, err := c.readyRebootHolder(ctx); err != nil || h != "node-z" || !rebooting {
		t.Fatalf("rebooting holder: holder=%q err=%v", h, err)
	}

	// Ready and Failed annotated nodes do not hold the window.
	c = rebootAdmissionController(
		nodeprepObject("node-a", string(v1alpha1.PhaseReady), true, false),
		nodeprepObject("node-b", string(v1alpha1.PhaseFailed), true, false),
		nodeprepObject("node-c", string(v1alpha1.PhaseProvisioning), true, false),
	)
	if h, _, err := c.readyRebootHolder(ctx); err != nil || h != "node-c" {
		t.Fatalf("ready/failed excluded: holder=%q err=%v", h, err)
	}
}

func TestRefreshRebootAdmission(t *testing.T) {
	ctx := context.Background()
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-a",
		Annotations: map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"},
	}}
	c := rebootAdmissionController(
		nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, false),
		nodeprepObject("node-b", string(v1alpha1.PhaseProvisioning), true, false),
	)

	var conds []metav1.Condition
	if !c.refreshRebootAdmission(ctx, np, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{}, &conds) {
		t.Fatal("admission condition must change")
	}
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "True" {
		t.Fatalf("holder must be admitted, got %q", got)
	}

	// A peer with the same annotation and a later name is held.
	peer := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-b",
		Annotations: map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"},
	}}
	conds = nil
	c.refreshRebootAdmission(ctx, peer, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{}, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "False" {
		t.Fatalf("peer must be held, got %q", got)
	}

	// A Ready node does not hold the window.
	ready := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-a",
		Annotations: map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"},
	}}
	conds = nil
	c.refreshRebootAdmission(ctx, ready, v1alpha1.PhaseReady, v1alpha1.PolicySpec{}, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "False" {
		t.Fatalf("Ready node must be NotApplicable, got %q", got)
	}
	if len(conds) != 1 || conds[0].Reason != v1alpha1.ReasonNotApplicable {
		t.Fatalf("Ready node reason = %+v", conds)
	}

	// No annotation: a stale condition is removed.
	plain := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-c"}}
	conds = []metav1.Condition{{Type: v1alpha1.ConditionRebootAdmitted, Status: metav1.ConditionTrue}}
	if !c.refreshRebootAdmission(ctx, plain, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{}, &conds) {
		t.Fatal("stale condition removal must report a change")
	}
	if len(conds) != 0 {
		t.Fatalf("stale condition not removed: %+v", conds)
	}
}

func conditionStatus(conds []metav1.Condition, typ string) string {
	for _, c := range conds {
		if c.Type == typ {
			return string(c.Status)
		}
	}
	return ""
}

func annotatedCompletion(t *testing.T, name string, at time.Time) *unstructured.Unstructured {
	t.Helper()
	u := nodeprepObject(name, string(v1alpha1.PhaseProvisioning), false, false)
	u.SetAnnotations(map[string]string{v1alpha1.RebootCompletedAnnotation: at.UTC().Format(time.RFC3339)})
	return u
}

func TestRefreshRebootAdmissionRebootDelay(t *testing.T) {
	ctx := context.Background()
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-a",
		Annotations: map[string]string{v1alpha1.ReadyRebootAnnotation: "pending"},
	}}

	// A recent completion on another node holds the next admission.
	c := rebootAdmissionController(
		nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, false),
		annotatedCompletion(t, "node-z", time.Now()),
	)
	var conds []metav1.Condition
	c.refreshRebootAdmission(ctx, np, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{RebootDelay: "5m"}, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "False" {
		t.Fatalf("recent completion must hold: %q %+v", got, conds)
	}
	if conds[0].Reason != v1alpha1.ReasonRebootDelay {
		t.Fatalf("reason = %q, want %q", conds[0].Reason, v1alpha1.ReasonRebootDelay)
	}

	// A completion older than the delay admits the holder.
	c = rebootAdmissionController(
		nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, false),
		annotatedCompletion(t, "node-z", time.Now().Add(-10*time.Minute)),
	)
	conds = nil
	c.refreshRebootAdmission(ctx, np, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{RebootDelay: "5m"}, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "True" {
		t.Fatalf("old completion must admit: %q %+v", got, conds)
	}

	// Invalid duration fails closed.
	c = rebootAdmissionController(nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, false))
	conds = nil
	c.refreshRebootAdmission(ctx, np, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{RebootDelay: "soon"}, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "False" || conds[0].Reason != v1alpha1.ReasonInvalidPolicy {
		t.Fatalf("invalid delay = %q %+v", got, conds)
	}

	// An already-rebooting holder keeps its admission regardless of the delay.
	c = rebootAdmissionController(
		nodeprepObject("node-a", string(v1alpha1.PhaseProvisioning), true, true),
		annotatedCompletion(t, "node-z", time.Now()),
	)
	conds = nil
	c.refreshRebootAdmission(ctx, np, v1alpha1.PhaseProvisioning, v1alpha1.PolicySpec{RebootDelay: "5m"}, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionRebootAdmitted); got != "True" {
		t.Fatalf("rebooting holder must stay admitted: %q %+v", got, conds)
	}
}

func TestRefreshVGPUChangeAdmission(t *testing.T) {
	ctx := context.Background()
	npA := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-a",
		Annotations: map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"},
	}}
	objA := nodeprepObject("node-a", string(v1alpha1.PhaseReady), false, false)
	objA.SetAnnotations(map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"})
	objB := nodeprepObject("node-b", string(v1alpha1.PhaseReady), false, false)
	objB.SetAnnotations(map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"})
	c := rebootAdmissionController(objA, objB)

	var conds []metav1.Condition
	c.refreshVGPUChangeAdmission(ctx, npA, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionVGPUChangeAdmitted); got != "True" {
		t.Fatalf("holder must be admitted, got %q %+v", got, conds)
	}

	npB := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-b",
		Annotations: map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"},
	}}
	conds = nil
	c.refreshVGPUChangeAdmission(ctx, npB, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionVGPUChangeAdmitted); got != "False" || conds[0].Reason != v1alpha1.ReasonChangeWindowBusy {
		t.Fatalf("peer must be held, got %q %+v", got, conds)
	}

	// A Failed annotated node does not hold the window.
	objF := nodeprepObject("node-0", string(v1alpha1.PhaseFailed), false, false)
	objF.SetAnnotations(map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"})
	c = rebootAdmissionController(objF, objB)
	conds = nil
	c.refreshVGPUChangeAdmission(ctx, npB, &conds)
	if got := conditionStatus(conds, v1alpha1.ConditionVGPUChangeAdmitted); got != "True" {
		t.Fatalf("failed node must not hold the window, got %q %+v", got, conds)
	}

	// No annotation: stale condition removed.
	plain := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-c"}}
	conds = []metav1.Condition{{Type: v1alpha1.ConditionVGPUChangeAdmitted, Status: metav1.ConditionTrue}}
	if !c.refreshVGPUChangeAdmission(ctx, plain, &conds) || len(conds) != 0 {
		t.Fatalf("stale vGPU change condition not removed: %+v", conds)
	}
}

func TestVGPUChangeHolderPrefersInProgress(t *testing.T) {
	ctx := context.Background()
	a := nodeprepObject("node-a", string(v1alpha1.PhaseReady), false, false)
	a.SetAnnotations(map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"})
	z := nodeprepObject("node-z", string(v1alpha1.PhaseReady), false, false)
	z.SetAnnotations(map[string]string{
		v1alpha1.VGPUChangeAnnotation:      "DC-2-48C",
		v1alpha1.VGPUChangeStateAnnotation: "draining",
	})
	c := rebootAdmissionController(a, z)
	if h, inProgress, err := c.vgpuChangeHolder(ctx); err != nil || h != "node-z" || !inProgress {
		t.Fatalf("in-progress holder = %q,%v,%v; want node-z,true", h, inProgress, err)
	}

	// No in-progress node: lexicographically first annotated node.
	c = rebootAdmissionController(a)
	if h, inProgress, err := c.vgpuChangeHolder(ctx); err != nil || h != "node-a" || inProgress {
		t.Fatalf("first candidate = %q,%v,%v; want node-a,false", h, inProgress, err)
	}
}
