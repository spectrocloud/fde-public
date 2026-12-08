package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfake "k8s.io/client-go/kubernetes/fake"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

// Classification mirrors the bash fn_inventory_hw description parsing: the
// Description line decides variant AND identity; "N/A" (DSX Air emulated)
// falls back to the Device type line.
func TestClassifyMlxconfig(t *testing.T) {
	// A real ConnectX-4 Lx (the lab hardware): mlxconfig prints the device
	// header — with the actual description — even when the device rejects
	// the probed key, so the bash classifies it Physical despite the probe
	// failing; so does the full-query parse.
	cx4lx := "Device #1:\n----------\nDevice type:    ConnectX4Lx\nDescription:    ConnectX-4 Lx EN LOM; 25GbE dual-port BP; PCIe3.0 x8\n" +
		"Name:           MCX4121A-XCAT\n\nConfigurations:                                         Next Boot\n" +
		"-E- The Device doesn't support INTERNAL_CPU_OFFLOAD_ENGINE parameter\n"
	typ, variant := classifyMlxconfig(cx4lx)
	if typ != "ConnectX-4_Lx_EN_LOM" || variant != "Physical" {
		t.Fatalf("cx4lx classified %s/%s, want ConnectX-4_Lx_EN_LOM/Physical", typ, variant)
	}
	if got := rawDeviceType(cx4lx); got != "ConnectX4Lx" {
		t.Fatalf("rawDeviceType = %q, want ConnectX4Lx", got)
	}

	// BlueField-3 DPU and SuperNIC both report Device type "BlueField3" —
	// only the Description tells them apart (the mlxfwmanager B3140H
	// SuperNIC description).
	bf3dpu := "Device type:    BlueField3\nDescription:    NVIDIA BlueField-3 DPU; 400Gb/s; ... ;\nINTERNAL_CPU_OFFLOAD_ENGINE ECPF(0)\n"
	typ, variant = classifyMlxconfig(bf3dpu)
	if typ != "DPU" || variant != "Physical" {
		t.Fatalf("bf3 dpu classified %s/%s, want DPU/Physical", typ, variant)
	}
	bf3snic := "Device type:    BlueField3\nDescription:    Nvidia BlueField-3 B3140H E-series HHHL SuperNIC; 400GbE (default mode) / NDR IB; " +
		"Single-port QSFP112; PCIe Gen5.0 x16; 8 Arm cores; 16GB on board DDR; integrated BMC; Crypto Enabled\n"
	typ, variant = classifyMlxconfig(bf3snic)
	if typ != "SuperNIC" || variant != "Physical" {
		t.Fatalf("bf3 supernic classified %s/%s, want SuperNIC/Physical", typ, variant)
	}

	// DSX Air emulated devices resolve Description to N/A: variant Air and
	// the Device type line decides. A BlueField-3 carries no marker there
	// and classifies Unknown (as the bash does); an emulated ConnectX
	// keeps its type.
	airBF3 := "Device type:    BlueField3\nDescription:    N/A\n"
	if typ, variant = classifyMlxconfig(airBF3); typ != "Unknown" || variant != "Air" {
		t.Fatalf("dsx-air bf3 classified %s/%s, want Unknown/Air", typ, variant)
	}
	airCx := "Device type:    ConnectX6DX\nDescription:    N/A\n"
	if typ, variant = classifyMlxconfig(airCx); typ != "ConnectX6DX" || variant != "Air" {
		t.Fatalf("dsx-air cx classified %s/%s, want ConnectX6DX/Air", typ, variant)
	}
}

func TestParseFlint(t *testing.T) {
	fw, psid := parseFlint("FW Version: 16.35.2000\nFW Release Date: 1.1.2024\nPSID: MT_0000000438\n")
	if fw != "16.35.2000" || psid != "MT_0000000438" {
		t.Fatalf("parseFlint = %q/%q", fw, psid)
	}
}

func TestFwVerComp(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"32.49.1014", "32.49.1014", 0},   // equal
		{"32.49.1000", "32.49.1014", -1},  // patch below
		{"32.50.0", "32.49.1014", 1},      // minor above decides before patch
		{"33.0.0", "32.49.1014", 1},       // major above
		{"32.49", "32.49.1014", -1},       // zero-padding: missing field = 0
		{"32.49.1014.0", "32.49.1014", 0}, // trailing zero field equals absent
		{"14.32.0100", "14.32.100", 0},    // leading zeros are base-10 (bash 10#)
		{"3.3.0-92", "3.3.0-202", -1},     // build tail: newer build sorts above
		{"3.3.0-202", "3.3.0-92", 1},      // (bash vercomp's arithmetic is wrong here)
		{"3.3.1-0", "3.3.0-999", 1},       // number decides before build
		{"4.0", "3.9.9", 1},
	}
	for _, tc := range cases {
		if got := fwVerComp(tc.a, tc.b); got != tc.want {
			t.Errorf("fwVerComp(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// The 0.1.63 gate: firmware.bfb.minVersion is the sole version input — a
// floor (vercomp >= 0 skips the flash), not an exact match.
func TestBFBFlashMinVersionGate(t *testing.T) {
	bf3 := func(fw string) pciDevice {
		return pciDevice{devType: "BlueField3", rawType: "BlueField3", pci: "0000:05:00.0", rshim: "/dev/rshim0", fwVer: fw}
	}
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		NorthSouth: v1alpha1.NorthSouthSpec{OffloadEngine: true}, // DPUs managed: the flash gates are reachable
		Firmware:   v1alpha1.FirmwareSource{BFB: v1alpha1.BFBSource{Name: "bf.bfb", MinVersion: "32.49.1014"}},
	}}
	run := func(d pciDevice) (v1alpha1.StepState, string) {
		a := &Agent{mellanoxFns: []pciDevice{d}}
		return stepBFBFlash(a, &v1alpha1.NodePrep{}, profile)
	}

	// At the floor: no flash, no reboot.
	st, msg := run(bf3("32.49.1014"))
	if st != v1alpha1.StepDone || !strings.Contains(msg, "matches or supersedes") {
		t.Fatalf("at-floor: %s %q", st, msg)
	}
	// Above the floor (a newer card must NOT be flashed — floor, not pin):
	st, msg = run(bf3("32.50.1"))
	if st != v1alpha1.StepDone || !strings.Contains(msg, "matches or supersedes") {
		t.Fatalf("above-floor: %s %q", st, msg)
	}
	// Zero-padded equality counts as current.
	st, _ = run(bf3("32.49.1014.0"))
	if st != v1alpha1.StepDone {
		t.Fatalf("zero-padded equal: %s", st)
	}
	// Below the floor: the upgrade trigger.
	st, msg = run(bf3("32.39.1002"))
	if st != v1alpha1.StepBlocked || !strings.Contains(msg, "firmware upgrade required") || !strings.Contains(msg, "running 32.39.1002, floor 32.49.1014") {
		t.Fatalf("below-floor: %s %q", st, msg)
	}
	// Unreadable version is MFT-pending, never a false match.
	st, msg = run(bf3(""))
	if st != v1alpha1.StepBlocked || !strings.Contains(msg, "MFT classification pending") {
		t.Fatalf("unknown fw: %s %q", st, msg)
	}
	// Empty floor: no version gate at all (falls through to the flash body).
	profile.Spec.Firmware.BFB.MinVersion = ""
	st, msg = run(bf3("32.39.1002"))
	if st != v1alpha1.StepBlocked || strings.Contains(msg, "floor") {
		t.Fatalf("empty floor must skip the gate, got %s %q", st, msg)
	}
}

// The flash gate is BlueField-3 only: ConnectX, BlueField-2 and unclassified
// devices are all reported as not flashable.
func TestBFBFlashGate(t *testing.T) {
	cases := []struct {
		name    string
		rawType string
		flash   bool
	}{
		{"bluefield-3", "BlueField3", true},
		{"bluefield-2", "BlueField2", false},
		{"connectx-4lx", "ConnectX4Lx", false},
		{"connectx-7", "ConnectX7", false},
	}
	for _, tc := range cases {
		d := pciDevice{devType: tc.rawType, rawType: tc.rawType, rshim: "/dev/rshim0"}
		if got := d.isBluefield3(); got != tc.flash {
			t.Fatalf("%s: isBluefield3 = %v, want %v", tc.name, got, tc.flash)
		}
	}
	// Without an rshim there is nothing to flash through either.
	d := pciDevice{devType: "DPU", rawType: "BlueField3"}
	if d.isBluefield3() && d.rshim != "" {
		t.Fatalf("bluefield-3 without rshim must not be a flash candidate")
	}
}

// The netplan stanza must match the bash heredoc byte for byte (trailing
// newline included) so detection compares exactly.
func TestRenderNetplan(t *testing.T) {
	if got, want := renderNetplan("r0_p0", 9216, true),
		"network:\n  version: 2\n  ethernets:\n    eth_r0_p0:\n      ignore-carrier: true\n      mtu: 9216\n"; got != want {
		t.Fatalf("switchdev netplan:\n%q\nwant\n%q", got, want)
	}
	if got, want := renderNetplan("r0", 9000, false),
		"network:\n  version: 2\n  ethernets:\n    eth_r0:\n      ignore-carrier: false\n      mtu: 9000\n"; got != want {
		t.Fatalf("legacy netplan:\n%q\nwant\n%q", got, want)
	}
}

// The udev rules match the bash echo lines exactly (KERNELS carries the full
// PCI address, RDMA rules carry rdma_rename and the RoCE ToS).
func TestRenderUdevRules(t *testing.T) {
	rails := []pciDevice{
		{pci: "0000:49:00.1", rail: "r0_p1"},
		{pci: "0000:49:00.0", rail: "r0_p0"},
	}
	net := renderNetRules(rails)
	want := "# managed by nodeprep agent (eth_rN rail renaming)\n" +
		"ACTION==\"add\", KERNELS==\"0000:49:00.0\", SUBSYSTEM==\"net\", NAME=\"eth_r0_p0\"\n" +
		"ACTION==\"add\", KERNELS==\"0000:49:00.1\", SUBSYSTEM==\"net\", NAME=\"eth_r0_p1\"\n"
	if net != want {
		t.Fatalf("net rules:\n%s\nwant:\n%s", net, want)
	}
	rdma := renderRDMARules(rails)
	if !strings.Contains(rdma, "PROGRAM=\"rdma_rename %k NAME_FIXED roce_r0_p0\"") {
		t.Fatalf("rdma rename line missing: %s", rdma)
	}
	if !strings.Contains(rdma, "cma_roce_tos -d roce_r0_p1 -t 96") {
		t.Fatalf("roce tos line missing: %s", rdma)
	}
	if !strings.Contains(rdma, "echo 96 > /sys/class/infiniband/roce_r0_p1/tc/1/traffic_class") {
		t.Fatalf("traffic_class line missing: %s", rdma)
	}
	// sorted by PCI: .0 before .1
	if strings.Index(rdma, "roce_r0_p0") > strings.Index(rdma, "roce_r0_p1") {
		t.Fatalf("rdma rules not sorted by PCI address")
	}
}

func TestLinkTypeNumAndClamps(t *testing.T) {
	if linkTypeNum("Ethernet") != 2 || linkTypeNum("ethernet") != 2 || linkTypeNum("") != 2 || linkTypeNum("InfiniBand") != 1 {
		t.Fatalf("linkTypeNum mapping wrong")
	}
	if fwVFCount(0) != 1 || fwVFCount(1) != 1 || fwVFCount(8) != 8 {
		t.Fatalf("fwVFCount clamp wrong")
	}
	if normNetnsMode("Y") != "1" || normNetnsMode("n") != "0" || normNetnsMode("0") != "0" || normNetnsMode("1\n") != "1" {
		t.Fatalf("normNetnsMode mapping wrong")
	}
}

// The 0.1.95 vocabulary mapping (Kevin): the CRD words exclusive|shared
// resolve to the kernel's 0|1; the numeric spellings of stored profiles that
// predate the CRD change keep resolving; anything else is a loud error, not
// a staged option the module would reject at load.
func TestNetnsModeCanonical(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
	}{
		{"exclusive", "0"},
		{"Exclusive ", "0"},
		{"shared", "1"},
		{"SHARED", "1"},
		{"0", "0"},
		{"1", "1"},
		{"", ""},
		{"  ", ""},
	} {
		got, err := netnsModeCanonical(c.in)
		if err != nil || got != c.want {
			t.Fatalf("netnsModeCanonical(%q) = %q, %v; want %q, nil", c.in, got, err, c.want)
		}
	}
	if _, err := netnsModeCanonical("always"); err == nil || !strings.Contains(err.Error(), "unsupported rdmaNetnsMode") {
		t.Fatalf("an unknown mode must error, got %v", err)
	}
}

func TestMatchesConnectX79(t *testing.T) {
	for _, c := range []struct {
		typ  string
		want bool
	}{
		{"ConnectX4Lx", false},
		{"ConnectX6", false},
		{"ConnectX7", true},
		{"ConnectX-7", true},
		{"ConnectX9", true},
		{"SuperNIC", false},
	} {
		if got := matchesConnectX79(c.typ); got != c.want {
			t.Fatalf("matchesConnectX79(%q) = %v, want %v", c.typ, got, c.want)
		}
	}
}

