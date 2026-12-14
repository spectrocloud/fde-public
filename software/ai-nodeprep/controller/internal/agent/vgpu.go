package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"

	"spectrocloud.com/nodeprep/api/v1alpha1"
	"spectrocloud.com/nodeprep/internal/k8sutil"
)

// NVIDIA vGPU orchestration for SRI-OV-VF-based vGPUs (setvGPUs=true).
//
// The vgpu-manager creates the VFs and leaves them on the nvidia driver. This
// pass runs only on a Ready node after the nodeprep taint is released (so the
// vgpu-manager can schedule), waits for sriov_numvfs == sriov_totalvfs on
// every selected GPU, optionally enables MIG and creates the GPU instances the
// selected vGPU type needs, then writes the type ID to the first N VFs'
// nvidia/current_vgpu_type (all remaining VFs are kept at 0).
//
// It is a post-Ready reconciler: failures and waiting states are reported on
// the VGPUConfigured condition and status.vgpu, never by changing the phase or
// re-applying the taint. Every boot re-runs the pass because MIG mode, VFs and
// current_vgpu_type are runtime state.

const (
	vgpuManagerNamespace = "gpu-operator"
	vgpuManagerLabel     = "app=nvidia-vgpu-manager-daemonset"
	vgpuCreatableFile    = "nvidia/creatable_vgpu_types"
	vgpuCurrentFile      = "nvidia/current_vgpu_type"
	vgpuInventoryTTL     = 60 * time.Second
	vgpuTaintTTL         = 15 * time.Second
)

// vGPU type-swap states, persisted in VGPUChangeStateAnnotation so an agent
// restart resumes the swap.
const (
	vgpuChangeStateDraining       = "draining"
	vgpuChangeStateEvicting       = "evicting"
	vgpuChangeStateWaitingManager = "waiting-manager"
	vgpuChangeStateWaitingVFs     = "waiting-vfs"
	vgpuChangeStateConfiguring    = "configuring"
)

// vgpuCreatable is one line of a VF's creatable_vgpu_types file.
type vgpuCreatable struct {
	ID   uint64
	Name string
}

// vgpuSMIType is one vGPU type in `nvidia-smi vgpu -s -v`.
type vgpuSMIType struct {
	Name         string
	TypeID       uint64
	MIGProfileID int // 0 = regular vGPU type ("N/A")
	MaxInstances int
}

type vgpuSMI struct {
	types []vgpuSMIType
}

