// Package controller implements the NodePrep cluster controller: node
// adoption via NodePrepProfile selectors, the taint contract, CAPI pause,
// worker-role label management, the legacy label mirror, and the fleet flash
// window (design NP-CTRL-001 §4, §6, §9).
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"spectrocloud.com/nodeprep/api/v1alpha1"
	"spectrocloud.com/nodeprep/internal/k8sutil"
	"spectrocloud.com/nodeprep/internal/phases"
)

var (
	profilesGVR  = schema.GroupVersionResource{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Resource: "nodeprepprofiles"}
	nodePrepsGVR = schema.GroupVersionResource{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Resource: "nodepreps"}
)

// reconcileTimeout bounds one node reconcile so a hung API call cannot block
// the informer's serial event delivery indefinitely (1.1.0).
const reconcileTimeout = 60 * time.Second

// Controller is the cluster controller. v0.1 runs a single replica without
// leader election (documented in the README).
type Controller struct {
	client kubernetes.Interface
	dyn    dynamic.Interface
	// ns is where Events are recorded and the informer-based components live.
	ns          string
	nodeIndexer cache.Indexer
	machineCRD  bool
	// noProfileLogged remembers nodes already reported as matching no
	// profile, so the 30s informer resync does not repeat the line forever.
	noProfileLogged map[string]bool
	// decodeFailLogged remembers profiles already reported as undecodable:
	// matchProfile skips such objects silently otherwise, and a stale
	// stored value (a schema type change landing before the stored objects
	// follow) would read as "no profile" with no hint why.
	decodeFailLogged map[string]bool
	// lastCRDProbe throttles the periodic Machine-CRD re-probe: the CRD is
	// detected once at startup, but a Machine CRD installed after the
	// controller started (fresh-cluster bootstrap ordering) would never be
	// seen again without it.
	lastCRDProbe time.Time
	// Last serialized-reboot completion observed, logged once per new
	// completion so the controller pod shows the inter-node pacing.
	lastRebootCompletion time.Time
	lastRebootFrom       string
}

func New(client kubernetes.Interface, dyn dynamic.Interface, ns string) *Controller {
	return &Controller{client: client, dyn: dyn, ns: ns, noProfileLogged: map[string]bool{}, decodeFailLogged: map[string]bool{}}
}

// Run starts the node informer and reconciles on every add/update/resync.
func (c *Controller) Run(ctx context.Context) error {
	c.machineCRD = machineCRDExists(ctx, c.dyn)

	factory := informers.NewSharedInformerFactory(c.client, 30*time.Second)
	nodeInf := factory.Core().V1().Nodes().Informer()
	nodeInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.enqueue(ctx, obj)
		},
		UpdateFunc: func(_, newObj interface{}) {
			c.enqueue(ctx, newObj)
		},
	})
	c.nodeIndexer = nodeInf.GetIndexer()

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), nodeInf.HasSynced) {
		return fmt.Errorf("node informer cache sync failed")
	}
	<-ctx.Done()
	return nil
}

func (c *Controller) enqueue(ctx context.Context, obj interface{}) {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return
	}
	// Reconciles are cheap (small clusters, cached reads); run them inline
	// behind the informer's delivery. A workqueue is warranted when the
	// flash window and CP admission see production scale.
	//
	// Bound each reconcile: informer event delivery is serial, so one call
	// that never returns (a TCP connection blackholed by a control-plane
	// outage) would wedge the controller permanently — alive and silent
	// while no further nodes are processed (1.1.0, Kevin: a single-CP
	// repave). A bounded context turns that into a logged failure and lets
	// the next resync retry; the health probe handles a longer outage.
	rctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()
	c.reconcileNode(rctx, node.Name)
}

// reprobeMachineCRD re-checks for the Machine CRD at most once a minute,
// so a CRD registered after controller start is picked up without turning
// a non-CAPI cluster's every reconcile into a List.
func (c *Controller) reprobeMachineCRD(ctx context.Context) bool {
	if time.Since(c.lastCRDProbe) < time.Minute {
		return c.machineCRD
	}
	c.lastCRDProbe = time.Now()
	c.machineCRD = probeMachineCRD(ctx, c.dyn)
	return c.machineCRD
}

// matchesSelection evaluates a profile's selection against a node (design
// §3.1): the excludeLabel disqualifies first, then the mode picks the node
// set — labelSelector gates on labels, allWorkers on "not a control plane",
// allNodes on everything. A profile with no selection block adopts nothing.
func matchesSelection(p *v1alpha1.NodePrepProfile, node *corev1.Node) bool {
	if ExcludeLabelMatch(p.Spec.Selection.GetExcludeLabel(), node.Labels) {
		return false
	}
	switch p.Spec.Selection.GetMode() {
	case "allWorkers":
		return !isControlPlane(node)
	case "allNodes":
		return true
	default: // "", labelSelector — the label gate
		sel := p.Spec.Selection.GetNodeSelector()
		if sel == nil {
			return false
		}
		s, err := metav1.LabelSelectorAsSelector(sel)
		if err != nil {
			return false
		}
		return s.Matches(labels.Set(node.Labels))
	}
}

