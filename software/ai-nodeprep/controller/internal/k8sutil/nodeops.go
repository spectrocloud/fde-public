package k8sutil

import (
	corev1 "k8s.io/api/core/v1"
)

// Pure decision + mutation helpers over Node objects. The controller applies
// taints, the worker-role label and the legacy mirror label through
// ApplyNodeChanges; the decision functions are unit-tested.

// TaintEffectFor returns the effect of the first taint with key, or "" when
// the node does not carry it. A node is expected to hold at most one taint per
// key; TaintStateFor exposes the count so callers can normalize duplicates.
func TaintEffectFor(node *corev1.Node, key string) corev1.TaintEffect {
	effect, _ := TaintStateFor(node, key)
	return effect
}

// TaintStateFor returns the first effect for key and how many taints carry the
// key. More than one means the list needs normalization (e.g. a NoSchedule
// left by an older controller alongside the current PreferNoSchedule).
func TaintStateFor(node *corev1.Node, key string) (corev1.TaintEffect, int) {
	effect, count := corev1.TaintEffect(""), 0
	for _, t := range node.Spec.Taints {
		if t.Key != key {
			continue
		}
		if count == 0 {
			effect = t.Effect
		}
		count++
	}
	return effect, count
}

// HasTaint reports whether the node carries key with NoSchedule effect. This
// is the blocking form; the controller may also hold the same key as
// PreferNoSchedule while a node is queued for a reboot.
func HasTaint(node *corev1.Node, key string) bool {
	for _, t := range node.Spec.Taints {
		if t.Key == key && t.Effect == corev1.TaintEffectNoSchedule {
			return true
		}
	}
	return false
}

// WithTaintEffect returns a copy of taints with any existing taint for key
// replaced by (key, effect), so the controller never leaves both a NoSchedule
// and a PreferNoSchedule taint for the same key on a node.
func WithTaintEffect(taints []corev1.Taint, key string, effect corev1.TaintEffect) []corev1.Taint {
	out := make([]corev1.Taint, 0, len(taints)+1)
	placed := false
	for _, t := range taints {
		if t.Key != key {
			out = append(out, t)
			continue
		}
		if !placed {
			out = append(out, corev1.Taint{Key: key, Effect: effect})
			placed = true
		}
	}
	if !placed {
		out = append(out, corev1.Taint{Key: key, Effect: effect})
	}
	return out
}

// WithTaint returns a copy of taints with key added at NoSchedule (idempotent).
func WithTaint(taints []corev1.Taint, key string) []corev1.Taint {
	return WithTaintEffect(taints, key, corev1.TaintEffectNoSchedule)
}

// WithoutTaint returns a copy of taints with every taint for key removed,
// regardless of effect.
func WithoutTaint(taints []corev1.Taint, key string) []corev1.Taint {
	out := taints[:0:0]
	for _, t := range taints {
		if t.Key != key {
			out = append(out, t)
		}
	}
	return out
}

// ApplyNodeChanges mutates node per the desired state and reports whether
// anything changed. wantTaint controls whether the nodeprep taint is present;
// when it is, taintEffect selects NoSchedule (normal prep) or PreferNoSchedule
// (node held for a reboot). Label values: the value to set, "" for empty, or
// "\x00delete" to remove.
func ApplyNodeChanges(node *corev1.Node, wantTaint bool, taintKey string, taintEffect corev1.TaintEffect, labels map[string]string) bool {
	changed := false
	current, count := TaintStateFor(node, taintKey)
	if wantTaint {
		if count != 1 || current != taintEffect {
			node.Spec.Taints = WithTaintEffect(node.Spec.Taints, taintKey, taintEffect)
			changed = true
		}
	} else if count != 0 {
		node.Spec.Taints = WithoutTaint(node.Spec.Taints, taintKey)
		changed = true
	}
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	for k, v := range labels {
		cur, exists := node.Labels[k]
		switch {
		case v == "\x00delete":
			if exists {
				delete(node.Labels, k)
				changed = true
			}
		default:
			if !exists || cur != v {
				node.Labels[k] = v
				changed = true
			}
		}
	}
	return changed
}
