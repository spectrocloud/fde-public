package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientfake "k8s.io/client-go/kubernetes/fake"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

// --- helpers ---------------------------------------------------------------

// ptRoots points the step's sysfs, host-/etc and tool roots at temp dirs and
// returns them. The IOMMU group tree starts active (one group).
func ptRoots(t *testing.T) (sysRoot, etc, tools, iommu string) {
	t.Helper()
	sysRoot, etc, tools, iommu = t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(iommu, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldSys, oldTools, oldIOMMU := sysBusPCIRoot, hostToolRoot, iommuGroupsDir
	sysBusPCIRoot, hostToolRoot, iommuGroupsDir = sysRoot, tools, iommu
	t.Cleanup(func() {
		sysBusPCIRoot, hostToolRoot, iommuGroupsDir = oldSys, oldTools, oldIOMMU
	})
	if err := os.MkdirAll(filepath.Join(tools, "usr/sbin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "usr/sbin/driverctl"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return sysRoot, etc, tools, iommu
}

func addPTDevice(t *testing.T, sysRoot, pci, vendor, device, driver string) {
	t.Helper()
	base := filepath.Join(sysRoot, pci)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "vendor"), []byte("0x"+vendor+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "device"), []byte("0x"+device+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if driver != "" {
		rebindPTDriver(t, sysRoot, pci, driver)
	}
}

func rebindPTDriver(t *testing.T, sysRoot, pci, driver string) {
	t.Helper()
	link := filepath.Join(sysRoot, pci, "driver")
	_ = os.Remove(link)
	if err := os.Symlink("/sys/bus/pci/drivers/"+driver, link); err != nil {
		t.Fatal(err)
	}
}

func writePT(t *testing.T, etc, pci, driver string) {
	t.Helper()
	dir := filepath.Join(etc, driverctlConfDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pci-"+pci), []byte(driver+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func ptProfile(ids ...string) *v1alpha1.NodePrepProfile {
	yes := true
	return &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		DevicePassthrough: v1alpha1.DevicePassthroughSpec{Enabled: true, DeviceIDs: ids},
		Policy:            v1alpha1.PolicySpec{HostMutations: &yes},
	}}
}

func ptAgent(etc string, exec func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error)) *Agent {
	return &Agent{
		hostMutations: true,
		hostEtcDir:    func() string { return etc },
		execFn:        exec,
	}
}

// --- normalization ---------------------------------------------------------

func TestNormalizePCIID(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"10de:2bb5", "10de:2bb5", true},
		{"  0x10DE:0x2BB5\n", "10de:2bb5", true},
		{"0000:2bb5", "0000:2bb5", true},
		{"10de", "", false},
		{"10de:2bb", "", false},
		{"10de:2bb5:1", "", false},
		{"zzzz:2bb5", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := normalizePCIID(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("normalizePCIID(%q) = %q,%v want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// --- step behaviour --------------------------------------------------------

// The zero profile (no devicePassthrough section at all) must be a no-op.
func TestDevicePassthroughAbsentSectionIsNoop(t *testing.T) {
	a := &Agent{execFn: func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected when devicePassthrough is absent")
		return "", nil
	}}
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, &v1alpha1.NodePrepProfile{})
	if state != v1alpha1.StepDone || !strings.Contains(msg, "devicePassthrough.enabled=false") {
		t.Fatalf("absent section: got %s %q, want Done/disabled", state, msg)
	}
}

func TestDevicePassthroughEnabledWithoutIDsSkips(t *testing.T) {
	a := &Agent{execFn: func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected with no deviceIDs")
		return "", nil
	}}
	p := ptProfile()
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, p)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "deviceIDs is empty") {
		t.Fatalf("enabled without IDs: got %s %q", state, msg)
	}
}

func TestDevicePassthroughNoMatchingDevicesIsNotBlocking(t *testing.T) {
	sysRoot, etc, _, _ := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:01:00.0", "8086", "1234", "ixgbe")
	a := ptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected when nothing matches")
		return "", nil
	})
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepDone || !strings.Contains(msg, "no PCI devices match 10de:2bb5") {
		t.Fatalf("no match: got %s %q, want Done with the unmatched ID named", state, msg)
	}
}