// matchProfile returns the first profile whose selection matches the node
// (deterministic by name order). nil when no profile claims the node.
func (c *Controller) matchProfile(ctx context.Context, node *corev1.Node) (*v1alpha1.NodePrepProfile, error) {
	list, err := c.dyn.Resource(profilesGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var names []string
	byName := map[string]*v1alpha1.NodePrepProfile{}
	for i := range list.Items {
		p := &v1alpha1.NodePrepProfile{}
		if err := decodeInto(&list.Items[i], p); err != nil {
			// An undecodable profile is skipped, not an error — but a
			// silent skip is indistinguishable from "no profile" for the
			// nodes it used to match (the 0.1.91 rollout: a stored
			// string-valued labelCompat after the boolean CRD change
			// logged "no longer matches any profile" every resync with
			// no hint why). Report it once per profile name.
			if !c.decodeFailLogged[list.Items[i].GetName()] {
				c.decodeFailLogged[list.Items[i].GetName()] = true
				fmt.Printf("[nodeprep] profile %s failed to decode and is ignored: %v (fix the stored object or its CRD schema)\n", list.Items[i].GetName(), err)
			}
			continue
		}
		names = append(names, p.Name)
		byName[p.Name] = p
	}
	sortStrings(names)
	for _, name := range names {
		p := byName[name]
		if matchesSelection(p, node) {
			return p, nil
		}
	}
	return nil, nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func (c *Controller) getNodePrep(ctx context.Context, nodeName string) (*v1alpha1.NodePrep, error) {
	u, err := c.dyn.Resource(nodePrepsGVR).Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	np := &v1alpha1.NodePrep{}
	if err := decodeInto(u, np); err != nil {
		return nil, err
	}
	return np, nil
}

func (c *Controller) reconcileNode(ctx context.Context, nodeName string) {
	defer utilruntime.HandleCrash()

	var node *corev1.Node
	if obj, exists, err := c.nodeIndexer.GetByKey(nodeName); err != nil || !exists {
		return
	} else {
		node = obj.(*corev1.Node)
	}

	profile, err := c.matchProfile(ctx, node)
	if err != nil {
		fmt.Printf("[nodeprep] profile match failed for %s: %v\n", nodeName, err)
		return
	}

	np, err := c.getNodePrep(ctx, nodeName)
	if err != nil {
		np = nil
	}

	if profile == nil {
		if np != nil {
			// De-adopted: leave the object for the operator (design §10);
			// it stays as the audit record of what ran. But release the
			// Machine — a stale pause annotation would block CAPI from
			// reconciling the Machine forever, with no NodePrep left to
			// ever remove it.
			if c.machineCRD || c.reprobeMachineCRD(ctx) {
				if m, found := findMachineForNode(ctx, c.dyn, node.Name); found {
					if changed, err := clearMachinePause(ctx, c.dyn, m); err != nil {
						fmt.Printf("[nodeprep] de-adoption: %v\n", err)
					} else if changed {
						msg := fmt.Sprintf("Machine %s/%s unpaused: node %s no longer matches any profile", m.GetNamespace(), m.GetName(), node.Name)
						k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, np.Name, corev1.EventTypeNormal, "MachineUnpaused", msg)
						fmt.Printf("[nodeprep] %s\n", msg)
					}
				}
			}
			fmt.Printf("[nodeprep] node %s no longer matches any profile; NodePrep retained\n", nodeName)
		} else if !c.noProfileLogged[nodeName] {
			// The most common "nothing happens" state: the controller is up
			// but no profile claims this node, so no NodePrep is created and
			// the agent idles. Say so once.
			c.noProfileLogged[nodeName] = true
			fmt.Printf("[nodeprep] node %s matches no NodePrepProfile selection; not adopting (add a selection block or widen it)\n", nodeName)
		}
		return
	}
	delete(c.noProfileLogged, nodeName)

	isCP := isControlPlane(node)
	// The design's sole CP gate (§3.1 controlPlane.prep, "may nodeprep run
	// on control-plane nodes at all"). selection.mode=allNodes scopes the
	// profile to every node; this gate decides whether CPs actually prep.
	// A retained NodePrep above the gate stays frozen in place (audit
	// record, design §10) — the walk stops here, the taint stays until an
	// operator deletes the NodePrep.
	if isCP && !profile.Spec.ControlPlane.PrepOn() {
		return
	}

	if np == nil && !nodeReady(node) {
		// A node registers before kubelet reports Ready and, on a control
		// plane, before kubeadm's role label and taint are visible. Adopting
		// on the first Add event races those signals: vm-cp-pool-02 was
		// adopted as a worker in the same second it was created, leaving a
		// Pending NodePrep despite controlPlane.prep=false (1.1.0). Wait for
		// the first Ready status — the informer fires again on that update.
		return
	}
	if np == nil {
		np, err = c.adoptNode(ctx, node, profile)
		if err != nil {
			fmt.Printf("[nodeprep] adoption failed for %s: %v\n", nodeName, err)
			return
		}
	} else if np.Spec.ProfileRef.Name != profile.Name {
		// Profile reassignment: patch the spec reference.
		if err := c.patchProfileRef(ctx, np.Name, profile.Name); err != nil {
			fmt.Printf("[nodeprep] profile reassignment failed for %s: %v\n", nodeName, err)
			return
		}
		np.Spec.ProfileRef.Name = profile.Name
	}

	c.lifecycle(ctx, node, profile, np, isCP)
}

// adoptNode creates the NodePrep object, importing the bash state label when
// present (design §10 import step).
func (c *Controller) adoptNode(ctx context.Context, node *corev1.Node, profile *v1alpha1.NodePrepProfile) (*v1alpha1.NodePrep, error) {
	phase := v1alpha1.PhasePending
	legacy, hasLegacy := node.Labels[v1alpha1.LegacyLabel]
	if hasLegacy {
		p, err := phases.FromLegacy(legacy)
		if err != nil {
			k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, node.Name, corev1.EventTypeWarning, "UnknownLegacyState",
				fmt.Sprintf("legacy label %s=%q is unknown; starting from Pending", v1alpha1.LegacyLabel, legacy))
		} else {
			phase = p
		}
	}

	np := &v1alpha1.NodePrep{
		TypeMeta: metav1.TypeMeta{APIVersion: v1alpha1.GroupName + "/" + v1alpha1.Version, Kind: v1alpha1.NodePrepKind},
		ObjectMeta: metav1.ObjectMeta{
			Name: node.Name,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: corev1.SchemeGroupVersion.String(),
				Kind:       "Node",
				Name:       node.Name,
				UID:        node.UID,
			}},
		},
		Spec: v1alpha1.NodePrepSpec{NodeName: node.Name, ProfileRef: v1alpha1.ProfileRef{Name: profile.Name}},
	}
	raw, err := json.Marshal(np)
	if err != nil {
		return nil, err
	}
	u, _, err := unstructured.UnstructuredJSONScheme.Decode(raw, nil, nil)
	if err != nil {
		return nil, err
	}
	if _, err := c.dyn.Resource(nodePrepsGVR).Create(ctx, u.(*unstructured.Unstructured), metav1.CreateOptions{}); err != nil {
		return nil, err
	}
	// CRDs with a status subresource ignore status on CREATE; the initial
	// phase has to be written through the subresource. Found in live testing:
	// without this the agent saw an empty phase and idled in UnknownPhase.
	patch, err := json.Marshal(map[string]interface{}{"status": map[string]interface{}{
		"phase":                     phase,
		"observedProfileGeneration": profile.Generation,
	}})
	if err != nil {
		return nil, err
	}
	if _, err := c.dyn.Resource(nodePrepsGVR).Patch(ctx, node.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "status"); err != nil {
		return nil, fmt.Errorf("initial status for %s: %w", node.Name, err)
	}
	msg := fmt.Sprintf("adopted by profile %s at phase %s", profile.ObjectMeta.Name, phase)
	if hasLegacy {
		msg += fmt.Sprintf(" (imported from legacy label %s=%q)", v1alpha1.LegacyLabel, legacy)
	}
	k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, node.Name, corev1.EventTypeNormal, "Adopted", msg)
	fmt.Printf("[nodeprep] %s\n", msg)
	return &v1alpha1.NodePrep{
		ObjectMeta: metav1.ObjectMeta{Name: node.Name},
		Spec:       v1alpha1.NodePrepSpec{NodeName: node.Name, ProfileRef: v1alpha1.ProfileRef{Name: profile.ObjectMeta.Name}},
		Status: v1alpha1.NodePrepStatus{
			Phase:                     phase,
			ObservedProfileGeneration: profile.Generation,
		},
	}, nil
}