// The lossless-RoCE class gate (0.1.75): SuperNIC only. The bash gate
// (fn_set_lossless_roce) also passed ConnectX-7..9, but on the emulated
// adapters the CC stack is not functional — the walk applied mlnx_qos/
// mlxreg settings nothing enforces — so the runtime class narrows to the
// Bluefield SuperNIC. matchesConnectX79 survives for the mlxconfig CC keys
// (buildFlashSet), which still apply on the ConnectX-7..9 class.
func TestLosslessGate(t *testing.T) {
	lossless, offClass := losslessClass([]pciDevice{
		{pci: "0000:05:00.0", devType: "SuperNIC", rawType: "BlueField-3", variant: "Physical"},
		{pci: "0000:49:00.0", devType: "ConnectX7", rawType: "ConnectX-7", variant: "Air", rail: "r0_p0"},
		{pci: "0000:49:00.1", devType: "ConnectX4LX", rawType: "ConnectX4Lx", variant: "Physical", rail: "r0_p1"},
	})
	if len(lossless) != 1 || lossless[0].pci != "0000:05:00.0" {
		t.Fatalf("SuperNIC must be the only lossless-class device, got %+v", lossless)
	}
	if len(offClass) != 2 || !strings.Contains(offClass[0], "ConnectX7") || !strings.Contains(offClass[1], "ConnectX4LX") {
		t.Fatalf("ConnectX-7 and ConnectX-4 Lx are off-class now: %v", offClass)
	}
}

// The full-query parser must pull config keys out of the real mlxconfig
// output shape — headers skipped, parenthesised values normalized — and it
// is what makes one-query-per-device detection possible.
func TestParseMlxconfigAll(t *testing.T) {
	out := "Device #1:\n----------\nDevice type:        ConnectX4LX\n" +
		"Name:               Super_Micro_B13DET_CX4LX_2p_x8_25g_Ax\n" +
		"Description:        ConnectX-4 Lx EN LOM; 25GbE dual-port BP; PCIe3.0 x8\n" +
		"Device:             0000:16:00.1\n\n" +
		"Configurations:                                         Next Boot\n" +
		"        SRIOV_EN                                        True(1)\n" +
		"        ROCE_RTT_RESP_DSCP_P1                           48\n" +
		"        ROCE_RTT_RESP_DSCP_MODE_P1                      FIXED_VALUE(1)\n" +
		"        LINK_TYPE_P1                                    ETH(2)\n" +
		"        NUM_OF_VFS                                      1\n"
	vals := parseMlxconfigAll(out)
	if vals["SRIOV_EN"] != "1" || vals["ROCE_RTT_RESP_DSCP_P1"] != "48" ||
		vals["ROCE_RTT_RESP_DSCP_MODE_P1"] != "1" || vals["LINK_TYPE_P1"] != "2" ||
		vals["NUM_OF_VFS"] != "1" {
		t.Fatalf("parse wrong: %v", vals)
	}
	for _, hdr := range []string{"Device", "Name", "Description", "Configurations", "Device type"} {
		if _, ok := vals[hdr]; ok {
			t.Fatalf("header %q must not be parsed as a config key", hdr)
		}
	}
	// a device that does not expose a key simply lacks it — the addKV gate
	if _, ok := vals["LINK_TYPE_P2"]; ok {
		t.Fatalf("LINK_TYPE_P2 must be absent for single-port gating")
	}
}

// The PFC readback is a column table, not the comma-separated --pfc input
// form; the parser must read the enabled row.
func TestPfcEnabled(t *testing.T) {
	out := "DCBX mode: OS controlled\nPriority trust state: dscp\nPFC configuration:\n\tpriority    0   1   2   3   4   5   6   7\n\tenabled     0   0   0   1   0   0   0   0   \n\tbuffer      0   0   0   1   0   0   0   0   \n"
	if got := pfcEnabled(out); got != "0,0,0,1,0,0,0,0" {
		t.Fatalf("pfcEnabled = %q, want 0,0,0,1,0,0,0,0", got)
	}
	if got := pfcEnabled("PFC configuration:\n\tpriority 0 1\n"); got != "" {
		t.Fatalf("pfcEnabled on a truncated table = %q, want empty", got)
	}
}

// On ConnectX-4 Lx the bash fn_set_lossless_roce gate excludes the whole
// body — the step must skip honestly and name the inventory it saw (the
// live lab hardware). The same skip now covers the emulated ConnectX-7 Air
// rails (0.1.75: SuperNIC-only class), and a SuperNIC passes the class
// gate.
func TestStepLosslessRoceOffClassSkip(t *testing.T) {
	cx4lx := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:49:00.0", devType: "ConnectX4LX", rawType: "ConnectX4Lx", variant: "Physical", rail: "r0_p0"},
		{pci: "0000:49:00.1", devType: "ConnectX4LX", rawType: "ConnectX4Lx", variant: "Physical", rail: "r0_p1"},
	}}
	cx7air := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:05:00.0", devType: "ConnectX7", rawType: "ConnectX-7", variant: "Air", rail: "r0_p0"},
		{pci: "0000:05:00.1", devType: "ConnectX7", rawType: "ConnectX-7", variant: "Air", rail: "r0_p1"},
	}}
	for name, a := range map[string]*Agent{"ConnectX4Lx": cx4lx, "ConnectX7 Air": cx7air} {
		profile := profileForTest(9000, "legacy", true)
		profile.Spec.EastWest.RoceCC = true

		state, msg := stepLosslessRoce(a, nil, profile)
		if state != v1alpha1.StepDone {
			t.Fatalf("%s: off-class hardware must skip Done, got %s: %s", name, state, msg)
		}
		if !strings.Contains(msg, "no lossless-RoCE class devices") || !strings.Contains(msg, "SuperNIC only") {
			t.Fatalf("%s: skip message should name the narrowed class: %s", name, msg)
		}
	}

	// A SuperNIC passes the class gate; on a bare agent the next gate
	// (mutations) is what stops it — proving the class gate let it through.
	a := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:08:00.0", devType: "SuperNIC", rawType: "BlueField-3", variant: "Physical", rail: "r0_p0"},
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.EastWest.RoceCC = true
	state, msg := stepLosslessRoce(a, nil, profile)
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "-host-mutations") {
		t.Fatalf("SuperNIC must pass the class gate (blocked on mutations next), got %s: %s", state, msg)
	}
}

func TestRailPort(t *testing.T) {
	if railPort("0000:49:00.0") != "0" || railPort("0000:49:00.1") != "1" {
		t.Fatalf("railPort wrong")
	}
}

func profileForTest(mtu int, eswitch string, mutations bool) *v1alpha1.NodePrepProfile {
	return &v1alpha1.NodePrepProfile{
		Spec: v1alpha1.NodePrepProfileSpec{
			EastWest: v1alpha1.EastWestSpec{LinkType: "Ethernet", MTU: mtu, EswitchMode: eswitch, RoceCC: true},
			Rails:    []v1alpha1.Rail{{Rail: "r0", PCIFunction: "49:00"}},
			Policy:   v1alpha1.PolicySpec{HostMutations: &mutations},
		},
	}
}

// stepFabricNetplan writes the exact stanza under the host etc dir and
// detects an unchanged file as Done without rewriting.
func TestStepFabricNetplan(t *testing.T) {
	dir := t.TempDir()
	var applied int
	a := &Agent{hostMutations: true, hostEtcDir: func() string { return dir },
		mellanoxFns: []pciDevice{
			{pci: "0000:49:00.0", rail: "r0_p0"},
			{pci: "0000:49:00.1", rail: "r0_p1"},
		},
		execFn: func(_ []string, _ time.Duration, name string, _ bool, _ []string) (string, error) {
			if name == "netplan" {
				applied++
			}
			return "", nil
		}}
	profile := profileForTest(9000, "legacy", true)

	state, msg := stepFabricNetplan(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "netplan written") {
		t.Fatalf("first run: %s %s", state, msg)
	}
	if applied != 1 {
		t.Fatalf("fresh write with no pending reboot must netplan apply once, got %d", applied)
	}
	for _, rail := range []string{"r0_p0", "r0_p1"} {
		b, err := os.ReadFile(filepath.Join(dir, "netplan", "gpu_fabric_eth_"+rail+".yaml"))
		if err != nil {
			t.Fatalf("netplan file missing: %v", err)
		}
		if string(b) != renderNetplan(rail, 9000, false) {
			t.Fatalf("netplan content mismatch for %s", rail)
		}
	}
	// legacy mode must render ignore-carrier false (switchdev only flips it)
	b, _ := os.ReadFile(filepath.Join(dir, "netplan", "gpu_fabric_eth_r0_p0.yaml"))
	if !strings.Contains(string(b), "ignore-carrier: false") {
		t.Fatalf("legacy netplan must set ignore-carrier: false")
	}

	state, msg = stepFabricNetplan(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "verified") {
		t.Fatalf("second run should detect-verify, got %s %s", state, msg)
	}
	if applied != 1 {
		t.Fatalf("verified files must not re-apply, got %d applies", applied)
	}
}

// Without -host-mutations the mutating steps report Blocked instead of
// guessing.
func TestMutationGate(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{hostEtcDir: func() string { return dir },
		mellanoxFns: []pciDevice{{pci: "0000:49:00.0", rail: "r0"}}}
	profile := profileForTest(9000, "legacy", true) // policy on, agent flag off

	state, msg := stepFabricNetplan(a, nil, profile)
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "-host-mutations") {
		t.Fatalf("netplan without agent flag: %s %s", state, msg)
	}
}

// With no BlueField-3 present the flash step is Done (skipped) and names the
// inventory it saw — the ConnectX-4 Lx case of the test cluster.
func TestStepBFBFlashNoBluefield(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:16:00.0", devType: "ConnectX4Lx", rawType: "ConnectX4Lx", variant: "Physical"},
		{pci: "0000:16:00.1", devType: "ConnectX4Lx", rawType: "ConnectX4Lx", variant: "Physical"},
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.NorthSouth.OffloadEngine = true
	profile.Spec.Firmware = v1alpha1.FirmwareSource{BFB: v1alpha1.BFBSource{Name: "bf-fwbundle-3.4.0-92_26.04-prod.bfb"}}

	state, msg := stepBFBFlash(a, nil, profile)
	if state != v1alpha1.StepDone {
		t.Fatalf("flash step must be Done (skip) on ConnectX-only hardware, got %s: %s", state, msg)
	}
	if !strings.Contains(msg, "no BlueField-3") || !strings.Contains(msg, "ConnectX4Lx") {
		t.Fatalf("skip message should name the non-flashable inventory: %s", msg)
	}
}

// A BlueField-3 without a configured BFB is Blocked with the reason, not
// silently skipped.
func TestStepBFBFlashBluefieldNeedsBFB(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:05:00.0", devType: "DPU", rawType: "BlueField3", variant: "Physical", rshim: "/dev/rshim0"},
	}}
	profile := profileForTest(9000, "legacy", true) // no firmware configured
	profile.Spec.NorthSouth.OffloadEngine = true

	state, msg := stepBFBFlash(a, nil, profile)
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "no firmware.bfb") {
		t.Fatalf("bluefield-3 without BFB config: %s %s", state, msg)
	}
}

// offloadEngine=false is the DPU management gate (0.1.84): the flash step
// is skipped with the gate named, even with flashable BlueField-3 hardware
// and a configured BFB.
func TestStepBFBFlashOffloadOffGate(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:05:00.0", devType: "DPU", rawType: "BlueField3", variant: "Physical", rshim: "/dev/rshim0"},
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.Firmware = v1alpha1.FirmwareSource{BFB: v1alpha1.BFBSource{Name: "bf.bfb"}}

	state, msg := stepBFBFlash(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "offloadEngine is false") {
		t.Fatalf("offloadEngine=false must skip BFB flash naming the gate: %s %s", state, msg)
	}
}