func TestDevicePassthroughBindsAndPersists(t *testing.T) {
	sysRoot, etc, _, _ := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:b2:00.0", "10de", "2bb5", "nvidia")
	addPTDevice(t, sysRoot, "0000:b4:00.0", "10de", "2bb5", "nvidia")

	var calls []string
	a := ptAgent(etc, func(_ []string, _ time.Duration, name string, _ bool, args []string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name != "/usr/sbin/driverctl" {
			t.Fatalf("unexpected tool %q", name)
		}
		if args[0] == "set-override" {
			pci := args[1]
			if args[2] != vfioDriver {
				t.Fatalf("set-override target = %q, want vfio-pci", args[2])
			}
			rebindPTDriver(t, sysRoot, pci, vfioDriver)
			writePT(t, etc, pci, vfioDriver)
		}
		return "", nil
	})

	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepDone {
		t.Fatalf("bind: got %s %q", state, msg)
	}
	if len(calls) != 2 {
		t.Fatalf("want one driverctl call per device, got %v", calls)
	}
	for _, pci := range []string{"0000:b2:00.0", "0000:b4:00.0"} {
		if got := a.driverctlOverride(pci); got != vfioDriver {
			t.Fatalf("override for %s = %q, want vfio-pci", pci, got)
		}
		if got := pciDriver(filepath.Join(sysRoot, pci)); got != vfioDriver {
			t.Fatalf("driver for %s = %q, want vfio-pci", pci, got)
		}
	}

	// Second pass: both bound and persisted, so no host exec at all.
	a.execFn = func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("a converged device must not be touched again")
		return "", nil
	}
	state, msg = stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepDone || !strings.Contains(msg, "bound to vfio-pci") {
		t.Fatalf("second pass: got %s %q", state, msg)
	}
}

func TestDevicePassthroughReplaysPersistedOverride(t *testing.T) {
	sysRoot, etc, _, _ := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:b2:00.0", "10de", "2bb5", "nvidia")
	writePT(t, etc, "0000:b2:00.0", vfioDriver)

	var calls []string
	a := ptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, args []string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] != "load-override" {
			t.Fatalf("persisted override must replay with load-override, got %v", args)
		}
		rebindPTDriver(t, sysRoot, args[1], vfioDriver)
		return "", nil
	})
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepDone {
		t.Fatalf("replay: got %s %q", state, msg)
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "load-override 0000:b2:00.0") {
		t.Fatalf("calls = %v", calls)
	}
}

func TestDevicePassthroughBlockedWithoutMutations(t *testing.T) {
	sysRoot, etc, _, _ := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:b2:00.0", "10de", "2bb5", "nvidia")
	a := ptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected without mutations")
		return "", nil
	})
	a.hostMutations = false
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "-host-mutations") {
		t.Fatalf("without mutations: got %s %q", state, msg)
	}
}

func TestDevicePassthroughBlockedWithoutDriverctl(t *testing.T) {
	sysRoot, etc, tools, _ := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:b2:00.0", "10de", "2bb5", "nvidia")
	if err := os.Remove(filepath.Join(tools, "usr/sbin/driverctl")); err != nil {
		t.Fatal(err)
	}
	a := ptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected without driverctl")
		return "", nil
	})
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "driverctl") || !strings.Contains(msg, "firmware.doca.packages") {
		t.Fatalf("missing driverctl: got %s %q", state, msg)
	}
}

func TestDevicePassthroughBlockedWhenIOMMUInactive(t *testing.T) {
	sysRoot, etc, _, iommu := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:b2:00.0", "10de", "2bb5", "nvidia")
	if err := os.Remove(filepath.Join(iommu, "0")); err != nil {
		t.Fatal(err)
	}
	a := ptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected while the IOMMU is inactive")
		return "", nil
	})
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "IOMMU is not active") {
		t.Fatalf("inactive IOMMU: got %s %q", state, msg)
	}
}

func TestDevicePassthroughRejectsInvalidID(t *testing.T) {
	a := &Agent{execFn: func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		t.Fatal("no exec expected for an invalid ID")
		return "", nil
	}}
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("not-an-id"))
	if state != v1alpha1.StepFailed || !strings.Contains(msg, "invalid deviceIDs") {
		t.Fatalf("invalid ID: got %s %q", state, msg)
	}
}

// --- grub integration ------------------------------------------------------