func createdToNodePrep(u *unstructured.Unstructured) (*v1alpha1.NodePrep, error) {
	np := &v1alpha1.NodePrep{}
	err := decodeInto(u, np)
	return np, err
}

func (c *Controller) patchProfileRef(ctx context.Context, name, profile string) error {
	patch, _ := json.Marshal(map[string]interface{}{
		"spec": map[string]interface{}{"profileRef": map[string]string{"name": profile}},
	})
	_, err := c.dyn.Resource(nodePrepsGVR).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// lifecycle applies the node-facing side of the design: taint contract,
// worker-role label, legacy mirror label, CAPI pause, flash window and CP
// admission conditions, and the Ready condition.
func (c *Controller) lifecycle(ctx context.Context, node *corev1.Node, profile *v1alpha1.NodePrepProfile, np *v1alpha1.NodePrep, isCP bool) {
	phase := np.Status.Phase
	if phase == "" {
		phase = v1alpha1.PhasePending
	}
	pol := profile.Spec.Policy
	bootVerified := k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionBootVerified) == "True"
	// bootIDMatch compares the NodePrep's recorded boot against the node's
	// RUNNING boot (kubelet-reported). A mismatch — or a never-recorded boot
	// — means the node rebooted and the agent has not yet verified the new
	// boot. Every reconcile already holds both values, so the node's first
	// post-boot status post (a node-informer event) triggers the label strip
	// and the taint front-run within seconds — no waiting for the agent's
	// boot-detect patch, no NotReady watching (tunnel blips and kubelet
	// restarts fake those with the bootID unchanged), and no agent-side
	// change.
	bootIDMatch := np.Status.BootID != "" && np.Status.BootID == node.Status.NodeInfo.BootID

	// --- Node object: taint + labels (single update with retry) ---
	labelsWant := map[string]string{}
	// The legacy state label is the bash-migration shim: labelCompat: true
	// keeps mirroring the phase onto it; the default (false) removes it —
	// nothing outside the controller reads the label anymore, so a node
	// still carrying a bash-era or v1-mirrored value gets cleaned up. The
	// delete marker is a no-op when the label is absent, so the 30s resync
	// never churns the node.
	if pol.LabelCompat {
		if v, err := phases.LegacyFor(phase); err == nil {
			labelsWant[v1alpha1.LegacyLabel] = v
		}
	} else {
		labelsWant[v1alpha1.LegacyLabel] = "\x00delete"
	}
	// The worker-role label choreography (design §6.3 as of 0.1.94) reaches
	// workers always and control-plane nodes only when they carry no
	// control-plane taint (WorkerLabelApplies), and is gated on the current
	// boot's verification — the SR-IOV Network Config Daemon's DaemonSet
	// only schedules onto nodes carrying the label, so the label must be
	// off for the whole walk and on only a verified boot.
	if WorkerLabelApplies(node, isCP) {
		switch WorkerLabelDecision(phase, bootVerified, bootIDMatch, pol) {
		case WorkerLabelSet:
			labelsWant[v1alpha1.WorkerRoleLabel] = ""
		case WorkerLabelRemove:
			labelsWant[v1alpha1.WorkerRoleLabel] = "\x00delete"
		}
	}
	// Once the post-Ready vGPU pass succeeds, keep the GPU-operator components
	// that conflict with SR-IOV vGPU off this node. Applied only while the
	// condition is True; labels are not removed implicitly.
	if k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionVGPUConfigured) == "True" {
		labelsWant[v1alpha1.VGPUSandboxDevicePluginLabel] = v1alpha1.VGPULabelValue
		labelsWant[v1alpha1.VGPUSandboxValidatorLabel] = v1alpha1.VGPULabelValue
		labelsWant[v1alpha1.VGPUVGPUDeviceManagerLabel] = v1alpha1.VGPULabelValue
	}
	// Taint front-run: on a boot the agent has not confirmed yet the taint
	// returns immediately, ahead of the agent's boot-detect patch (which
	// flips BootVerified — TaintShouldExist's signal — at the agent's pace
	// rather than the first node event). Mid-walk phases already carry the
	// taint, so this only ever fires on Ready nodes.
	wantTaint := TaintShouldExist(phase, bootVerified, pol)
	if !bootIDMatch {
		wantTaint = wantTaint || pol.TaintsOn()
	}
	// A node queued for a reboot uses the non-blocking taint form so new
	// workloads are merely steered away while it waits its turn; the normal
	// blocking form returns for the rest of the prep after the reboot.
	taintEffect := corev1.TaintEffectNoSchedule
	if HeldForReboot(np) {
		taintEffect = corev1.TaintEffectPreferNoSchedule
	}
	c.applyNodeChanges(ctx, node, wantTaint, taintEffect, labelsWant, phase, np.Name)

	// --- CAPI pause ---
	if pol.CAPause {
		if !c.machineCRD {
			c.reprobeMachineCRD(ctx)
		}
		if c.machineCRD {
			if msg, err := reconcileCAPAPause(ctx, c.dyn, node.Name, phase, phase != v1alpha1.PhaseReady); err != nil {
				k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, np.Name, corev1.EventTypeWarning, "CAPAPauseFailed", err.Error())
				fmt.Printf("[nodeprep] %v\n", err)
			} else if msg != "" {
				reason := "MachinePaused"
				if phase == v1alpha1.PhaseReady {
					reason = "MachineUnpaused"
				}
				k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, np.Name, corev1.EventTypeNormal, reason, msg)
				fmt.Printf("[nodeprep] %s\n", msg)
			}
		}
	}

	// --- Conditions ---
	conds := np.Status.Conditions
	if changed := c.refreshAdmissionConditions(ctx, np, phase, pol, profile.Spec.ControlPlane, isCP, &conds); changed {
		c.patchConditions(ctx, np.Name, conds)
	}
	// Ready mirrors the phase; reasons name what is holding it back.
	readyStatus, readyReason, readyMsg := readyFor(phase, np)
	if k8sutil.SetCondition(&conds, v1alpha1.ConditionReady, readyStatus, readyReason, readyMsg, np.Status.ObservedProfileGeneration) {
		c.patchConditions(ctx, np.Name, conds)
	}
}