// A stale northSouth.numVFs with offloadEngine=false is no VF demand: the
// VF GUID step must not wake for DPUs the profile leaves alone.
func TestStepVfGuidsOffloadOffGate(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{
		{pci: "0000:0d:00.0", devType: "DPU", rawType: "BlueField3", rail: "dpu"},
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.NorthSouth.NumVFs = 1

	state, msg := stepVfGuids(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "no VFs requested") {
		t.Fatalf("northSouth.numVFs with offloadEngine=false must not count as demand: %s %s", state, msg)
	}
}

// With zero VFs requested the VF GUID step is a no-op regardless of
// hardware (the VF pipeline is v0.2).
func TestStepVfGuidsNoVFs(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:49:00.0", rail: "r0"}}}
	profile := profileForTest(9000, "legacy", true)

	state, msg := stepVfGuids(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "no VFs requested") {
		t.Fatalf("vfGuids with numVFs=0: %s %s", state, msg)
	}
}

func TestStepDisableACSPolicySkip(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:49:00.0"}}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.Policy.DisableACS = false

	state, msg := stepDisableACS(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "skipped by policy") {
		t.Fatalf("disableACS=false must skip: %s %s", state, msg)
	}
}

// SR-IOV VFs and ACS-disable are mutually exclusive: a requested VF count on
// either fabric side (east-west or north-south) makes the step ignore
// disableACS, even when it is true. The north-south count only represents a
// VF request when the profile manages DPUs (offloadEngine, 0.1.84) — a stale
// count with offloadEngine=false leaves the ACS path open.
func TestStepDisableACSVFExclusivity(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:49:00.0"}}}
	for _, side := range []string{"eastWest", "northSouth"} {
		profile := profileForTest(9000, "legacy", true)
		profile.Spec.Policy.DisableACS = true
		if side == "eastWest" {
			profile.Spec.EastWest.NumVFs = 1
		} else {
			profile.Spec.NorthSouth.NumVFs = 1
			profile.Spec.NorthSouth.OffloadEngine = true
		}

		state, msg := stepDisableACS(a, nil, profile)
		if state != v1alpha1.StepDone || !strings.Contains(msg, "mutually exclusive") {
			t.Fatalf("%s.numVFs>0 must skip ACS disable: %s %s", side, state, msg)
		}
	}
}

// The disableACS message names every device ACS was written to — the
// operator-facing mutation record — and the steady state says "no ACS
// changes" instead of "disabled on 0".
// The bash subtracts 50 bytes from every Ethernet VF's MTU; that headroom is
// a switchdev requirement only (operator-corrected, 2026-09-04). Legacy VFs
// carry the full profile MTU.
// The auto branch of grubParams' IOMMU derivation keys off the CPU vendor
// parsed from /proc/cpuinfo (grubCPUVendor). The function reads /proc/cpuinfo
// directly and cannot be chrooted in-process, so the parse itself is
// exercised live on the test node instead — covered by the live verification
// in the 0.1.45 walk (vendor_id: GenuineIntel → intel_iommu=on derived).

// sriovTotalvfsOutcome is the sriov-nv-stage machine (0.1.51): the stage
// annotation is the clock, exactly one warm load reboot is ever requested,
// and a boot past a cold halt never re-arms the cycle. Replaces
// sriovNvPendingLoad (0.1.46-0.1.50), which requested a load reboot every
// Blocked pass — and whose 0.1.50 in-memory pass counter reset on every
// boot, so the cycle never actually capped (bl-r1-c2-06 reboot-cycled
// live through r3→r4→r5).
func TestSriovTotalvfsOutcome(t *testing.T) {
	staged := sriovNvStage{NV: 4, Reboots: 7, State: sriovStateStaged}
	load := sriovNvStage{NV: 4, Reboots: 8, State: sriovStateLoad}
	cold := sriovNvStage{NV: 4, Reboots: 9, State: sriovStateCold}

	// staged, same boot: the apply reboot is still pending — hold, no write.
	if out, next := sriovTotalvfsOutcome(staged, 4, 7); out != sriovStagedWait || next != nil {
		t.Fatalf("staged at reboots=7 on boot 7: want stagedWait/no-write, got %d/%v", out, next)
	}

	// staged, boot advanced: the commit boot ran — request the warm load
	// and move the stage to load at the new boot count.
	out, next := sriovTotalvfsOutcome(staged, 4, 8)
	if out != sriovWarmLoad || next == nil || next.State != sriovStateLoad || next.Reboots != 8 || next.NV != 4 {
		t.Fatalf("staged at 7 on boot 8: want warmLoad/load@8, got %d/%v", out, next)
	}

	// load, same boot: the warm load is already requested (requestRebootBg
	// dedups), nothing to persist.
	if out, next := sriovTotalvfsOutcome(load, 4, 8); out != sriovWarmLoad || next != nil {
		t.Fatalf("load at 8 on boot 8: want warmLoad/no-write, got %d/%v", out, next)
	}

	// load, boot advanced: the warm load did not land — halt cold.
	out, next = sriovTotalvfsOutcome(load, 4, 9)
	if out != sriovWarmSpent || next == nil || next.State != sriovStateCold || next.Reboots != 9 {
		t.Fatalf("load at 8 on boot 9: want warmSpent/cold@9, got %d/%v", out, next)
	}

	// cold, same boot: hold for the operator's power cycle, no write.
	if out, next := sriovTotalvfsOutcome(cold, 4, 9); out != sriovColdHold || next != nil {
		t.Fatalf("cold at 9 on boot 9: want coldHold/no-write, got %d/%v", out, next)
	}

	// cold, boot advanced: a boot ran since the halt and the count is still
	// short — spent; the message flips to "if the cycle already happened,
	// lower numVFs". No write, no reboot request.
	if out, next := sriovTotalvfsOutcome(cold, 4, 10); out != sriovColdSpent || next != nil {
		t.Fatalf("cold at 9 on boot 10: want coldSpent/no-write, got %d/%v", out, next)
	}

	// NV below the demand — or no stage at all: the mlxconfig step owes the
	// apply, whatever the recorded state says.
	for _, st := range []sriovNvStage{staged, load, cold, {NV: 0, Reboots: 12, State: sriovStateCold}, {}} {
		if out, next := sriovTotalvfsOutcome(st, 8, 12); out != sriovNeedsApply || next != nil {
			t.Fatalf("stage %+v with want 8: want needsApply/no-write, got %d/%v", st, out, next)
		}
	}
}

// setSriovStage merges one PF's entry over the others in the annotation and
// mirrors it into np.Annotations (the fake client's tracker serves the
// NodePrep, so the metadata patch succeeds and the mirror runs).
func TestSriovStageAnnotationMerge(t *testing.T) {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{}
	npU.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Kind: v1alpha1.NodePrepKind})
	npU.SetName("node-1")
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding the fake NodePrep: %v", err)
	}
	a := &Agent{nodeName: "node-1", dyn: dyn}

	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a.setSriovStage(np, "0000:49:00.0", sriovNvStage{NV: 4, Reboots: 7, State: sriovStateStaged})
	a.setSriovStage(np, "0000:49:00.1", sriovNvStage{NV: 4, Reboots: 8, State: sriovStateLoad})

	m := sriovStageParse(np.Annotations[sriovNvStageAnnotation])
	if len(m) != 2 {
		t.Fatalf("want both PFs merged into one annotation, got %+v", m)
	}
	if m["0000:49:00.0"].State != sriovStateStaged || m["0000:49:00.1"].State != sriovStateLoad {
		t.Fatalf("per-PF entries clobbered each other: %+v", m)
	}

	// Absent or corrupt annotation parses as untracked, never a half-stage.
	if m := sriovStageParse(""); len(m) != 0 {
		t.Fatalf("empty annotation must parse as untracked, got %+v", m)
	}
	if m := sriovStageParse("not json at all"); len(m) != 0 {
		t.Fatalf("corrupt annotation must parse as untracked, got %+v", m)
	}
}

func TestSriovChipKey(t *testing.T) {
	cases := []struct{ pci, want string }{
		{"0000:49:00.0", "0000:49:00"},
		{"0000:49:00.1", "0000:49:00"}, // same chip as .0 — one firmware
		{"0000:16:00.0", "0000:16:00"}, // the LOM pair is a different chip
		{"0000:49:00", "0000:49:00"},   // already function-less
	}
	for _, c := range cases {
		if got := sriovChipKey(c.pci); got != c.want {
			t.Errorf("sriovChipKey(%q) = %q, want %q", c.pci, got, c.want)
		}
	}
}

func TestFwResetWarmLoadOncePerChip(t *testing.T) {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{}
	npU.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Kind: v1alpha1.NodePrepKind})
	npU.SetName("node-1")
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding the fake NodePrep: %v", err)
	}
	a := &Agent{nodeName: "node-1", dyn: dyn, client: clientfake.NewSimpleClientset(), allowReboot: true}

	// A staged stage one boot old transitions to load and issues the warm
	// load: the firmware reset runs on that pass (recorded per chip even
	// though the tool is absent on the test host — the dedup is the
	// pass-scoped decision, not the exec), the request is recorded with the
	// PF's PCI, and the stage lands in the annotation.
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.0":{"nv":4,"reboots":7,"state":"staged"}}`}
	np.Status.Reboots.Total = 8
	msg, cold, _ := a.blockedSriovShort(np, pciDevice{pci: "0000:49:00.0"}, 4, 1, false)
	if cold {
		t.Fatalf("the warm load pass must not report cold, got %q", msg)
	}
	if !strings.Contains(msg, "warm load reboot is requested") {
		t.Fatalf("warm-load message must request the reboot, got %q", msg)
	}
	if !a.fwResetChips["0000:49:00"] {
		t.Fatalf("the transition pass must record the chip for the firmware reset, got %+v", a.fwResetChips)
	}
	if st := sriovStageParse(np.Annotations[sriovNvStageAnnotation])["0000:49:00.0"]; st.State != sriovStateLoad || st.Reboots != 8 {
		t.Fatalf("the transition must persist the load stage at the new boot count, got %+v", st)
	}
	if len(a.pendingReboot) != 1 || a.pendingReboot[0].pci != "0000:49:00.0" {
		t.Fatalf("exactly one warm-load request scoped to the PF expected, got %+v", a.pendingReboot)
	}

	// The steady-state pass while the reboot is pending re-records the
	// request (deduped) but must NOT re-run the reset: the map was seeded
	// by the transition pass and the message carries no reset fragment.
	msg, _, _ = a.blockedSriovShort(np, pciDevice{pci: "0000:49:00.0"}, 4, 1, false)
	if strings.Contains(msg, "firmware reset") {
		t.Fatalf("steady-state warm-load passes must not re-run the reset, got %q", msg)
	}
	if len(a.pendingReboot) != 1 {
		t.Fatalf("requestRebootBg must dedup the steady-state re-record, got %+v", a.pendingReboot)
	}

	// The sibling PF of the same chip on the same pass reuses the chip's
	// reset decision — one entry, not two.
	np2 := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np2.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.1":{"nv":4,"reboots":7,"state":"staged"}}`}
	np2.Status.Reboots.Total = 8
	if _, cold, _ := a.blockedSriovShort(np2, pciDevice{pci: "0000:49:00.1"}, 4, 1, false); cold {
		t.Fatalf("sibling warm-load pass must not report cold")
	}
	if len(a.fwResetChips) != 1 {
		t.Fatalf("both PFs of one chip must share a single reset decision, got %+v", a.fwResetChips)
	}
}

func TestVfMTUWant(t *testing.T) {
	profile := profileForTest(9000, "legacy", true)
	if got := vfMTUWant(profile); got != 9000 {
		t.Fatalf("legacy eswitch VF MTU = %d, want full 9000", got)
	}
	profile.Spec.EastWest.EswitchMode = "switchdev"
	if got := vfMTUWant(profile); got != 8950 {
		t.Fatalf("switchdev VF MTU = %d, want 8950 (bash -50 headroom)", got)
	}
	profile.Spec.EastWest.MTU = 0
	if got := vfMTUWant(profile); got != 0 {
		t.Fatalf("unset MTU = %d, want 0 (no MTU config)", got)
	}
}

// VF MTU/bring-up enumeration is east-west rail-only: DPU-side VFs and
// non-rail functions are not fn_rename_devices' concern, and a VF itself
// never has VFs.
func TestRailVFNetdevsGating(t *testing.T) {
	a := &Agent{}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.EastWest.NumVFs = 1
	profile.Spec.NorthSouth.NumVFs = 2

	if got := railVFNetdevs(a, profile, pciDevice{pci: "0000:49:00.0", rail: "dpu", ibdev: "mlx5_0"}); got != nil {
		t.Fatalf("dpu rail must be excluded: %v", got)
	}
	if got := railVFNetdevs(a, profile, pciDevice{pci: "0000:49:00.0", rail: "", ibdev: "mlx5_0"}); got != nil {
		t.Fatalf("non-rail function must be excluded: %v", got)
	}
	if got := railVFNetdevs(a, profile, pciDevice{pci: "0000:49:00.2", rail: "r0_p0", ibdev: "mlx5_2", isVF: true}); got != nil {
		t.Fatalf("a VF must never have VFs: %v", got)
	}
	// A rail PF whose VFs do not exist yet (no virtfn in sysfs) lists nothing
	// rather than failing.
	if got := railVFNetdevs(a, profile, pciDevice{pci: "0000:49:00.0", rail: "r0", ibdev: "mlx5_bogus"}); got != nil {
		t.Fatalf("absent VFs must list empty, got %v", got)
	}
}