func TestGrubWantParamsPassthroughIOMMU(t *testing.T) {
	old := iommuGroupsDir
	t.Cleanup(func() { iommuGroupsDir = old })
	contains := func(list []string, s string) bool {
		for _, v := range list {
			if v == s {
				return true
			}
		}
		return false
	}

	p := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		DevicePassthrough: v1alpha1.DevicePassthroughSpec{Enabled: true, DeviceIDs: []string{"10de:2bb5"}},
	}}

	// Active IOMMU, iommuPassthrough unset (default false): no cmdline change,
	// hence no extra reboot.
	iommuGroupsDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(iommuGroupsDir, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := grubWantParams(p); contains(got, "iommu=pt") {
		t.Fatalf("active IOMMU without iommuPassthrough must not stage iommu=pt, got %v", got)
	}

	// Explicit iommuPassthrough adds iommu=pt even when the IOMMU is active.
	p.Spec.DevicePassthrough.IommuPassthrough = true
	if got := grubWantParams(p); !contains(got, "iommu=pt") {
		t.Fatalf("iommuPassthrough=true must stage iommu=pt on an active IOMMU, got %v", got)
	}

	// VFs plus the explicit flag must not duplicate iommu=pt.
	pv := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		EastWest:          v1alpha1.EastWestSpec{NumVFs: 4},
		DevicePassthrough: v1alpha1.DevicePassthroughSpec{Enabled: true, DeviceIDs: []string{"10de:2bb5"}, IommuPassthrough: true},
	}}
	if got := grubWantParams(pv); len(got) != len(uniqueStrings(got)) {
		t.Fatalf("duplicate kernel parameter in %v", got)
	}

	// Inactive IOMMU: stage iommu=pt (and the vendor parameter when the CPU
	// vendor is readable — the test host may be arm64, so only iommu=pt is
	// asserted). Passthrough never asks for pci=realloc.
	iommuGroupsDir = t.TempDir()
	p.Spec.DevicePassthrough.IommuPassthrough = false
	got := grubWantParams(p)
	if !contains(got, "iommu=pt") {
		t.Fatalf("inactive IOMMU must stage iommu=pt, got %v", got)
	}
	if contains(got, "pci=realloc") {
		t.Fatalf("passthrough must not demand pci=realloc, got %v", got)
	}

	// hostBoot.iommu=off suppresses the implicit vendor/IOMMU staging.
	p.Spec.HostBoot.IOMMU = "off"
	if got := grubWantParams(p); contains(got, "iommu=pt") {
		t.Fatalf("hostBoot.iommu=off must suppress implicit passthrough IOMMU staging, got %v", got)
	}

	// ...but an explicit iommuPassthrough is an operator override and still
	// adds iommu=pt; the vendor parameter stays suppressed by "off".
	p.Spec.DevicePassthrough.IommuPassthrough = true
	got = grubWantParams(p)
	if !contains(got, "iommu=pt") {
		t.Fatalf("explicit iommuPassthrough must override hostBoot.iommu=off for iommu=pt, got %v", got)
	}
	if contains(got, "intel_iommu=on") || contains(got, "amd_iommu=on") {
		t.Fatalf("hostBoot.iommu=off must still suppress the vendor IOMMU parameter, got %v", got)
	}

	// The section being disabled gates the explicit option too.
	p.Spec.DevicePassthrough.Enabled = false
	if got := grubWantParams(p); contains(got, "iommu=pt") {
		t.Fatalf("devicePassthrough.enabled=false must not stage iommu=pt, got %v", got)
	}
}

func uniqueStrings(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// A driverctl timeout usually means the host driver's remove path is waiting
// on the device's usage count (NVIDIA's does). The failure message must name
// that, not leave a bare "timed out" in the ledger.
func TestDevicePassthroughTimeoutHint(t *testing.T) {
	sysRoot, etc, _, _ := ptRoots(t)
	addPTDevice(t, sysRoot, "0000:b2:00.0", "10de", "2bb5", "nvidia")
	a := ptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		return "", fmt.Errorf("/usr/sbin/driverctl set-override 0000:b2:00.0 vfio-pci: timed out after 2m0s")
	})
	state, msg := stepDevicePassthrough(a, &v1alpha1.NodePrep{}, ptProfile("10de:2bb5"))
	if state != v1alpha1.StepFailed || !strings.Contains(msg, "may still be in use") {
		t.Fatalf("timeout: got %s %q", state, msg)
	}
}

// --- first-reboot staging --------------------------------------------------

func activeIommuGroups(t *testing.T) {
	t.Helper()
	old := iommuGroupsDir
	iommuGroupsDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(iommuGroupsDir, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { iommuGroupsDir = old })
}

func noIommuCmdline(t *testing.T) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "cmdline")
	if err := os.WriteFile(f, []byte("BOOT_IMAGE=/vmlinuz root=/dev/sda1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := grubCmdlineFile
	grubCmdlineFile = f
	t.Cleanup(func() { grubCmdlineFile = old })
}

func ptAptAgent(etc string, exec func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error)) *Agent {
	return &Agent{
		hostMutations: true,
		hostEtcDir:    func() string { return etc },
		client:        clientfake.NewSimpleClientset(),
		execFn:        exec,
	}
}