// applyNodeChanges updates the Node with the desired taint and label state,
// with a small retry loop against update conflicts (same pattern as the
// legacy controller). wantEffect selects NoSchedule (normal prep) or
// PreferNoSchedule (node held for a reboot). Events fire on taint transitions.
func (c *Controller) applyNodeChanges(ctx context.Context, node *corev1.Node, wantTaint bool, wantEffect corev1.TaintEffect, labelsWant map[string]string, phase v1alpha1.Phase, npName string) {
	// Fast path on the informer copy; the retry loop re-reads before writing.
	currentEffect, taintCount := k8sutil.TaintStateFor(node, v1alpha1.TaintKey)
	taintChanged := (wantTaint && (taintCount != 1 || currentEffect != wantEffect)) || (!wantTaint && taintCount != 0)
	labelsChanged := false
	for k, v := range labelsWant {
		cur, ok := node.Labels[k]
		if v == "\x00delete" {
			if ok {
				labelsChanged = true
			}
			continue
		}
		if !ok || cur != v {
			labelsChanged = true
		}
	}
	if !taintChanged && !labelsChanged {
		return
	}
	for i := 0; i < 3; i++ {
		n, err := c.client.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
		if err != nil {
			fmt.Printf("[nodeprep] failed getting node %s: %v\n", node.Name, err)
			return
		}
		oldEffect := k8sutil.TaintEffectFor(node, v1alpha1.TaintKey)
		if !k8sutil.ApplyNodeChanges(n, wantTaint, v1alpha1.TaintKey, wantEffect, labelsWant) {
			return
		}
		_, err = c.client.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{})
		if err == nil {
			newEffect := k8sutil.TaintEffectFor(n, v1alpha1.TaintKey)
			switch {
			case newEffect != "" && oldEffect == "":
				k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, npName, corev1.EventTypeNormal, "TaintApplied",
					fmt.Sprintf("nodeprep taint held (%s): node is owned by nodeprep", newEffect))
			case newEffect == "" && oldEffect != "":
				k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, npName, corev1.EventTypeNormal, "TaintReleased",
					fmt.Sprintf("nodeprep taint released: phase %s with boot verified", phase))
			case newEffect != oldEffect:
				k8sutil.Emit(ctx, c.client, v1alpha1.NodePrepKind, npName, corev1.EventTypeNormal, "TaintEffectChanged",
					fmt.Sprintf("nodeprep taint effect %s -> %s (phase %s)", oldEffect, newEffect, phase))
			}
			return
		}
		fmt.Printf("[nodeprep] failed updating node %s, retrying: %v\n", node.Name, err)
		time.Sleep(200 * time.Millisecond)
	}
}

