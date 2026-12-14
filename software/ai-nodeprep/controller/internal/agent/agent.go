package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"spectrocloud.com/nodeprep/api/v1alpha1"
	"spectrocloud.com/nodeprep/internal/k8sutil"
)

var nodePrepsGVR = schema.GroupVersionResource{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Resource: "nodepreps"}

// maxStepAttempts is the counted retry budget for a step. Failures that look
// like transient infrastructure (DNS down, API server unreachable while the
// control plane forms) are paced but NOT counted against it — see
// transientRetryError and the StepFailed arm of runStage (1.1.0).
const maxStepAttempts = 10

// podExecFunc executes a command in a pod container (test seam).
type podExecFunc func(ctx context.Context, namespace, pod, container string, args []string) (string, error)

// drainFunc drains the node before a serialized reboot. done=false means the
// drain is still in progress; message is the ledger/condition text.
type drainFunc func(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (done bool, message string, err error)

// Agent is the node-side engine. It is stateless across restarts: all
// progress lives in the NodePrep status (design §2 principle 1).
type Agent struct {
	client        kubernetes.Interface
	dyn           dynamic.Interface
	restConfig    *rest.Config
	podExecFn     podExecFunc
	drainFn       drainFunc
	vgpuDrainFn   drainFunc
	evictPodFn    func(ctx context.Context, namespace, name string) error
	nodeName      string
	ns            string
	interval      time.Duration
	allowReboot   bool
	hostMutations bool
	rebootCommand string

	// execFn, when set, replaces the nsenter host exec entirely (test seam —
	// the unit environment has no /host; same pattern as hostToolRoot).
	execFn func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error)

	// verifyOnly marks a boot-verify pass: the firmware-config step runs
	// detect-only (no reset/set, no reboot request) — a Ready node's
	// verification must never rewrite firmware NV (0.1.72).
	verifyOnly bool

	// Host filesystem locations (mounted via hostPath in the DaemonSet).
	hostKubeletDir string
	hostEtcUdev    string
	hostRunDir     string
	bfbDir         func() string
	spcxDir        func() string
	hostEtcDir     func() string

	// mellanoxFns is the Mellanox PCI inventory from the latest scan.
	mellanoxFns []pciDevice

	// mftCache holds per-PCI-address MFT classification results; failures
	// are not cached so a classification that ran before MFT was installed
	// corrects itself on a later refresh.
	mftCache map[string]mftInfo

	// mlxconfigUnexposed memoizes, per PCI address, the managed NV keys the
	// device does not expose — learned from every full-table read (the
	// authority) via refreshMlxconfigExposure. The Ready-phase selective
	// query must not name them: mlxconfig rejects the whole query with
	// "-E- The Device doesn't support <KEY> parameter", which forced a
	// full-table fallback on EVERY verify pass on the demo cluster's
	// ConnectX-4 Lx rails (Kevin, 2026-09-23) — the walk already knew the
	// key was unexposed and simply never told the verify. A key absent from
	// a full read is the same fact addKV gates the walk's set on, so
	// filtering candidates with it cannot hide drift: a key the device does
	// not carry can never be in the walk's managed set. In-memory per agent
	// process; entries clear as soon as a full read shows the key present.
	mlxconfigUnexposed map[string]map[string]bool

	// mftPendingLogged fires the one-line "MFT not installed yet" inventory
	// notice once per process instead of per device per cycle (found noisy
	// live on a fresh node: 4 lines × every poll cycle through the whole
	// Provisioning window before aptPackages installs MFT).
	mftPendingLogged bool

	// rebootIssued guards the one-shot reboot execution per boot.
	rebootIssued bool

	// pendingReboot accumulates reboot requests raised by step bodies
	// during a stage pass; checkpointReboot fires them once the walk goes
	// quiet (bash needs_reboot semantics, design §5.2). A recorded request
	// also blocks the stage transition and a halt-now request stops the
	// pass itself (0.1.66) — the walk can no longer carry a pending reboot
	// into later steps or stages.
	pendingReboot []rebootRequest

	// stageProgressed reports whether the last runStage pass changed any
	// step's state or attempts — the quiescence signal for the checkpoint.
	stageProgressed bool

	// cpRole caches the node's control-plane role label for ~1min; the §6.4
	// admission gate fails closed on it (nodeIsControlPlane).
	cpRole      bool
	cpRoleKnown bool
	cpRoleUntil time.Time

	// krel caches the host's uname -r for package-name expansion
	// ($(uname -r) in firmware.doca.packages); fetched once per process.
	krel      string
	krelKnown bool

	// fipsWaitLogged / fipsReadyLogged dedup the waitForFipsKernel gate's
	// log line and event to one occurrence per agent process. A kernel
	// change only happens across a reboot, and a reboot restarts the pod —
	// so a fresh process always observes the new kernel.
	fipsWaitLogged  bool
	fipsReadyLogged bool

	// noPrepLogged keeps the "no NodePrep yet" line to one occurrence
	// instead of one per poll cycle.
	noPrepLogged bool

	// skipLogged dedups the per-device mlxconfig skip lines (0.1.82,
	// Kevin: the inventory-cycle repetition filled the logs with
	// superfluous information): "not rail-mapped in spec.rails" and "does
	// not expose <key>" are static facts of the hardware — they log once
	// per process, keyed by the full message (a changed reason for the
	// same device is a different line and logs again).
	skipLogged map[string]bool

	// backoffUntil paces re-running steps that just Failed (design §5.1
	// retry budget): in-memory, doubling with each consecutive failure,
	// cleared on success and on the resume annotation.
	backoffUntil map[string]time.Time

	// transientFailures counts consecutive transient (infrastructure)
	// failures per step for pacing only. They never feed the counted retry
	// budget, so an API-server outage or a DNS failure cannot exhaust a step
	// (1.1.0). In-memory like backoffUntil: an agent restart resets the
	// pacing, never any durable state.
	transientFailures map[string]int

	// fwResetChips dedups the mlxfwreset firmware reset (0.1.59) to one run
	// per physical chip per step pass — the mezz's two PFs share one
	// firmware, so a reset staged for either function reinitializes both,
	// and a second reset would just bounce the driver again. Cleared at the
	// top of the steps that issue resets.
	fwResetChips map[string]bool

	// sriovRewindRequested is pass-scoped (reset at the top of runStage):
	// stepSriovNumVFs sets it when an imported Finalizing walk blocks on a
	// VF demand its Configuring stage never ran (0.1.60), and
	// maybeRewindImportedWalk consumes it after the step loop — the rewind
	// must ride runStage's own ledger patch, since a patch from inside the
	// step body would be clobbered by runStage's full-ledger write.
	sriovRewindRequested bool

	// sriovPluginBouncePending marks a failed device-plugin bounce (0.1.62):
	// the Ready-phase verify passes retry it via bounceSriovDevicePlugin
	// until it succeeds. In-memory by design — an agent restart loses one
	// retry, not the walk; the pod list is the only state.
	sriovPluginBouncePending bool

	// lastBootVerify paces Ready-phase boot-verify: verify runs immediately
	// on a boot change, otherwise at most every bootVerifyInterval (the
	// critical-step bodies cost hundreds of host commands per pass).
	lastBootVerify struct {
		bootID string
		at     time.Time
	}

	// hookDone remembers the boot-hook content already verified/enabled this
	// process lifetime, so the steady-state cycle costs zero host execs.
	hookDone string

	// ibCoreInitramfs remembers the ib_core modprobe.d content whose
	// initramfs refresh this process already ran or armed (see
	// stageIbCoreNetns) — the 10-minute update-initramfs must stay off the
	// steady-state poll.
	ibCoreInitramfs string

	// verbose (-verbose / NODEPREP_VERBOSE=true, troubleshooting) logs every
	// host exec in full: quiet sweeps and tool dumps (mlxconfig/flint
	// queries, the ACS lspci+setpci traffic) become visible again.
	verbose bool

	// vGPU orchestration (setvGPUs): cached nvidia-smi inventory keyed by
	// boot and type; the TTL keeps the 3k-line dump off every 5s poll while
	// the type is converging.
	vgpuInvBoot string
	vgpuInvType string
	vgpuInvAt   time.Time
	vgpuInfos   map[string]vgpuSMI

	// nodeprep taint cache for the post-Ready vGPU gate.
	taintKnown   bool
	taintPresent bool
	taintUntil   time.Time
}