// reconcileVGPU is the post-Ready vGPU pass. It is called from the Ready arm
// of cycle; no-op unless the profile enables setvGPUs.
func (a *Agent) reconcileVGPU(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile, bootID string) {
	dp := profile.Spec.DevicePassthrough
	if !dp.VGPUOn() {
		return
	}
	vgpuType := strings.TrimSpace(dp.VGPUType)
	st := &v1alpha1.VGPUStatus{Type: vgpuType}

	if !a.mutationsAllowed(profile) {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed,
			"vGPU orchestration requires -host-mutations and policy.hostMutations")
		return
	}
	if vgpuType == "" {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
			"setvGPUs=true requires devicePassthrough.vGPUType")
		return
	}
	if len(dp.DeviceIDs) == 0 {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonMissingDeviceIDs,
			"setvGPUs=true requires devicePassthrough.deviceIDs; only GPUs listed there are managed")
		return
	}
	if a.nodeprepTaintPresent(ctx) {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForTaint,
			"waiting for the nodeprep taint to be released so the vgpu-manager can schedule on this node")
		return
	}

	gpus, err := targetGPUs(profile)
	if err != nil {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("scanning GPUs: %v", err))
		return
	}
	if len(gpus) == 0 {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonNotApplicable,
			"no GPU on this node matches devicePassthrough.deviceIDs; vGPU orchestration does not apply")
		return
	}

	// A type swap in progress may intentionally have no VFs (the manager was
	// evicted). Advance it before the normal VF-readiness checks; once it
	// reaches "configuring", the node is back at the base scenario and the
	// normal flow below takes over.
	changeState := ""
	if np != nil {
		changeState = np.Annotations[v1alpha1.VGPUChangeStateAnnotation]
	}
	if changeState != "" && changeState != vgpuChangeStateConfiguring {
		a.advanceVGPUChange(ctx, np, profile, gpus, st)
		return
	}

	// Wait for the vgpu-manager's VFs on every selected GPU. The VFs must be
	// bound to nvidia (the manager's job); a vfio-pci parent cannot create
	// them.
	vfsByGPU := map[string][]string{}
	for _, gpu := range gpus {
		if gpu.driver != "nvidia" {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForHostDriver,
				fmt.Sprintf("%s is bound to %q, not nvidia; the vgpu-manager cannot create vGPU VFs on it", gpu.pci, gpu.driver))
			return
		}
		total, err := readSysfsInt(filepath.Join(sysBusPCIRoot, gpu.pci, "sriov_totalvfs"))
		if err != nil || total == 0 {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
				fmt.Sprintf("%s exposes no SR-IOV VFs (sriov_totalvfs missing or 0)", gpu.pci))
			return
		}
		num, err := readSysfsInt(filepath.Join(sysBusPCIRoot, gpu.pci, "sriov_numvfs"))
		if err != nil || num < total {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVFs,
				fmt.Sprintf("%s: %d/%d VFs present; waiting for the vgpu-manager", gpu.pci, num, total))
			return
		}
		vfs, err := gpuVFs(gpu.pci)
		if err != nil || len(vfs) == 0 {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVFs,
				fmt.Sprintf("%s: VFs not enumerated yet; waiting for the vgpu-manager", gpu.pci))
			return
		}
		vfsByGPU[gpu.pci] = vfs
	}

	// Newer GPUs (Ada onward) expose creatable_vgpu_types on the VFs. The
	// older MDEV model has mdev_supported_types instead; those are out of
	// scope for this flow.
	for _, gpu := range gpus {
		if _, err := os.Stat(filepath.Join(sysBusPCIRoot, vfsByGPU[gpu.pci][0], vgpuCreatableFile)); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
				fmt.Sprintf("%s has no %s (MDEV-era GPU); the SR-IOV vGPU flow does not support it", gpu.pci, vgpuCreatableFile))
			return
		}
	}

	pod, err := a.findVGPUManagerPod(ctx)
	if err != nil {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("listing the vgpu-manager pod: %v", err))
		return
	}
	if pod == nil {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVGPUManager,
			"waiting for a Ready nvidia-vgpu-manager pod on this node")
		return
	}

	infos, err := a.vgpuInventory(ctx, pod, bootID, vgpuType)
	if err != nil {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("nvidia-smi vgpu -s -v: %v", err))
		return
	}
	types := map[string]vgpuSMIType{}
	for _, gpu := range gpus {
		t, ok := findVGPUSMIType(infos[vgpuBDFKey(gpu.pci)], vgpuType)
		if !ok {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
				fmt.Sprintf("vGPU type %s is not offered on %s", vgpuType, gpu.pci))
			return
		}
		types[gpu.pci] = t
	}
	first := types[gpus[0].pci]
	for _, gpu := range gpus {
		t := types[gpu.pci]
		if t.MaxInstances != first.MaxInstances || t.MIGProfileID != first.MIGProfileID {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
				fmt.Sprintf("vGPU type %s resolves differently across the selected GPUs (max instances / MIG profile)", vgpuType))
			return
		}
	}
	if first.MaxInstances <= 0 {
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
			fmt.Sprintf("vGPU type %s reports no usable Max Instances", vgpuType))
		return
	}
	st.DesiredInstances = first.MaxInstances
	st.MIGProfileID = first.MIGProfileID

	// Type change: at least one VF carries a different, non-zero vGPU type.
	// A fresh/partially configured set may have zero or the desired type;
	// only a genuinely different active type needs the drain/reset swap.
	if first.TypeID > 0 {
		current, err := vgpuCurrentTypes(gpus, vfsByGPU)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("reading current_vgpu_type: %v", err))
			return
		}
		if vgpuHasOtherType(current, first.TypeID) {
			if np == nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, "vGPU type change detected without a NodePrep object")
				return
			}
			if err := a.setAnnotation(np, v1alpha1.VGPUChangeAnnotation, vgpuType); err != nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU type change: %v", err))
				return
			}
			if k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionVGPUChangeAdmitted) != "True" {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForAdmission,
					fmt.Sprintf("vGPU type change to %s detected; waiting for the one-at-a-time vGPU change window", vgpuType))
				return
			}
			if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateDraining); err != nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
				return
			}
			a.advanceVGPUChange(ctx, np, profile, gpus, st)
			return
		}
	}

	// Idempotency: if the intended VFs already carry the type and every other
	// VF is 0, the node is configured. Do not re-read creatable_vgpu_types on
	// a configured VF — the driver may stop listing types there once the VF
	// has an active vGPU.
	if first.TypeID > 0 {
		if ok, configured := vgpuVFsConfigured(gpus, vfsByGPU, first.MaxInstances, first.TypeID); ok {
			st.ConfiguredVFs = configured
			a.finishVGPUChange(ctx, np)
			a.setVGPUState(ctx, np, st, "True", v1alpha1.ReasonVGPUConfigured,
				fmt.Sprintf("vGPU type %s already configured on %d VF(s) (%d per GPU; MIG profile %d)",
					vgpuType, len(configured), first.MaxInstances, first.MIGProfileID))
			return
		}
	}

	// MIG-backed types: the type's GPU Instance Profile ID is numeric. Enable
	// MIG and create the instances only when none exist. The number of -cgi
	// IDs is Max Instances (Kevin, 1.2.2); Max Instances Per GI is not used.
	if first.MIGProfileID > 0 {
		enabled, hasInstances, out, err := a.migState(ctx, pod)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("nvidia-smi mig -lgi: %v: %s", err, strings.TrimSpace(out)))
			return
		}
		if !hasInstances {
			if !enabled {
				if out, err := a.nvidiaSMI(ctx, pod, "-mig", "1"); err != nil {
					a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("nvidia-smi -mig 1: %v: %s", err, strings.TrimSpace(out)))
					return
				}
			}
			ids := make([]string, first.MaxInstances)
			for i := range ids {
				ids[i] = strconv.Itoa(first.MIGProfileID)
			}
			out, err := a.nvidiaSMI(ctx, pod, "mig", "-cgi", strings.Join(ids, ","), "-C")
			if err != nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("nvidia-smi mig -cgi: %v: %s", err, strings.TrimSpace(out)))
				return
			}
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonConfiguringMIG,
				fmt.Sprintf("MIG mode/GPU instances requested (%s x%d); waiting for creatable_vgpu_types", strings.Join(ids, ","), first.MaxInstances))
			return
		}
	}

	// creatable_vgpu_types is the authority on the decimal ID to write. It is
	// read after MIG creation, because MIG-backed types only appear once the
	// GPU instances exist.
	var typeID uint64
	haveTypeID := false
	for _, gpu := range gpus {
		vfs := vfsByGPU[gpu.pci]
		// Prefer an unused VF: a VF with an active vGPU may no longer list
		// creatable types. If every VF is in use, fall back to the first.
		vf := vfs[0]
		if first.MaxInstances < len(vfs) {
			vf = vfs[first.MaxInstances]
		}
		list, err := readCreatableTypes(vf)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("reading creatable_vgpu_types on %s: %v", vf, err))
			return
		}
		ct, ok := matchCreatableType(list, vgpuType)
		if !ok {
			if first.MIGProfileID > 0 {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonConfiguringMIG,
					fmt.Sprintf("waiting for %s to appear in creatable_vgpu_types after MIG setup", vgpuType))
				return
			}
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
				fmt.Sprintf("vGPU type %s is not in creatable_vgpu_types on %s", vgpuType, gpu.pci))
			return
		}
		if haveTypeID && ct.ID != typeID {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUUnsupported,
				fmt.Sprintf("vGPU type %s has different IDs across the selected GPUs", vgpuType))
			return
		}
		typeID, haveTypeID = ct.ID, true
	}

	// Write the type to the first Max Instances VFs of each GPU and keep every
	// other VF at 0. The VF list is ordered by virtfn index.
	var configured []string
	for _, gpu := range gpus {
		vfs := vfsByGPU[gpu.pci]
		if len(vfs) < first.MaxInstances {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVFs,
				fmt.Sprintf("%s: %d VFs enumerated, need %d", gpu.pci, len(vfs), first.MaxInstances))
			return
		}
		for i, vf := range vfs {
			want := "0"
			if i < first.MaxInstances {
				want = strconv.FormatUint(typeID, 10)
			}
			path := filepath.Join(sysBusPCIRoot, vf, vgpuCurrentFile)
			cur, err := os.ReadFile(path)
			if err != nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("reading %s: %v", path, err))
				return
			}
			if strings.TrimSpace(string(cur)) != want {
				if err := a.writeVGPUSysfs(path, want+"\n"); err != nil {
					a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("writing %s=%s: %v", path, want, err))
					return
				}
				cur, err = os.ReadFile(path)
				if err != nil || strings.TrimSpace(string(cur)) != want {
					a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed,
						fmt.Sprintf("%s readback = %q, want %s", path, strings.TrimSpace(string(cur)), want))
					return
				}
			}
			if i < first.MaxInstances {
				configured = append(configured, vf)
			}
		}
	}
	st.ConfiguredVFs = configured
	a.finishVGPUChange(ctx, np)
	a.setVGPUState(ctx, np, st, "True", v1alpha1.ReasonVGPUConfigured,
		fmt.Sprintf("vGPU type %s configured on %d VF(s) (%d per GPU; MIG profile %d)",
			vgpuType, len(configured), first.MaxInstances, first.MIGProfileID))
}