// refreshAdmissionConditions computes FlashAdmitted and (for control planes)
// MaintenanceAdmitted from the fleet state. Returns true when conditions changed.
func (c *Controller) refreshAdmissionConditions(ctx context.Context, np *v1alpha1.NodePrep, phase v1alpha1.Phase, pol v1alpha1.PolicySpec, cp v1alpha1.ControlPlaneSpec, isCP bool, conds *[]metav1.Condition) bool {
	changed := false
	maxFlash := pol.MaxConcurrentFlashes
	busyFlash := c.countBusyFlashers(ctx, np.Name)
	if phase == v1alpha1.PhaseProvisioning || phase == v1alpha1.PhaseFlashing {
		if AdmitFlashing(busyFlash, maxFlash) {
			changed = k8sutil.SetCondition(conds, v1alpha1.ConditionFlashAdmitted, "True", v1alpha1.ReasonAdmitted,
				fmt.Sprintf("%d other node(s) flashing", busyFlash), 0) || changed
		} else {
			changed = k8sutil.SetCondition(conds, v1alpha1.ConditionFlashAdmitted, "False", v1alpha1.ReasonWindowFull,
				fmt.Sprintf("flash window full: %d/%d nodes flashing", busyFlash, maxFlash), 0) || changed
		}
	}
	if isCP {
		// Quorum admission (design §6.4): at most expected − quorum(expected)
		// control-plane nodes mid-prep, so a 3-node CP is never more than one
		// member short of quorum while another reboots.
		busyCP, err := c.countBusyControlPlanes(ctx, np.Name)
		maxCP := CPMaxConcurrent(c.expectedControlPlaneCount(ctx, cp))
		switch {
		case err != nil:
			// Fail closed: without a reliable count, do not risk a second
			// member going down; the next resync retries.
			changed = k8sutil.SetCondition(conds, v1alpha1.ConditionMaintenanceAdmitted, "False", "CPCountFailed",
				fmt.Sprintf("cannot count mid-prep control planes (%v); admission held", err), 0) || changed
		case AdmitControlPlane(busyCP, maxCP, cp.Strategy):
			changed = k8sutil.SetCondition(conds, v1alpha1.ConditionMaintenanceAdmitted, "True", v1alpha1.ReasonAdmitted,
				fmt.Sprintf("control-plane window available (%d/%d mid-prep)", busyCP, maxCP), 0) || changed
		default:
			changed = k8sutil.SetCondition(conds, v1alpha1.ConditionMaintenanceAdmitted, "False", v1alpha1.ReasonQuorumFloor,
				fmt.Sprintf("%d other control-plane node(s) mid-prep; window holds %d (quorum floor)", busyCP, maxCP), 0) || changed
		}
	}
	changed = c.refreshRebootAdmission(ctx, np, phase, pol, conds) || changed
	changed = c.refreshVGPUChangeAdmission(ctx, np, conds) || changed
	return changed
}