// bootVerifyInterval paces the Ready-phase re-verification. A new boot
// always verifies immediately (design §6.1); between boots the drift check
// runs on this maintenance cadence, not every poll cycle.
const bootVerifyInterval = 5 * time.Minute

// maxLoadReboots is gone (0.1.51): the sriovNumVFs load-reboot attempt is
// now tracked in the sriov-nv-stage NodePrep annotation — durable across
// agent restarts and node reboots, unlike the in-memory counter 0.1.50
// used, which counted poll passes instead of reboots and reset on every
// boot (bl-r1-c2-06 reboot-cycled live).

func New(client kubernetes.Interface, dyn dynamic.Interface, restConfig *rest.Config, nodeName, ns string, interval time.Duration, allowReboot, hostMutations, verbose bool, rebootCommand string) *Agent {
	a := &Agent{
		client: client, dyn: dyn, restConfig: restConfig, nodeName: nodeName, ns: ns,
		interval: interval, allowReboot: allowReboot, hostMutations: hostMutations,
		verbose:           verbose,
		rebootCommand:     rebootCommand,
		backoffUntil:      map[string]time.Time{},
		transientFailures: map[string]int{},
		mftCache:          map[string]mftInfo{},
		hostKubeletDir:    "/host/var/lib/kubelet",
		hostEtcUdev:       "/host/etc/udev/rules.d",
		hostRunDir:        "/host/run",
		bfbDir:            func() string { return "/host/opt/spectrocloud/spcx/bfb" },
		spcxDir:           func() string { return "/host/opt/spectrocloud/spcx" },
		hostEtcDir:        func() string { return "/host/etc" },
	}
	a.podExecFn = a.execPod
	a.drainFn = a.drainNodeForReboot
	a.vgpuDrainFn = a.drainNodeForVGPUChange
	a.evictPodFn = a.evictPod
	return a
}