// vgpuCurrentTypes reads every selected VF's current_vgpu_type.
func vgpuCurrentTypes(gpus []ptDevice, vfsByGPU map[string][]string) (map[string]string, error) {
	out := map[string]string{}
	for _, gpu := range gpus {
		for _, vf := range vfsByGPU[gpu.pci] {
			b, err := os.ReadFile(filepath.Join(sysBusPCIRoot, vf, vgpuCurrentFile))
			if err != nil {
				return nil, err
			}
			out[vf] = strings.TrimSpace(string(b))
		}
	}
	return out, nil
}

// vgpuHasOtherType reports whether any VF carries a non-zero type other than
// the desired one — the signal that a drain/reset swap is required.
func vgpuHasOtherType(current map[string]string, desired uint64) bool {
	want := strconv.FormatUint(desired, 10)
	for _, v := range current {
		if v != "" && v != "0" && v != want {
			return true
		}
	}
	return false
}

// advanceVGPUChange runs the one-node type-swap state machine: drain, evict
// the per-node vgpu-manager (VF/driver/MIG reset), wait for the new manager
// and recreated VFs, then mark the node ready for the normal configuration
// flow. State is persisted in annotations so an agent restart resumes it.
func (a *Agent) advanceVGPUChange(ctx context.Context, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile, gpus []ptDevice, st *v1alpha1.VGPUStatus) {
	if np == nil {
		return
	}
	state := np.Annotations[v1alpha1.VGPUChangeStateAnnotation]
	switch state {
	case "", vgpuChangeStateDraining:
		if a.vgpuDrainFn == nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, "vGPU type change drain is not configured")
			return
		}
		done, msg, err := a.vgpuDrainFn(ctx, np, profile)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, "node drain before vGPU type change: "+err.Error())
			return
		}
		if !done {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonDraining, msg)
			return
		}
		pod, err := a.findVGPUManagerPod(ctx)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("listing the vgpu-manager pod: %v", err))
			return
		}
		if pod == nil {
			if err := a.setAnnotation(np, v1alpha1.VGPUManagerEvictedAnnotation, ""); err != nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vgpu-manager eviction: %v", err))
				return
			}
			if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateWaitingManager); err != nil {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
				return
			}
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonResetting,
				"drain complete; vgpu-manager is not running; waiting for it to restart")
			return
		}
		if err := a.setAnnotation(np, v1alpha1.VGPUManagerEvictedAnnotation, string(pod.UID)); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vgpu-manager eviction: %v", err))
			return
		}
		if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateEvicting); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
			return
		}
		if err := a.client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed,
				fmt.Sprintf("deleting vgpu-manager pod %s/%s: %v", pod.Namespace, pod.Name, err))
			return
		}
		a.vgpuInfos = nil // the driver is being unloaded; re-read the inventory later
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonResetting,
			"vgpu-manager pod evicted; waiting for it to restart and recreate VFs")
	case vgpuChangeStateEvicting:
		pod, err := a.findVGPUManagerPod(ctx)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("listing the vgpu-manager pod: %v", err))
			return
		}
		evicted := np.Annotations[v1alpha1.VGPUManagerEvictedAnnotation]
		if pod != nil && string(pod.UID) == evicted {
			if err := a.client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed,
					fmt.Sprintf("deleting vgpu-manager pod %s/%s: %v", pod.Namespace, pod.Name, err))
				return
			}
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonResetting,
				"waiting for the evicted vgpu-manager pod to terminate")
			return
		}
		if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateWaitingManager); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
			return
		}
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonResetting,
			"vgpu-manager pod is restarting; waiting for the new pod")
	case vgpuChangeStateWaitingManager:
		pod, err := a.findVGPUManagerPod(ctx)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("listing the vgpu-manager pod: %v", err))
			return
		}
		if pod == nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVGPUManager,
				"waiting for the restarted vgpu-manager pod to become Ready")
			return
		}
		if evicted := np.Annotations[v1alpha1.VGPUManagerEvictedAnnotation]; evicted != "" && string(pod.UID) == evicted {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonResetting,
				"waiting for a new vgpu-manager pod (old UID still Ready)")
			return
		}
		if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateWaitingVFs); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
			return
		}
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonResetting,
			"vgpu-manager restarted; waiting for VFs to be recreated")
	case vgpuChangeStateWaitingVFs:
		for _, gpu := range gpus {
			total, err := readSysfsInt(filepath.Join(sysBusPCIRoot, gpu.pci, "sriov_totalvfs"))
			if err != nil || total == 0 {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVFs,
					fmt.Sprintf("%s: sriov_totalvfs unavailable while waiting for the manager reset", gpu.pci))
				return
			}
			num, err := readSysfsInt(filepath.Join(sysBusPCIRoot, gpu.pci, "sriov_numvfs"))
			if err != nil || num < total {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVFs,
					fmt.Sprintf("%s: %d/%d VFs recreated; waiting for the vgpu-manager", gpu.pci, num, total))
				return
			}
			if vfs, err := gpuVFs(gpu.pci); err != nil || len(vfs) == 0 {
				a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVFs,
					fmt.Sprintf("%s: VFs not enumerated yet after the manager reset", gpu.pci))
				return
			}
		}
		pod, err := a.findVGPUManagerPod(ctx)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("listing the vgpu-manager pod: %v", err))
			return
		}
		if pod == nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForVGPUManager,
				"waiting for the restarted vgpu-manager pod to become Ready")
			return
		}
		_, hasInstances, out, err := a.migState(ctx, pod)
		if err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed,
				fmt.Sprintf("nvidia-smi mig -lgi: %v: %s", err, strings.TrimSpace(out)))
			return
		}
		if hasInstances {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonWaitingForMIGReset,
				"MIG instances are still present after the vgpu-manager restart; waiting for the driver unload to remove them")
			return
		}
		a.vgpuInfos = nil
		if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateConfiguring); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
			return
		}
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonConfiguringVFs,
			"VFs recreated and MIG reset; configuring the new vGPU type")
	case vgpuChangeStateConfiguring:
		// The normal configuration flow below owns this state.
	default:
		if err := a.setAnnotation(np, v1alpha1.VGPUChangeStateAnnotation, vgpuChangeStateDraining); err != nil {
			a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonVGPUFailed, fmt.Sprintf("recording the vGPU swap state: %v", err))
			return
		}
		a.setVGPUState(ctx, np, st, "False", v1alpha1.ReasonDraining,
			"unknown vGPU swap state; restarting the drain")
	}
}