func TestAcsSummary(t *testing.T) {
	got := acsSummary([]string{"ff:0f.0", "ff:1d.0"}, []string{"ff:10.0", "ff:11.0", "ff:1e.0"}, nil, nil)
	want := "disabled ACS on: ff:0f.0, ff:1d.0 (3 already clear, 0 without ACS capability)"
	if got != want {
		t.Fatalf("acsSummary:\n%s\nwant\n%s", got, want)
	}
	if got := acsSummary(nil, []string{"a", "b"}, []string{"c", "d", "e"}, nil); got != "no ACS changes: 2 already clear, 3 without ACS capability" {
		t.Fatalf("steady-state summary = %q", got)
	}
	// The storage exclusion is a safety property: name the bridges, never
	// bury them in a count.
	if got := acsSummary(nil, nil, nil, []string{"0000:3d:06.0", "0001:89:04.0"}); got !=
		"no ACS changes: 0 already clear, 0 without ACS capability; left ACS enabled on storage-facing bridges: 0000:3d:06.0, 0001:89:04.0" {
		t.Fatalf("storage exclusion summary = %q", got)
	}
}

// The rename step is a no-op on InfiniBand rails (bash LINKTYPE_EW gate).
func TestStepUdevRulesNonEthernetSkip(t *testing.T) {
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:49:00.0", rail: "r0"}}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.EastWest.LinkType = "InfiniBand"

	state, msg := stepUdevRules(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "not Ethernet") {
		t.Fatalf("InfiniBand rename must skip: %s %s", state, msg)
	}
}

// udevCurrent requires both rule files to render identically and the runtime
// names/MTU/up-state to match — a stale file or a missing rename forces the
// apply path.
func TestUdevCurrent(t *testing.T) {
	udev := t.TempDir()
	a := &Agent{hostEtcUdev: udev, hostMutations: true}
	rails := []pciDevice{{pci: "0000:49:00.0", rail: "r0"}}
	profile := profileForTest(9000, "legacy", true)

	if udevCurrent(a, profile, rails) {
		t.Fatalf("nothing written yet, must not be current")
	}
	if err := os.WriteFile(filepath.Join(udev, "70-persistent-net.rules"), []byte(renderNetRules(rails)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(udev, "60-persistent-rdma.rules"), []byte(renderRDMARules(rails)), 0o644); err != nil {
		t.Fatal(err)
	}
	// rule files match, but /sys has no eth_r0 here — still not current
	if udevCurrent(a, profile, rails) {
		t.Fatalf("without the renamed runtime interface it must not be current")
	}
}

// mlxconfigErr must carry the tool's -E- diagnosis into the step message:
// the raw exec error is just "exit status 3", and the rejection detail is
// in the combined output — live from the 65535 VF ceiling probe on the
// CX-4 Lx mezz (FW 14.32.1010), where mlxconfig reports the firmware's
// maximum in the error and rejects before any NV write.
func TestMlxconfigErr(t *testing.T) {
	out := "Device #1:\n----------\n" +
		"Configurations:                                         Next Boot                         New\n" +
		"        NUM_OF_VFS                                      4                                 65535\n" +
		" Apply new Configuration? (y/n) [n] : y\n" +
		"Applying... Failed!\n" +
		"-E- Parameter NUM_OF_VFS' value is larger than maximum allowed 127\n"
	err := mlxconfigErr(out, errors.New("exit status 3"))
	if !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("exit status dropped: %v", err)
	}
	if !strings.Contains(err.Error(), "maximum allowed 127") {
		t.Fatalf("rejection detail lost: %v", err)
	}

	// No -E- lines (e.g. a timeout or a killed exec): the error passes
	// through untouched rather than growing an empty annotation.
	if got := mlxconfigErr("some unrelated output", errors.New("exit status 1")); got.Error() != "exit status 1" {
		t.Fatalf("without -E- lines the error must pass through, got %q", got.Error())
	}
}

// blockedSriovShort's cold states must never leave a pending reboot
// request behind: the halt IS the fix for 0.1.51's reboot cycle. The
// cold-hold path exercised here runs with an empty pendingReboot and
// returns Blocked with the power-cycle instruction.
func TestBlockedSriovShortColdHaltRecordsNoReboot(t *testing.T) {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{}
	npU.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Kind: v1alpha1.NodePrepKind})
	npU.SetName("node-1")
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding the fake NodePrep: %v", err)
	}
	a := &Agent{nodeName: "node-1", dyn: dyn, client: clientfake.NewSimpleClientset(), allowReboot: true}

	// A cold-halted PF, one boot after the halt: Blocked with the
	// cold-cycle instruction, ColdRebootRequired=True, and — the point —
	// no reboot request recorded, so checkpointReboot has nothing to fire.
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.0":{"nv":4,"reboots":9,"state":"cold"}}`}
	np.Status.Reboots.Total = 9
	msg, cold, _ := a.blockedSriovShort(np, pciDevice{pci: "0000:49:00.0"}, 4, 1, false)
	if !cold {
		t.Fatalf("cold hold must report cold, got cold=%v", cold)
	}
	if !strings.Contains(msg, "cold power cycle") || !strings.Contains(msg, "no further reboots") {
		t.Fatalf("cold-hold message must instruct the power cycle and promise the halt: %q", msg)
	}
	if len(a.pendingReboot) != 0 {
		t.Fatalf("the cold halt must not record a reboot request, got %+v", a.pendingReboot)
	}

	// The warm-attempt-spent transition (load@9 on boot 10) moves to cold
	// and likewise records nothing.
	np2 := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np2.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.0":{"nv":4,"reboots":9,"state":"load"}}`}
	np2.Status.Reboots.Total = 10
	msg, cold, _ = a.blockedSriovShort(np2, pciDevice{pci: "0000:49:00.0"}, 4, 1, false)
	if !cold || !strings.Contains(msg, "power the node down and back up") {
		t.Fatalf("warm spent must halt with the power-cycle instruction, got cold=%v/%q", cold, msg)
	}
	if len(a.pendingReboot) != 0 {
		t.Fatalf("warmSpent must not record a reboot request, got %+v", a.pendingReboot)
	}
	if st := sriovStageParse(np2.Annotations[sriovNvStageAnnotation])["0000:49:00.0"]; st.State != sriovStateCold || st.Reboots != 10 {
		t.Fatalf("warmSpent must persist the cold stage at the new boot count, got %+v", st)
	}

	// A stale warm-load request recorded before the halt (0.1.51 re-derived
	// it from a stale reboot count on the first post-boot pass) must be
	// dropped by the cold halt; unrelated reasons and other functions'
	// requests ride along.
	np3 := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np3.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.0":{"nv":4,"reboots":10,"state":"load"}}`}
	np3.Status.Reboots.Total = 11
	a.pendingReboot = []rebootRequest{
		{reason: v1alpha1.RebootMlxConfigApplied, message: "stale warm load", pci: "0000:49:00.0"},
		{reason: v1alpha1.RebootMlxConfigApplied, message: "sibling's fresh warm load", pci: "0000:49:00.1"},
		{reason: v1alpha1.RebootGrubChanged, message: "unrelated"},
	}
	_, _, _ = a.blockedSriovShort(np3, pciDevice{pci: "0000:49:00.0"}, 4, 1, false)
	for _, r := range a.pendingReboot {
		if r.reason == v1alpha1.RebootMlxConfigApplied && r.pci == "0000:49:00.0" {
			t.Fatalf("the cold halt must drop the stale MlxConfigApplied request of the cold PF itself, got %+v", a.pendingReboot)
		}
	}
	if len(a.pendingReboot) != 2 {
		t.Fatalf("sibling and unrelated pending requests must survive the drop, got %+v", a.pendingReboot)
	}
	for _, r := range a.pendingReboot {
		if r.reason == v1alpha1.RebootMlxConfigApplied && r.pci == "0000:49:00.1" {
			return
		}
	}
	t.Fatalf("the sibling PF's warm-load request must survive .0's cold halt regardless of loop order, got %+v", a.pendingReboot)
}

// TestClearSriovStage pins the demand-satisfied stage cleanup (0.1.58):
// one PF's entry goes, its sibling's survives, the annotation disappears
// entirely with the last entry, and an absent entry is a no-op.
func TestClearSriovStage(t *testing.T) {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{}
	npU.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Kind: v1alpha1.NodePrepKind})
	npU.SetName("node-1")
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding the fake NodePrep: %v", err)
	}
	a := &Agent{nodeName: "node-1", dyn: dyn, client: clientfake.NewSimpleClientset()}
	np := &v1alpha1.NodePrep{}
	np.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.0":{"nv":4,"reboots":1,"state":"cold"},"0000:49:00.1":{"nv":4,"reboots":2,"state":"load"}}`}

	readAnn := func() string {
		u, err := dyn.Resource(nodePrepsGVR).Get(context.Background(), "node-1", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading back: %v", err)
		}
		ann, _, _ := unstructured.NestedString(u.Object, "metadata", "annotations", sriovNvStageAnnotation)
		return ann
	}

	// Absent entry: no-op, nothing patched.
	before := readAnn()
	a.clearSriovStage(np, "0000:16:00.0")
	if readAnn() != before || len(sriovStageParse(np.Annotations[sriovNvStageAnnotation])) != 2 {
		t.Fatalf("clearing an absent entry must not touch anything, ann=%q np=%q", readAnn(), np.Annotations[sriovNvStageAnnotation])
	}

	// Clear one PF: its sibling survives, in-memory and on the API.
	a.clearSriovStage(np, "0000:49:00.0")
	m := sriovStageParse(np.Annotations[sriovNvStageAnnotation])
	if len(m) != 1 || m["0000:49:00.1"].State != sriovStateLoad {
		t.Fatalf("sibling stage must survive, got %v", m)
	}
	if got := readAnn(); got != np.Annotations[sriovNvStageAnnotation] {
		t.Fatalf("API annotation %q must mirror the in-memory %q", got, np.Annotations[sriovNvStageAnnotation])
	}

	// Clear the last PF: the annotation is removed entirely.
	a.clearSriovStage(np, "0000:49:00.1")
	if _, ok := np.Annotations[sriovNvStageAnnotation]; ok {
		t.Fatalf("empty stage map must drop the annotation, got %q", np.Annotations[sriovNvStageAnnotation])
	}
	if got := readAnn(); got != "" {
		t.Fatalf("API annotation must be gone, got %q", got)
	}

	// Idempotent: clearing again is a no-op.
	a.clearSriovStage(np, "0000:49:00.1")
	if got := readAnn(); got != "" {
		t.Fatalf("repeat clear must stay gone, got %q", got)
	}
}

// TestSyncColdPhase pins the phase overlay (0.1.54): the cold halt reads in
// .status.phase mid-walk, lifts when the condition clears, and never moves
// a Ready or Failed node.
func TestSyncColdPhase(t *testing.T) {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": v1alpha1.GroupName + "/" + v1alpha1.Version,
		"kind":       v1alpha1.NodePrepKind,
		"metadata":   map[string]interface{}{"name": "node-1"},
	}}
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding the fake NodePrep: %v", err)
	}
	setAPIPhase := func(phase string) {
		patch, _ := json.Marshal(map[string]interface{}{"status": map[string]interface{}{"phase": phase}})
		if _, err := dyn.Resource(nodePrepsGVR).Patch(context.Background(), "node-1", types.MergePatchType, patch, metav1.PatchOptions{}, "status"); err != nil {
			t.Fatalf("setting API phase to %s: %v", phase, err)
		}
	}
	readPhase := func() string {
		u, err := dyn.Resource(nodePrepsGVR).Get(context.Background(), "node-1", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading back: %v", err)
		}
		ph, _, _ := unstructured.NestedString(u.Object, "status", "phase")
		return ph
	}
	coldTrue := []metav1.Condition{{Type: v1alpha1.ConditionColdRebootRequired, Status: "True"}}

	// Finalizing + cold -> the phase names the manual action.
	setAPIPhase("Finalizing")
	a := &Agent{nodeName: "node-1", dyn: dyn, client: clientfake.NewSimpleClientset(), allowReboot: true}
	np := &v1alpha1.NodePrep{}
	np.Status.Phase = v1alpha1.PhaseFinalizing
	np.Status.Conditions = coldTrue
	a.syncColdPhase(context.Background(), np)
	if np.Status.Phase != v1alpha1.PhaseColdRebootRequired {
		t.Fatalf("cold halt mid-walk must set the phase, got %s", np.Status.Phase)
	}
	if got := readPhase(); got != string(v1alpha1.PhaseColdRebootRequired) {
		t.Fatalf("API phase = %q, want ColdRebootRequired", got)
	}

	// Halted + still cold: no churn on repeated passes.
	a.syncColdPhase(context.Background(), np)
	if got := readPhase(); got != string(v1alpha1.PhaseColdRebootRequired) {
		t.Fatalf("repeated passes must not churn the phase, got %q", got)
	}

	// Condition cleared -> resume the parked Finalizing walk.
	np.Status.Conditions = nil
	a.syncColdPhase(context.Background(), np)
	if np.Status.Phase != v1alpha1.PhaseFinalizing {
		t.Fatalf("cleared condition must resume Finalizing, got %s", np.Status.Phase)
	}
	if got := readPhase(); got != string(v1alpha1.PhaseFinalizing) {
		t.Fatalf("API phase after resume = %q, want Finalizing", got)
	}

	// Ready keeps its phase even with the condition set (boot-verify
	// re-runs the sriov body; the condition alone names the regression).
	setAPIPhase("Ready")
	np2 := &v1alpha1.NodePrep{}
	np2.Status.Phase = v1alpha1.PhaseReady
	np2.Status.Conditions = coldTrue
	a.syncColdPhase(context.Background(), np2)
	if np2.Status.Phase != v1alpha1.PhaseReady || readPhase() != "Ready" {
		t.Fatalf("Ready must keep its phase under the cold condition (got in-memory %s, api %q)", np2.Status.Phase, readPhase())
	}

	// Failed likewise — recovery is the resume annotation, not the overlay.
	setAPIPhase("Failed")
	np3 := &v1alpha1.NodePrep{}
	np3.Status.Phase = v1alpha1.PhaseFailed
	np3.Status.Conditions = coldTrue
	a.syncColdPhase(context.Background(), np3)
	if np3.Status.Phase != v1alpha1.PhaseFailed || readPhase() != "Failed" {
		t.Fatalf("Failed must keep its phase under the cold condition (got in-memory %s, api %q)", np3.Status.Phase, readPhase())
	}
}