// Run drives the poll loop. Polling (rather than watches) keeps v0.1 small;
// the design's watch-driven engine replaces it in v0.2.
func (a *Agent) Run(ctx context.Context) error {
	bootID, err := readBootID()
	if err != nil {
		return fmt.Errorf("read boot_id: %w", err)
	}
	a.logf("starting on node %s, boot %s", a.nodeName, bootID)

	t := time.NewTicker(a.interval)
	defer t.Stop()
	for {
		a.cycle(ctx, bootID)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func readBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (a *Agent) fetchNodePrep(ctx context.Context) (*v1alpha1.NodePrep, error) {
	u, err := a.dyn.Resource(nodePrepsGVR).Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	np := &v1alpha1.NodePrep{}
	if err := json.Unmarshal(raw, np); err != nil {
		return nil, err
	}
	return np, nil
}

func (a *Agent) fetchProfile(ctx context.Context, np *v1alpha1.NodePrep) (*v1alpha1.NodePrepProfile, error) {
	profilesGVR := schema.GroupVersionResource{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Resource: "nodeprepprofiles"}
	u, err := a.dyn.Resource(profilesGVR).Get(ctx, np.Spec.ProfileRef.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	p := &v1alpha1.NodePrepProfile{}
	if err := json.Unmarshal(raw, p); err != nil {
		return nil, err
	}
	return p, nil
}

// logf prints the agent's log line. Every host action, step result, and
// phase transition flows through here (design §2: observable by default),
// so pod logs alone tell an operator what the agent did and why.
func (a *Agent) logf(format string, args ...interface{}) {
	fmt.Printf("[nodeprep-agent] "+format+"\n", args...)
}

// logOnce emits a line at most once per process — for skip messages that
// would otherwise repeat on every walk and boot-verify pass. Only step
// bodies call this (single walk goroutine).
func (a *Agent) logOnce(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if a.skipLogged == nil {
		a.skipLogged = map[string]bool{}
	}
	if a.skipLogged[msg] {
		return
	}
	a.skipLogged[msg] = true
	a.logf("%s", msg)
}

func (a *Agent) emit(ctx context.Context, eventType, reason, message string) {
	a.logf("event %s %s: %s", eventType, reason, message)
	k8sutil.Emit(ctx, a.client, v1alpha1.NodePrepKind, a.nodeName, eventType, reason, message)
}

// patchStatus merges a partial status onto the NodePrep status subresource.
func (a *Agent) patchStatus(ctx context.Context, partial map[string]interface{}) error {
	patch, err := json.Marshal(map[string]interface{}{"status": partial})
	if err != nil {
		return err
	}
	_, err = a.dyn.Resource(nodePrepsGVR).Patch(ctx, a.nodeName, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	return err
}

func (a *Agent) setPhase(ctx context.Context, phase v1alpha1.Phase, reason, message string) error {
	if err := a.patchStatus(ctx, map[string]interface{}{"phase": string(phase)}); err != nil {
		a.logf("phase patch to %s failed: %v", phase, err)
		return err
	}
	a.emit(ctx, corev1.EventTypeNormal, "PhaseTransition", fmt.Sprintf("phase -> %s (%s): %s", phase, reason, message))
	return nil
}

// syncColdPhase mirrors the SR-IOV cold halt into .status.phase (0.1.54):
// while the ColdRebootRequired condition is True mid-walk in Finalizing,
// the phase reads ColdRebootRequired so an operator sees at a glance that
// the node waits for a manual power cycle; when the condition clears the
// phase resumes the Finalizing walk it parked. Both directions only fire
// on an actual mismatch, so the 5s poll never churns the phase. A Ready
// node (boot-verify re-runs the sriov step body) and a Failed node keep
// their phase — the condition alone names the situation there, and
// resuming from the ledger stage would wrongly demote Ready.
func (a *Agent) syncColdPhase(ctx context.Context, np *v1alpha1.NodePrep) {
	cold := k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionColdRebootRequired) == "True"
	switch {
	case cold && np.Status.Phase == v1alpha1.PhaseFinalizing:
		if err := a.setPhase(ctx, v1alpha1.PhaseColdRebootRequired, "cold reboot required",
			"firmware NV changes need a manual power cycle (power off, then on); the walk parks here until then"); err == nil {
			np.Status.Phase = v1alpha1.PhaseColdRebootRequired
		}
	case !cold && np.Status.Phase == v1alpha1.PhaseColdRebootRequired:
		if err := a.setPhase(ctx, v1alpha1.PhaseFinalizing, "cold halt resolved",
			"the ColdRebootRequired condition cleared; the parked Finalizing walk resumes"); err == nil {
			np.Status.Phase = v1alpha1.PhaseFinalizing
		}
	}
}

// cycle is one reconciliation pass.
func (a *Agent) cycle(ctx context.Context, bootID string) {
	np, err := a.fetchNodePrep(ctx)
	if err != nil {
		// Almost always "not adopted yet": the controller creates the
		// NodePrep only when a profile's nodeSelector matches this node.
		// Log once so an idle agent is explainable from its logs alone.
		if !a.noPrepLogged {
			a.noPrepLogged = true
			a.logf("no NodePrep object for node %s yet (%v); waiting for the controller to adopt it", a.nodeName, err)
		}
		return
	}
	a.noPrepLogged = false

	// Status is ignored on CREATE for CRDs with a status subresource, so a
	// NodePrep created before the controller wrote the initial phase (or one
	// created by hand) arrives with an empty phase. Pending is the canonical
	// start (design §5.2); heal it instead of idling in UnknownPhase.
	if np.Status.Phase == "" {
		np.Status.Phase = v1alpha1.PhasePending
		if err := a.patchStatus(ctx, map[string]interface{}{"phase": string(v1alpha1.PhasePending)}); err != nil {
			a.logf("initial phase patch failed: %v", err)
			return
		}
	}
	profile, err := a.fetchProfile(ctx, np)
	if err != nil {
		a.emit(ctx, corev1.EventTypeWarning, "ProfileMissing", fmt.Sprintf("profile %s unavailable: %v", np.Spec.ProfileRef.Name, err))
		return
	}

	// Control-plane prep gate (1.1.0): the controller enforces
	// controlPlane.prep at adoption, but a NodePrep created while the CP role
	// was not yet visible (or before the profile set prep=false) would
	// otherwise keep walking on the agent side. Freeze it here too — the
	// controller's gate only stops new adoption, and its retained NodePrep
	// is meant to stay frozen.
	if !profile.Spec.ControlPlane.PrepOn() && a.nodeIsControlPlane(ctx) {
		a.logOnce("profile %s sets controlPlane.prep=false; holding this control-plane node", np.Spec.ProfileRef.Name)
		return
	}

	// Profile edit (design §5.1, the coarse v0.1 form of inputsHash): a new
	// profile generation invalidates every step — the machine re-walks from
	// Provisioning and each step re-converges. All steps are idempotent
	// (detect first, apply only what's missing), so a no-op edit just
	// re-verifies. The observed generation is advanced here so the re-open
	// happens exactly once per edit; per-step input hashing lands with real
	// Apply.
	if profile.Generation != np.Status.ObservedProfileGeneration {
		a.logf("profile %s generation %d -> %d; re-opening all steps",
			np.Spec.ProfileRef.Name, np.Status.ObservedProfileGeneration, profile.Generation)
		// A node that was Ready before this re-walk may need a reboot to
		// remove iommu=pt. Mark it so the controller can serialize those
		// reboots across the fleet (one Ready-origin reboot at a time); the
		// annotation is cleared after the boot or when the node is Ready
		// again.
		wasReady := np.Status.Phase == v1alpha1.PhaseReady
		if wasReady && profile.Spec.DevicePassthrough.SuppressIOMMUPassthrough() {
			if err := a.setAnnotation(np, v1alpha1.ReadyRebootAnnotation, "pending"); err != nil {
				a.logf("ready-reboot annotation write failed: %v", err)
			}
		}
		steps := np.Status.Steps
		for i := range steps {
			if steps[i].State == v1alpha1.StepPending {
				continue
			}
			steps[i] = v1alpha1.StepStatus{Name: steps[i].Name, Stage: steps[i].Stage, State: v1alpha1.StepPending}
		}
		a.pendingReboot = nil // the re-walk raises fresh requests as it converges
		if err := a.patchStatus(ctx, map[string]interface{}{
			"steps":                     steps,
			"observedProfileGeneration": profile.Generation,
		}); err != nil {
			a.logf("profile-change reset failed: %v", err)
			return
		}
		np.Status.Steps = steps
		np.Status.ObservedProfileGeneration = profile.Generation
		a.emit(ctx, corev1.EventTypeNormal, "ProfileChanged",
			fmt.Sprintf("profile %s generation %d; all steps re-opened", np.Spec.ProfileRef.Name, profile.Generation))
		a.setPhase(ctx, v1alpha1.PhaseProvisioning, "profile changed",
			fmt.Sprintf("profile generation %d applied; steps re-opened", profile.Generation))
		return
	}

	// Boot protocol (design §5.2): detect boot_id changes, clear the
	// RebootRequired condition, count the reboot, and re-verify at boot.
	changedBoot := np.Status.BootID != "" && np.Status.BootID != bootID
	if changedBoot || np.Status.BootID == "" {
		perStage := np.Status.Reboots.PerStage
		if perStage == nil {
			perStage = map[string]int{}
		}
		total := np.Status.Reboots.Total
		phase := np.Status.Phase
		if changedBoot {
			total++
			perStage[string(phase)]++
		}
		steps := np.Status.Steps
		conds := np.Status.Conditions
		if changedBoot {
			k8sutil.SetCondition(&conds, v1alpha1.ConditionBootVerified, "False", v1alpha1.ReasonPending,
				"new boot detected; runtime-critical steps must re-verify before the taint is released", 0)
			k8sutil.SetCondition(&conds, v1alpha1.ConditionRebootRequired, "False", v1alpha1.ReasonVerified,
				"reboot completed (boot_id changed)", 0)
			// Runtime-transient steps re-verify at every boot (bash
			// complete-stage semantics: the OS-level state is (re)established
			// after the last reboot, not before it). A nodeprep-requested
			// reboot after these steps ran — e.g. a Configuring mlxconfig
			// reboot riding into the Finalizing stage — wipes the OS-level
			// state: sriov_numvfs resets to 0 on the driver re-probe, the
			// per-VF sriov/ sysfs dirs vanish with it, setpci's ACS clears
			// are lost, and the VF netdevs' MTU/link state (ip link) resets.
			// Done steps never re-run, so without this the walk parks forever
			// (found live on bl-r1-c2-02: vfGuids blocked on absent sriov/0
			// while sriovNumVFs read Done "0→1" against a host showing
			// numvfs=0). All four are cheap, detect-first and idempotent:
			// converged hosts re-verify in one pass.
			// The OVS steps re-open too: the eswitch mode the flip leaves
			// behind, the bridges and the DPDK port attachments are all
			// runtime state that a boot wipes (ovsdb-server is not running
			// post-boot until the setup step starts it; the bash re-runs
			// fn_set_vfs's OVS block and fn_add_pfs_to_rail_bridges in the
			// at-boot precomplete pass). losslessRoce re-opens for the same
			// reason (PFC/ECN are NIC runtime state) and — with ovsBridges —
			// preserves the bash's boot-pass order: fn_set_lossless_roce
			// configures the PF before fn_add_pfs_to_rail_bridges hands it
			// to OVS's PMD. ovsSetup runs before ovsBridges in the ledger,
			// so a fresh boot converges OVS before the ports attach.
			for i := range steps {
				switch steps[i].Name {
				case "sriovNumVFs", "vfGuids", "disableACS", "udevRules", "ovsSetup", "ovsBridges", "losslessRoce":
					if steps[i].State == v1alpha1.StepDone {
						steps[i] = v1alpha1.StepStatus{Name: steps[i].Name, Stage: steps[i].Stage, State: v1alpha1.StepPending}
					}
				}
			}
		}
		if err := a.patchStatus(ctx, map[string]interface{}{
			"bootId": bootID,
			"reboots": map[string]interface{}{
				"total":    total,
				"perStage": perStage,
			},
			"conditions": conds,
			"steps":      steps,
		}); err != nil {
			a.logf("boot sync failed: %v", err)
			return
		}
		// Mirror what was patched back into the in-memory np: runStage below
		// reads np.Status.Reboots.Total, and the cycle that detects the boot
		// must already see the incremented count. Without the mirror the
		// first post-boot pass re-derives the pre-boot stage outcome — a
		// staged SR-IOV load re-requested its warm reboot from a stale
		// reboots=0, and the stale request fired a second reboot from the
		// next quiet checkpoint (live on bl-r1-c2-06, 0.1.51).
		np.Status.Reboots.Total = total
		np.Status.Reboots.PerStage = perStage
		if changedBoot {
			a.emit(ctx, corev1.EventTypeNormal, "BootDetected", fmt.Sprintf("boot changed %s -> %s; reboot #%d recorded", np.Status.BootID, bootID, total))
			// A serialized reboot just completed: record the time so the
			// controller can hold the next node back for policy.rebootDelay,
			// then free the window and restore schedulability.
			if np.Annotations[v1alpha1.ReadyRebootAnnotation] != "" {
				if err := a.setAnnotation(np, v1alpha1.RebootCompletedAnnotation, time.Now().UTC().Format(time.RFC3339)); err != nil {
					a.logf("reboot-completed annotation write failed: %v", err)
				}
			}
			np.Status.BootID = bootID
			np.Status.Conditions = conds
			a.clearReadyRebootAnnotation(ctx, np)
			if !vGPUChangeInProgress(np) {
				if err := a.uncordonAfterDrain(ctx, np); err != nil {
					a.logf("uncordon after drain: %v", err)
				}
			}
		}
	}

	// The cold halt shows in the phase at a glance (0.1.54); see
	// syncColdPhase. Runs before every early return so the phase stays
	// truthful even while a requested reboot holds the walk.
	a.syncColdPhase(ctx, np)

	// Resume annotation on a Failed NodePrep (design §5.2 recovery).
	if np.Status.Phase == v1alpha1.PhaseFailed {
		if _, ok := np.Annotations[v1alpha1.ResumeAnnotation]; ok {
			if err := a.removeAnnotation(ctx, v1alpha1.ResumeAnnotation); err == nil {
				a.backoffUntil = map[string]time.Time{}
				steps := np.Status.Steps
				for i := range steps {
					if steps[i].State == v1alpha1.StepFailed {
						steps[i] = v1alpha1.StepStatus{Name: steps[i].Name, Stage: steps[i].Stage, State: v1alpha1.StepPending}
					}
				}
				_ = a.patchStatus(ctx, map[string]interface{}{"steps": steps})
				a.setPhase(ctx, v1alpha1.PhaseProvisioning, "resume", "resume annotation processed; steps reset")
				a.emit(ctx, corev1.EventTypeNormal, "Resumed", "NodePrep resumed by operator annotation")
				return
			}
		}
	}

	// Install the boot hook before anything can reboot the node — including
	// the FIPS wait below. The hook is the only thing that clears stale
	// kubelet manager state BEFORE kubelet starts; a node whose hook was
	// still uninstalled when the FIPS action rebooted it came back with
	// kubelet refusing to start ("the expected machine state is different
	// from the real one") and was lost. Installing two files plus a unit is
	// not a firmware/kernel operation, so it is deliberately outside the
	// FIPS hold (1.1.0, Kevin). Mutations-gated like every host write.
	if a.mutationsAllowed(profile) {
		if msg, err := a.ensureBootHook(profile); err != nil {
			a.logf("boot hook install failed: %v", err)
		} else if msg != "" {
			a.logf("boot hook: %s", msg)
		}
	}

	// FIPS-kernel gate (1.1.0, Kevin): FIPS environments boot the node from
	// MAAS on a non-FIPS kernel while a Palette cluster-profile action
	// installs Ubuntu Pro's FIPS kernel. With spec.selection.waitForFipsKernel
	// set, nothing may touch the host until the running kernel is the FIPS
	// one — inventory, the walk and boot-verify all wait, so
	// DOCA and the kernel installation cannot run in parallel. The check is
	// cheap (uname -r, cached per process) and the hold is silent after the
	// first line + event. A reboot into the FIPS kernel starts a fresh agent
	// process, which clears both flags and proceeds normally.
	if profile.Spec.Selection.GetWaitForFipsKernel() {
		release, err := a.kernelRelease(nil)
		if err != nil {
			if !a.fipsWaitLogged {
				a.fipsWaitLogged = true
				msg := fmt.Sprintf("cannot determine the running kernel (%v); holding all nodeprep actions until it is readable", err)
				a.logf("waitForFipsKernel: %s", msg)
				a.emit(ctx, corev1.EventTypeWarning, "WaitingForFipsKernel", msg)
			}
			return
		}
		if !fipsKernel(release) {
			if !a.fipsWaitLogged {
				a.fipsWaitLogged = true
				msg := fmt.Sprintf("running kernel %q is not a FIPS kernel; holding all nodeprep actions until the FIPS kernel boots (spec.selection.waitForFipsKernel)", release)
				a.logf("waitForFipsKernel: %s", msg)
				a.emit(ctx, corev1.EventTypeNormal, "WaitingForFipsKernel", msg)
			}
			return
		}
		if !a.fipsReadyLogged {
			a.fipsReadyLogged = true
			a.logf("waitForFipsKernel: running FIPS kernel %q; nodeprep actions enabled", release)
		}
	}

	// Refresh inventory each cycle (cheap, sysfs-only in v0.1).
	if err := a.refreshInventory(ctx, np, profile); err != nil {
		a.logf("inventory scan failed: %v", err)
	}

	// A requested reboot is in flight (design §5.2 config→reboot→precomplete):
	// hold the walk. The host is about to go down — running further steps
	// (kubelet restarts, driver markers) on a dying host is wasted work and
	// the ledger reads wrong afterwards. The boot_id change clears the
	// condition above and re-verification resumes the walk. Without
	// -allow-reboot there is nothing to wait for: keep walking so the
	// blocked steps stay visible.
	if a.allowReboot && k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionRebootRequired) == "True" {
		// The request is durable in status, but the reboot command is a
		// one-shot per agent process. A process that starts after the
		// condition was recorded (agent rollout, crash) would otherwise hold
		// the walk forever: re-arm the reboot from the condition it sees.
		if !a.rebootIssued {
			reason, message := rebootCondition(np)
			a.logf("reboot requested and pending; re-arming it after an agent restart")
			a.requestReboot(ctx, reason, message)
		}
		a.logf("reboot requested and pending; holding the walk until the boot_id changes")
		return
	}

	// Run the current stage. The cold overlay phase (0.1.54) belongs here
	// too: parking the phase must not stop the walk, because the Finalizing
	// step bodies are what re-check sriov_totalvfs and observe the
	// convergence after the operator's power cycle. Without the case the
	// switch idled in UnknownPhase and the halt could never clear
	// (0.1.55; found live on bl-r1-c2-06 during its power cycle).
	switch np.Status.Phase {
	case v1alpha1.PhasePending, v1alpha1.PhaseProvisioning, v1alpha1.PhaseFlashing, v1alpha1.PhaseConfiguring, v1alpha1.PhaseFinalizing, v1alpha1.PhaseColdRebootRequired:
		a.runStage(ctx, np, profile)
		a.checkpointReboot(ctx)
	case v1alpha1.PhaseReady:
		a.pendingReboot = nil // goals met; the walk no longer owes a reboot
		// A vGPU type swap owns the cordon until finishVGPUChange uncordons
		// it after the new types are set; the Ready loop must not release it
		// early.
		if !vGPUChangeInProgress(np) {
			if err := a.uncordonAfterDrain(ctx, np); err != nil {
				a.logf("uncordon after drain: %v", err)
			}
		}
		a.clearReadyRebootAnnotation(ctx, np)
		a.verifyReady(ctx, np, profile, bootID)
		a.reconcileVGPU(ctx, np, profile, bootID)
	case v1alpha1.PhaseFailed:
		a.pendingReboot = nil // hold; recovery is the resume annotation (design §5.2)
	default:
		a.emit(ctx, corev1.EventTypeWarning, "UnknownPhase", fmt.Sprintf("unknown phase %q", np.Status.Phase))
	}
}

// nodeIsControlPlane reports whether this node carries the control-plane
// role label (design §6.4 gate). Cached ~1min; until the first successful
// read it conservatively reports control plane so the admission gate fails
// closed — a worker merely idles one cycle, a CP never preps un-admitted.
func (a *Agent) nodeIsControlPlane(ctx context.Context) bool {
	if time.Now().Before(a.cpRoleUntil) {
		return a.cpRole
	}
	node, err := a.client.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		if !a.cpRoleKnown {
			a.logf("control-plane role check failed (%v); holding CP admission gate until the node is readable", err)
			return true
		}
		return a.cpRole // stale but recent answer
	}
	cp := false
	if _, ok := node.Labels["node-role.kubernetes.io/control-plane"]; ok {
		cp = true
	}
	if _, ok := node.Labels["node-role.kubernetes.io/master"]; ok {
		cp = true
	}
	// The role label lands after registration; the control-plane taint does
	// not. Checking both is what keeps a freshly repaved CP out of worker
	// treatment (1.1.0, vm-cp-pool-03).
	for _, t := range node.Spec.Taints {
		if t.Key == "node-role.kubernetes.io/control-plane" || t.Key == "node-role.kubernetes.io/master" {
			cp = true
		}
	}
	a.cpRole, a.cpRoleKnown, a.cpRoleUntil = cp, true, time.Now().Add(time.Minute)
	return cp
}

func (a *Agent) removeAnnotation(ctx context.Context, key string) error {
	patch, _ := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": map[string]interface{}{key: nil}},
	})
	_, err := a.dyn.Resource(nodePrepsGVR).Patch(ctx, a.nodeName, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// clearReadyRebootAnnotation frees the one-at-a-time Ready-origin reboot
// window: it runs after the reboot that removed iommu=pt, or when the node
// reaches Ready without needing one. The controller then admits the next
// annotated NodePrep.
func (a *Agent) clearReadyRebootAnnotation(ctx context.Context, np *v1alpha1.NodePrep) {
	if np == nil || np.Annotations[v1alpha1.ReadyRebootAnnotation] == "" {
		return
	}
	if err := a.removeAnnotation(ctx, v1alpha1.ReadyRebootAnnotation); err != nil {
		a.logf("ready-reboot annotation clear failed: %v", err)
		return
	}
	delete(np.Annotations, v1alpha1.ReadyRebootAnnotation)
}

// setAnnotation patches one metadata annotation and mirrors it into np's
// in-memory copy, so a later read of np.Annotations sees the value the API
// now holds (stepSriovNumVFs advances the sriov-nv-stage machine through
// this on state transitions only — SetCondition-style no-op semantics keep
// the 5s poll from churning resourceVersions).
func (a *Agent) setAnnotation(np *v1alpha1.NodePrep, key, value string) error {
	patch, _ := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": map[string]interface{}{key: value}},
	})
	_, err := a.dyn.Resource(nodePrepsGVR).Patch(context.Background(), a.nodeName, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return err
	}
	if np.Annotations == nil {
		np.Annotations = map[string]string{}
	}
	np.Annotations[key] = value
	return nil
}

