package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	// Active IOMMU: no cmdline change, hence no extra reboot.
	iommuGroupsDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(iommuGroupsDir, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := grubWantParams(p); contains(got, "iommu=pt") {
		t.Fatalf("active IOMMU must not stage iommu=pt, got %v", got)
	}

	// Inactive IOMMU: stage iommu=pt (and the vendor parameter when the CPU
	// vendor is readable — the test host may be arm64, so only iommu=pt is
	// asserted). Passthrough never asks for pci=realloc.
	iommuGroupsDir = t.TempDir()
	got := grubWantParams(p)
	if !contains(got, "iommu=pt") {
		t.Fatalf("inactive IOMMU must stage iommu=pt, got %v", got)
	}
	if contains(got, "pci=realloc") {
		t.Fatalf("passthrough must not demand pci=realloc, got %v", got)
	}

	// hostBoot.iommu=off is honoured even when the IOMMU is inactive.
	p.Spec.HostBoot.IOMMU = "off"
	if got := grubWantParams(p); contains(got, "iommu=pt") {
		t.Fatalf("hostBoot.iommu=off must suppress passthrough IOMMU staging, got %v", got)
	}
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