// The imported-walk rewind (0.1.60): an imported Finalizing ledger — only
// Finalizing entries, the shape verified live on re-adopted bl-r1-c2-06 —
// whose VF demand exceeds the committed NV must gain its Configuring stage
// as Pending (the mlxconfig step that raises NUM_OF_VFS lives there), and
// pending reboot requests must drop so the re-walk raises fresh ones.
func TestMaybeRewindImportedWalk(t *testing.T) {
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	ledger := []v1alpha1.StepStatus{
		{Name: "sriovNumVFs", Stage: v1alpha1.PhaseFinalizing, State: v1alpha1.StepBlocked, Message: "profile wants 8 VFs"},
		{Name: "vfGuids", Stage: v1alpha1.PhaseFinalizing, State: v1alpha1.StepBlocked},
		{Name: "udevRules", Stage: v1alpha1.PhaseFinalizing, State: v1alpha1.StepDone},
	}

	a := &Agent{}
	a.sriovRewindRequested = true
	a.pendingReboot = []rebootRequest{{reason: v1alpha1.RebootGrubChanged, message: "stale"}}
	out, fired := a.maybeRewindImportedWalk(np, ledger)
	if !fired {
		t.Fatalf("the rewind must fire when requested")
	}
	if len(a.pendingReboot) != 0 {
		t.Fatalf("the rewind must drop pending reboot requests, got %+v", a.pendingReboot)
	}
	var mlx *v1alpha1.StepStatus
	for i := range out {
		if out[i].Name == "mlxconfig" && out[i].Stage == v1alpha1.PhaseConfiguring {
			mlx = &out[i]
		}
	}
	if mlx == nil || mlx.State != v1alpha1.StepPending {
		t.Fatalf("the rewind must add the Configuring mlxconfig step as Pending, got %+v", out)
	}
	// Finalizing states ride along untouched — the blocked sriovNumVFs
	// keeps reporting until the raise lands.
	for _, s := range out {
		if s.Stage == v1alpha1.PhaseFinalizing && s.Name == "sriovNumVFs" && s.State != v1alpha1.StepBlocked {
			t.Fatalf("the rewind must not touch Finalizing states, got %+v", s)
		}
	}

	// Not requested: the ledger passes through untouched.
	a2 := &Agent{}
	out2, fired2 := a2.maybeRewindImportedWalk(np, ledger)
	if fired2 || len(out2) != len(ledger) {
		t.Fatalf("an unrequested rewind must be a no-op, got fired=%v len=%d", fired2, len(out2))
	}

	// Idempotent: a re-fire on the already-rewound ledger keeps every
	// Configuring entry Pending.
	a3 := &Agent{}
	a3.sriovRewindRequested = true
	out3, fired3 := a3.maybeRewindImportedWalk(np, out)
	if !fired3 {
		t.Fatalf("a re-fire must still report the rewind")
	}
	for _, s := range out3 {
		if s.Stage == v1alpha1.PhaseConfiguring && s.State != v1alpha1.StepPending {
			t.Fatalf("a re-fire must keep Configuring steps Pending, got %+v", s)
		}
	}
}

// A PF whose firmware NV is below the demand with no stage armed reports
// the sriovNeedsApply outcome — the signal the imported-walk rewind keys
// on. This is exactly the shape of a walk imported at Finalizing: no
// Configuring pass ever armed a stage, and the committed NV is the old,
// lower count.
func TestBlockedSriovShortNeedsApply(t *testing.T) {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{}
	npU.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha1.GroupName, Version: v1alpha1.Version, Kind: v1alpha1.NodePrepKind})
	npU.SetName("node-1")
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seeding the fake NodePrep: %v", err)
	}
	a := &Agent{nodeName: "node-1", dyn: dyn, client: clientfake.NewSimpleClientset()}

	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	msg, cold, needsApply := a.blockedSriovShort(np, pciDevice{pci: "0000:49:00.0"}, 8, 4, false)
	if cold || !needsApply {
		t.Fatalf("no stage + short NV must report needsApply and not cold, got cold=%v needsApply=%v", cold, needsApply)
	}
	if !strings.Contains(msg, "mlxconfig step raises") {
		t.Fatalf("the needsApply message must name the mlxconfig step, got %q", msg)
	}
	// An armed stage at or above the demand with the load reboot still
	// pending is a warm-load outcome, never needsApply — the rewind must
	// not re-run Configuring for a demand the NV already carries. (The
	// boot count here matches the recorded one, so no stage advance
	// fires.)
	np2 := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	np2.Annotations = map[string]string{sriovNvStageAnnotation: `{"0000:49:00.0":{"nv":8,"reboots":4,"state":"load"}}`}
	np2.Status.Reboots.Total = 4
	_, cold2, needsApply2 := a.blockedSriovShort(np2, pciDevice{pci: "0000:49:00.0"}, 8, 4, false)
	if needsApply2 || cold2 {
		t.Fatalf("an armed stage above the demand must be a warm-load outcome, got cold=%v needsApply=%v", cold2, needsApply2)
	}
}

// The ECN tree hangs off the RDMA/CC stack openibd brings up; when
// openibd fails at boot (found live on DSX Air) it never appears. 0.1.65:
// the step restarts a failed openibd (bash fn_inventory_hw) and treats a
// still-absent tree as log-and-continue (bash's non-fatal ECN writes) —
// a missing tree must not fail the step, while a present-but-wrong tree
// still must.

func TestOpenibdRestartDecision(t *testing.T) {
	failed := "\u00d7 openibd.service - openibd - configure Mellanox devices\n" +
		"     Loaded: loaded (/usr/lib/systemd/system/openibd.service; enabled; preset: enabled)\n" +
		"     Active: failed (Result: exit-code) since Mon 2026-09-07 11:56:24 UTC; 11min ago\n" +
		"    Main PID: 2140 (code=exited, status=1/FAILURE)"
	if got := openibdRestartDecision(failed); got != "restart" {
		t.Fatalf("real failed status must restart, got %q", got)
	}
	if got := openibdRestartDecision("\u25cf openibd.service - openibd\n     Active: active (running) since Mon 2026-09-07; 3s ago"); got != "healthy" {
		t.Fatalf("running service must be left alone, got %q", got)
	}
	if got := openibdRestartDecision("Unit openibd.service could not be found."); got != "absent" {
		t.Fatalf("missing unit must be reported absent, got %q", got)
	}
	if got := openibdRestartDecision("\u25cf openibd.service\n     Active: inactive (dead)"); got != "other" {
		t.Fatalf("inactive must be left alone like the bash, got %q", got)
	}
}