// refreshInventory scans sysfs and writes nics/gpus to status. The patch and
// its log line fire only when the scan changed, so an idle node does not
// churn the NodePrep's resourceVersion every poll cycle.
func (a *Agent) refreshInventory(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) error {
	nics, gpus, mellanox, err := scanInventory(profile)
	if err != nil {
		return err
	}
	if len(mellanox) > 0 {
		a.enrichMellanox(mellanox)
		// Re-render from the enriched devices, PFs only (0.1.57): the
		// previous index mapping nics[i] = mellanox[i] silently depended
		// on nics and mellanox having the same length and order.
		nics = nics[:0]
		for _, d := range mellanox {
			if d.isVF {
				continue
			}
			nics = append(nics, d.nicStatus())
		}
	}
	a.mellanoxFns = mellanox
	if reflect.DeepEqual(np.Status.Nics, nics) && reflect.DeepEqual(np.Status.Gpus, gpus) {
		return nil
	}
	physical, virtual := countGPUs(gpus)
	a.logf("inventory: NICs %d, Mellanox functions %d", len(nics), len(mellanox))
	a.logf("inventory: physical GPUs %d, vGPUs %d", physical, virtual)
	np.Status.Nics = nics
	np.Status.Gpus = gpus
	return a.patchStatus(ctx, map[string]interface{}{
		"nics": nics,
		"gpus": gpus,
	})
}