// Default false must not add a grub parameter or a reboot on its own.
func TestStepAptPackagesIommuPassthroughDefaultOff(t *testing.T) {
	activeIommuGroups(t)
	noIommuCmdline(t)
	etc := t.TempDir()
	yes := true
	a := ptAptAgent(etc, func(_ []string, _ time.Duration, name string, _ bool, _ []string) (string, error) {
		if name == "update-grub" {
			t.Fatal("no grub change expected with iommuPassthrough=false and an active IOMMU")
		}
		return "", nil
	})
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		DevicePassthrough: v1alpha1.DevicePassthroughSpec{Enabled: true, DeviceIDs: []string{"10de:2bb5"}},
		Policy:            v1alpha1.PolicySpec{HostMutations: &yes},
	}}
	state, msg := stepAptPackages(a, &v1alpha1.NodePrep{}, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "skipped") {
		t.Fatalf("default-off passthrough: got %s %q, want Done/skipped", state, msg)
	}
	if len(a.pendingReboot) != 0 {
		t.Fatalf("default-off passthrough must not request a reboot: %+v", a.pendingReboot)
	}
	if _, err := os.Stat(filepath.Join(etc, "default/grub.d/90-nodeprep.cfg")); !os.IsNotExist(err) {
		t.Fatalf("default-off passthrough must not write the grub dropin (err=%v)", err)
	}
}

// A fresh node's first reboot without DOCA packages: the grub dropin carrying
// iommu=pt must exist when the grub-change reboot is requested.
func TestStepAptPackagesIommuPassthroughGrubReboot(t *testing.T) {
	activeIommuGroups(t)
	noIommuCmdline(t)
	etc := t.TempDir()
	yes := true
	a := ptAptAgent(etc, func(_ []string, _ time.Duration, _ string, _ bool, _ []string) (string, error) {
		return "", nil
	})
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		DevicePassthrough: v1alpha1.DevicePassthroughSpec{Enabled: true, DeviceIDs: []string{"10de:2bb5"}, IommuPassthrough: true},
		Policy:            v1alpha1.PolicySpec{HostMutations: &yes},
	}}
	state, msg := stepAptPackages(a, &v1alpha1.NodePrep{}, profile)
	if state != v1alpha1.StepDone {
		t.Fatalf("grub reboot path: got %s %q", state, msg)
	}
	dropin, err := os.ReadFile(filepath.Join(etc, "default/grub.d/90-nodeprep.cfg"))
	if err != nil || !strings.Contains(string(dropin), "iommu=pt") {
		t.Fatalf("iommu=pt must be staged in the grub dropin (err=%v): %q", err, dropin)
	}
	if len(a.pendingReboot) != 1 || a.pendingReboot[0].reason != v1alpha1.RebootGrubChanged {
		t.Fatalf("want one RebootGrubChanged request, got %+v", a.pendingReboot)
	}
	if a.pendingReboot[0].haltNow {
		t.Fatalf("a grub-only change rides the quiet checkpoint, not halt-now: %+v", a.pendingReboot[0])
	}
}

// A fresh node's first reboot WITH DOCA packages is the DOCA halt; the dropin
// must already be on disk when that request is recorded.
func TestStepAptPackagesIommuPassthroughDocaReboot(t *testing.T) {
	activeIommuGroups(t)
	noIommuCmdline(t)
	etc := t.TempDir()
	yes := true
	a := ptAptAgent(etc, func(_ []string, _ time.Duration, name string, _ bool, _ []string) (string, error) {
		switch name {
		case "uname":
			return "6.2.0-test\n", nil
		case "dpkg-query", "dpkg", "apt-get", "update-grub":
			return "", nil
		}
		return "", nil
	})
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		Firmware:          v1alpha1.FirmwareSource{DOCA: v1alpha1.DOCASource{Packages: []string{"doca-all"}}},
		DevicePassthrough: v1alpha1.DevicePassthroughSpec{Enabled: true, DeviceIDs: []string{"10de:2bb5"}, IommuPassthrough: true},
		Policy:            v1alpha1.PolicySpec{HostMutations: &yes},
	}}
	state, msg := stepAptPackages(a, &v1alpha1.NodePrep{}, profile)
	if state != v1alpha1.StepDone {
		t.Fatalf("DOCA first-reboot path: got %s %q", state, msg)
	}
	dropin, err := os.ReadFile(filepath.Join(etc, "default/grub.d/90-nodeprep.cfg"))
	if err != nil || !strings.Contains(string(dropin), "iommu=pt") {
		t.Fatalf("iommu=pt must be staged before the DOCA reboot request (err=%v): %q", err, dropin)
	}
	if len(a.pendingReboot) != 1 || a.pendingReboot[0].reason != v1alpha1.RebootDocaInstalled {
		t.Fatalf("want one RebootDocaInstalled request, got %+v", a.pendingReboot)
	}
	if !a.pendingReboot[0].haltNow {
		t.Fatalf("the DOCA install reboot must halt the pass: %+v", a.pendingReboot[0])
	}
}