func TestLosslessEcnTreeGate(t *testing.T) {
	root := t.TempDir()
	old := sysClassNetRoot
	sysClassNetRoot = root
	t.Cleanup(func() { sysClassNetRoot = old })

	// renamedTo reads the real sysfs for the PCI function's netdev; keep
	// the query failing so the device falls back to d.netdev (this host
	// has no /sys/bus/pci either).
	a := &Agent{}

	// Absent tree: no ecn readback errors may appear (the mlnx_qos exec
	// still fails in the unit environment — that error is expected).
	if err := os.MkdirAll(filepath.Join(root, "eth_r0"), 0o755); err != nil {
		t.Fatal(err)
	}
	errsStr := a.verifyLossless([]pciDevice{{pci: "0000:05:00.0", netdev: "eth_r0", devType: "ConnectX7", rail: "r0"}})
	joined := errsStr
	if strings.Contains(joined, "ecn") {
		t.Fatalf("absent ecn tree must not produce readback errors: %s", joined)
	}
	if !strings.Contains(joined, "mlnx_qos query") {
		t.Fatalf("expected the mlnx_qos query error, got: %s", joined)
	}

	// Present tree with wrong values: readback failures must still fire.
	for _, p := range [][]string{
		{"eth_r1", "ecn", "roce_rp", "enable"},
		{"eth_r1", "ecn", "roce_np", "enable"},
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Join(p...)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(root, "eth_r1", "ecn", "roce_rp", "enable", "3"),
		filepath.Join(root, "eth_r1", "ecn", "roce_np", "enable", "3"),
	} {
		if err := os.WriteFile(f, []byte("0"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Present tree with wrong values: readback failures must still fire.
	// ecnReadbackErrs directly — verifyLossless's mlnx_qos query fails in
	// the unit environment and continues past the probes.
	errsStr = strings.Join(ecnReadbackErrs("eth_r1"), "; ")
	if !strings.Contains(errsStr, "ecn/roce_rp/enable/3 readback failed") || !strings.Contains(errsStr, "ecn/roce_np/enable/3 readback failed") || !strings.Contains(errsStr, "cnp_dscp readback failed") {
		t.Fatalf("present-but-wrong ecn tree must fail readback: %s", errsStr)
	}
}

// 0.1.66 live finding: the ECN writes used os.WriteFile on the pod's
// read-only /sys mount, failed EROFS into notes, and the notes were dropped
// on the Failed return — the step then read back the untouched defaults and
// failed 5/5 on all eight rails the moment DOCA 3.5.0 created the tree.
// writeEcnAttr routes production writes through writeSysfs (the nsenter tee
// channel sriov_numvfs and the VF GUIDs already use); over the test seam
// (sysClassNetRoot at a temp dir) it stays a plain write, and what it
// writes must be exactly what ecnReadbackErrs looks for.
func TestWriteEcnAttrLandsWhereReadbackLooks(t *testing.T) {
	root := t.TempDir()
	old := sysClassNetRoot
	sysClassNetRoot = root
	t.Cleanup(func() { sysClassNetRoot = old })

	a := &Agent{}
	for _, attr := range []struct{ path, val string }{
		{filepath.Join(root, "eth_r0", "ecn", "roce_rp", "enable", "3"), "1"},
		{filepath.Join(root, "eth_r0", "ecn", "roce_np", "enable", "3"), "1"},
		{filepath.Join(root, "eth_r0", "ecn", "roce_np", "cnp_dscp"), "48"},
	} {
		if err := os.MkdirAll(filepath.Dir(attr.path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := a.writeEcnAttr(attr.path, attr.val); err != nil {
			t.Fatalf("writeEcnAttr(%s): %v", attr.path, err)
		}
		if got, err := os.ReadFile(attr.path); err != nil || string(got) != attr.val {
			t.Fatalf("written value must stick at %s, got %q err %v", attr.path, got, err)
		}
	}
	if errs := ecnReadbackErrs("eth_r0"); len(errs) != 0 {
		t.Fatalf("a fully-written tree must pass readback, got %v", errs)
	}
}

// The flash set the DSX Air ConnectX-7 build actually applies (isCx79 CC
// keys + Air ConnectX branch), in the steady-state full-query shape. Keys
// (0.1.96 selective form) filters the output to the requested parameters —
// the way a real `mlxconfig q KEY...` answers only what was asked.
func mlxconfigAirQuery(out map[string]string, keys ...string) string {
	order := []string{"NUM_OF_VFS", "SRIOV_EN", "ROCE_CC_RTT_TIMESTAMP_FORMAT", "ROCE_RTT_RESP_DSCP_P1",
		"ROCE_RTT_RESP_DSCP_MODE_P1", "ROCE_ADAPTIVE_ROUTING_EN", "USER_PROGRAMMABLE_CC",
		"TX_SCHEDULER_LOCALITY_MODE", "ROCE_CC_STEERING_EXT", "LINK_TYPE_P1"}
	var want map[string]bool
	if len(keys) > 0 {
		want = map[string]bool{}
		for _, k := range keys {
			want[k] = true
		}
	}
	form := map[string]string{
		"SRIOV_EN":                     "True(%s)",
		"ROCE_ADAPTIVE_ROUTING_EN":     "True(%s)",
		"USER_PROGRAMMABLE_CC":         "True(%s)",
		"ROCE_RTT_RESP_DSCP_MODE_P1":   "FIXED_VALUE(%s)",
		"LINK_TYPE_P1":                 "ETH(%s)",
		"ROCE_CC_RTT_TIMESTAMP_FORMAT": "DEVICE_DEFAULT(%s)",
	}
	b := &strings.Builder{}
	b.WriteString("Device #0:\n----------\nDevice type: ConnectX7\n\n")
	b.WriteString("Configurations:                                         Next Boot\n")
	for _, k := range order {
		if want != nil && !want[k] {
			continue
		}
		v, ok := out[k]
		if !ok {
			continue
		}
		if f, ok := form[k]; ok {
			v = fmt.Sprintf(f, v)
		}
		b.WriteString("        " + k + "  " + v + "\n")
	}
	return b.String()
}

// A boot-verify pass on a Ready node must detect-and-report only: no
// mlxconfig reset, no set, no reboot request — even when the device reads
// drifted. Found live on DSX Air (0.1.71): the emulated NV table reads
// pre-init DEVICE_DEFAULT values in the first minute after boot, the
// boot-verify apply on that read reset the NV, re-wrote identical values
// and armed a warm reboot, and the paced re-verify six minutes later
// matched the untouched NV — a reboot loop fed entirely by a transient
// read, each cycle's reset wiping non-profile NV config.
func TestMlxconfigBootVerifyDetectOnly(t *testing.T) {
	profile := &v1alpha1.NodePrepProfile{}
	profile.Spec.EastWest.LinkType = "Ethernet"
	profile.Spec.EastWest.NumVFs = 1
	profile.Spec.EastWest.RoceCC = true
	yes := true
	profile.Spec.Policy.HostMutations = &yes

	// The findHostTool gate needs a fake host tool (same seam as the OVS
	// tests); the exec itself goes through the execFn stub.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usr", "bin", "mlxconfig"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRoot := hostToolRoot
	hostToolRoot = dir
	defer func() { hostToolRoot = oldRoot }()

	full := map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1", "ROCE_CC_RTT_TIMESTAMP_FORMAT": "0",
		"ROCE_RTT_RESP_DSCP_P1": "48", "ROCE_RTT_RESP_DSCP_MODE_P1": "1",
		"ROCE_ADAPTIVE_ROUTING_EN": "1", "USER_PROGRAMMABLE_CC": "1",
		"TX_SCHEDULER_LOCALITY_MODE": "2", "ROCE_CC_STEERING_EXT": "2", "LINK_TYPE_P1": "2",
	}
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:05:00.0", devType: "ConnectX7", variant: "Air", rail: "r0"}}}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	// Matched NV: detect-only reports Done from the query alone.
	var cmds []string
	a.execFn = func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "mlxconfig" && len(args) >= 3 && args[2] == "q" {
			return mlxconfigAirQuery(full, args[3:]...), nil
		}
		return "", fmt.Errorf("unexpected exec: %s %v", name, args)
	}
	a.verifyOnly = true
	st, msg := stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("matched NV must verify Done, got %s %q", st, msg)
	}
	if len(cmds) != 1 {
		t.Fatalf("detect-only must exec only the query, got %v", cmds)
	}
	// 0.1.96 (Kevin/DSX Air): the Ready-phase read is selective — exactly the
	// candidate keys this device's class could manage, never the bare `q`
	// full-table dump (the emulated NV strains under it).
	if got, want := queryKeys(cmds[0], t), mlxconfigCandidateKeys(); !equalSets(got, want) {
		t.Fatalf("the verify query must request exactly the class's candidate keys, got %v\nwant %v\ncmd: %s", got, want, cmds[0])
	}

	// Drifted NV: Blocked with the per-key detail — and still only queries.
	full["LINK_TYPE_P1"] = "4"
	cmds = nil
	st, msg = stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepBlocked {
		t.Fatalf("drifted NV must Block, got %s %q", st, msg)
	}
	if !strings.Contains(msg, "LINK_TYPE_P1=4 want 2") {
		t.Fatalf("drift message must name the key, got %q", msg)
	}
	if strings.Contains(strings.ToLower(msg), "reboot") {
		t.Fatalf("detect-only must never request a reboot, got %q", msg)
	}
	if len(cmds) != 1 {
		t.Fatalf("drifted detect-only must exec only the query, got %v", cmds)
	}
	if len(a.pendingReboot) != 0 {
		t.Fatalf("detect-only must not arm a reboot, got %v", a.pendingReboot)
	}

	// The walk path is untouched: with verifyOnly off and mutations on, the
	// step reaches the apply (here: the stub rejects the reset — Failed, but
	// proving the gate let it through).
	a.verifyOnly = false
	a.hostMutations = true
	st, msg = stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepFailed || !strings.Contains(msg, "reset") {
		t.Fatalf("walk path must attempt the apply (Failed on the stub's reset refusal), got %s %q", st, msg)
	}
	if !strings.Contains(strings.Join(cmds, "\n"), "-y reset") {
		t.Fatalf("walk path must run the reset, got %v", cmds)
	}
}

// The DSX Air exception (0.1.73, Kevin's direction): the emulated adapter
// reverts ROCE_ADAPTIVE_ROUTING_EN to 0 at every boot no matter what the
// walk staged (0.1.72 live: the 16:26 apply set 1 and its post-set verify
// read 1; the next boot read 0 on all 8 devices). The revert must not read
// as drift on an emulated device — boot-verify reports Done with the
// revert noted, and the walk-time detect must not reset+set (that was the
// reboot loop) — while the same read on Physical hardware is still drift.
func TestMlxconfigAirAdaptiveRevertNotDrift(t *testing.T) {
	profile := &v1alpha1.NodePrepProfile{}
	profile.Spec.EastWest.LinkType = "Ethernet"
	profile.Spec.EastWest.NumVFs = 1
	profile.Spec.EastWest.RoceCC = true
	yes := true
	profile.Spec.Policy.HostMutations = &yes

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usr", "bin", "mlxconfig"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRoot := hostToolRoot
	hostToolRoot = dir
	defer func() { hostToolRoot = oldRoot }()

	// Every flash key matches the profile except ROCE_ADAPTIVE_ROUTING_EN,
	// which the emulator dropped back to 0 at boot.
	full := map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1", "ROCE_CC_RTT_TIMESTAMP_FORMAT": "0",
		"ROCE_RTT_RESP_DSCP_P1": "48", "ROCE_RTT_RESP_DSCP_MODE_P1": "1",
		"ROCE_ADAPTIVE_ROUTING_EN": "0", "USER_PROGRAMMABLE_CC": "1",
		"TX_SCHEDULER_LOCALITY_MODE": "2", "ROCE_CC_STEERING_EXT": "2", "LINK_TYPE_P1": "2",
	}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	var cmds []string
	newAgent := func(variant string) *Agent {
		cmds = nil
		return &Agent{
			mellanoxFns: []pciDevice{{pci: "0000:05:00.0", devType: "ConnectX7", variant: variant, rail: "r0"}},
			execFn: func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error) {
				cmds = append(cmds, name+" "+strings.Join(args, " "))
				if name == "mlxconfig" && len(args) >= 3 && args[2] == "q" {
					return mlxconfigAirQuery(full, args[3:]...), nil
				}
				return "", fmt.Errorf("unexpected exec: %s %v", name, args)
			},
		}
	}

	// Air, boot-verify: Done from the query alone, the revert noted.
	a := newAgent("Air")
	a.verifyOnly = true
	st, msg := stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("the Air revert must not Block boot-verify, got %s %q", st, msg)
	}
	if !strings.Contains(msg, "ROCE_ADAPTIVE_ROUTING_EN reads 0") {
		t.Fatalf("the Done message must note the ignored revert, got %q", msg)
	}
	if len(cmds) != 1 {
		t.Fatalf("detect-only must exec only the query, got %v", cmds)
	}

	// Air, walk path: matched without a write — no reset, no set, no
	// reboot request (the reboot-loop killer).
	a = newAgent("Air")
	a.hostMutations = true
	st, msg = stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("the walk path must treat the Air revert as matched, got %s %q", st, msg)
	}
	if len(cmds) != 1 || strings.Contains(strings.Join(cmds, "\n"), "reset") {
		t.Fatalf("the Air revert must not trigger a reset+set, got %v", cmds)
	}
	if len(a.pendingReboot) != 0 {
		t.Fatalf("no write means no reboot request, got %v", a.pendingReboot)
	}

	// Physical hardware: the same read is real drift — boot-verify Blocks
	// naming the key, and the note must not leak into the message.
	a = newAgent("Physical")
	a.verifyOnly = true
	st, msg = stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepBlocked || !strings.Contains(msg, "ROCE_ADAPTIVE_ROUTING_EN=0 want 1") {
		t.Fatalf("on Physical hardware the same read must stay drift, got %s %q", st, msg)
	}
	if strings.Contains(msg, "ignored") {
		t.Fatalf("the Air note must not appear for Physical hardware, got %q", msg)
	}
}

// queryKeys extracts the requested parameter names from a recorded
// "mlxconfig -d <pci> q K..." command line.
func queryKeys(cmd string, t *testing.T) []string {
	t.Helper()
	f := strings.Fields(cmd)
	for i := range f {
		if f[i] == "q" {
			return f[i+1:]
		}
	}
	t.Fatalf("command is not a query: %s", cmd)
	return nil
}

func equalSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ma := map[string]bool{}
	for _, k := range a {
		ma[k] = true
	}
	for _, k := range b {
		if !ma[k] {
			return false
		}
	}
	return true
}

// mlxconfigCandidateKeys computes the verify-pass query keys for the test's
// Air ConnectX-7 shape (Ethernet, RoceCC, 1 VF) through the production
// derivation (flashQueryKeys over the probe map).
func mlxconfigCandidateKeys() []string {
	a := &Agent{}
	d := pciDevice{pci: "0000:05:00.0", devType: "ConnectX7", variant: "Air", rail: "r0"}
	probe := make(map[string]string, len(mlxconfigManagedKeys))
	for _, k := range mlxconfigManagedKeys {
		probe[k] = ""
	}
	p := mlxconfigParams{lt: 2, ltNS: 2, roceCC: "1", dpuOffload: "0",
		cnxVFs: fwVFCount(1), dpuVFs: fwVFCount(0)}
	return flashQueryKeys(a, d, p, probe)
}

// The 0.1.96 selective read (Kevin/DSX Air: the emulated NIC strains under
// the full NV dump): the Ready-phase verify asks for exactly the candidate
// keys its class could manage — never the bare `q` full-table dump — and
// the selective result drift-checks identically.
func TestMlxconfigVerifyQueriesSelectiveKeys(t *testing.T) {
	profile := &v1alpha1.NodePrepProfile{}
	profile.Spec.EastWest.LinkType = "Ethernet"
	profile.Spec.EastWest.NumVFs = 1
	profile.Spec.EastWest.RoceCC = true
	yes := true
	profile.Spec.Policy.HostMutations = &yes

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usr", "bin", "mlxconfig"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRoot := hostToolRoot
	hostToolRoot = dir
	defer func() { hostToolRoot = oldRoot }()

	full := map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1", "LINK_TYPE_P1": "2",
		"ROCE_RTT_RESP_DSCP_P1": "48", "ROCE_RTT_RESP_DSCP_MODE_P1": "1",
		"ROCE_ADAPTIVE_ROUTING_EN": "1", "USER_PROGRAMMABLE_CC": "1",
		"TX_SCHEDULER_LOCALITY_MODE": "2", "ROCE_CC_STEERING_EXT": "2",
		"ROCE_CC_RTT_TIMESTAMP_FORMAT": "0",
	}
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:05:00.0", devType: "ConnectX7", variant: "Air", rail: "r0"}}}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	var cmds []string
	a.execFn = func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "mlxconfig" && len(args) >= 3 && args[2] == "q" {
			return mlxconfigAirQuery(full, args[3:]...), nil
		}
		return "", fmt.Errorf("unexpected exec: %s %v", name, args)
	}
	a.verifyOnly = true
	st, msg := stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("matched NV must verify Done from the selective read, got %s %q", st, msg)
	}
	keys := queryKeys(cmds[0], t)
	got := map[string]bool{}
	for _, k := range keys {
		got[k] = true
	}
	// The managed core must be present…
	for _, k := range []string{"LINK_TYPE_P1", "NUM_OF_VFS", "SRIOV_EN", "ROCE_ADAPTIVE_ROUTING_EN"} {
		if !got[k] {
			t.Fatalf("the selective query must include managed key %s, got %v", k, keys)
		}
	}
	// …the DPU-only key must not ride an adapter query…
	if got["INTERNAL_CPU_OFFLOAD_ENGINE"] {
		t.Fatalf("an adapter's selective query must not carry the DPU-only key, got %v", keys)
	}
	// …and the read must be a subset of the managed universe, not the dump.
	if len(keys) >= len(mlxconfigManagedKeys) {
		t.Fatalf("the selective query must stay under the managed universe, got %d keys: %v", len(keys), keys)
	}
}