// vGPUChangeInProgress reports whether a vGPU type swap owns the node's
// cordon. The Ready loop and the boot-change path must not uncordon it until
// finishVGPUChange releases the window.
func vGPUChangeInProgress(np *v1alpha1.NodePrep) bool {
	if np == nil {
		return false
	}
	return np.Annotations[v1alpha1.VGPUChangeAnnotation] != "" ||
		np.Annotations[v1alpha1.VGPUChangeStateAnnotation] != ""
}

// finishVGPUChange releases the swap window after the new type is configured:
// uncordon first, then clear the swap annotations. If the uncordon fails the
// annotations stay so the controller does not admit the next node.
func (a *Agent) finishVGPUChange(ctx context.Context, np *v1alpha1.NodePrep) {
	if np == nil {
		return
	}
	if np.Annotations[v1alpha1.VGPUChangeAnnotation] == "" &&
		np.Annotations[v1alpha1.VGPUChangeStateAnnotation] == "" &&
		np.Annotations[v1alpha1.VGPUManagerEvictedAnnotation] == "" {
		return
	}
	if err := a.uncordonAfterDrain(ctx, np); err != nil {
		a.logf("vGPU change: uncordon before releasing the window failed: %v", err)
		return
	}
	if err := a.removeAnnotations(ctx, np,
		v1alpha1.VGPUChangeAnnotation,
		v1alpha1.VGPUChangeStateAnnotation,
		v1alpha1.VGPUManagerEvictedAnnotation); err != nil {
		a.logf("vGPU change: clearing swap annotations failed: %v", err)
	}
}