// refreshVGPUChangeAdmission serializes vGPU type swaps: exactly one node
// carrying VGPUChangeAnnotation is admitted at a time. The holder keeps the
// slot until its agent clears the annotation after the new type is configured.
func (c *Controller) refreshVGPUChangeAdmission(ctx context.Context, np *v1alpha1.NodePrep, conds *[]metav1.Condition) bool {
	set := func(status, reason, message string) bool {
		changed := k8sutil.SetCondition(conds, v1alpha1.ConditionVGPUChangeAdmitted, status, reason, message, 0)
		if changed {
			fmt.Printf("[nodeprep] %s: vGPU type swap VGPUChangeAdmitted=%s/%s: %s\n", np.Name, status, reason, message)
		}
		return changed
	}
	if np.Annotations[v1alpha1.VGPUChangeAnnotation] == "" {
		for i := range *conds {
			if (*conds)[i].Type == v1alpha1.ConditionVGPUChangeAdmitted {
				*conds = append((*conds)[:i], (*conds)[i+1:]...)
				fmt.Printf("[nodeprep] %s: vGPU type-swap window condition cleared (swap annotations gone)\n", np.Name)
				return true
			}
		}
		return false
	}
	target := np.Annotations[v1alpha1.VGPUChangeAnnotation]
	holder, inProgress, err := c.vgpuChangeHolder(ctx)
	if err != nil {
		return set("False", "ChangeWindowCheckFailed",
			fmt.Sprintf("cannot determine the vGPU type-swap window (%v); admission held", err))
	}
	if holder == np.Name {
		msg := fmt.Sprintf("one-at-a-time vGPU type-swap window granted for %s", target)
		if inProgress {
			msg += " (swap in progress)"
		}
		return set("True", v1alpha1.ReasonAdmitted, msg)
	}
	return set("False", v1alpha1.ReasonChangeWindowBusy,
		fmt.Sprintf("waiting for %s's vGPU type swap (%s)", holder, target))
}

// vgpuChangeHolder returns the node that owns the vGPU type-swap window. A
// node already mid-swap (VGPUChangeStateAnnotation set) keeps the slot even
// if a lexicographically earlier node becomes a candidate later; otherwise
// the first annotated non-Failed node is chosen.
func (c *Controller) vgpuChangeHolder(ctx context.Context) (string, bool, error) {
	list, err := c.dyn.Resource(nodePrepsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", false, err
	}
	var candidates, inProgress []string
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetAnnotations()[v1alpha1.VGPUChangeAnnotation] == "" {
			continue
		}
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		if phase == string(v1alpha1.PhaseFailed) {
			continue
		}
		candidates = append(candidates, item.GetName())
		if item.GetAnnotations()[v1alpha1.VGPUChangeStateAnnotation] != "" {
			inProgress = append(inProgress, item.GetName())
		}
	}
	if len(inProgress) > 0 {
		sortStrings(inProgress)
		return inProgress[0], true, nil
	}
	if len(candidates) == 0 {
		return "", false, nil
	}
	sortStrings(candidates)
	return candidates[0], false, nil
}