// Hardware/MFT builds that reject a selective query naming a key the device
// does not support must still verify: the pass falls back to the walk-time
// full-table read for that device instead of failing boot-verify forever
// (the pre-0.1.96 behavior for such devices).
func TestMlxconfigVerifySelectiveFallback(t *testing.T) {
	profile := &v1alpha1.NodePrepProfile{}
	profile.Spec.EastWest.LinkType = "Ethernet"
	profile.Spec.EastWest.NumVFs = 1
	profile.Spec.EastWest.RoceCC = true
	yes := true
	profile.Spec.Policy.HostMutations = &yes

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usr", "bin", "mlxconfig"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRoot := hostToolRoot
	hostToolRoot = dir
	defer func() { hostToolRoot = oldRoot }()

	full := map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1", "LINK_TYPE_P1": "2",
		"ROCE_RTT_RESP_DSCP_P1": "48", "ROCE_RTT_RESP_DSCP_MODE_P1": "1",
		"ROCE_ADAPTIVE_ROUTING_EN": "1", "USER_PROGRAMMABLE_CC": "1",
		"TX_SCHEDULER_LOCALITY_MODE": "2", "ROCE_CC_STEERING_EXT": "2",
		"ROCE_CC_RTT_TIMESTAMP_FORMAT": "0",
	}
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:05:00.0", devType: "ConnectX7", variant: "Physical", rail: "r0"}}}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	var cmds []string
	a.execFn = func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "mlxconfig" && len(args) >= 3 && args[2] == "q" {
			if len(args) > 3 {
				return "", fmt.Errorf("MFE-parms: parameter not supported by the device")
			}
			return mlxconfigAirQuery(full), nil
		}
		return "", fmt.Errorf("unexpected exec: %s %v", name, args)
	}
	a.verifyOnly = true
	st, msg := stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("a selective-query failure must fall back to the full read and verify, got %s %q", st, msg)
	}
	if len(cmds) != 2 || !strings.HasSuffix(cmds[1], " q") {
		t.Fatalf("the fallback must be the bare full-table query, got %v", cmds)
	}
}

// refreshMlxconfigExposure/​mlxconfigQueryableKeys: a full read records which
// managed keys the device carries, and a key that later turns up present must
// leave the memo (a firmware update that adds a parameter cannot stay
// filtered out of the verify query forever).
func TestMlxconfigExposureMemo(t *testing.T) {
	a := &Agent{}
	// CX-4 Lx-like read: no LINK_TYPE_P1/P2, and none of the CX-7 keys.
	a.refreshMlxconfigExposure("0000:49:00.0", map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1", "ROCE_RTT_RESP_DSCP_P1": "48",
	})
	keys := a.mlxconfigQueryableKeys("0000:49:00.0", []string{"SRIOV_EN", "LINK_TYPE_P1", "NUM_OF_VFS", "LINK_TYPE_P2"})
	if len(keys) != 2 || keys[0] != "SRIOV_EN" || keys[1] != "NUM_OF_VFS" {
		t.Fatalf("a known-unexposed key must not survive into the query list, got %v", keys)
	}
	// Another device's memo never bleeds over.
	if got := a.mlxconfigQueryableKeys("0000:05:00.0", []string{"LINK_TYPE_P1"}); len(got) != 1 {
		t.Fatalf("the memo is per PCI address, got %v", got)
	}
	// Self-heal: the key appears in a later full read.
	a.refreshMlxconfigExposure("0000:49:00.0", map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1", "LINK_TYPE_P1": "2",
	})
	if got := a.mlxconfigQueryableKeys("0000:49:00.0", []string{"LINK_TYPE_P1", "LINK_TYPE_P2"}); len(got) != 1 || got[0] != "LINK_TYPE_P1" {
		t.Fatalf("a key present in the latest full read must be queryable again, got %v", got)
	}
	// The universe guard: an empty read memoizes the managed universe and
	// nothing else.
	a.refreshMlxconfigExposure("0000:99:00.0", map[string]string{})
	managed := map[string]bool{}
	for _, k := range mlxconfigManagedKeys {
		managed[k] = true
	}
	for k := range a.mlxconfigUnexposed["0000:99:00.0"] {
		if !managed[k] {
			t.Fatalf("only managed keys may enter the memo, got %q", k)
		}
	}
	if len(a.mlxconfigUnexposed["0000:99:00.0"]) != len(mlxconfigManagedKeys) {
		t.Fatalf("an empty read marks the whole managed universe unexposed, got %d of %d",
			len(a.mlxconfigUnexposed["0000:99:00.0"]), len(mlxconfigManagedKeys))
	}
}

// The demo-cluster case (Kevin, 2026-09-23): the walk's full read showed the
// ConnectX-4 Lx rails do not expose LINK_TYPE_P1, so the selective verify
// query must not name it. Before the fix every pass named it, mlxconfig
// rejected the whole query ("-E- The Device doesn't support LINK_TYPE_P1
// parameter") and the pass fell back to the full table — forever. The first
// pass here still pays that fallback once (there is nothing to know yet) and
// learns from it; every pass after queries the reduced list, single exec, no
// fallback.
func TestMlxconfigVerifyDropsKnownUnexposedKeys(t *testing.T) {
	profile := &v1alpha1.NodePrepProfile{}
	profile.Spec.EastWest.LinkType = "Ethernet"
	profile.Spec.EastWest.NumVFs = 1
	yes := true
	profile.Spec.Policy.HostMutations = &yes

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usr", "bin", "mlxconfig"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRoot := hostToolRoot
	hostToolRoot = dir
	defer func() { hostToolRoot = oldRoot }()

	// The device's whole configuration table: a 25GbE ConnectX-4 Lx has no
	// LINK_TYPE_* parameter at all (mlxconfig: "The Device doesn't support
	// LINK_TYPE_P1 parameter").
	full := map[string]string{
		"NUM_OF_VFS": "1", "SRIOV_EN": "1",
		"ROCE_RTT_RESP_DSCP_P1": "48", "ROCE_RTT_RESP_DSCP_MODE_P1": "1",
	}
	a := &Agent{mellanoxFns: []pciDevice{{pci: "0000:49:00.0", devType: "ConnectX4LX", variant: "Physical", rail: "r0"}}}
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	var cmds []string
	a.execFn = func(env []string, timeout time.Duration, name string, quiet bool, args []string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name != "mlxconfig" || len(args) < 3 || args[2] != "q" {
			return "", fmt.Errorf("unexpected exec: %s %v", name, args)
		}
		for _, k := range args[3:] {
			if k == "LINK_TYPE_P1" {
				return "", fmt.Errorf("Device #1:\n\nDevice type:        ConnectX4LX\n\n-E- The Device doesn't support LINK_TYPE_P1 parameter")
			}
		}
		return mlxconfigAirQuery(full, args[3:]...), nil
	}
	a.verifyOnly = true

	// Pass 1: nothing known yet — the candidates name LINK_TYPE_P1, the
	// device rejects the query, and the pass falls back to the full read
	// (which is also where the knowledge comes from).
	st, msg := stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("the fallback pass must still verify the device, got %s %q", st, msg)
	}
	if !strings.Contains(cmds[0], "LINK_TYPE_P1") {
		t.Fatalf("with nothing memoized the first pass queries the full candidate list, got %q", cmds[0])
	}
	if len(cmds) != 2 || strings.HasSuffix(cmds[0], " q") {
		t.Fatalf("the first pass must be selective-then-fallback, got %v", cmds)
	}
	if !a.mlxconfigUnexposed["0000:49:00.0"]["LINK_TYPE_P1"] {
		t.Fatalf("the full read must record LINK_TYPE_P1 as unexposed, memo: %v", a.mlxconfigUnexposed["0000:49:00.0"])
	}

	// Pass 2: same agent — one selective query, without the unexposed keys,
	// and no fallback.
	cmds = nil
	st, msg = stepMlxconfig(a, np, profile)
	if st != v1alpha1.StepDone || !strings.Contains(msg, "verified on 1 device(s)") {
		t.Fatalf("the learned pass must verify the device, got %s %q", st, msg)
	}
	if len(cmds) != 1 {
		t.Fatalf("a learned device must not fall back again, got %v", cmds)
	}
	for _, k := range queryKeys(cmds[0], t) {
		if k == "LINK_TYPE_P1" {
			t.Fatalf("the query must not name a key the device is known not to expose, got %q", cmds[0])
		}
	}
	// The keys the device does carry are still drift-checked.
	for _, k := range []string{"SRIOV_EN", "NUM_OF_VFS", "ROCE_RTT_RESP_DSCP_P1"} {
		found := false
		for _, q := range queryKeys(cmds[0], t) {
			if q == k {
				found = true
			}
		}
		if !found {
			t.Fatalf("the reduced query must keep drift-checking %s, got %q", k, cmds[0])
		}
	}
}

// Every key buildFlashSet can emit must live in mlxconfigManagedKeys, or
// the Ready-phase selective query would silently stop drift-checking a key
// the walk still manages. The probe map claims every managed key exposed,
// so the emitted set is the complete per-class universe; the grid permutes
// class × variant × profile parameters.
func TestMlxconfigFlashKeysAreManaged(t *testing.T) {
	a := &Agent{}
	probe := make(map[string]string, len(mlxconfigManagedKeys))
	for _, k := range mlxconfigManagedKeys {
		probe[k] = ""
	}
	managed := map[string]bool{}
	for _, k := range mlxconfigManagedKeys {
		managed[k] = true
	}
	for _, devType := range []string{"SuperNIC", "DPU", "ConnectX7", "ConnectX8", "ConnectX9", "ConnectX6"} {
		for _, variant := range []string{"Physical", "Air"} {
			for _, lt := range []int{1, 2} {
				for _, roceCC := range []string{"0", "1"} {
					for _, dpuOffload := range []string{"0", "1"} {
						for _, vfs := range []int{0, 8} {
							p := mlxconfigParams{lt: lt, ltNS: lt, roceCC: roceCC, dpuOffload: dpuOffload,
								cnxVFs: fwVFCount(vfs), dpuVFs: fwVFCount(vfs)}
							d := pciDevice{pci: "0000:05:00.0", devType: devType, variant: variant}
							for _, kv := range buildFlashSet(a, d, probe, p) {
								if !managed[kv.key] {
									t.Fatalf("buildFlashSet emits %s (class %s/%s lt=%d roceCC=%s) but it is not in mlxconfigManagedKeys — the Ready-phase selective query would never read it", kv.key, devType, variant, lt, roceCC)
								}
							}
						}
					}
				}
			}
		}
	}
}

// The no-pending-reboot apply (live defect on the ai-nodeprep cluster: a
// re-prepped node whose mlxconfig verified clean never rebooted, so the
// freshly written netplan files sat unapplied for the boot's lifetime).
// Files written with no reboot in flight → netplan apply runs in-step; with
// a pending reboot the files ride the boot ("applied at boot"); already-
// correct files verify without any apply.
func TestStepFabricNetplanApply(t *testing.T) {
	yes := true
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		EastWest: v1alpha1.EastWestSpec{MTU: 9000},
		Rails:    []v1alpha1.Rail{{Rail: "r0", PCIFunction: "49:00"}},
		Policy:   v1alpha1.PolicySpec{HostMutations: &yes},
	}}
	newAgent := func() (*Agent, *[]string) {
		var calls []string
		etc := t.TempDir() // one dir per agent: write/verify must see the same tree
		a := &Agent{
			client:        clientfake.NewSimpleClientset(),
			hostMutations: true,
			hostEtcDir:    func() string { return etc },
			mellanoxFns:   []pciDevice{{pci: "0000:49:00.0", rail: "r0"}},
			execFn: func(_ []string, _ time.Duration, name string, _ bool, _ []string) (string, error) {
				calls = append(calls, name)
				return "", nil
			},
		}
		return a, &calls
	}
	np := &v1alpha1.NodePrep{}

	// Fresh write, no reboot pending: netplan apply must run.
	a, calls := newAgent()
	state, msg := stepFabricNetplan(a, np, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "netplan apply ran") {
		t.Fatalf("no-reboot write: got %s %q, want Done with 'netplan apply ran'", state, msg)
	}
	if !slices.Contains(*calls, "netplan") {
		t.Fatalf("no-reboot write must run netplan apply, calls: %v", *calls)
	}

	// Same write with a reboot pending (mlxconfig armed one moments ago in
	// the same pass): ride the boot, do not apply mid-walk.
	a, calls = newAgent()
	a.requestRebootBg(v1alpha1.RebootMlxConfigApplied, "test", "")
	state, msg = stepFabricNetplan(a, np, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "applied at boot") {
		t.Fatalf("pending-reboot write: got %s %q, want Done with 'applied at boot'", state, msg)
	}
	for _, c := range *calls {
		if c == "netplan" {
			t.Fatalf("pending reboot must suppress the in-step apply, calls: %v", *calls)
		}
	}

	// Already-correct files: verified, no apply (steady-state cost zero).
	a, calls = newAgent()
	_, _ = stepFabricNetplan(a, np, profile) // writes + applies once
	n := len(*calls)
	if _, msg = stepFabricNetplan(a, np, profile); !strings.Contains(msg, "netplan verified") {
		t.Fatalf("second pass: got %q, want 'netplan verified'", msg)
	}
	if slices.Contains((*calls)[n:], "netplan") {
		t.Fatalf("verified files must not re-apply, calls: %v", (*calls)[n:])
	}
}

