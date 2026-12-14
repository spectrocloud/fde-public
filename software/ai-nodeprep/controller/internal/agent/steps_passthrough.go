package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

// PCI device passthrough preparation (1.2.1, NP-CTRL-001 §5.1 step DAG).
//
// spec.devicePassthrough selects PCI functions by vendor:device ID (e.g.
// 10de:2bb5) and hands them to the vfio-pci driver so they can be assigned
// to a VM (KubeVirt host devices). driverctl is the persistence mechanism:
// `driverctl set-override <pci> vfio-pci` unbinds the current driver, binds
// vfio-pci, and stores the override under /etc/driverctl.d/pci-<pci>. The
// package's udev rule replays every stored override at boot through
// driverctl@<device>.service, so the binding survives reboots without a
// nodeprep-requested reboot.
//
// The step is detect-first and idempotent, like every other step: a bound
// device with a persisted override costs two sysfs/file reads and no host
// exec. It is critical, so boot-verify re-checks the binding and repairs it
// if the host's boot ordering ever binds a host driver first.

const (
	vfioDriver = "vfio-pci"

	// driverctlConfDir is driverctl's persisted-override directory, relative
	// to the host's /etc (hostEtcDir). Files are named pci-<pci-address> and
	// contain the driver name driverctl should bind on the next boot.
	driverctlConfDir = "driverctl.d"
)

const defaultSysBusPCIRoot = "/sys/bus/pci/devices"

// Test seams: the unit environment has neither sysfs nor the host mount.
var (
	// sysBusPCIRoot is the PCI device tree the step scans.
	sysBusPCIRoot = defaultSysBusPCIRoot
	// iommuGroupsDir is the kernel's IOMMU-group tree. It is non-empty only
	// when the IOMMU is active (VT-d/AMD-Vi enabled and the kernel driving
	// it); vfio-pci devices cannot be used by a VM without it.
	iommuGroupsDir = "/sys/kernel/iommu_groups"
)

// ptDevice is one PCI function matched by spec.devicePassthrough.deviceIDs.
type ptDevice struct {
	pci    string // 0000:b2:00.0
	vendor string // 10de
	device string // 2bb5
	class  string // 0x030200 (GPU), 0x020000 (NIC), ...
	driver string // current driver name, "" when unbound
	isVF   bool   // SR-IOV virtual function (physfn link present)
}

// isGPUClass reports the PCI base class 0x03 (display/3D controller), the
// class shared by GPU PFs and their VFs. vGPU mode leaves these on nvidia.
func isGPUClass(class string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(class)), "0x03")
}

// normalizePCIID canonicalizes a spec device ID: page/templating whitespace,
// upper case and optional 0x prefixes are accepted, the result is the
// lower-case vendor:device form sysfs uses ("10de:2bb5").
func normalizePCIID(s string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return "", false
	}
	norm := func(p string) (string, bool) {
		p = strings.ToLower(strings.TrimSpace(p))
		p = strings.TrimPrefix(p, "0x")
		if len(p) != 4 {
			return "", false
		}
		if _, err := strconv.ParseUint(p, 16, 16); err != nil {
			return "", false
		}
		return p, true
	}
	vendor, okV := norm(parts[0])
	device, okD := norm(parts[1])
	if !okV || !okD {
		return "", false
	}
	return vendor + ":" + device, true
}

// sysfsPCIID normalizes a sysfs vendor/device value ("0x10de\n" → "10de").
func sysfsPCIID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "0x")
	for len(s) < 4 {
		s = "0" + s
	}
	return s
}

// iommuGroups counts the kernel's IOMMU groups. readable is false when the
// tree cannot be read at all (not the same as an active IOMMU with zero
// groups).
func iommuGroups() (n int, readable bool) {
	entries, err := os.ReadDir(iommuGroupsDir)
	if err != nil {
		return 0, false
	}
	return len(entries), true
}

// iommuActive reports whether the running kernel has a live IOMMU. BIOS
// virtualization/IOMMU is a host-firmware prerequisite the agent cannot
// change; the kernel parameter alone only matters when the firmware exposes
// the unit.
func iommuActive() bool {
	n, readable := iommuGroups()
	return readable && n > 0
}