// refreshRebootAdmission implements the one-at-a-time Ready-origin reboot
// window for iommu=pt removal. The agent annotates a NodePrep whose re-walk
// started from Ready; exactly one annotated node (the lexicographically
// first, or any already rebooting) receives RebootAdmitted=True. The others
// hold, so a fleet-wide profile change cannot reboot every worker at once.
//
// policy.rebootDelay holds the next node back until that long after the
// previous node's serialized reboot completed, so its workloads can stabilize
// before the next node is drained/rebooted.
func (c *Controller) refreshRebootAdmission(ctx context.Context, np *v1alpha1.NodePrep, phase v1alpha1.Phase, pol v1alpha1.PolicySpec, conds *[]metav1.Condition) bool {
	set := func(status, reason, message string) bool {
		changed := k8sutil.SetCondition(conds, v1alpha1.ConditionRebootAdmitted, status, reason, message, 0)
		if changed {
			fmt.Printf("[nodeprep] %s: serialized reboot RebootAdmitted=%s/%s: %s\n", np.Name, status, reason, message)
		}
		return changed
	}
	if np.Annotations[v1alpha1.ReadyRebootAnnotation] == "" {
		// No annotation: drop a stale admission condition.
		for i := range *conds {
			if (*conds)[i].Type == v1alpha1.ConditionRebootAdmitted {
				*conds = append((*conds)[:i], (*conds)[i+1:]...)
				fmt.Printf("[nodeprep] %s: serialized reboot window condition cleared (no ready-reboot annotation)\n", np.Name)
				return true
			}
		}
		return false
	}
	if phase == v1alpha1.PhaseReady || phase == v1alpha1.PhaseFailed {
		return set("False", v1alpha1.ReasonNotApplicable,
			"node is not mid-re-walk; the Ready-origin reboot window does not apply")
	}
	holder, rebooting, err := c.readyRebootHolder(ctx)
	if err != nil {
		return set("False", "RebootWindowCheckFailed",
			fmt.Sprintf("cannot determine the one-at-a-time reboot window (%v); admission held", err))
	}
	if holder == "" {
		return set("False", v1alpha1.ReasonRebootWindowBusy,
			"no eligible annotated node found; admission held")
	}
	if !rebooting {
		delay, delayErr := pol.RebootDelayDuration()
		if delayErr != nil {
			return set("False", v1alpha1.ReasonInvalidPolicy, delayErr.Error()+"; admission held")
		}
		if delay > 0 {
			latest, from, latestErr := c.latestRebootCompletion(ctx)
			if latestErr != nil {
				return set("False", "RebootWindowCheckFailed",
					fmt.Sprintf("cannot read serialized reboot completion times (%v); admission held", latestErr))
			}
			if !latest.IsZero() && time.Since(latest) < delay {
				return set("False", v1alpha1.ReasonRebootDelay,
					fmt.Sprintf("waiting %s for workloads to stabilize after %s's reboot (policy.rebootDelay=%s)",
						(delay-time.Since(latest)).Round(time.Second), from, delay))
			}
		}
	}
	if holder == np.Name {
		msg := "one-at-a-time Ready-origin reboot window granted"
		if rebooting {
			msg += " (in-flight reboot)"
		}
		return set("True", v1alpha1.ReasonAdmitted, msg)
	}
	return set("False", v1alpha1.ReasonRebootWindowBusy,
		fmt.Sprintf("waiting for %s's Ready-origin reboot window", holder))
}

// readyRebootHolder picks the single annotated NodePrep allowed to reboot:
// an already-rebooting annotated node wins (it must not lose its admission),
// otherwise the lexicographically first annotated, mid-walk node. Ready and
// Failed nodes do not hold the window.
func (c *Controller) readyRebootHolder(ctx context.Context) (string, bool, error) {
	list, err := c.dyn.Resource(nodePrepsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", false, err
	}
	var candidates, rebooting []string
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetAnnotations()[v1alpha1.ReadyRebootAnnotation] == "" {
			continue
		}
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		if phase == string(v1alpha1.PhaseReady) || phase == string(v1alpha1.PhaseFailed) {
			continue
		}
		candidates = append(candidates, item.GetName())
		conds, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
		for _, cnd := range conds {
			m, ok := cnd.(map[string]interface{})
			if !ok {
				continue
			}
			if m["type"] == v1alpha1.ConditionRebootRequired && m["status"] == "True" {
				rebooting = append(rebooting, item.GetName())
			}
		}
	}
	if len(rebooting) > 0 {
		sortStrings(rebooting)
		return rebooting[0], true, nil
	}
	if len(candidates) == 0 {
		return "", false, nil
	}
	sortStrings(candidates)
	return candidates[0], false, nil
}

// latestRebootCompletion returns the most recent serialized-reboot completion
// timestamp recorded by an agent (RebootCompletedAnnotation) and the node it
// came from.
func (c *Controller) latestRebootCompletion(ctx context.Context) (time.Time, string, error) {
	list, err := c.dyn.Resource(nodePrepsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return time.Time{}, "", err
	}
	var latest time.Time
	var from string
	for i := range list.Items {
		item := &list.Items[i]
		raw := item.GetAnnotations()[v1alpha1.RebootCompletedAnnotation]
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			continue
		}
		if t.After(latest) {
			latest, from = t, item.GetName()
		}
	}
	if latest.After(c.lastRebootCompletion) {
		c.lastRebootCompletion = latest
		c.lastRebootFrom = from
		fmt.Printf("[nodeprep] %s: serialized reboot completed at %s\n", from, latest.UTC().Format(time.RFC3339))
	}
	return latest, from, nil
}