// setVGPUState patches status.vgpu and the VGPUConfigured condition. Both are
// written in one merge patch, and only when they change.
func (a *Agent) setVGPUState(ctx context.Context, np *v1alpha1.NodePrep, st *v1alpha1.VGPUStatus, condStatus, reason, message string) {
	st.State = reason
	st.Message = message
	cur, err := a.fetchNodePrep(ctx)
	if err != nil {
		a.logf("vGPU status patch skipped: %v", err)
		return
	}
	conds := cur.Status.Conditions
	condChanged := k8sutil.SetCondition(&conds, v1alpha1.ConditionVGPUConfigured, condStatus, reason, message, 0)
	statusChanged := !reflect.DeepEqual(cur.Status.VGPU, st)
	if !condChanged && !statusChanged {
		return
	}
	partial := map[string]interface{}{}
	if condChanged {
		partial["conditions"] = conds
	}
	if statusChanged {
		partial["vgpu"] = st
	}
	if err := a.patchStatus(ctx, partial); err != nil {
		a.logf("vGPU status patch failed: %v", err)
		return
	}
	if condChanged {
		np.Status.Conditions = conds
	}
	np.Status.VGPU = st
}

// targetGPUs returns the parent GPUs selected by deviceIDs (class 0x03, not a
// VF), ordered by PCI address.
func targetGPUs(profile *v1alpha1.NodePrepProfile) ([]ptDevice, error) {
	want := map[string]bool{}
	for _, raw := range profile.Spec.DevicePassthrough.DeviceIDs {
		if id, ok := normalizePCIID(raw); ok {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	devs, err := scanPassthroughDevices(want)
	if err != nil {
		return nil, err
	}
	var out []ptDevice
	for _, d := range devs {
		if !isGPUClass(d.class) || d.isVF {
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pci < out[j].pci })
	return out, nil
}

// gpuVFs returns the VF BDFs of a parent GPU, ordered by virtfn index.
func gpuVFs(parent string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysBusPCIRoot, parent))
	if err != nil {
		return nil, err
	}
	type vf struct {
		idx int
		bdf string
	}
	var vfs []vf
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "virtfn") {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "virtfn"))
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(sysBusPCIRoot, parent, e.Name()))
		if err != nil {
			continue
		}
		vfs = append(vfs, vf{idx, filepath.Base(resolved)})
	}
	sort.Slice(vfs, func(i, j int) bool { return vfs[i].idx < vfs[j].idx })
	out := make([]string, 0, len(vfs))
	for _, v := range vfs {
		out = append(out, v.bdf)
	}
	return out, nil
}