// runStage executes the steps of the current phase, advances on completion,
// and enforces the flash window / CP admission gates (design §5.2, §9.1).
func (a *Agent) runStage(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) {
	phase := walkStageFor(np.Status.Phase)
	// Quiescence signal for the reboot checkpoint: only a pass that actually
	// changed a step counts as progress; early returns (admission gates, the
	// halt-now hold, the pending-reboot stage block) leave it false so a
	// recorded request still fires.
	a.stageProgressed = false
	// Pass-scoped request from the step bodies (sriovNumVFs sets it when an
	// imported Finalizing walk blocks on a VF raise its Configuring stage
	// never ran); consumed by maybeRewindImportedWalk after the step loop.
	a.sriovRewindRequested = false
	if phase == v1alpha1.PhasePending {
		a.setPhase(ctx, v1alpha1.PhaseProvisioning, "start", "inventory done; starting provisioning")
		return
	}

	// A halt-now reboot request (requestRebootHalt) recorded by a previous
	// pass stops this one before any step runs: the host is carrying a
	// staged but unapplied install, and this pass is the quiet pass
	// checkpointReboot fires the reboot from. Without the hold the walk
	// would keep consuming steps against a host that is about to reboot.
	if a.hasHaltNowRequest() {
		a.logf("halt-now reboot request pending; holding the stage pass until the boot_id changes")
		return
	}

	// Admission gates: flashing requires the fleet window; control-plane
	// prep requires the serial maintenance window (design §6.4).
	if phase == v1alpha1.PhaseProvisioning {
		if k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionFlashAdmitted) == "False" {
			return // controller will flip the condition; next cycle proceeds
		}
		// A missing MaintenanceAdmitted condition is NOT consent: the
		// controller sets it on its first reconcile, and prepping before
		// that would let a freshly adopted CP run in parallel with an
		// admitted peer (found live: a queued CP walked Provisioning and
		// requested a reboot while another member was mid-prep).
		if a.nodeIsControlPlane(ctx) &&
			k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionMaintenanceAdmitted) != "True" {
			return
		}
	}

	defs := stepsForStage(phase)
	ledger := ensureSteps(np.Status.Steps, defs, phase)
	np.Status.Steps = ledger

	blocked, failed, allDone := false, false, true
	for _, def := range defs {
		s := stepByName(ledger, def.name)
		if s == nil {
			continue // cannot happen: ensureSteps adds every def
		}
		if s.State == v1alpha1.StepDone {
			continue
		}
		if until, ok := a.backoffUntil[s.Name]; ok && time.Now().Before(until) {
			allDone = false // pacing a recent failure; retry on a later cycle
			continue
		}
		prev := *s
		state, msg := def.run(a, np, profile)
		s.Message = msg
		var wait time.Duration
		transient := false
		switch state {
		case v1alpha1.StepDone:
			s.State = v1alpha1.StepDone
			now := metav1.Now()
			s.CompletedAt = &now
			delete(a.backoffUntil, s.Name)
			delete(a.transientFailures, s.Name)
		case v1alpha1.StepBlocked:
			s.State = v1alpha1.StepBlocked
			blocked = true
			allDone = false
		case v1alpha1.StepFailed:
			s.State = v1alpha1.StepFailed
			allDone = false
			// Infrastructure-level failures (DNS down, API server unreachable
			// while the control plane forms) are expected to heal. Pace them
			// with their own in-memory counter and retry indefinitely: they
			// must not consume the counted budget, or a short control-plane
			// outage fails a node that would have converged (1.1.0).
			if transientRetryError(s.Message) {
				transient = true
				if a.transientFailures == nil {
					a.transientFailures = map[string]int{}
				}
				a.transientFailures[s.Name]++
				wait = stepBackoff(a.interval, a.transientFailures[s.Name])
				a.backoffUntil[s.Name] = time.Now().Add(wait)
				break
			}
			// A real failure restarts the transient pacing (that counter is
			// for pacing only) and consumes one counted attempt.
			delete(a.transientFailures, s.Name)
			s.Attempts++
			// Pacing: hold the step back for a doubling interval so a
			// flaky mirror cannot burn the whole budget in one poll window
			// (in-memory only; an agent restart just resets the pacing).
			wait = stepBackoff(a.interval, s.Attempts)
			a.backoffUntil[s.Name] = time.Now().Add(wait)
			if s.Attempts >= maxStepAttempts {
				failed = true
			}
		}
		// Every step result change is logged, so pod logs alone tell an
		// operator what ran and why (design §2). Unchanged results stay
		// silent to keep the 5s poll from spamming.
		switch {
		case transient:
			// Log every occurrence: during an outage this paced line is the
			// evidence that the walk is alive and waiting rather than wedged.
			if s.State != prev.State {
				a.stageProgressed = true
			}
			a.logf("step %s failed transiently (not counted, retry in %s): %s", def.name, wait, s.Message)
		case s.State != prev.State || s.Message != prev.Message || s.Attempts != prev.Attempts:
			// Message-only churn is not progress (a blocked step re-reports
			// the same wall every cycle); state and attempt changes are.
			if s.State != prev.State || s.Attempts != prev.Attempts {
				a.stageProgressed = true
			}
			switch s.State {
			case v1alpha1.StepDone:
				a.logf("step %s done: %s", def.name, s.Message)
			case v1alpha1.StepBlocked:
				a.logf("step %s blocked: %s", def.name, s.Message)
			case v1alpha1.StepFailed:
				a.logf("step %s failed (attempt %d/%d, retry in %s): %s", def.name, s.Attempts, maxStepAttempts, wait, s.Message)
			default:
				a.logf("step %s -> %s: %s", def.name, s.State, s.Message)
			}
		}
		// A step body just recorded a halt-now request (DOCA install, bash
		// v105 L353 "rebooting now"): stop consuming the stage. Later steps
		// must not run against a host that is about to reboot — found live
		// on DSX Air 0.1.65, where mlxconfig ran in the same pass DOCA
		// finished and staged its own NV request on top. The ledger patch
		// below still persists this pass's results, and the stage block
		// keeps the walk from advancing over the steps that never ran.
		if a.hasHaltNowRequest() {
			a.logf("step %s requested an immediate reboot; halting the pass before later steps", def.name)
			break
		}
	}
	ledger, rewound := a.maybeRewindImportedWalk(np, ledger)
	if err := a.patchStatus(ctx, map[string]interface{}{"steps": ledger}); err != nil {
		a.logf("step ledger patch failed: %v", err)
	} else {
		np.Status.Steps = ledger
		if rewound {
			// The ledger now carries the re-opened Configuring stage; flip
			// the phase so the walk actually re-enters it. The guard
			// annotation goes down only after the phase patch succeeds — a
			// failed flip must re-fire the rewind next pass, not park it.
			if err := a.setPhase(ctx, v1alpha1.PhaseConfiguring, "vf raise rewind",
				"the walk was imported at Finalizing, but the profile's VF demand exceeds the committed NV; re-running Configuring so the mlxconfig step can raise NUM_OF_VFS"); err != nil {
				a.logf("sriov-rewind phase flip failed: %v", err)
			} else {
				np.Status.Phase = v1alpha1.PhaseConfiguring
				if err := a.setAnnotation(np, sriovRewoundAnnotation, time.Now().UTC().Format(time.RFC3339)); err != nil {
					a.logf("sriov-rewound annotation write failed: %v", err)
				}
			}
		}
	}

	if failed {
		name := firstStepNamed(ledger, v1alpha1.StepFailed)
		a.emit(ctx, corev1.EventTypeWarning, "StepFailed",
			fmt.Sprintf("step %s exhausted %d attempts; NodePrep failed (resume with annotation %s)", name, maxStepAttempts, v1alpha1.ResumeAnnotation))
		a.setPhase(ctx, v1alpha1.PhaseFailed, "retry budget", "retry budget exhausted on "+name)
		return
	}
	if blocked {
		return // hold phase; the Ready condition names the blocked step
	}
	if !allDone {
		return // a step is Failed under budget; hold and retry — never advance past it
	}

	// Stage complete → advance. A recorded reboot request blocks the
	// transition first (bash v105 L938-943: NEEDREBOOT ends the stage at
	// fn_update_state <stage> reboot — the walk re-enters the SAME stage
	// after the boot instead of advancing). Found live on DSX Air 0.1.65:
	// the MlxConfigApplied request rode the quiet checkpoint while the walk
	// advanced to Finalizing, and Finalizing steps ran against the
	// staged-but-unapplied firmware state. The Ready transition stays
	// exempt: a request only a natural boot can satisfy (e.g. a firmware
	// ceiling above the wanted VF count) must not park a converged node
	// (checkpointReboot's doc carries that escape).
	next, ok := nextStage(phase)
	if !ok {
		return
	}
	if len(a.pendingReboot) > 0 && next != v1alpha1.PhaseReady {
		return
	}
	if next == v1alpha1.PhaseReady {
		a.finalizeAndVerify(ctx, np, profile)
		return
	}
	a.setPhase(ctx, next, "stage complete", fmt.Sprintf("all %s steps done", phase))
}