// expectedControlPlaneCount resolves the CP replica count for the quorum
// math: the profile's explicit expectedCount, else the KubeadmControlPlane
// replicas (design §6.4), else the CP nodes present on the cluster.
func (c *Controller) expectedControlPlaneCount(ctx context.Context, cp v1alpha1.ControlPlaneSpec) int {
	if cp.ExpectedCount > 0 {
		return cp.ExpectedCount
	}
	if n, err := kcpReplicas(ctx, c.dyn); err == nil && n > 0 {
		return n
	}
	n := 0
	for _, obj := range c.nodeIndexer.List() {
		if isControlPlane(obj.(*corev1.Node)) {
			n++
		}
	}
	return n
}

func (c *Controller) countBusyFlashers(ctx context.Context, exclude string) int {
	return c.countInPhase(ctx, exclude, v1alpha1.PhaseFlashing)
}

// countBusyControlPlanes counts control-plane NodePreps that are consuming
// the maintenance window (design §6.4): past Provisioning, or admitted while
// still in Provisioning/Pending. A peer parked with MaintenanceAdmitted=False
// is waiting, not busy — counting it deadlocks the window (every member
// waits on every other). Self is excluded by name; the reconciled node's own
// admission is decided from the returned count.
func (c *Controller) countBusyControlPlanes(ctx context.Context, exclude string) (int, error) {
	list, err := c.dyn.Resource(nodePrepsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetName() == exclude {
			continue
		}
		if node, ok, _ := c.nodeIndexer.GetByKey(item.GetName()); !ok || !isControlPlane(node.(*corev1.Node)) {
			continue
		}
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		admitted := ""
		conds, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
		for _, cnd := range conds {
			m, ok := cnd.(map[string]interface{})
			if !ok {
				continue
			}
			if m["type"] == v1alpha1.ConditionMaintenanceAdmitted {
				if s, ok := m["status"].(string); ok {
					admitted = s
				}
				break
			}
		}
		if BusyControlPlane(v1alpha1.Phase(phase), admitted) {
			n++
		}
	}
	return n, nil
}

func (c *Controller) countInPhase(ctx context.Context, exclude string, phase v1alpha1.Phase) int {
	list, err := c.dyn.Resource(nodePrepsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0
	}
	n := 0
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetName() == exclude {
			continue
		}
		p, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		if v1alpha1.Phase(p) == phase {
			n++
		}
	}
	return n
}

func (c *Controller) patchConditions(ctx context.Context, name string, conds []metav1.Condition) {
	patch, err := json.Marshal(map[string]interface{}{"status": map[string]interface{}{"conditions": conds}})
	if err != nil {
		return
	}
	_, err = c.dyn.Resource(nodePrepsGVR).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	if err != nil {
		fmt.Printf("[nodeprep] failed patching conditions on %s: %v\n", name, err)
	}
}

// readyFor derives the Ready condition from the phase and step states.
func readyFor(phase v1alpha1.Phase, np *v1alpha1.NodePrep) (status, reason, message string) {
	switch phase {
	case v1alpha1.PhaseReady:
		return "True", v1alpha1.ReasonVerified, "node prepared and boot verified"
	case v1alpha1.PhaseFailed:
		return "False", v1alpha1.ReasonStepFailed, "a step exhausted its retry budget; see events and status.steps"
	default:
		for _, s := range np.Status.Steps {
			if s.State == v1alpha1.StepBlocked {
				return "False", v1alpha1.ReasonStepsBlocked, fmt.Sprintf("step %s blocked: %s", s.Name, s.Message)
			}
			if s.State == v1alpha1.StepFailed {
				return "False", v1alpha1.ReasonStepFailed, fmt.Sprintf("step %s failed: %s", s.Name, s.Message)
			}
		}
		return "False", v1alpha1.ReasonConverging, fmt.Sprintf("nodeprep converging at phase %s", phase)
	}
}

// nodeReady reports the kubelet-reported Ready condition. Adoption waits for
// it so a node's role label and taint are in place before it can be classed.
func nodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func isControlPlane(node *corev1.Node) bool {
	if _, ok := node.Labels["node-role.kubernetes.io/control-plane"]; ok {
		return true
	}
	if _, ok := node.Labels["node-role.kubernetes.io/master"]; ok {
		return true
	}
	// A node registers with its control-plane taint before kubeadm applies
	// the role label. Checking only labels let the controller adopt a
	// freshly repaved control plane as a worker and walk it despite
	// controlPlane.prep=false (1.1.0, vm-cp-pool-03). The label still
	// matters: an untainted control plane must count too.
	for _, t := range node.Spec.Taints {
		if t.Key == "node-role.kubernetes.io/control-plane" || t.Key == "node-role.kubernetes.io/master" {
			return true
		}
	}
	return false
}

// decodeInto converts an unstructured object into a typed struct via JSON.
func decodeInto(u *unstructured.Unstructured, out interface{}) error {
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
