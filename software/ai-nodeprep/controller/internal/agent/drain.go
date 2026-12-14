package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

// Node drain for a serialized reboot. The node is cordoned, controlled pods
// are evicted through the Eviction API (so PodDisruptionBudgets are honored),
// and the reboot waits until the node has no evictable pods left. DaemonSet
// and static/mirror pods are skipped; bare pods are skipped with a warning
// because eviction would delete them permanently. policy.drainTimeout bounds
// the wait: when it elapses the reboot proceeds with a DrainTimeout warning.
// policy.rebootDelay is enforced by the controller between nodes.

func (a *Agent) drainNodeForReboot(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (bool, string, error) {
	return a.drainNodeFor(ctx, np, profile, "serialized reboot")
}

func (a *Agent) drainNodeForVGPUChange(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (bool, string, error) {
	return a.drainNodeFor(ctx, np, profile, "vGPU type change")
}

func (a *Agent) drainNodeFor(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile, purpose string) (bool, string, error) {
	timeout, err := profile.Spec.Policy.DrainTimeoutDuration()
	if err != nil {
		return false, "", err
	}
	started := time.Now().UTC()
	if np != nil {
		if raw := np.Annotations[v1alpha1.DrainStartedAnnotation]; raw != "" {
			if t, perr := time.Parse(time.RFC3339, raw); perr == nil {
				started = t
			}
		} else if err := a.setAnnotation(np, v1alpha1.DrainStartedAnnotation, started.Format(time.RFC3339)); err != nil {
			return false, "", fmt.Errorf("recording drain start: %w", err)
		}
	}

	node, err := a.client.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		return false, "", fmt.Errorf("reading node: %w", err)
	}
	if !node.Spec.Unschedulable {
		// Record ownership before the patch: a crash between the two must
		// still let a later pass uncordon the node (the patch is harmless if
		// the marker exists on an already-schedulable node).
		if np != nil {
			if err := a.setAnnotation(np, v1alpha1.DrainCordonedAnnotation, "true"); err != nil {
				return false, "", fmt.Errorf("recording drain cordon ownership: %w", err)
			}
		}
		patch := []byte(`{"spec":{"unschedulable":true}}`)
		if _, err := a.client.CoreV1().Nodes().Patch(ctx, a.nodeName, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return false, "", fmt.Errorf("cordoning node: %w", err)
		}
		a.emit(ctx, corev1.EventTypeNormal, "NodeCordoned", "node cordoned for the "+purpose+"")
	}

	pods, err := a.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + a.nodeName})
	if err != nil {
		return false, "", fmt.Errorf("listing pods: %w", err)
	}
	var remaining, warnings, evictErrs []string
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != a.nodeName {
			continue
		}
		if skip, why := skipDrainPod(p); skip {
			if why != "" {
				warnings = append(warnings, why)
			}
			continue
		}
		name := p.Namespace + "/" + p.Name
		if p.DeletionTimestamp != nil {
			remaining = append(remaining, name)
			continue
		}
		if a.evictPodFn == nil {
			return false, "", fmt.Errorf("pod eviction is not configured")
		}
		if err := a.evictPodFn(ctx, p.Namespace, p.Name); err != nil {
			evictErrs = append(evictErrs, fmt.Sprintf("%s: %v", name, err))
		}
		// Eviction is asynchronous; count it until a later list no longer
		// sees it.
		remaining = append(remaining, name)
	}

	if len(remaining) == 0 {
		msg := "node drain complete"
		if w := drainWarnings(warnings); w != "" {
			msg += "; " + w
		}
		return true, msg, nil
	}
	remainingNote := fmt.Sprintf("%d pod(s) still present (%s)", len(remaining), strings.Join(firstN(remaining, 5), ", "))
	if len(evictErrs) > 0 {
		remainingNote += "; eviction errors: " + strings.Join(firstN(evictErrs, 3), "; ")
	}
	if w := drainWarnings(warnings); w != "" {
		remainingNote += "; " + w
	}
	if timeout > 0 {
		elapsed := time.Since(started)
		if elapsed >= timeout {
			msg := fmt.Sprintf("drain timed out after %s: %s; proceeding with the "+purpose, timeout, remainingNote)
			a.emit(ctx, corev1.EventTypeWarning, "DrainTimeout", msg)
			return true, msg, nil
		}
		return false, fmt.Sprintf("draining before "+purpose+": %s; timeout in %s", remainingNote, (timeout - elapsed).Round(time.Second)), nil
	}
	return false, "draining before " + purpose + ": " + remainingNote, nil
}

// skipDrainPod reports whether a pod must be left alone by the drain.
func skipDrainPod(p *corev1.Pod) (bool, string) {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return true, ""
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" || o.Kind == "Node" {
			return true, ""
		}
	}
	if p.Annotations["kubernetes.io/config.mirror"] != "" {
		return true, ""
	}
	if len(p.OwnerReferences) == 0 {
		return true, fmt.Sprintf("bare pod %s/%s left in place (eviction would delete it permanently)", p.Namespace, p.Name)
	}
	return false, ""
}

func drainWarnings(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	sort.Strings(warnings)
	// Deduplicate while preserving one warning per pod.
	seen := map[string]bool{}
	var unique []string
	for _, w := range warnings {
		if seen[w] {
			continue
		}
		seen[w] = true
		unique = append(unique, w)
	}
	return "skipped: " + strings.Join(unique, "; ")
}

func firstN(list []string, n int) []string {
	if len(list) > n {
		return list[:n]
	}
	return list
}

// uncordonAfterDrain restores schedulability after the serialized reboot, but
// only if this agent cordoned the node. Operator-cordoned nodes stay cordoned;
// the drain annotations are cleared either way.
func (a *Agent) uncordonAfterDrain(ctx context.Context, np *v1alpha1.NodePrep) error {
	if np == nil {
		return nil
	}
	_, started := np.Annotations[v1alpha1.DrainStartedAnnotation]
	cordoned := np.Annotations[v1alpha1.DrainCordonedAnnotation] == "true"
	if !started && !cordoned {
		return nil
	}
	if cordoned {
		node, err := a.client.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading node: %w", err)
		}
		if node.Spec.Unschedulable {
			patch := []byte(`{"spec":{"unschedulable":false}}`)
			if _, err := a.client.CoreV1().Nodes().Patch(ctx, a.nodeName, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
				return fmt.Errorf("patching node: %w", err)
			}
			a.emit(ctx, corev1.EventTypeNormal, "NodeUncordoned", "node uncordoned after the serialized reboot drain")
		}
	}
	return a.removeAnnotations(ctx, np, v1alpha1.DrainStartedAnnotation, v1alpha1.DrainCordonedAnnotation)
}

func (a *Agent) removeAnnotations(ctx context.Context, np *v1alpha1.NodePrep, keys ...string) error {
	if np == nil || len(keys) == 0 {
		return nil
	}
	ann := map[string]interface{}{}
	for _, k := range keys {
		ann[k] = nil
	}
	patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": ann}})
	if _, err := a.dyn.Resource(nodePrepsGVR).Patch(ctx, a.nodeName, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		a.logf("annotation cleanup failed: %v", err)
		return err
	}
	for _, k := range keys {
		delete(np.Annotations, k)
	}
	return nil
}

// evictPod is the production eviction implementation (PodDisruptionBudget
// aware). NotFound means another actor already removed the pod.
func (a *Agent) evictPod(ctx context.Context, namespace, name string) error {
	ev := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	err := a.client.PolicyV1().Evictions(namespace).Evict(ctx, ev)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