// finalizeAndVerify runs boot-verify before entering Ready (design §6.1).
func (a *Agent) finalizeAndVerify(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) {
	if a.bootVerify(ctx, np, profile) {
		conds := np.Status.Conditions
		k8sutil.SetCondition(&conds, v1alpha1.ConditionBootVerified, "True", v1alpha1.ReasonVerified,
			"runtime-critical steps verified on boot "+np.Status.BootID, 0)
		_ = a.patchStatus(ctx, map[string]interface{}{"conditions": conds})
		a.setPhase(ctx, v1alpha1.PhaseReady, "boot-verify", "all stages complete and boot verified; taint release follows")
		// The node's VF state is settled: bounce the NVIDIA Network
		// Operator's SR-IOV device plugin if one is running here, so it
		// restarts against the walk's final device inventory. The plugin
		// discovers VFs once at startup and does not watch sysfs — after a
		// VF-count change that lands without a reboot, its advertised
		// inventory goes stale (Kevin, 2026-09-04, live on the 4→0
		// downsize). Best-effort and AFTER the phase flip, so a bounce
		// failure can never hold the walk back from Ready; the replacement
		// pod may sit Pending for the few seconds until the controller
		// releases the taint, which the DaemonSet retries on its own.
		a.bounceSriovDevicePlugin(ctx)
		return
	}
	conds := np.Status.Conditions
	k8sutil.SetCondition(&conds, v1alpha1.ConditionBootVerified, "False", v1alpha1.ReasonPending,
		"boot verification has not passed", 0)
	_ = a.patchStatus(ctx, map[string]interface{}{"conditions": conds})
	a.emit(ctx, corev1.EventTypeWarning, "BootVerifyFailed", "runtime-critical steps are not clean; staying in Finalizing")
}

// The NVIDIA Network Operator's SR-IOV device plugin: the DaemonSet whose
// pod advertises this node's VF devices to the scheduler. Identified by pod
// name prefix in the operator's namespace — labels churn between operator
// releases, the names do not.
const (
	sriovDevicePluginNamespace  = "nvidia-network-operator"
	sriovDevicePluginNamePrefix = "network-operator-sriov-device-plugin-"
)

// bounceSriovDevicePlugin deletes this node's sriov-device-plugin pod so the
// DaemonSet recreates it and re-discovers the device inventory. Fired at the
// walk's flip to Ready (finalizeAndVerify) and retried from the Ready-phase
// verify passes while an attempt is pending. Requires pods list/delete for
// the agent's ClusterRole (externally enforced manifests — without them the
// attempt fails and retries, surfacing the permission gap in the logs).
func (a *Agent) bounceSriovDevicePlugin(ctx context.Context) {
	pods, err := a.client.CoreV1().Pods(sriovDevicePluginNamespace).List(ctx, metav1.ListOptions{
		FieldSelector: "spec.nodeName=" + a.nodeName,
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Cluster without the Network Operator: nothing to bounce.
			a.sriovPluginBouncePending = false
			return
		}
		a.bounceFailed(ctx, fmt.Sprintf("listing pods in %s: %v", sriovDevicePluginNamespace, err))
		return
	}
	bounced, failed := 0, false
	for i := range pods.Items {
		p := &pods.Items[i]
		// NodeName is checked client-side too: fake clients (tests) ignore
		// field selectors, and it keeps the filter true regardless of what
		// the server honors.
		if p.Spec.NodeName != a.nodeName || !strings.HasPrefix(p.Name, sriovDevicePluginNamePrefix) {
			continue
		}
		if err := a.client.CoreV1().Pods(sriovDevicePluginNamespace).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			// NotFound = another actor (the DaemonSet controller) beat us
			// to it; the pod is gone either way.
			failed = true
			a.logf("device-plugin bounce: delete %s failed: %v", p.Name, err)
			continue
		}
		bounced++
	}
	if bounced > 0 {
		a.emit(ctx, corev1.EventTypeNormal, "DevicePluginBounced",
			fmt.Sprintf("deleted %d %spod(s) so the SR-IOV device plugin restarts and re-discovers the node's VF state", bounced, sriovDevicePluginNamePrefix))
	}
	a.sriovPluginBouncePending = failed
}

// bounceFailed records a failed bounce and raises the condition exactly once
// per pending stretch — the 5-minute retries must not spam events.
func (a *Agent) bounceFailed(ctx context.Context, detail string) {
	if !a.sriovPluginBouncePending {
		a.emit(ctx, corev1.EventTypeWarning, "DevicePluginBounceFailed",
			"could not bounce the SR-IOV device plugin ("+detail+"); will retry on Ready verify passes")
	} else {
		a.logf("device-plugin bounce retry failed: %s", detail)
	}
	a.sriovPluginBouncePending = true
}