// vgpuVFsConfigured reports whether the first n VFs of every GPU carry typeID
// and every remaining VF is 0.
func vgpuVFsConfigured(gpus []ptDevice, vfsByGPU map[string][]string, n int, typeID uint64) (bool, []string) {
	var configured []string
	for _, gpu := range gpus {
		vfs := vfsByGPU[gpu.pci]
		if len(vfs) < n {
			return false, nil
		}
		for i, vf := range vfs {
			want := "0"
			if i < n {
				want = strconv.FormatUint(typeID, 10)
			}
			b, err := os.ReadFile(filepath.Join(sysBusPCIRoot, vf, vgpuCurrentFile))
			if err != nil || strings.TrimSpace(string(b)) != want {
				return false, nil
			}
			if i < n {
				configured = append(configured, vf)
			}
		}
	}
	return true, configured
}

func readCreatableTypes(vf string) ([]vgpuCreatable, error) {
	b, err := os.ReadFile(filepath.Join(sysBusPCIRoot, vf, vgpuCreatableFile))
	if err != nil {
		return nil, err
	}
	var out []vgpuCreatable
	for _, line := range strings.Split(string(b), "\n") {
		idPart, namePart, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSpace(idPart), 10, 64)
		if err != nil {
			continue // header "ID : vGPU Name"
		}
		out = append(out, vgpuCreatable{ID: id, Name: strings.TrimSpace(namePart)})
	}
	return out, nil
}