// The per-device mlxconfig skip lines ("is not rail-mapped in spec.rails",
// "does not expose <key>") are static facts of the hardware and used to
// repeat on every inventory cycle (walk + boot-verify) — on the ai-nodeprep
// cluster 8 of the first 15 log lines were skips (Kevin, 0.1.82: log once
// per container lifetime). logOnce keys by the full message: a different
// device or a changed reason logs again.
func TestMlxconfigSkipLinesLogOnce(t *testing.T) {
	yes := true
	profile := &v1alpha1.NodePrepProfile{Spec: v1alpha1.NodePrepProfileSpec{
		Policy: v1alpha1.PolicySpec{HostMutations: &yes},
	}}
	profile.Spec.EastWest.LinkType = "Ethernet"
	profile.Spec.EastWest.NumVFs = 1

	// stepMlxconfig gates on a findable mlxconfig before the device loop.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usr", "bin", "mlxconfig"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRoot := hostToolRoot
	hostToolRoot = dir
	defer func() { hostToolRoot = oldRoot }()

	// The rail-mapped mezz PF's query lacks LINK_TYPE_P1 (the live
	// LINK_TYPE_P1-not-exposed case); the query is otherwise complete.
	query := "Device type: ConnectX4Lx\nConfigurations:\n\tSRIOV_EN                     1\n\tNUM_OF_VFS                   1\n"
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a := &Agent{
		hostMutations: true,
		mellanoxFns: []pciDevice{
			{pci: "0000:16:00.0", devType: "ConnectX4Lx", variant: "Physical", rail: ""}, // unmapped
			{pci: "0000:16:00.1", devType: "ConnectX4Lx", variant: "Physical", rail: ""}, // unmapped (2nd device)
			{pci: "0000:49:00.0", devType: "ConnectX4Lx", variant: "Physical", rail: "r0"},
		},
		execFn: func(_ []string, _ time.Duration, name string, _ bool, args []string) (string, error) {
			if name == "mlxconfig" {
				return query, nil
			}
			return "", fmt.Errorf("unexpected exec: %s %v", name, args)
		},
	}

	out := captureStdout(t, func() { stepMlxconfig(a, np, profile) })
	out += captureStdout(t, func() { stepMlxconfig(a, np, profile) }) // second inventory cycle

	// Each static skip line exactly once across both cycles — despite the
	// unmapped devices logging on every pass and the missing key being
	// re-discovered per device per pass.
	for _, line := range []string{
		"mlxconfig: 0000:16:00.0 is not rail-mapped in spec.rails, skipping",
		"mlxconfig: 0000:16:00.1 is not rail-mapped in spec.rails, skipping",
		"mlxconfig: 0000:49:00.0 does not expose LINK_TYPE_P1, skipping key",
	} {
		if n := strings.Count(out, line); n != 1 {
			t.Fatalf("%q logged %d times across two cycles, want exactly 1:\n%s", line, n, out)
		}
	}
}

// --- ACS storage exclusion (1.2.0) ----------------------------------------

// acsTestEnv points the storage sysfs roots and the host tool root at temp
// dirs and installs a fake setpci.
func acsTestEnv(t *testing.T) (nvmeRoot, blockRoot, tools string) {
	t.Helper()
	nvmeRoot, blockRoot, tools = t.TempDir(), t.TempDir(), t.TempDir()
	oldNVMe, oldBlock, oldTools := sysClassNVMeRoot, sysBlockRoot, hostToolRoot
	sysClassNVMeRoot, sysBlockRoot, hostToolRoot = nvmeRoot, blockRoot, tools
	t.Cleanup(func() { sysClassNVMeRoot, sysBlockRoot, hostToolRoot = oldNVMe, oldBlock, oldTools })
	if err := os.MkdirAll(filepath.Join(tools, "usr/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "usr/bin/setpci"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return nvmeRoot, blockRoot, tools
}

func mkSysPath(t *testing.T, root string, parts ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{root}, parts...)...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func linkBlockDevice(t *testing.T, classDir, name, target string) {
	t.Helper()
	base := filepath.Join(classDir, name)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(base, "device")); err != nil {
		t.Fatal(err)
	}
}

func TestCanonicalBDF(t *testing.T) {
	cases := map[string]string{
		"3d:06.0":        "0000:3d:06.0",
		"0000:3d:06.0":   "0000:3d:06.0",
		"0001:89:04.0":   "0001:89:04.0",
		" 0001:89:04.0 ": "0001:89:04.0",
	}
	for in, want := range cases {
		if got := canonicalBDF(in); got != want {
			t.Errorf("canonicalBDF(%q) = %q, want %q", in, got, want)
		}
	}
	if _, ok := parseBDF("garbage"); ok {
		t.Fatal("parseBDF must reject a non-BDF")
	}
	if got, ok := parseBDF("3d:06.0"); !ok || got != "0000:3d:06.0" {
		t.Fatalf("parseBDF(domain-less) = %q,%v", got, ok)
	}
}

// storageBridgeBDFs derives every PCI component above a local block device's
// endpoint: NVMe controllers, SCSI disks, both PCI domains. Virtual entries
// (dm-*, loop*, nvme-subsystem) and fabric paths contribute no bridges, and a
// missing device link is reported as unresolved.
func TestStorageBridgeBDFs(t *testing.T) {
	nvmeRoot, blockRoot, _ := acsTestEnv(t)
	devices := t.TempDir()

	linkBlockDevice(t, nvmeRoot, "nvme0", mkSysPath(t, devices, "pci0000:3d", "0000:3d:06.0", "0000:3e:00.0"))
	linkBlockDevice(t, nvmeRoot, "nvme1", mkSysPath(t, devices, "pci0001:89", "0001:89:04.0", "0001:8b:00.0"))
	linkBlockDevice(t, nvmeRoot, "nvme2", mkSysPath(t, devices, "virtual", "nvme-subsystem", "nvme-subsys0"))
	if err := os.MkdirAll(filepath.Join(nvmeRoot, "nvme3"), 0o755); err != nil { // missing device link
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(nvmeRoot, "nvme-subsystem0"), 0o755); err != nil { // not a controller
		t.Fatal(err)
	}

	linkBlockDevice(t, blockRoot, "sda", mkSysPath(t, devices, "pci0000:00", "0000:00:01.1", "0000:00:17.0"))
	linkBlockDevice(t, blockRoot, "sdb", mkSysPath(t, devices, "pci0001:00", "0001:00:01.1", "0001:00:17.0"))
	linkBlockDevice(t, blockRoot, "dm-0", mkSysPath(t, devices, "virtual", "block", "dm-0"))
	linkBlockDevice(t, blockRoot, "loop0", mkSysPath(t, devices, "virtual", "block", "loop0"))

	scan, err := storageBridgeBDFs()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"0000:3d:06.0", "0001:89:04.0", "0000:00:01.1", "0001:00:01.1"} {
		if _, ok := scan.bridges[want]; !ok {
			t.Errorf("bridge %s missing from %v", want, scan.bridges)
		}
	}
	for _, not := range []string{"0000:3e:00.0", "0001:8b:00.0", "0000:00:17.0", "0001:00:17.0"} {
		if _, ok := scan.bridges[not]; ok {
			t.Errorf("endpoint %s must not be in the bridge set", not)
		}
	}
	if scan.localDevices != 4 {
		t.Errorf("localDevices = %d, want 4 (nvme0, nvme1, sda, sdb)", scan.localDevices)
	}
	if !slices.Contains(scan.unresolved, "nvme3") {
		t.Errorf("missing device link must be unresolved, got %v", scan.unresolved)
	}
}

// The sweep must never touch a storage-facing bridge, and the ledger must
// name it. Everything else keeps the existing read/write/readback behavior.
func TestStepDisableACSSkipsStorageBridges(t *testing.T) {
	nvmeRoot, _, _ := acsTestEnv(t)
	devices := t.TempDir()
	linkBlockDevice(t, nvmeRoot, "nvme0", mkSysPath(t, devices, "pci0000:3d", "0000:3d:06.0", "0000:3e:00.0"))

	var setpciCalls []string
	written := map[string]bool{}
	a := &Agent{hostMutations: true, execFn: func(_ []string, _ time.Duration, name string, _ bool, args []string) (string, error) {
		switch name {
		case "lspci":
			return strings.Join([]string{
				"0000:3d:06.0 PCI bridge: Intel Corporation ...",
				"0000:3e:00.0 Non-Volatile memory controller: ...",
				"0000:af:02.0 PCI bridge: Intel Corporation ...",
				"0000:b1:00.0 PCI bridge: Intel Corporation ...",
			}, "\n"), nil
		case "setpci":
			bdf := ""
			for i, arg := range args {
				if arg == "-s" && i+1 < len(args) {
					bdf = args[i+1]
				}
			}
			setpciCalls = append(setpciCalls, bdf)
			if strings.HasSuffix(args[len(args)-1], "=0000") {
				written[bdf] = true
				return "001d\n", nil
			}
			if written[bdf] {
				return "0000\n", nil
			}
			return "001d\n", nil
		}
		return "", fmt.Errorf("unexpected exec %s %v", name, args)
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.Policy.DisableACS = true

	state, msg := stepDisableACS(a, nil, profile)
	if state != v1alpha1.StepDone {
		t.Fatalf("step: %s %q", state, msg)
	}
	for _, call := range setpciCalls {
		if call == "0000:3d:06.0" {
			t.Fatalf("storage-facing bridge was read or written: calls %v", setpciCalls)
		}
	}
	if !strings.Contains(msg, "left ACS enabled on storage-facing bridges: 0000:3d:06.0") {
		t.Fatalf("ledger must name the protected bridge: %q", msg)
	}
	if !strings.Contains(msg, "disabled ACS on: 0000:3e:00.0, 0000:af:02.0, 0000:b1:00.0") {
		t.Fatalf("disabled list wrong: %q", msg)
	}
}

// A block device whose device link cannot be resolved fails the step closed:
// a partial exclusion set must never license a sweep.
func TestStepDisableACSBlocksOnUnresolvedTopology(t *testing.T) {
	nvmeRoot, _, _ := acsTestEnv(t)
	if err := os.MkdirAll(filepath.Join(nvmeRoot, "nvme0"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &Agent{hostMutations: true, execFn: func(_ []string, _ time.Duration, name string, _ bool, args []string) (string, error) {
		if name == "lspci" {
			return "0000:af:02.0 PCI bridge: Intel Corporation ...", nil
		}
		t.Fatalf("setpci must not run on an unresolved topology: %s %v", name, args)
		return "", nil
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.Policy.DisableACS = true

	state, msg := stepDisableACS(a, nil, profile)
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "cannot resolve the PCI path") {
		t.Fatalf("unresolved topology: %s %q", state, msg)
	}
}

// A PCI-backed block device with no upstream bridge is a topology we cannot
// certify; fail closed rather than sweeping.
func TestStepDisableACSBlocksWithoutDerivableBridges(t *testing.T) {
	nvmeRoot, _, _ := acsTestEnv(t)
	devices := t.TempDir()
	linkBlockDevice(t, nvmeRoot, "nvme0", mkSysPath(t, devices, "pci0000:3e", "0000:3e:00.0"))

	a := &Agent{hostMutations: true, execFn: func(_ []string, _ time.Duration, name string, _ bool, args []string) (string, error) {
		if name == "lspci" {
			return "0000:af:02.0 PCI bridge: Intel Corporation ...", nil
		}
		t.Fatalf("setpci must not run without a derivable bridge set: %s %v", name, args)
		return "", nil
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.Policy.DisableACS = true

	state, msg := stepDisableACS(a, nil, profile)
	if state != v1alpha1.StepBlocked || !strings.Contains(msg, "no upstream bridge") {
		t.Fatalf("no-bridge topology: %s %q", state, msg)
	}
}

// With no local block devices there is nothing to protect; the sweep proceeds.
func TestStepDisableACSNoLocalStorageSweeps(t *testing.T) {
	acsTestEnv(t)
	written := false
	a := &Agent{hostMutations: true, execFn: func(_ []string, _ time.Duration, name string, _ bool, args []string) (string, error) {
		switch name {
		case "lspci":
			return "0000:af:02.0 PCI bridge: Intel Corporation ...", nil
		case "setpci":
			if strings.HasSuffix(args[len(args)-1], "=0000") {
				written = true
				return "001d\n", nil
			}
			if written {
				return "0000\n", nil
			}
			return "001d\n", nil
		}
		return "", fmt.Errorf("unexpected exec %s %v", name, args)
	}}
	profile := profileForTest(9000, "legacy", true)
	profile.Spec.Policy.DisableACS = true

	state, msg := stepDisableACS(a, nil, profile)
	if state != v1alpha1.StepDone || !strings.Contains(msg, "disabled ACS on: 0000:af:02.0") {
		t.Fatalf("no-local-storage sweep: %s %q", state, msg)
	}
	if strings.Contains(msg, "storage-facing bridges") {
		t.Fatalf("no storage exclusion expected: %q", msg)
	}
}