// verifyReady re-checks a Ready node: boot-verify must pass on the current
// boot before BootVerified stays True. Drift flips BootVerified to False,
// which re-applies the taint — the maintenance-window re-entry (design §6.1).
// A boot change verifies immediately; between boots the check runs at most
// every bootVerifyInterval — the critical-step bodies cost hundreds of host
// commands (mlxconfig queries, an ACS setpci sweep) per pass, and running
// them every poll cycle was continuous exec spam on the node.
func (a *Agent) verifyReady(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile, bootID string) {
	newBoot := a.lastBootVerify.bootID != bootID
	if !newBoot && time.Since(a.lastBootVerify.at) < bootVerifyInterval {
		return
	}
	// A failed bounce retries here — at the verify cadence, not the poll
	// cadence, so a permanent failure (missing RBAC, no operator) logs one
	// line per 5 minutes rather than one per poll.
	if a.sriovPluginBouncePending {
		a.bounceSriovDevicePlugin(ctx)
	}
	verified := k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionBootVerified) == "True"
	defer func() { a.lastBootVerify.bootID, a.lastBootVerify.at = bootID, time.Now() }()
	if a.bootVerify(ctx, np, profile) {
		if !verified {
			conds := np.Status.Conditions
			k8sutil.SetCondition(&conds, v1alpha1.ConditionBootVerified, "True", v1alpha1.ReasonVerified,
				"boot verification passed on boot "+np.Status.BootID, 0)
			_ = a.patchStatus(ctx, map[string]interface{}{"conditions": conds})
			a.emit(ctx, corev1.EventTypeNormal, "BootVerified", "taint may be released")
		}
		return
	}
	// A failed pass flips the condition (and re-taints) once; the retry is
	// paced by the interval like a passing one.
	if verified {
		conds := np.Status.Conditions
		k8sutil.SetCondition(&conds, v1alpha1.ConditionBootVerified, "False", v1alpha1.ReasonDriftDetected,
			"drift detected on Ready node; taint re-applied pending repair", 0)
		_ = a.patchStatus(ctx, map[string]interface{}{"conditions": conds})
		a.emit(ctx, corev1.EventTypeWarning, "DriftDetected", "Ready node drifted; taint re-applied (design §6.1 maintenance window)")
	}
}

// bootVerify re-runs Detect over the runtime-critical steps (design §6.1).
// Fresh state and messages are written into the step ledger as it goes — a
// verify pass is the step's latest outcome while Ready, and a
// provisioning-era message would otherwise keep describing state (e.g. a
// superseded inventory classification) for the life of the boot.
func (a *Agent) bootVerify(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) bool {
	// 0.1.72: a boot-verify pass runs on an already-Ready node, within the
	// first minute of a boot — where the emulated NV table reads pre-init
	// defaults. The firmware-config step runs detect-only in this context:
	// no reset, no set, no reboot request (stepMlxconfigVerify).
	a.verifyOnly = true
	defer func() { a.verifyOnly = false }()
	changed := false
	ok := true
	for _, def := range stepDefs {
		if !def.critical {
			continue
		}
		state, msg := def.run(a, np, profile)
		if s := stepByName(np.Status.Steps, def.name); s != nil {
			// A changed result is logged as well as patched: verify passes
			// run quiet (the sweeps are hostExecQuiet), so this line is the
			// only log record of, say, an ACS drift repair.
			if s.State != state || s.Message != msg {
				a.logf("boot-verify step %s: %s — %s", def.name, state, msg)
			}
			// The state lands in the ledger alongside the message: the
			// boot-transient re-open (boot change on an already-Ready
			// node) flips those steps to Pending, and a message-only
			// patch left them Pending forever even though this pass had
			// just run their bodies to Done — found live on bl-r1-c2-02
			// boot #7: a Ready, boot-verified node whose ledger showed
			// sriovNumVFs/vfGuids/udevRules/disableACS all Pending.
			if s.State != state {
				s.State = state
				changed = true
			}
			if s.Message != msg {
				s.Message = msg
				changed = true
			}
		}
		if state != v1alpha1.StepDone {
			ok = false
			// No early return: a step early in the defs order that fails
			// would starve every later step's re-open behind it for the
			// whole boot (DSX Air 0.1.72: a Blocked mlxconfig — the
			// emulated NV's pre-init read — parked the pass before the
			// Finalizing steps could re-apply the boot-wiped runtime
			// state). Run every critical step, aggregate, and fail the
			// pass once.
		}
	}
	if changed {
		if err := a.patchStatus(ctx, map[string]interface{}{"steps": np.Status.Steps}); err != nil {
			a.logf("boot-verify step patch failed: %v", err)
		}
	}
	return ok
}

// ensureSteps merges the current stage's step definitions into the
// persistent ledger. Prior stages keep their entries — the ledger is the
// node's full prep history, not just the active stage. A definition for a
// stage the node has already walked through (first seen by a newer agent on
// a mid-prep node) is recorded Done: it ran before the ledger began
// accumulating.
func ensureSteps(existing []v1alpha1.StepStatus, defs []stepDef, phase v1alpha1.Phase) []v1alpha1.StepStatus {
	out := append(existing[:0:0], existing...)
	known := map[string]bool{}
	for _, s := range out {
		known[s.Name] = true
	}
	for _, d := range defs {
		if known[d.name] {
			continue
		}
		known[d.name] = true
		st, msg := v1alpha1.StepPending, ""
		var done *metav1.Time
		if stageRank(d.stage) < stageRank(phase) {
			st, msg = v1alpha1.StepDone, "completed before the ledger began accumulating"
			now := metav1.Now()
			done = &now
		}
		out = append(out, v1alpha1.StepStatus{Name: d.name, Stage: d.stage, State: st, Message: msg, CompletedAt: done})
	}
	return out
}

// stepByName returns a pointer into the ledger slice, so runStage can mutate
// the entry that gets patched back to the API server.
func stepByName(steps []v1alpha1.StepStatus, name string) *v1alpha1.StepStatus {
	for i := range steps {
		if steps[i].Name == name {
			return &steps[i]
		}
	}
	return nil
}

// stageRank orders the phase chain for the ledger backfill decision.
func stageRank(p v1alpha1.Phase) int {
	switch p {
	case v1alpha1.PhasePending:
		return 0
	case v1alpha1.PhaseProvisioning:
		return 1
	case v1alpha1.PhaseFlashing:
		return 2
	case v1alpha1.PhaseConfiguring:
		return 3
	case v1alpha1.PhaseFinalizing:
		return 4
	case v1alpha1.PhaseReady:
		return 5
	}
	return -1
}

func firstStepNamed(steps []v1alpha1.StepStatus, state v1alpha1.StepState) string {
	for _, s := range steps {
		if s.State == state {
			return s.Name
		}
	}
	return "unknown"
}

// walkStageFor resolves the stage whose steps a walk pass executes. The
// cold overlay phase (0.1.54) parks the Finalizing walk but must NOT stop
// it: its step bodies are what re-check sriov_totalvfs and observe the
// convergence after the operator's power cycle. Everything phase-keyed in
// runStage — step selection, ledger backfill, stage advance — goes through
// this mapping.
func walkStageFor(p v1alpha1.Phase) v1alpha1.Phase {
	if p == v1alpha1.PhaseColdRebootRequired {
		return v1alpha1.PhaseFinalizing
	}
	return p
}

func nextStage(p v1alpha1.Phase) (v1alpha1.Phase, bool) {
	switch p {
	case v1alpha1.PhaseProvisioning:
		return v1alpha1.PhaseFlashing, true
	case v1alpha1.PhaseFlashing:
		return v1alpha1.PhaseConfiguring, true
	case v1alpha1.PhaseConfiguring:
		return v1alpha1.PhaseFinalizing, true
	case v1alpha1.PhaseFinalizing:
		return v1alpha1.PhaseReady, true
	}
	return "", false
}

// patchCondition merges ONE condition into the NodePrep's CURRENT conditions
// (fresh read, modify, write). Patching a whole conditions array built from
// a stale or partial copy (found live) deletes conditions the controller
// wrote in the meantime — its MaintenanceAdmitted gate disappeared and a
// queued control plane started prepping un-admitted.
func (a *Agent) patchCondition(ctx context.Context, c metav1.Condition) {
	np, err := a.fetchNodePrep(ctx)
	if err != nil {
		a.logf("condition patch skipped: %v", err)
		return
	}
	conds := np.Status.Conditions
	k8sutil.SetCondition(&conds, c.Type, string(c.Status), c.Reason, c.Message, c.ObservedGeneration)
	if err := a.patchStatus(ctx, map[string]interface{}{"conditions": conds}); err != nil {
		a.logf("condition patch failed: %v", err)
	}
}