// scanPassthroughDevices walks the PCI tree and returns every function whose
// vendor:device ID is in want, ordered by PCI address.
func scanPassthroughDevices(want map[string]bool) ([]ptDevice, error) {
	entries, err := os.ReadDir(sysBusPCIRoot)
	if err != nil {
		return nil, err
	}
	var out []ptDevice
	for _, e := range entries {
		base := filepath.Join(sysBusPCIRoot, e.Name())
		vraw, err := os.ReadFile(filepath.Join(base, "vendor"))
		if err != nil {
			continue // not a PCI function node (symlink races included)
		}
		draw, err := os.ReadFile(filepath.Join(base, "device"))
		if err != nil {
			continue
		}
		vendor, device := sysfsPCIID(string(vraw)), sysfsPCIID(string(draw))
		if !want[vendor+":"+device] {
			continue
		}
		class, _ := os.ReadFile(filepath.Join(base, "class"))
		_, vfErr := os.Stat(filepath.Join(base, "physfn"))
		out = append(out, ptDevice{
			pci: e.Name(), vendor: vendor, device: device,
			class: strings.TrimSpace(string(class)), driver: pciDriver(base), isVF: vfErr == nil,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pci < out[j].pci })
	return out, nil
}

// pciDriver returns the name of the driver currently bound to a function,
// "" when it is unbound (or the node disappeared mid-scan).
func pciDriver(base string) string {
	link, err := os.Readlink(filepath.Join(base, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(link)
}

// driverctlOverride returns the persisted driverctl override for a function
// ("" when none). Reading the file is the same state driverctl's boot-time
// load-override consults, and it costs no host exec on every verify pass.
func (a *Agent) driverctlOverride(pci string) string {
	b, err := os.ReadFile(filepath.Join(a.hostEtcDir(), driverctlConfDir, "pci-"+pci))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// awaitBinding waits for the driver and the persisted override to agree —
// driverctl verifies the bind itself, but a probe can still be settling when
// the exec returns.
func (a *Agent) awaitBinding(pci string, timeout time.Duration) (driver, override string, ok bool) {
	deadline := time.Now().Add(timeout)
	for {
		driver = pciDriver(filepath.Join(sysBusPCIRoot, pci))
		override = a.driverctlOverride(pci)
		if driver == vfioDriver && override == vfioDriver {
			return driver, override, true
		}
		if time.Now().After(deadline) {
			return driver, override, false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// hostExecPath maps a /host-prefixed tool path to its host-namespace path:
// findHostTool checks the mounted host filesystem, while hostExec runs the
// tool through nsenter inside the host's own mount namespace.
func hostExecPath(p string) string {
	root := strings.TrimSuffix(hostToolRoot, "/")
	if root != "" && strings.HasPrefix(p, root+"/") {
		return strings.TrimPrefix(p, root)
	}
	return p
}

// describePT renders the matched functions for the ledger message.
func describePT(devs []ptDevice) string {
	parts := make([]string, 0, len(devs))
	for _, d := range devs {
		drv := d.driver
		if drv == "" {
			drv = "unbound"
		}
		parts = append(parts, fmt.Sprintf("%s (%s:%s, driver %s)", d.pci, d.vendor, d.device, drv))
	}
	return strings.Join(parts, ", ")
}

// stepDevicePassthrough prepares the spec's PCI functions for userspace
// assignment: unbind the host driver and bind vfio-pci through driverctl,
// persisting the override so the boot-time udev rule replays it.
//
// Skipped when the feature is off or no IDs are configured, and Done when no
// function on this node carries a configured ID — a profile may cover a
// fleet whose nodes have different hardware. A node-level prerequisite that
// is missing (IOMMU inactive, driverctl absent, mutations disabled) reports
// Blocked with the remedy rather than half-preparing the device.
func stepDevicePassthrough(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	dp := profile.Spec.DevicePassthrough
	if !dp.Enabled {
		return v1alpha1.StepDone, "skipped by policy (devicePassthrough.enabled=false)"
	}
	if len(dp.DeviceIDs) == 0 {
		return v1alpha1.StepDone, "skipped: devicePassthrough.enabled is true but deviceIDs is empty"
	}

	want := map[string]bool{}
	var invalid []string
	for _, raw := range dp.DeviceIDs {
		id, ok := normalizePCIID(raw)
		if !ok {
			invalid = append(invalid, strconv.Quote(raw))
			continue
		}
		want[id] = true
	}
	if len(invalid) > 0 {
		return v1alpha1.StepFailed, fmt.Sprintf(
			"invalid deviceIDs %s: each entry must be a vendor:device hex pair (e.g. 10de:2bb5)",
			strings.Join(invalid, ", "))
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	devs, err := scanPassthroughDevices(want)
	if err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("scanning %s: %v", sysBusPCIRoot, err)
	}
	allDevs := devs
	var skippedGPUParents []string
	skippedGPUCount := 0
	if profile.Spec.DevicePassthrough.SetVGPUs {
		// vGPU mode: the parent GPUs and their VFs stay on the nvidia driver
		// (the vgpu-manager creates the VFs, which bind to nvidia). Only
		// non-GPU IDs in deviceIDs still go through the vfio-pci step.
		kept := make([]ptDevice, 0, len(devs))
		for _, d := range devs {
			if isGPUClass(d.class) {
				skippedGPUCount++
				if !d.isVF {
					skippedGPUParents = append(skippedGPUParents, d.pci)
				}
				continue
			}
			kept = append(kept, d)
		}
		devs = kept
	}
	if len(devs) == 0 {
		if skippedGPUCount > 0 {
			parents := "none matched"
			if len(skippedGPUParents) > 0 {
				parents = strings.Join(skippedGPUParents, ", ")
			}
			targetType := strings.TrimSpace(profile.Spec.DevicePassthrough.VGPUType)
			if targetType == "" {
				targetType = "unset"
			}
			return v1alpha1.StepDone, fmt.Sprintf(
				"skipped for vGPU mode (setvGPUs=true, vGPUType=%s): %d physical GPU(s) (%s), %d vGPU VF(s); parent GPUs and VFs stay on the nvidia driver",
				targetType, len(skippedGPUParents), parents, skippedGPUCount-len(skippedGPUParents))
		}
		return v1alpha1.StepDone, fmt.Sprintf("no PCI devices match %s; nothing to bind", strings.Join(ids, ", "))
	}

	matched := map[string]bool{}
	for _, d := range allDevs {
		matched[d.vendor+":"+d.device] = true
	}
	var missing []string
	for _, id := range ids {
		if !matched[id] {
			missing = append(missing, id)
		}
	}

	// vfio-pci needs an active IOMMU before a VM can use the function. The
	// kernel parameter is staged by the provisioning stage (grub params) when
	// the IOMMU is inactive; a host whose firmware does not expose the IOMMU
	// can never converge and is named here rather than silently bound.
	groups, iommuReadable := iommuGroups()
	if iommuReadable && groups == 0 {
		return v1alpha1.StepBlocked, fmt.Sprintf(
			"IOMMU is not active (%s is empty) but %d PCI function(s) match %s: enable VT-d/AMD-Vi (IOMMU) in the host firmware — the kernel parameters are staged by the provisioning stage and apply at the next reboot",
			iommuGroupsDir, len(devs), strings.Join(ids, ", "))
	}
	iommuNote := ""
	if iommuReadable {
		iommuNote = fmt.Sprintf("; IOMMU active (%d groups)", groups)
	}

	var pending, ready []ptDevice
	for _, d := range devs {
		if d.driver == vfioDriver && a.driverctlOverride(d.pci) == vfioDriver {
			ready = append(ready, d)
			continue
		}
		pending = append(pending, d)
	}
	if len(pending) == 0 {
		return v1alpha1.StepDone, fmt.Sprintf("bound to vfio-pci with persistent driverctl overrides: %s%s", describePT(ready), iommuNote)
	}

	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "device passthrough binding requires -host-mutations and policy.hostMutations: " + describePT(pending)
	}
	tool, err := findHostTool("driverctl")
	if err != nil {
		return v1alpha1.StepBlocked, fmt.Sprintf(
			"driverctl not found on the host (%v); add driverctl to firmware.doca.packages so the provisioning stage installs it", err)
	}
	toolPath := hostExecPath(tool)

	var bound []string
	for _, d := range pending {
		// A persisted override that is not currently applied (a driver raced
		// the boot-time udev replay, or the module was reloaded) is replayed
		// with load-override; a first-time target gets a fresh set-override,
		// which also saves the override.
		args := []string{"load-override", d.pci}
		if a.driverctlOverride(d.pci) != vfioDriver {
			args = []string{"set-override", d.pci, vfioDriver}
		}
		out, err := a.hostExec(nil, 2*time.Minute, toolPath, args...)
		if err != nil {
			detail := strings.TrimSpace(out)
			if strings.Contains(err.Error(), "timed out") {
				// A host driver's remove path can wait on the device's usage
				// count (NVIDIA's does, and the wait can outlast any sane
				// exec timeout). Name the usual holder class instead of
				// leaving a bare timeout in the ledger.
				detail += " (the device may still be in use — stop GPU consumers such as a GPU operator's exporter or DRA plugin and retry)"
			}
			return v1alpha1.StepFailed, fmt.Sprintf("driverctl %s on %s: %v: %s",
				args[0], d.pci, err, detail)
		}
		driver, override, ok := a.awaitBinding(d.pci, 10*time.Second)
		if !ok {
			return v1alpha1.StepFailed, fmt.Sprintf(
				"driverctl %s on %s reported success but the binding did not settle (driver %q, persisted override %q); want both vfio-pci",
				args[0], d.pci, driver, override)
		}
		bound = append(bound, d.pci)
	}

	msg := fmt.Sprintf("bound to vfio-pci with persistent driverctl overrides: %s", strings.Join(bound, ", "))
	if len(ready) > 0 {
		msg += fmt.Sprintf("; already bound: %s", describePT(ready))
	}
	if len(missing) > 0 {
		msg += fmt.Sprintf("; no PCI function on this node matches %s", strings.Join(missing, ", "))
	}
	return v1alpha1.StepDone, msg + iommuNote
}