func matchCreatableType(list []vgpuCreatable, shorthand string) (vgpuCreatable, bool) {
	for _, t := range list {
		if lastField(t.Name) == shorthand {
			return t, true
		}
	}
	return vgpuCreatable{}, false
}

func lastField(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

// vgpuBDFKey normalizes a bus address from nvidia-smi (`00000000:B2:00.0`) or
// sysfs (`0000:b2:00.0`) to `b2:00.0`.
func vgpuBDFKey(s string) string {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) >= 3 {
		parts = parts[len(parts)-2:]
	}
	return strings.ToLower(strings.Join(parts, ":"))
}

func parseVGPUSMI(out string) map[string]vgpuSMI {
	res := map[string]vgpuSMI{}
	var gpuKey string
	var cur *vgpuSMIType
	flush := func() {
		if gpuKey != "" && cur != nil && cur.Name != "" {
			g := res[gpuKey]
			g.types = append(g.types, *cur)
			res[gpuKey] = g
		}
		cur = nil
	}
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if f := strings.Fields(t); len(f) >= 2 && f[0] == "GPU" && strings.Contains(f[1], ":") {
			flush()
			gpuKey = vgpuBDFKey(f[1])
			continue
		}
		if strings.HasPrefix(t, "vGPU Type ID") {
			flush()
			cur = &vgpuSMIType{}
			if _, v, ok := strings.Cut(t, ":"); ok {
				hex := strings.TrimPrefix(strings.TrimSpace(v), "0x")
				if n, err := strconv.ParseUint(hex, 16, 64); err == nil {
					cur.TypeID = n
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		key, val, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch key {
		case "Name":
			cur.Name = val
		case "GPU Instance Profile ID":
			if val != "N/A" {
				if n, err := strconv.Atoi(val); err == nil {
					cur.MIGProfileID = n
				}
			}
		case "Max Instances":
			if n, err := strconv.Atoi(val); err == nil {
				cur.MaxInstances = n
			}
		}
	}
	flush()
	return res
}

func findVGPUSMIType(info vgpuSMI, shorthand string) (vgpuSMIType, bool) {
	for _, t := range info.types {
		if lastField(t.Name) == shorthand {
			return t, true
		}
	}
	return vgpuSMIType{}, false
}

// vgpuInventory runs `nvidia-smi vgpu -s -v` in the per-node vgpu-manager pod,
// cached by boot and type for vgpuInventoryTTL.
func (a *Agent) vgpuInventory(ctx context.Context, pod *corev1.Pod, bootID, vgpuType string) (map[string]vgpuSMI, error) {
	if a.vgpuInfos != nil && a.vgpuInvBoot == bootID && a.vgpuInvType == vgpuType && time.Since(a.vgpuInvAt) < vgpuInventoryTTL {
		return a.vgpuInfos, nil
	}
	out, err := a.nvidiaSMI(ctx, pod, "vgpu", "-s", "-v")
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, tailString([]byte(out), 500))
	}
	infos := parseVGPUSMI(out)
	a.vgpuInfos, a.vgpuInvBoot, a.vgpuInvType, a.vgpuInvAt = infos, bootID, vgpuType, time.Now()
	return infos, nil
}