// rebootCondition returns the recorded RebootRequired reason and message, so
// a restarted agent can re-arm the durable request with its original context.
func rebootCondition(np *v1alpha1.NodePrep) (reason, message string) {
	for _, c := range np.Status.Conditions {
		if c.Type == v1alpha1.ConditionRebootRequired && c.Status == metav1.ConditionTrue {
			return c.Reason, c.Message
		}
	}
	return "RebootRequired", "pending reboot recorded by an earlier agent process"
}

// requestReboot records the requirement in status and — once, per boot,
// when -allow-reboot is set — executes the reboot command after a grace
// period (design §5.2 protocol step 3). Callers reach it through the
// checkpoint (checkpointReboot), not directly from step bodies.
func (a *Agent) requestReboot(ctx context.Context, reason, message string) {
	a.patchCondition(ctx, metav1.Condition{
		Type:    v1alpha1.ConditionRebootRequired,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
	if !a.allowReboot {
		a.emit(ctx, corev1.EventTypeWarning, "RebootSuppressed", fmt.Sprintf("reboot requested (%s) but -allow-reboot is false", reason))
		return
	}
	if a.rebootIssued {
		return
	}
	a.rebootIssued = true
	a.emit(ctx, corev1.EventTypeNormal, "Rebooting", "nodeprep-initiated reboot (design §5.2)")
	go func() {
		time.Sleep(60 * time.Second) // status-write grace, as shutdown -r +1
		a.logf("executing reboot command: %s", a.rebootCommand)
		parts := strings.Fields(a.rebootCommand)
		if len(parts) == 0 {
			return
		}
		cmd := exec.Command(parts[0], parts[1:]...) // #nosec G204 -- operator-configured command
		if out, err := cmd.CombinedOutput(); err != nil {
			// The walk holds on RebootRequired=True; a failed reboot command
			// would deadlock the prep invisibly, so surface it as an event.
			a.logf("reboot command failed: %v: %s", err, out)
			a.emit(context.Background(), corev1.EventTypeWarning, "RebootFailed",
				fmt.Sprintf("reboot command %q failed: %v: %s", a.rebootCommand, err, strings.TrimSpace(string(out))))
		}
	}()
}

// rebootRequest is one step body's reboot request, held until the
// checkpoint fires it. pci ("" for host-wide requests) attributes the
// request to the device that raised it: dropPendingReboots can then void
// one function's stale request without eating a sibling function's fresh
// one, regardless of the order the step loop processed them in.
type rebootRequest struct {
	reason  string
	message string
	pci     string
	// haltNow stops the stage pass the moment the request is recorded
	// (requestRebootHalt): later steps must not run against a host that is
	// about to reboot. The bash reserves this for the DOCA install (v105
	// L353); every other request rides to the stage boundary.
	haltNow bool
}

// requestRebootBg lets step bodies (which carry no context) request a
// reboot. The request is RECORDED, not executed: checkpointReboot fires it
// once the stage pass goes quiet, and the recorded request blocks the
// stage transition (runStage) so later stages never start on a host whose
// requested reboot has not landed — bash semantics (v105 accumulates
// needs_reboot across a stage and re-enters the stage after the boot,
// L938-943). Firing at request time raced multi-cycle steps live: grub's
// request armed the 60s timer while aptPackages was still configuring
// doca-all, the grace expired mid-dpkg, and the reboot left dpkg
// interrupted — aptPackages then burned its retry budget and failed the
// NodePrep (bl-r1-c2-02, 0.1.38). Requests dedup by reason because blocked
// steps re-request on every cycle while the walk converges around them.
func (a *Agent) requestRebootBg(reason, message string, pci string) {
	a.recordRebootRequest(reason, message, pci, false)
}

// requestRebootHalt records a reboot request that additionally stops the
// stage pass the moment it lands (runStage breaks before later steps).
// The bash reserves this for the DOCA install (v105 L353-354 "Host reboot
// is needed after installing DOCA, rebooting now..." — fn_update_state
// inithw reboot, mid-stage, before any later step runs). Found live on
// DSX Air 0.1.65: the DOCA request rode the quiet checkpoint, mlxconfig
// ran and staged its own NV request in the same pass, and the walk then
// carried both across the Configuring→Finalizing advance.
func (a *Agent) requestRebootHalt(reason, message string, pci string) {
	a.recordRebootRequest(reason, message, pci, true)
}

func (a *Agent) recordRebootRequest(reason, message, pci string, haltNow bool) {
	for _, r := range a.pendingReboot {
		if r.reason == reason && r.pci == pci {
			return
		}
	}
	a.pendingReboot = append(a.pendingReboot, rebootRequest{reason: reason, message: message, pci: pci, haltNow: haltNow})
	tense := "reboot fires when the walk goes quiet; the walk holds at the stage boundary until it lands"
	if haltNow {
		tense = "reboot fires at the end of this pass; later steps hold until the node reboots"
	}
	a.emit(context.Background(), corev1.EventTypeNormal, "RebootRequested",
		fmt.Sprintf("%s: %s (%s)", reason, message, tense))
}

// hasHaltNowRequest reports whether any recorded reboot request must stop
// the stage pass immediately (requestRebootHalt).
func (a *Agent) hasHaltNowRequest() bool {
	for _, r := range a.pendingReboot {
		if r.haltNow {
			return true
		}
	}
	return false
}

// dropPendingReboots discards recorded requests of one reason without
// firing them. The cold halt of the SR-IOV stage machine uses it: a warm
// load request recorded before the machine learned the load needs a cold
// power cycle must never fire from a later quiet checkpoint — that is the
// second reboot 0.1.51 issued live on bl-r1-c2-06 after ColdRebootRequired
// was already set.
func (a *Agent) dropPendingReboots(reason string, pci string) {
	kept := a.pendingReboot[:0]
	for _, r := range a.pendingReboot {
		if r.reason == reason && (pci == "" || r.pci == "" || r.pci == pci) {
			continue
		}
		kept = append(kept, r)
	}
	a.pendingReboot = kept
}

// checkpointReboot is the bash needs_reboot checkpoint: after a stage pass,
// if reboot requests have accumulated and NOTHING changed state this pass,
// the walk is stuck without a fresh boot — fire one reboot carrying every
// pending request (doca install + grub cmdline + ib_core netns land in a
// single boot, exactly the grouping the bash performs). A pass that made
// progress — a step converged, a failed step is retrying — keeps the walk
// going; the pending requests ride along and fire at the first quiet pass.
// Since 0.1.66 the ride is bounded: the recorded requests block the stage
// transition in runStage (and a halt-now request stops the pass itself),
// so the first quiet pass arrives at the latest when the stage runs out of
// steps — a walk can no longer carry a request into a later stage (found
// live on DSX Air: the MlxConfigApplied request rode the advance into
// Finalizing). Reaching Ready with a pending request is legitimate: if every step
// converged without needing the fresh boot (e.g. the firmware ceiling
// already covered the wanted VF count), the NV change simply applies at
// the node's next natural reboot and nothing fires.
func (a *Agent) checkpointReboot(ctx context.Context) {
	if a.stageProgressed || a.rebootIssued || len(a.pendingReboot) == 0 {
		return
	}
	reason, message := aggregateReboots(a.pendingReboot)
	a.pendingReboot = nil
	a.requestReboot(ctx, reason, message)
}

// aggregateReboots folds pending requests into one condition: the first
// reason is the machine-readable token (metav1 reasons are plain tokens),
// the full set names itself in the message.
func aggregateReboots(reqs []rebootRequest) (reason, message string) {
	reasons := make([]string, 0, len(reqs))
	msgs := make([]string, 0, len(reqs))
	for _, r := range reqs {
		reasons = append(reasons, r.reason)
		msgs = append(msgs, r.message)
	}
	if len(reasons) == 1 {
		return reasons[0], msgs[0]
	}
	return reasons[0], fmt.Sprintf("%s: %s", strings.Join(reasons, "+"), strings.Join(msgs, " | "))
}

var _ = unstructured.Unstructured{}