// migState reads `nvidia-smi mig -lgi` to decide whether MIG mode is enabled
// and whether any GPU instances already exist.
func (a *Agent) migState(ctx context.Context, pod *corev1.Pod) (enabled, hasInstances bool, out string, err error) {
	out, err = a.nvidiaSMI(ctx, pod, "mig", "-lgi")
	if err != nil {
		return false, false, out, err
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "no mig-enabled devices found") {
		return false, false, out, nil
	}
	enabled = true
	hasInstances = !strings.Contains(lower, "no gpu instances found") && strings.Contains(lower, "gpu instance")
	return enabled, hasInstances, out, nil
}

// nvidiaSMI execs nvidia-smi with args in the vgpu-manager pod's container.
func (a *Agent) nvidiaSMI(ctx context.Context, pod *corev1.Pod, args ...string) (string, error) {
	if a.podExecFn == nil {
		return "", fmt.Errorf("pod exec is not configured")
	}
	if len(pod.Spec.Containers) == 0 {
		return "", fmt.Errorf("vgpu-manager pod %s has no containers", pod.Name)
	}
	cmd := append([]string{"nvidia-smi"}, args...)
	return a.podExecFn(ctx, pod.Namespace, pod.Name, pod.Spec.Containers[0].Name, cmd)
}

// findVGPUManagerPod returns the Ready nvidia-vgpu-manager pod on this node.
func (a *Agent) findVGPUManagerPod(ctx context.Context) (*corev1.Pod, error) {
	pods, err := a.client.CoreV1().Pods(vgpuManagerNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: vgpuManagerLabel,
		FieldSelector: "spec.nodeName=" + a.nodeName,
	})
	if err != nil {
		return nil, err
	}
	var ready []*corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != a.nodeName || p.Status.Phase != corev1.PodRunning || !podReady(p) {
			continue
		}
		ready = append(ready, p)
	}
	if len(ready) == 0 {
		return nil, nil
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].Name < ready[j].Name })
	return ready[0], nil
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// nodeprepTaintPresent reports whether this node still carries the nodeprep
// taint, cached for vgpuTaintTTL. On a read error it holds (returns true)
// rather than orchestrating before the taint is demonstrably gone.
func (a *Agent) nodeprepTaintPresent(ctx context.Context) bool {
	if time.Now().Before(a.taintUntil) {
		return a.taintPresent
	}
	node, err := a.client.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		a.taintUntil = time.Now().Add(vgpuTaintTTL)
		if a.taintKnown {
			return a.taintPresent
		}
		return true
	}
	a.taintKnown = true
	a.taintPresent = k8sutil.TaintEffectFor(node, v1alpha1.TaintKey) != ""
	a.taintUntil = time.Now().Add(vgpuTaintTTL)
	return a.taintPresent
}

// writeVGPUSysfs writes a VF nvidia attribute. In production the pod's /sys is
// read-only, so the write goes through the host's tee (writeSysfs); tests
// point sysBusPCIRoot at a writable temp tree.
func (a *Agent) writeVGPUSysfs(path, content string) error {
	if sysBusPCIRoot == defaultSysBusPCIRoot {
		return a.writeSysfs(path, content)
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// execPod is the production pod-exec implementation (remotecommand over the
// agent's rest.Config).
func (a *Agent) execPod(ctx context.Context, namespace, pod, container string, args []string) (string, error) {
	if a.restConfig == nil {
		return "", fmt.Errorf("no Kubernetes rest config for pod exec")
	}
	req := a.client.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   args,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(a.restConfig, "POST", req.URL())
	if err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err = exec.StreamWithContext(cctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
	out := stdout.String()
	if stderr.Len() > 0 {
		if out != "" {
			out += "\n"
		}
		out += stderr.String()
	}
	if err != nil {
		return out, fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	return out, nil
}
