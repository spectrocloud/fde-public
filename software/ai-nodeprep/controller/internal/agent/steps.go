// Package agent implements the node-side engine: a poll loop that walks the
// NodePrep phase machine, runs steps Detect→Apply→Verify, tracks boot_id for
// the reboot protocol, and verifies at boot before Ready (design NP-CTRL-001
// §5, §6.1).
//
// v0.1 scope: inventory via sysfs, real downloads, and detect-only hardware
// steps. Mutating hardware/OS steps require the agent flag -host-mutations;
// without it they report Blocked honestly instead of guessing.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"spectrocloud.com/nodeprep/api/v1alpha1"
	"spectrocloud.com/nodeprep/internal/k8sutil"
)

// stepDef is one entry of the stage DAG (design §5.1). critical steps are
// re-verified at every boot before the taint may be released (§6.1).
type stepDef struct {
	name     string
	stage    v1alpha1.Phase
	critical bool
	run      func(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string)
}

// stepDefs enumerates the v0.1 steps. Hardware steps gate on Mellanox
// presence: without the hardware they are trivially Done (nothing to do),
// with it they require either host mutations enabled or the v0.2 tool
// integration and say so.
var stepDefs = []stepDef{
	// --- Provisioning (bash fn_init_sw_stage) ---
	{name: "downloads", stage: v1alpha1.PhaseProvisioning, run: stepDownloads},
	{name: "aptUpgrade", stage: v1alpha1.PhaseProvisioning, run: stepAptUpgrade},
	{name: "aptPackages", stage: v1alpha1.PhaseProvisioning, run: stepAptPackages},
	{name: "lldpdConfig", stage: v1alpha1.PhaseProvisioning, run: stepLldpdConfig},
	// grubParams is not a step since 0.1.78 either: the dropin write +
	// update-grub live inside aptPackages (grubParamsStatus/stageGrubDropin),
	// so the cmdline change rides the same reboot as the DOCA install. The
	// standalone step ran after aptPackages — the DOCA halt stopped the pass
	// before it could run, and it then armed its own reboot on the next
	// boot: a whole extra boot per fresh node, same shape as ibCoreNetns.
	{name: "rshimService", stage: v1alpha1.PhaseProvisioning, run: stepRshimService},
	// ibCoreNetns is not a step since 0.1.75: the modprobe.d write + the
	// initramfs refresh live inside aptPackages, so the change rides the
	// reboot the DOCA install requests anyway (spcx live walk: the standalone
	// step armed its own reboot for a one-line modprobe.d change — a whole
	// extra boot per fresh node).
	// --- Flashing (bash fn_init_hw_stage) ---
	{name: "bfbFlash", stage: v1alpha1.PhaseFlashing, run: stepBFBFlash},
	// --- Configuring (bash fn_config_stage) ---
	{name: "mlxconfig", stage: v1alpha1.PhaseConfiguring, critical: true, run: stepMlxconfig},
	{name: "netplanMTU", stage: v1alpha1.PhaseConfiguring, critical: true, run: stepFabricNetplan},
	// --- Finalizing (bash fn_set_vfs et al.) ---
	{name: "sriovNumVFs", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepSriovNumVFs},
	{name: "vfGuids", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepVfGuids},
	// The OVS setup is the tail of fn_set_vfs (bash L775-793): it runs before
	// the rename/VF bring-up; the PF ports attach later in ovsBridges.
	{name: "ovsSetup", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepOvsSetup},
	{name: "udevRules", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepUdevRules},
	{name: "losslessRoce", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepLosslessRoce},
	{name: "ovsBridges", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepOvsBridges},
	{name: "disableACS", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepDisableACS},
	// Passthrough preparation runs after the hardware-configuration steps so
	// a device that is also a firmware/rail target is fully configured before
	// its host driver goes away (1.2.1).
	{name: "devicePassthrough", stage: v1alpha1.PhaseFinalizing, critical: true, run: stepDevicePassthrough},
	{name: "kubeletState", stage: v1alpha1.PhaseFinalizing, run: stepKubeletState},
	{name: "nfsRdma", stage: v1alpha1.PhaseFinalizing, run: stepNfsRdma},
	{name: "driverReadyMarker", stage: v1alpha1.PhaseFinalizing, run: stepDriverReady},
}

func stepsForStage(stage v1alpha1.Phase) []stepDef {
	var out []stepDef
	for _, s := range stepDefs {
		if s.stage == stage {
			out = append(out, s)
		}
	}
	return out
}

// Profile edits re-open steps via the generation check in cycle (design
// §5.1); per-step inputsHash lands with real Apply.

func (a *Agent) hasMellanox() bool { return len(a.mellanoxFns) > 0 }

func (a *Agent) mutationsAllowed(profile *v1alpha1.NodePrepProfile) bool {
	return a.hostMutations && profile.Spec.Policy.MutationsOn()
}

// stepDownloads implements the BFB/DOCA download with sha256 verification
// (design fixes P4). Without firmware.source configured it is Done (skipped).
func stepDownloads(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	fw := profile.Spec.Firmware
	if fw.Source == "" {
		return v1alpha1.StepDone, "skipped: no firmware source configured"
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "downloads require -host-mutations and policy.hostMutations"
	}
	configured, unverified := 0, false
	if fw.BFB.Name != "" {
		configured++
		if fw.BFB.SHA256 == "" {
			unverified = true
		}
		url := strings.TrimSuffix(fw.Source, "/") + "/firmware/bfb/" + fw.BFB.Name
		if err := a.downloadFile(url, filepath.Join(a.bfbDir(), fw.BFB.Name), fw.BFB.SHA256); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("BFB download: %v", err)
		}
	}
	if fw.DOCA.Deb != "" {
		configured++
		if fw.DOCA.SHA256 == "" {
			unverified = true
		}
		url := strings.TrimSuffix(fw.Source, "/") + "/" + fw.DOCA.Deb
		if err := a.downloadFile(url, filepath.Join(a.spcxDir(), fw.DOCA.Deb), fw.DOCA.SHA256); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("DOCA deb download: %v", err)
		}
	}
	switch {
	case configured == 0:
		return v1alpha1.StepDone, "skipped: no BFB or DOCA artifact configured"
	case unverified:
		return v1alpha1.StepDone, "firmware artifacts present (no checksum configured for one or more artifacts: not integrity-verified)"
	default:
		return v1alpha1.StepDone, "firmware artifacts present and checksum-verified"
	}
}

// downloadFile ensures url's payload is present at dest with wantSHA
// verified. A file already at dest that hashes to wantSHA is reused as-is —
// the spcx cache lives on the host and survives agent restarts and reboots,
// so re-preps must not re-fetch the 711 MB BFB and 843 MB DOCA deb. Anything
// else (missing, empty, hash-mismatched — e.g. a rotated upstream artifact)
// is fetched fresh via .tmp+rename. A local copy cannot be called known-good
// without a configured checksum, so an empty wantSHA always re-downloads.
// Every download is logged start-to-finish (URL, destination, bytes,
// duration, checksum) so pod logs audit exactly what landed on the host
// (design §2: observable by default).
func (a *Agent) downloadFile(url, dest, wantSHA string) error {
	a.logf("download %s -> %s", url, dest)
	if wantSHA != "" {
		if info, err := os.Stat(dest); err == nil && info.Size() > 0 {
			if got := fileSHA256(dest); got == wantSHA {
				a.logf("reusing %s (%d bytes, sha256 verified) from the local cache", filepath.Base(dest), info.Size())
				return nil
			} else if got != "" {
				a.logf("local %s failed sha256 verification (got %s), re-downloading", filepath.Base(dest), got)
			}
		}
	}
	// The spcx cache does not exist on a fresh node (found in live testing:
	// os.Create fails with ENOENT after a perfectly good HTTP 200).
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dest), err)
	}
	tmp := dest + ".tmp"
	start := time.Now()
	resp, err := http.Get(url) // #nosec G107 -- source is operator-configured (MAAS/TFTP mirror)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s from %s", resp.Status, url)
	}
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	checksum := "sha256 not verified (none configured)"
	if wantSHA != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if got != wantSHA {
			os.Remove(tmp)
			return fmt.Errorf("sha256 mismatch for %s: got %s want %s", filepath.Base(dest), got, wantSHA)
		}
		checksum = "sha256 verified"
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	a.logf("downloaded %s: %d bytes in %s, %s", filepath.Base(dest), n, time.Since(start).Round(time.Millisecond), checksum)
	return nil
}

// fileSHA256 hashes a file's contents; "" when unreadable (the caller then
// treats the copy as unusable and re-downloads).
func fileSHA256(path string) string {
	f, err := os.Open(path) // #nosec G304 -- path is the step's own cache destination
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// grubWantParams computes the managed cmdline parameters (iommu, hugepages)
// from the profile (bash fn_init_sw_stage L379-402). Empty = nothing
// managed.
func grubWantParams(profile *v1alpha1.NodePrepProfile) []string {
	hb := profile.Spec.HostBoot
	var want []string
	switch strings.ToLower(hb.IOMMU) {
	case "intel":
		want = append(want, "intel_iommu=on")
	case "amd":
		want = append(want, "amd_iommu=on")
	}
	// VFs requested: SR-IOV needs the vendor IOMMU on and passthrough on the
	// next boot (bash fn_init_sw_stage L379-402), regardless of hostBoot.
	// pci=realloc rides the same condition (Kevin, dsx-new): with VFs
	// demanded the kernel must reallocate PCI BAR space or the VF BARs may
	// not fit the firmware's MMIO reservations. An enabled devicePassthrough
	// section with iommuPassthrough=false is the explicit master switch: it
	// suppresses iommu=pt even for VF-demanding profiles.
	dp := profile.Spec.DevicePassthrough
	suppressPt := dp.SuppressIOMMUPassthrough()
	if profile.Spec.EastWest.NumVFs > 0 || dpuNSVFs(profile) > 0 {
		switch grubCPUVendor() {
		case "intel":
			want = appendUnique(want, "intel_iommu=on")
		case "amd":
			want = appendUnique(want, "amd_iommu=on")
		}
		if !suppressPt {
			want = appendUnique(want, "iommu=pt")
		}
		want = appendUnique(want, "pci=realloc")
	}
	// Explicit passthrough IOMMU mode: add iommu=pt even when the IOMMU is
	// already active (the implicit passthrough block below only stages it
	// when the IOMMU needs enabling). Gated on the section being enabled, but
	// not on this node matching a device ID — one profile can cover a
	// heterogeneous fleet.
	if dp.Enabled && dp.IommuPassthrough {
		want = appendUnique(want, "iommu=pt")
	}
	// PCI passthrough needs the IOMMU too (KubeVirt host devices, 1.2.1).
	// When the running kernel already has an active IOMMU (populated
	// iommu_groups — some kernels/firmware enable it without an explicit
	// cmdline parameter), no cmdline change is staged and the walk does not
	// pay a reboot for it. hostBoot.iommu=off is honoured: the passthrough
	// step then reports the missing prerequisite instead of overriding an
	// explicit operator choice.
	if dp.On() && !strings.EqualFold(hb.IOMMU, "off") && !iommuActive() {
		switch grubCPUVendor() {
		case "intel":
			want = appendUnique(want, "intel_iommu=on")
		case "amd":
			want = appendUnique(want, "amd_iommu=on")
		}
		if !suppressPt {
			want = appendUnique(want, "iommu=pt")
		}
	}
	if hb.Hugepages.Pages1G > 0 {
		want = append(want, "default_hugepagesz=1G", fmt.Sprintf("hugepagesz=1G"), fmt.Sprintf("hugepages=%d", hb.Hugepages.Pages1G))
	} else if hb.Hugepages.Pages2M > 0 {
		want = append(want, "default_hugepagesz=2M", fmt.Sprintf("hugepagesz=2M"), fmt.Sprintf("hugepages=%d", hb.Hugepages.Pages2M))
	}
	return want
}

// grubParamsStatus classifies each managed parameter against the host:
// missingFromConfig = neither the running kernel booted with it nor the
// grub config arranges it (staging required); notRunning = the config
// already arranges it but the running kernel has not booted with it yet
// (reboot required, no staging). The bash checks the config file, not
// /proc/cmdline, for iommu=pt — this split keeps that semantics for
// staging while still catching the reboot the arrangement still needs
// (an agent restart loses the in-memory request; without this the walk
// would advance to Ready with hugepages/IOMMU applying only at some
// natural reboot).
func grubParamsStatus(a *Agent, want []string) (missingFromConfig, notRunning []string) {
	for _, w := range want {
		inConfig := grubParamArranged(a, w)
		if grubParamInCmdline(w) {
			continue
		}
		if inConfig {
			notRunning = append(notRunning, w)
		} else {
			missingFromConfig = append(missingFromConfig, w)
		}
	}
	return missingFromConfig, notRunning
}

// stageGrubDropin writes /etc/default/grub.d/90-nodeprep.cfg and regenerates
// grub.cfg (the mutation half of the former stepGrubParams, folded into
// aptPackages in 0.1.78). remove lists exact tokens (e.g. iommu=pt) the
// drop-in must strip from the inherited cmdline even though they are not
// re-appended.
func (a *Agent) stageGrubDropin(want, remove []string) error {
	// The drop-in is idempotent by construction: every wanted key is sed-
	// stripped from the inherited cmdline before being re-appended, and each
	// exact removal token is stripped too, so a re-run rewrites the same
	// lines.
	dropin := renderGrubDropin(want, remove)
	path := filepath.Join(a.hostEtcDir(), "default/grub.d/90-nodeprep.cfg")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create grub.d: %v", err)
	}
	if err := os.WriteFile(path, []byte(dropin), 0o644); err != nil {
		return fmt.Errorf("write 90-nodeprep.cfg: %v", err)
	}
	if _, err := a.hostExec(nil, 5*time.Minute, "update-grub"); err != nil {
		return fmt.Errorf("update-grub: %v", err)
	}
	return nil
}

// grubCPUVendor classifies the CPU from /proc/cpuinfo (bash lscpu greps
// "Model name" for intel/amd; vendor_id is the stable equivalent).
func grubCPUVendor() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		v := strings.ToLower(line)
		if strings.HasPrefix(v, "vendor_id") {
			if strings.Contains(v, "genuineintel") || strings.Contains(v, "intel") {
				return "intel"
			}
			if strings.Contains(v, "authenticamd") || strings.Contains(v, "amd") {
				return "amd"
			}
		}
	}
	return ""
}

// appendUnique appends p unless it is already in the list (hostBoot and the
// VF block can both ask for the same iommu parameter).
func appendUnique(list []string, p string) []string {
	for _, x := range list {
		if x == p {
			return list
		}
	}
	return append(list, p)
}

// grubCmdlineFile is the kernel's boot cmdline (seam for tests — the unit
// environment would otherwise read the test process's kernel cmdline).
var grubCmdlineFile = "/proc/cmdline"

// grubParamInCmdline reports whether the running kernel booted with param
// (/proc/cmdline is the kernel's, visible from the pod).
func grubParamInCmdline(param string) bool {
	if b, err := os.ReadFile(grubCmdlineFile); err == nil {
		return grubLineHasParam(string(b), param)
	}
	return false
}

// grubParamArranged reports whether the host grub config already arranges
// param for the next boot: /etc/default/grub (GRUB_CMDLINE_LINUX*) or the
// nodeprep drop-in. Word-boundary match so "noiommu=pt" doesn't satisfy
// "iommu=pt".
func grubParamArranged(a *Agent, param string) bool {
	for _, path := range []string{
		filepath.Join(a.hostEtcDir(), "default/grub"),
		filepath.Join(a.hostEtcDir(), "default/grub.d/90-nodeprep.cfg"),
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "GRUB_CMDLINE_LINUX") && grubLineHasParam(line, param) {
				return true
			}
		}
	}
	return false
}

// grubLineHasParam matches the full "key=value" token between boundaries
// (line start/end, whitespace or quote) — bash greps for the literal
// "iommu=pt", so iommu=off or iommu=ptrue must not count as present.
func grubLineHasParam(line, param string) bool {
	return regexp.MustCompile(`(^|[\s"'])` + regexp.QuoteMeta(param) + `($|[\s"'])`).MatchString(line)
}

// renderGrubDropin assembles /etc/default/grub.d/90-nodeprep.cfg: inherit
// the stock cmdline, sed-strip every managed key, strip each exact removal
// token (iommu=pt when the profile forbids it), re-append the managed
// key=value pairs, xargs-trim.
func renderGrubDropin(want, remove []string) string {
	clean := ""
	for i, w := range want {
		key := strings.SplitN(w, "=", 2)[0]
		sep := ";"
		if i == len(want)-1 {
			sep = ""
		}
		clean += fmt.Sprintf("s/(^|[[:space:]])%s=[^[:space:]]*//g%s", key, sep)
	}
	removeExpr := ""
	for i, r := range remove {
		sep := ";"
		if i == len(remove)-1 {
			sep = ""
		}
		removeExpr += fmt.Sprintf("s/(^|[[:space:]])%s([[:space:]]|$)/\\1/g%s", regexp.QuoteMeta(r), sep)
	}
	pairs := strings.Join(want, " ")
	if removeExpr == "" {
		return fmt.Sprintf(`GRUB_CMDLINE_LINUX=" $GRUB_CMDLINE_LINUX "
GRUB_CMDLINE_LINUX="$(printf '%%s' "$GRUB_CMDLINE_LINUX" | sed -E '%s')"
GRUB_CMDLINE_LINUX="$GRUB_CMDLINE_LINUX %s"
GRUB_CMDLINE_LINUX="$(echo "$GRUB_CMDLINE_LINUX" | xargs)"
`, clean, pairs)
	}
	return fmt.Sprintf(`GRUB_CMDLINE_LINUX=" $GRUB_CMDLINE_LINUX "
GRUB_CMDLINE_LINUX="$(printf '%%s' "$GRUB_CMDLINE_LINUX" | sed -E '%s')"
GRUB_CMDLINE_LINUX="$(printf '%%s' "$GRUB_CMDLINE_LINUX" | sed -E '%s')"
GRUB_CMDLINE_LINUX="$GRUB_CMDLINE_LINUX %s"
GRUB_CMDLINE_LINUX="$(echo "$GRUB_CMDLINE_LINUX" | xargs)"
`, clean, removeExpr, pairs)
}

// ibCoreNetnsSysfs is the running module's parameter file (seam for tests —
// the unit environment has no /sys/module/ib_core).
var ibCoreNetnsSysfs = "/sys/module/ib_core/parameters/netns_mode"

// stageIbCoreNetns applies the profile's rdmaNetnsMode (resolved to the
// kernel's numeric form by netnsModeCanonical — the mapping lives here too,
// so no caller can stage a word the module would reject) as
// 'options ib_core netns_mode=<mode>' (bash writes the same file in its
// SR-IOV block) and reports whether the initramfs snapshot still needs a
// refresh for it. The work lives inside aptPackages since 0.1.75 (Kevin's
// direction after the spcx live walk): as a standalone step it ran after
// aptPackages and armed its own reboot for a one-line modprobe.d change —
// a whole extra boot per fresh node. The module reload now rides the reboot
// the DOCA install requests anyway.
//
// Refresh policy: a fresh staging always wants one — ib_core.ko can ship in
// the initramfs, whose /etc/modprobe.d copy was baked at package-install
// time, often minutes before this write; a module loaded from the initramfs
// never sees this file, so a bare reboot would come back with the
// compiled-in default and the intent would silently loop. A file already
// staged wants one only while the running module still holds another value
// and this process has not already run the refresh for this content: the
// 10-minute heavy exec must stay off the steady-state poll, but a crashed
// pass (file written, refresh never ran) must still converge — it retries
// on the next process, not every cycle (the flag is set optimistically in
// refreshIbCoreInitramfs).
func (a *Agent) stageIbCoreNetns(raw string) (bool, error) {
	mode, err := netnsModeCanonical(raw)
	if err != nil {
		return false, err
	}
	if mode == "" {
		return false, nil
	}
	conf := "options ib_core netns_mode=" + mode + "\n"
	dir := filepath.Join(a.hostEtcDir(), "modprobe.d")
	path := filepath.Join(dir, "ib_core.conf")
	if cur, err := os.ReadFile(path); err != nil || string(cur) != conf {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, fmt.Errorf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
			return false, fmt.Errorf("write %s: %v", path, err)
		}
		a.logf("aptPackages: staged %s (ib_core netns_mode=%s)", path, mode)
		a.ibCoreInitramfs = conf // armed: the refresh runs once this process
		return true, nil
	}
	if a.ibCoreInitramfs == conf {
		return false, nil // refreshed (or staged) this process lifetime
	}
	if got, err := os.ReadFile(ibCoreNetnsSysfs); err == nil && normNetnsMode(string(got)) == mode {
		a.ibCoreInitramfs = conf // already active in the running module
		return false, nil
	}
	a.ibCoreInitramfs = conf // armed: retries next process, not every cycle
	return true, nil         // staged but not loaded: refresh (retries a crashed pass)
}

// refreshIbCoreInitramfs rebuilds the host's initramfs snapshot so the
// staged modprobe.d reaches the early-load path (see stageIbCoreNetns).
func (a *Agent) refreshIbCoreInitramfs(env []string) error {
	if out, err := a.heavyHostExec(env, 10*time.Minute, "update-initramfs", "-u"); err != nil {
		return fmt.Errorf("update-initramfs -u: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// ibCoreNetnsNote is the ledger note for a staged netns_mode: the running
// module keeps its value until the reboot the DOCA install (or the walk's
// mlxconfig work) requests anyway. mode arrives canonical (numeric).
func ibCoreNetnsNote(mode string) string {
	return "ib_core netns_mode=" + mode + " staged (modprobe.d + initramfs); module reloads at the next reboot"
}

// normNetnsMode folds the parameter spellings together: sysfs reports Y/N,
// modprobe.d and the profile speak 0/1.
func normNetnsMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "y", "yes", "1", "true":
		return "1"
	case "n", "no", "0", "false":
		return "0"
	}
	return strings.TrimSpace(v)
}

// netnsModeCanonical resolves the profile's rdmaNetnsMode to the numeric
// form the ib_core module actually takes. Since 0.1.95 the CRD (and Palette
// profiles) speak the operator-facing words — exclusive | shared (Kevin):
// the kernel parameter keeps its 0 | 1 values, so the agent maps and stages
// the numeric form everywhere (modprobe.d, cmdline mirror, ledger notes).
// The numeric spellings stay accepted for stored profiles that predate the
// CRD change — a re-decoded old profile must not fail, and the normalized
// staging content is byte-identical, so the 0.1.95 rollout re-stages
// nothing on clusters already holding netns_mode. Anything else fails
// loudly instead of staging an option the module would reject at load.
func netnsModeCanonical(v string) (string, error) {
	t := strings.TrimSpace(v)
	if t == "" {
		return "", nil
	}
	switch strings.ToLower(t) {
	case "exclusive":
		return "0", nil
	case "shared":
		return "1", nil
	}
	if n := normNetnsMode(t); n == "0" || n == "1" {
		return n, nil
	}
	return "", fmt.Errorf("unsupported rdmaNetnsMode %q (use \"exclusive\" or \"shared\")", t)
}

// stepNotConfiguredYet marks provision-side package steps deferred to v0.2;
// they are Done (skipped) so the vanilla end-to-end loop stays green.

// stepAptPackages installs the DOCA host packages configured in the profile,
// deliberately with NO Mellanox-hardware gate: the host userspace is useful
// without NICs and lab nodes install it too, matching the bash script. The
// deb bundle, when configured, is installed first (it bootstraps the NVIDIA
// apt repository), then the named packages via apt. Detection is dpkg state,
// so the step is idempotent and only the missing pieces are installed.
// kernelRelease returns the host's uname -r, cached for the process
// lifetime: a nodeprep never crosses a kernel change without a reboot, and
// a reboot re-verifies the boot before any step advances.
func (a *Agent) kernelRelease(env []string) (string, error) {
	if a.krelKnown {
		return a.krel, nil
	}
	out, err := a.hostExec(env, 30*time.Second, "uname", "-r")
	if err != nil {
		return "", err
	}
	a.krel, a.krelKnown = strings.TrimSpace(out), true
	return a.krel, nil
}

// expandPkg expands the one supported shell-style placeholder in profile
// package names — $(uname -r), e.g. linux-headers-$(uname -r) — from the
// host kernel release. The agent execs argv arrays, never a shell, so any
// other shell expression cannot work and is refused here rather than
// handed to apt as literal text (found live: apt exit 100 on
// "linux-headers-$(uname -r)" before expansion existed).
func expandPkg(pkg, krel string) (string, error) {
	out := strings.ReplaceAll(pkg, "$(uname -r)", krel)
	if strings.ContainsAny(out, "$`") {
		return "", fmt.Errorf("unsupported shell expression (only $(uname -r) is expanded)")
	}
	return out, nil
}

// stepAptPackages is the compound software step: DOCA package installs, the
// ib_core netns_mode staging (0.1.75) and the grub cmdline staging (0.1.78)
// all run here and share ONE reboot — the standalone steps each ran after
// aptPackages, where the DOCA halt stopped the pass before they could run,
// and each then armed its own reboot on the next boot: a whole extra boot
// per fresh node, twice (spcx live walks). Kevin: "all three need to have
// had the chance to run without preempting the other." Since 0.1.90 a
// staged netns_mode is also mirrored onto the kernel cmdline (the SR-IOV
// Network Operator checks only the ib_core.netns_mode parameter; see the
// comment at the mirror above).
func stepAptPackages(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	fw := profile.Spec.Firmware
	hb := profile.Spec.HostBoot
	hasPkgs := fw.DOCA.Deb != "" || len(fw.DOCA.Packages) > 0
	grubWant := grubWantParams(profile)
	// Resolve the profile's rdmaNetnsMode to the kernel's numeric form once
	// (exclusive|shared → 0|1, 0.1.95); every consumer below — modprobe.d,
	// cmdline mirror, reboot message, ledger note — speaks the numeric form.
	netnsMode, err := netnsModeCanonical(hb.RDMANetnsMode)
	if err != nil {
		return v1alpha1.StepFailed, "ib_core netns_mode: " + err.Error()
	}
	// Mirror a staged ib_core netns_mode onto the kernel cmdline (Kevin,
	// dsx-nwo-267 reboot loop): the SR-IOV Network Operator checks ONLY the
	// ib_core.netns_mode parameter — a modprobe.d-only configuration reads
	// as unset, the operator's own attempt to set the parameter fails on
	// Ubuntu, and the node reboots in a loop. The kernel param is the
	// stronger carrier anyway: it applies however early ib_core loads,
	// initramfs included, so the dropin and the modprobe.d file say the
	// same thing in both load paths.
	if netnsMode != "" {
		grubWant = appendUnique(grubWant, "ib_core.netns_mode="+netnsMode)
	}
	grubMissing, grubNotRunning := grubParamsStatus(a, grubWant)
	// An enabled devicePassthrough section with iommuPassthrough=false must
	// actively remove iommu=pt from the effective cmdline, even when it is
	// not one of the wanted parameters (it may come from /etc/default/grub or
	// an older nodeprep drop-in). The drop-in strips the exact token; a
	// reboot is needed only when the running kernel still carries it.
	var grubRemove []string
	if profile.Spec.DevicePassthrough.SuppressIOMMUPassthrough() {
		grubRemove = []string{"iommu=pt"}
	}
	dropinStale := false
	if len(grubRemove) > 0 {
		path := filepath.Join(a.hostEtcDir(), "default/grub.d/90-nodeprep.cfg")
		desiredDropin := renderGrubDropin(grubWant, grubRemove)
		currentDropin, dropinErr := os.ReadFile(path)
		dropinStale = dropinErr != nil || string(currentDropin) != desiredDropin
	}
	removeRunning := false
	for _, r := range grubRemove {
		if grubParamInCmdline(r) {
			removeRunning = true
		}
	}
	needGrubWrite := len(grubMissing) > 0 || (len(grubRemove) > 0 && dropinStale)
	if !hasPkgs && netnsMode == "" && len(grubWant) == 0 && !needGrubWrite && !removeRunning {
		return v1alpha1.StepDone, "skipped: no DOCA deb or packages, rdmaNetnsMode or hostBoot parameters configured"
	}
	if !a.mutationsAllowed(profile) {
		blocked := "package/modprobe changes"
		if len(grubMissing) > 0 {
			blocked += " and grub cmdline (" + strings.Join(grubMissing, " ") + ")"
		}
		if len(grubRemove) > 0 && (dropinStale || removeRunning) {
			blocked += " and grub cmdline removal (" + strings.Join(grubRemove, " ") + ")"
		}
		return v1alpha1.StepBlocked, blocked + " require -host-mutations and policy.hostMutations"
	}
	env := append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	ibRefresh, err := a.stageIbCoreNetns(netnsMode)
	if err != nil {
		return v1alpha1.StepFailed, "ib_core netns_mode: " + err.Error()
	}

	// The deb must already be on the host: the downloads step fetches it
	// into the spcx cache during the same stage (it runs first).
	debHostPath := ""
	if fw.DOCA.Deb != "" {
		debHostPath = strings.TrimPrefix(filepath.Join(a.spcxDir(), fw.DOCA.Deb), "/host")
		if _, err := os.Stat(filepath.Join(a.spcxDir(), fw.DOCA.Deb)); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("DOCA deb %s missing from %s; configure firmware.source so the downloads step fetches it first", fw.DOCA.Deb, a.spcxDir())
		}
	}

	// Package names may reference the running kernel (the DOCA/DKMS build
	// needs the matching headers): expand $(uname -r) before detect or
	// install touches them.
	krel, err := a.kernelRelease(env)
	if err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("reading kernel release for package expansion: %v", err)
	}
	pkgs := make([]string, 0, len(fw.DOCA.Packages))
	for _, p := range fw.DOCA.Packages {
		x, err := expandPkg(p, krel)
		if err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("package %q: %v", p, err)
		}
		pkgs = append(pkgs, x)
	}

	debNeeded := false
	debPkg := ""
	if fw.DOCA.Deb != "" {
		out, err := a.hostExec(nil, 2*time.Minute, "dpkg-deb", "-f", debHostPath, "Package")
		if err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("cannot read package name from %s: %v", fw.DOCA.Deb, err)
		}
		debPkg = strings.TrimSpace(out)
		debNeeded = !a.pkgInstalled(env, debPkg)
	}
	missing := []string{}
	for _, p := range pkgs {
		if !a.pkgInstalled(env, p) {
			missing = append(missing, p)
		}
	}
	pkgWork := false
	docaReboot := false
	held := []string{}
	if debNeeded || len(missing) > 0 {
		pkgWork = true
		docaReboot = debNeeded || slices.Contains(missing, "doca-all")

		// An interrupted earlier install leaves packages "unpacked" and apt
		// refusing to proceed ("E: dpkg was interrupted, you must manually run
		// 'dpkg --configure -a'"). Our own reboot protocol can create that
		// state — a pre-checkpoint reboot firing while dpkg ran (found live on
		// bl-r1-c2-02, 0.1.38: doca-all left mid-configure, every retry exit
		// 100). Finish the outstanding configuration first; idempotent and a
		// fast no-op on a clean state.
		if _, err := a.heavyHostExec(env, 30*time.Minute, "dpkg", "--configure", "-a"); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("dpkg --configure -a: %v", err)
		}

		if debNeeded {
			if _, err := a.heavyHostExec(env, 15*time.Minute, "dpkg", "--install", debHostPath); err != nil {
				return v1alpha1.StepFailed, fmt.Sprintf("dpkg --install %s: %v", fw.DOCA.Deb, err)
			}
		}
		if len(missing) > 0 {
			if fw.DOCA.Deb != "" {
				// the bundle deb bootstrapped the NVIDIA apt repository; refresh
				if _, err := a.heavyHostExec(env, 10*time.Minute, "apt-get", "update"); err != nil {
					return v1alpha1.StepFailed, fmt.Sprintf("apt-get update: %v", err)
				}
			}
			args := append([]string{"install", "--yes"}, missing...)
			if _, err := a.heavyHostExec(env, 30*time.Minute, "apt-get", args...); err != nil {
				return v1alpha1.StepFailed, fmt.Sprintf("apt-get install %v: %v", missing, err)
			}
		}

		// Bash-faithful guard (v105 L325): hold the running kernel's versioned
		// headers after install so later kernel churn or autoremove cannot
		// remove them out from under the running kernel.
		for _, p := range missing {
			if !strings.HasPrefix(p, "linux-headers-") {
				continue
			}
			if _, err := a.hostExec(env, 2*time.Minute, "apt-mark", "hold", p); err != nil {
				return v1alpha1.StepFailed, fmt.Sprintf("apt-mark hold %s: %v", p, err)
			}
			held = append(held, p)
		}
	}

	// --- the folded config tails, in Kevin's order: ib_core's initramfs
	// refresh, then the grub dropin + update-grub. Both run even when the
	// packages were already installed — a crashed pass (or an agent restart
	// that lost the in-memory reboot request) still converges here.
	if ibRefresh {
		// The refresh runs after the installs so the snapshot also carries
		// the new packages' modules; the module reload needs no reboot
		// request of its own — the reboot decision below covers it.
		if err := a.refreshIbCoreInitramfs(env); err != nil {
			return v1alpha1.StepFailed, "ib_core netns_mode staged but " + err.Error()
		}
	}
	if needGrubWrite {
		// Staged BEFORE the reboot decision below: a fresh node's first
		// reboot (the DOCA halt or the grub-change request) must already
		// carry every managed parameter, including devicePassthrough's
		// iommu=pt. The same write removes iommu=pt when the profile forbids
		// it.
		if err := a.stageGrubDropin(grubWant, grubRemove); err != nil {
			return v1alpha1.StepFailed, err.Error()
		}
	}

	// Removing iommu=pt from a node that was Ready before this re-walk needs
	// a reboot. Serialize those reboots: the controller admits one annotated
	// NodePrep at a time through RebootAdmitted, so a fleet-wide profile
	// change cannot reboot every worker at once.
	if removeRunning && np != nil && np.Annotations[v1alpha1.ReadyRebootAnnotation] != "" &&
		k8sutil.ConditionStatus(np.Status.Conditions, v1alpha1.ConditionRebootAdmitted) != "True" {
		return v1alpha1.StepBlocked, "iommu=pt removal is staged, but this node was Ready before the re-walk; waiting for the one-at-a-time reboot window (RebootAdmitted)"
	}

	// The admitted Ready-origin node drains gracefully before the reboot:
	// cordon, evict controlled pods, and hold the window until the node is
	// empty (or policy.drainTimeout expires). The controller enforces
	// policy.rebootDelay between one node's completed reboot and the next
	// node's admission.
	drainNote := ""
	if removeRunning && np != nil && np.Annotations[v1alpha1.ReadyRebootAnnotation] != "" {
		if a.drainFn == nil {
			return v1alpha1.StepBlocked, "serialized reboot drain is not configured"
		}
		done, drainMsg, err := a.drainFn(context.Background(), np, profile)
		if err != nil {
			return v1alpha1.StepBlocked, "node drain before serialized reboot: " + err.Error()
		}
		if !done {
			return v1alpha1.StepBlocked, drainMsg
		}
		drainNote = drainMsg
	}

	// --- ONE reboot decision for everything this step staged (Kevin: "any
	// of them can stage a reboot at the end of that stage"). The DOCA
	// install halts the pass now (bash v105 L353, requestRebootHalt 0.1.66);
	// a config-only change (grub cmdline, ib_core netns) rides the quiet
	// checkpoint, held at the stage boundary until the boot lands. The grub
	// case also fires when the dropin was arranged earlier but the kernel
	// has not booted with the parameters yet — an agent restart loses the
	// in-memory request, and without this the walk would advance with
	// hugepages/IOMMU applying only at some natural reboot.
	removalReboot := removeRunning
	switch {
	case docaReboot:
		riders := []string{}
		if len(grubMissing) > 0 || len(grubNotRunning) > 0 {
			riders = append(riders, "grub cmdline")
		}
		if ibRefresh {
			riders = append(riders, "ib_core netns_mode")
		}
		if removalReboot {
			riders = append(riders, "iommu=pt removal")
		}
		msg := "DOCA host software installed; reboot loads the OFED driver stack"
		if len(riders) > 0 {
			msg += "; the same boot applies " + strings.Join(riders, " and ")
		}
		a.requestRebootHalt(v1alpha1.RebootDocaInstalled, msg, "")
	case len(grubMissing) > 0 || len(grubNotRunning) > 0:
		staged := append(append([]string{}, grubMissing...), grubNotRunning...)
		msg := fmt.Sprintf("grub cmdline updated (%s); reboot required to apply", strings.Join(staged, " "))
		if ibRefresh {
			msg += "; ib_core netns_mode reloads at the same boot"
		}
		if removalReboot {
			msg += "; iommu=pt removed from the cmdline"
		}
		a.requestRebootBg(v1alpha1.RebootGrubChanged, msg, "")
	case ibRefresh:
		msg := fmt.Sprintf("ib_core netns_mode=%s staged; reboot required to reload ib_core", netnsMode)
		if removalReboot {
			msg += "; iommu=pt removed from the cmdline"
		}
		a.requestRebootBg(v1alpha1.RebootIbCoreNetns, msg, "")
	case removalReboot:
		a.requestRebootBg(v1alpha1.RebootGrubChanged,
			"iommu=pt removed from the managed grub cmdline; reboot required to apply", "")
	}

	// --- ledger message: what ran, what it rides ---
	notes := []string{}
	if pkgWork {
		pkgParts := []string{}
		if debNeeded {
			pkgParts = append(pkgParts, "deb "+fw.DOCA.Deb+" ("+debPkg+")")
		}
		if len(missing) > 0 {
			pkgParts = append(pkgParts, "packages "+strings.Join(missing, ","))
		}
		if len(held) > 0 {
			pkgParts = append(pkgParts, "held "+strings.Join(held, ","))
		}
		notes = append(notes, "installed "+strings.Join(pkgParts, " and "))
	} else if hasPkgs {
		notes = append(notes, "DOCA packages already installed (dpkg state clean)")
	} else {
		notes = append(notes, "no DOCA packages configured")
	}
	if ibRefresh {
		notes = append(notes, ibCoreNetnsNote(netnsMode))
	}
	if len(grubMissing) > 0 {
		notes = append(notes, fmt.Sprintf("grub 90-nodeprep.cfg written (%s), update-grub ran", strings.Join(grubMissing, " ")))
	} else if len(grubNotRunning) > 0 {
		notes = append(notes, fmt.Sprintf("grub 90-nodeprep.cfg already arranged (%s); reboot applies it", strings.Join(grubNotRunning, " ")))
	} else if len(grubWant) > 0 {
		notes = append(notes, fmt.Sprintf("kernel cmdline has required parameters (%s)", strings.Join(grubWant, " ")))
	}
	if len(grubRemove) > 0 {
		switch {
		case needGrubWrite:
			notes = append(notes, "iommu=pt removed from the managed grub cmdline")
		case removeRunning:
			notes = append(notes, "iommu=pt removal staged; reboot pending")
		default:
			notes = append(notes, "iommu=pt absent from the managed grub cmdline")
		}
	}
	if drainNote != "" {
		notes = append(notes, drainNote)
	}
	return v1alpha1.StepDone, strings.Join(notes, "; ")
}

// stepLldpdConfig implements bash v105 L363-368: write the rcp LLDPD config
// (/etc/lldpd.d/rcp-lldpd.conf, 0644) and enable lldpd. The bash relies on
// lldpd's package postinst having started it; here a (re)written config is
// followed by a restart so it takes effect without waiting for a boot.
// lldpd itself must come from the profile's package list — a missing unit
// fails the step with that pointer rather than being silently skipped.
func stepLldpdConfig(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	conf := "configure system hostname .\nconfigure lldp portidsubtype ifname\n"
	dir := filepath.Join(a.hostEtcDir(), "lldpd.d")
	path := filepath.Join(dir, "rcp-lldpd.conf")
	env := os.Environ()

	needWrite := true
	if b, err := os.ReadFile(path); err == nil && string(b) == conf {
		if fi, statErr := os.Stat(path); statErr == nil && fi.Mode().Perm() == 0o644 {
			needWrite = false
		}
	}
	_, enableErr := a.hostExec(env, 30*time.Second, "systemctl", "is-enabled", "--quiet", "lldpd")
	needEnable := enableErr != nil

	if !needWrite && !needEnable {
		return v1alpha1.StepDone, "lldpd configured (unchanged)"
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "lldpd config requires -host-mutations and policy.hostMutations"
	}
	if needWrite {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("writing %s: %v", path, err)
		}
	}
	if needEnable {
		if _, err := a.hostExec(env, 30*time.Second, "systemctl", "enable", "lldpd"); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("enabling lldpd (is lldpd in firmware.doca.packages?): %v", err)
		}
	}
	if needWrite {
		// lldpcli consumes /etc/lldpd.d at service start; restart so the new
		// config applies now, not only at the next boot.
		if _, err := a.hostExec(env, 2*time.Minute, "systemctl", "restart", "lldpd"); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("restarting lldpd to apply the config: %v", err)
		}
	}
	if !needWrite {
		return v1alpha1.StepDone, "lldpd enabled"
	}
	return v1alpha1.StepDone, "rcp-lldpd.conf written, lldpd enabled"
}

// stepRshimService implements bash v105 L452-460: rshim enabled and running
// (daemon-reload → enable → restart → verify active), so the BlueField
// flash path in the next stage finds a live rshim. An already-enabled,
// already-active service is left untouched (the bash restarts unconditionally
// every run; the controller's steps are detect-first and idempotent). A node
// without the unit — mft not in the package list, or no rshim in the image —
// skips honestly: there is nothing to enable.
// systemctlUnitMissing reports whether systemd's combined output says the
// queried unit does not exist. The wording varies by subcommand and release:
// "Failed to query unit: Unit file X.service does not exist." (is-enabled,
// newer systemd), "Failed to enable unit: Unit file X.service does not
// exist." (enable), the older "No such file or directory", and bare
// "not-found" from list-unit-files style probes. Found live on DSX Air
// (0.1.64): matching only the older "No such file" wording let a
// BlueField-less host fall through to `enable`, whose different wording
// failed the step — the DSX Air fleet has no rshim anywhere (emulated
// ConnectX-7), the first host without the unit where the step ran.
func systemctlUnitMissing(out string) bool {
	return strings.Contains(out, "does not exist") ||
		strings.Contains(out, "No such file") ||
		strings.Contains(out, "not-found") ||
		strings.Contains(out, "not found")
}

func stepRshimService(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	env := os.Environ()
	out, err := a.hostExec(env, 30*time.Second, "systemctl", "is-enabled", "rshim")
	// The unit-missing skip keys on systemd's own wording, which varies by
	// invocation: `is-enabled` prints "Failed to query unit: Unit file
	// rshim.service does not exist." (or the older "No such file or
	// directory"), `enable` prints "Failed to enable unit: Unit file
	// rshim.service does not exist.", and `systemctl cat`-style probes
	// return "not-found" — all seen across the lab fleet and DSX Air
	// (0.1.64: the `is-enabled` "No such file" probe alone let a
	// unit-less host fall through to the enable call, whose "Failed to
	// enable unit" error then burned a retry). The enable failure below
	// re-checks the same wording so a unit that vanishes mid-step also
	// lands here as a skip, not a Failed.
	if err != nil && systemctlUnitMissing(out) {
		return v1alpha1.StepDone, "skipped: rshim unit not present (install mft via firmware.doca.packages)"
	}
	enabled := err == nil && strings.TrimSpace(out) == "enabled"
	activeOut, activeErr := a.hostExec(env, 30*time.Second, "systemctl", "is-active", "rshim")
	active := activeErr == nil && strings.TrimSpace(activeOut) == "active"
	if enabled && active {
		return v1alpha1.StepDone, "rshim enabled and active (unchanged)"
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, fmt.Sprintf("rshim needs enable=%v restart=%v; requires -host-mutations and policy.hostMutations", !enabled, !active)
	}
	if _, err := a.hostExec(env, 30*time.Second, "systemctl", "daemon-reload"); err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("daemon-reload: %v", err)
	}
	if !enabled {
		if out, err := a.hostExec(env, 30*time.Second, "systemctl", "enable", "rshim"); err != nil {
			if systemctlUnitMissing(out) {
				return v1alpha1.StepDone, "skipped: rshim unit not present (install mft via firmware.doca.packages)"
			}
			return v1alpha1.StepFailed, fmt.Sprintf("enabling rshim: %v", err)
		}
	}
	if _, err := a.hostExec(env, 2*time.Minute, "systemctl", "restart", "rshim"); err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("restarting rshim: %v", err)
	}
	// The bash sleeps 10s then greps status; poll instead, bounded.
	for i := 0; i < 10; i++ {
		out, err := a.hostExec(env, 30*time.Second, "systemctl", "is-active", "rshim")
		if err == nil && strings.TrimSpace(out) == "active" {
			return v1alpha1.StepDone, "rshim enabled and active"
		}
		time.Sleep(2 * time.Second)
	}
	return v1alpha1.StepFailed, fmt.Sprintf("rshim not active 20s after restart: %s", strings.TrimSpace(activeOut))
}

// stepAptUpgrade implements the bash APT_UPDATE gate (nodeprep-v105.sh
// fn_init_sw_stage): bring package lists current, then upgrade the system
// with conffiles preserved on conflict. Runs before the DOCA packages step
// (the bash upgrades first too). apt work is heavy — host systemd unit —
// and NEEDRESTART_MODE=l keeps services from restarting mid-prep. Detection
// is the upgrade simulation after the list refresh: nothing upgradable
// reads as already current, so re-runs are cheap.
func stepAptUpgrade(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !profile.Spec.Firmware.AptUpgrade {
		return v1alpha1.StepDone, "skipped by policy (firmware.aptUpgrade=false)"
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "apt upgrade requires -host-mutations and policy.hostMutations"
	}
	env := append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=l")
	if _, err := a.heavyHostExec(env, 10*time.Minute, "apt-get", "update"); err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("apt-get update: %v", err)
	}
	sim, err := a.hostExec(env, 5*time.Minute, "apt-get", "-s", "upgrade")
	if err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("apt-get -s upgrade: %v", err)
	}
	upgradable := parseUpgradableCount(sim)
	if upgradable == 0 {
		return v1alpha1.StepDone, "apt update completed; 0 packages upgradable"
	}
	if _, err := a.heavyHostExec(env, 60*time.Minute, "apt-get", "upgrade", "--yes", "--quiet",
		"-o", "Dpkg::Options::=--force-confold"); err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("apt-get upgrade (%d packages): %v", upgradable, err)
	}
	return v1alpha1.StepDone, fmt.Sprintf("apt update + upgrade completed (%d packages upgraded)", upgradable)
}

// parseUpgradableCount reads "N upgraded" from apt-get's plan summary.
func parseUpgradableCount(simOut string) int {
	for _, ln := range strings.Split(simOut, "\n") {
		if i := strings.Index(ln, " upgraded"); i > 0 {
			f := strings.Fields(strings.TrimSpace(ln[:i]))
			if len(f) > 0 {
				if n, err := strconv.Atoi(f[len(f)-1]); err == nil {
					return n
				}
			}
		}
	}
	return 0
}

// stepNeedsMFT is the shared shape of the hardware steps that require host
// tooling (bfb-install, mlxconfig, mlnx_qos, mlxreg): Done without Mellanox
// hardware, Blocked with it unless mutations are enabled — and in v0.1 even
// then they defer to v0.2 rather than half-run a flash.
func stepNeedsMFT(tool, what string) func(*Agent, *v1alpha1.NodePrep, *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	return func(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
		if !a.hasMellanox() {
			return v1alpha1.StepDone, "skipped: no Mellanox hardware present"
		}
		if _, err := findHostTool(tool); err != nil {
			return v1alpha1.StepBlocked, fmt.Sprintf("Mellanox hardware present but %s not found: %v", tool, err)
		}
		if !a.mutationsAllowed(profile) {
			return v1alpha1.StepBlocked, fmt.Sprintf("%s requires -host-mutations (detect-only run)", what)
		}
		return v1alpha1.StepBlocked, what + " lands in v0.2 with full Detect/Apply/Verify"
	}
}

// sriovNvStageAnnotation tracks, per Mellanox PF, where a NUM_OF_VFS
// change stands relative to the node's reboot count (0.1.51). The stage
// state machine lives in NodePrep metadata — not agent memory — because
// every reboot restarts the agent: 0.1.50's in-memory counter counted poll
// passes (the step re-runs every 5s while Blocked), reset on every boot,
// and as a result never capped anything — bl-r1-c2-06 reboot-cycled live.
const sriovNvStageAnnotation = "nodeprep.spectrocloud.com/sriov-nv-stage"

// sriovNvStage is one PF's position in the SR-IOV NV pipeline:
//   - staged: the mlxconfig step wrote the shadow value; its apply reboot
//     commits it (this firmware class commits a change on the boot after
//     the set — 0.1.46).
//   - load: committed; the ONE warm reboot that loads it has been
//     requested.
//   - cold: the warm load did not expose the VFs (sriov_totalvfs still
//     short); the walk halted its reboot cycle and ColdRebootRequired
//     asks the operator to power the node down and back up.
//
// Reboots is the node's Reboots.Total when the state was recorded — the
// clock that tells a later boot from a later poll pass.
type sriovNvStage struct {
	NV      int    `json:"nv"`
	Reboots int    `json:"reboots"`
	State   string `json:"state"`
}

const (
	sriovStateStaged = "staged"
	sriovStateLoad   = "load"
	sriovStateCold   = "cold"
)

// sriovStageParse decodes the annotation; absent or corrupt input yields
// an empty map (every stage untracked).
func sriovStageParse(v string) map[string]sriovNvStage {
	m := map[string]sriovNvStage{}
	if v == "" {
		return m
	}
	_ = json.Unmarshal([]byte(v), &m)
	return m
}

// setSriovStage records one PF's stage, merged over the other PFs'
// entries, and mirrors it into np.Annotations so the same pass and later
// passes read the value the API now holds.
func (a *Agent) setSriovStage(np *v1alpha1.NodePrep, pci string, st sriovNvStage) {
	m := sriovStageParse(np.Annotations[sriovNvStageAnnotation])
	m[pci] = st
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	if err := a.setAnnotation(np, sriovNvStageAnnotation, string(b)); err != nil {
		a.logf("sriov-nv-stage annotation update failed: %v", err)
	}
}

// clearSriovStage drops one PF's entry from the sriov-nv-stage annotation
// and mirrors the removal into np (the parse on the next pass must not
// resurrect it). A no-op — no API write — when the PF has no entry. The
// demand-satisfied paths of stepSriovNumVFs use it: an armed stage under a
// satisfied demand is either a landed load or a downward change deferred
// to the cold cycle, and a stale armed stage could fire a spurious warm
// load from a transient totalvfs read (0.1.58).
func (a *Agent) clearSriovStage(np *v1alpha1.NodePrep, pci string) {
	m := sriovStageParse(np.Annotations[sriovNvStageAnnotation])
	if _, ok := m[pci]; !ok {
		return
	}
	delete(m, pci)
	if len(m) == 0 {
		if err := a.removeAnnotation(context.Background(), sriovNvStageAnnotation); err != nil {
			a.logf("sriov-nv-stage annotation removal failed: %v", err)
			return
		}
		delete(np.Annotations, sriovNvStageAnnotation)
		return
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	if err := a.setAnnotation(np, sriovNvStageAnnotation, string(b)); err != nil {
		a.logf("sriov-nv-stage annotation update failed: %v", err)
	}
}

// sriovRewoundAnnotation marks that this walk has already been rewound to
// Configuring for an imported Finalizing state whose VF demand exceeded the
// committed NV (0.1.60). Once per NodePrep — the guard keeps a firmware
// that can never satisfy the demand (mlxconfig unable to write the count,
// a flash set that skips the PF) from ping-ponging Finalizing→Configuring
// every 5s poll: without it the walk would re-run mlxconfig, converge
// nothing, and rewind again forever.
const sriovRewoundAnnotation = "nodeprep.spectrocloud.com/sriov-rewound"

// maybeRewindImportedWalk applies the imported-walk rewind the sriovNumVFs
// step body requested this pass (a.sriovRewindRequested): it upserts the
// Configuring stage into the ledger as Pending and clears pending reboot
// requests, mirroring the profile-generation re-walk. It runs inside
// runStage BEFORE the ledger patch so the reset rides the same write as the
// pass's step results — a separate earlier patch would be clobbered by
// runStage's full-ledger write at the end of the pass. An imported walk's
// ledger holds only Finalizing entries (verified live on re-adopted
// bl-r1-c2-06), so the Configuring defs are ADDED, not just re-opened;
// ensureSteps adds a missing def as Pending at its own stage. The phase
// flip and guard annotation land after the ledger patch (in runStage); if
// any of those fail, the rewind simply re-fires next pass — the upsert is
// idempotent.
func (a *Agent) maybeRewindImportedWalk(np *v1alpha1.NodePrep, ledger []v1alpha1.StepStatus) ([]v1alpha1.StepStatus, bool) {
	if !a.sriovRewindRequested {
		return ledger, false
	}
	ledger = ensureSteps(ledger, stepsForStage(v1alpha1.PhaseConfiguring), v1alpha1.PhaseConfiguring)
	for i := range ledger {
		if ledger[i].Stage == v1alpha1.PhaseConfiguring && ledger[i].State != v1alpha1.StepPending {
			ledger[i] = v1alpha1.StepStatus{Name: ledger[i].Name, Stage: ledger[i].Stage, State: v1alpha1.StepPending}
		}
	}
	a.pendingReboot = nil // the re-walk raises fresh requests as it converges
	return ledger, true
}

// sriovChipKey groups the PCI functions of one physical device: strip the
// function suffix. 0000:49:00.0 and 0000:49:00.1 are two ports of one
// firmware chip — a reset on either reinitializes both (observed live: the
// sibling's VFs drop and its E-Switch re-enables with the reset's driver
// restart), so every FW-reset decision is per chip, not per PF.
func sriovChipKey(pci string) string {
	if i := strings.LastIndex(pci, "."); i >= 0 {
		return pci[:i]
	}
	return pci
}

// fwResetOncePerChip runs the firmware reset that makes the next warm
// reboot consume a pending SR-IOV NV change (0.1.59), at most once per
// physical chip per pass. Recipe validated live on the CX-4 Lx mezz
// (FW 14.32.1010): set NUM_OF_VFS, detach the VFs, `mlxfwreset --device
// <pci> reset --yes` (default level 3: driver restart + PCI reset), then
// the warm reboot loads the staged NUM_OF_VFS — where a warm reboot without
// the reset never does, and the reset alone never lands it either (the
// firmware samples NUM_OF_VFS at function init, not at FW reload; the
// reset consumes mlxconfig's pending-write latch so the boot's function
// init sees the new value). This is the Mellanox nic-configuration-
// operator's FW_RESET_AFTER_CONFIG_UPDATE flow (its ResetNicFirmware runs
// between the NV apply and the host reboot).
//
// The VFs are detached first: a reset with VFs attached silently reverts
// the staged NV on this firmware (flash rewound to the running config,
// observed live) — which would turn a pending escalation into silent
// convergence-with-drift. Detaching is bounded by the reboot that follows
// in this pipeline anyway; the walk recreates the VFs once totalvfs
// permits. The reset is best-effort: on any failure (tool missing, refused,
// timeout) the message says so and the walk falls through to the plain
// warm-load-then-cold ladder, which remains the ultimate backstop.
//
// Returns a message fragment for the ledger ("" when this chip was already
// reset in this pass), and never fails the calling step.
func (a *Agent) fwResetOncePerChip(np *v1alpha1.NodePrep, pci string) string {
	chip := sriovChipKey(pci)
	if a.fwResetChips == nil {
		a.fwResetChips = map[string]bool{}
	}
	if a.fwResetChips[chip] {
		return ""
	}
	a.fwResetChips[chip] = true
	if _, err := findHostTool("mlxfwreset"); err != nil {
		return fmt.Sprintf("firmware reset skipped on %s: %v", chip, err)
	}
	// Detach the VFs of every PF on the chip — the reset reinitializes
	// them all, and attached VFs revert the staging.
	for _, fn := range a.mellanoxFns {
		if fn.isVF || sriovChipKey(fn.pci) != chip {
			continue
		}
		base := "/sys/bus/pci/devices/" + fn.pci
		if got, err := readSysfsInt(base + "/sriov_numvfs"); err == nil && got > 0 {
			if err := a.writeSysfs(base+"/sriov_numvfs", "0\n"); err != nil {
				return fmt.Sprintf("firmware reset aborted on %s: detaching VFs on %s failed (%v) — a reset with VFs attached reverts the staged NV", chip, fn.pci, err)
			}
		}
	}
	out, err := a.hostExec(nil, 3*time.Minute, "mlxfwreset", "--device", pci, "reset", "--yes")
	if err != nil {
		return fmt.Sprintf("firmware reset failed on %s (%s): %v — falling back to the plain warm reboot", chip, strings.TrimSpace(out), err)
	}
	return fmt.Sprintf("mlxfwreset firmware reset performed on %s (driver restart + PCI reset) to arm the staged NV for the warm reboot", chip)
}

// sriovStageOutcome is what a sriov_totalvfs shortfall wants next, given
// the PF's stage and the node's reboot count.
type sriovStageOutcome int

const (
	sriovNeedsApply sriovStageOutcome = iota // NV does not satisfy the demand: the mlxconfig step's apply reboot lands it
	sriovStagedWait                          // staged; the apply reboot has not run yet: hold
	sriovWarmLoad                            // committed: request the one warm load reboot
	sriovWarmSpent                           // the warm load boot ran, sriov_totalvfs still short: halt cold
	sriovColdHold                            // halted; waiting for the operator's power cycle
	sriovColdSpent                           // a boot ran after the halt, sriov_totalvfs still short
)

// sriovTotalvfsOutcome advances the stage machine. The stage annotation is
// the clock: a state recorded at Reboots=R is stale once the node's boot
// counter passes R — one boot after staged commits the NV, one boot after
// the load request is the warm load attempt, and a boot after cold means
// the operator (or something else) rebooted a halted walk. The machine
// requests exactly one warm load reboot; from warmSpent on it never asks
// for another — only the operator's power cycle can move sriov_totalvfs
// (0.1.51, revisiting the 0.1.46 "warm reboots suffice" reading: warm
// loads work on some hardware and not on others, live on identical CX-4 Lx
// FW 14.32.1010). next is the stage to persist, nil when the outcome
// changes nothing.
func sriovTotalvfsOutcome(st sriovNvStage, want, reboots int) (sriovStageOutcome, *sriovNvStage) {
	if st.State == "" || st.NV < want {
		return sriovNeedsApply, nil
	}
	switch st.State {
	case sriovStateStaged:
		if reboots > st.Reboots {
			return sriovWarmLoad, &sriovNvStage{NV: st.NV, Reboots: reboots, State: sriovStateLoad}
		}
		return sriovStagedWait, nil
	case sriovStateLoad:
		if reboots > st.Reboots {
			return sriovWarmSpent, &sriovNvStage{NV: st.NV, Reboots: reboots, State: sriovStateCold}
		}
		return sriovWarmLoad, nil
	case sriovStateCold:
		if reboots > st.Reboots {
			return sriovColdSpent, nil
		}
		return sriovColdHold, nil
	}
	return sriovNeedsApply, nil
}

// totalvfsAdvice explains a running firmware that exposes less SR-IOV than
// the profile wants while the committed NV does not yet satisfy the
// demand — i.e. the mlxconfig step still owes the apply. capMissing adapts
// the wording for a PF with no SR-IOV PCIe capability at all.
func (a *Agent) totalvfsAdvice(nic pciDevice, want int, capMissing bool) string {
	if _, err := findHostTool("mlxconfig"); err != nil {
		return "the mlxconfig step raises NUM_OF_VFS and its apply reboot lands it"
	}
	vals, err := a.mlxconfigGetAll(nic.pci)
	if err != nil {
		return fmt.Sprintf("mlxconfig query failed (%v); the mlxconfig step raises NUM_OF_VFS and its apply reboot lands it", err)
	}
	if capMissing {
		return fmt.Sprintf("firmware NV carries NUM_OF_VFS=%s; the mlxconfig step raises it to %d, and the apply reboot plus NV load expose the SR-IOV PCIe capability", vals["NUM_OF_VFS"], want)
	}
	return fmt.Sprintf("firmware NV carries NUM_OF_VFS=%s; the mlxconfig step raises it to %d and its apply reboot lands it", vals["NUM_OF_VFS"], want)
}

// setSriovColdReboot maintains the ColdRebootRequired condition (0.1.51):
// True from the moment the warm load attempt is spent, False again as soon
// as no PF is cold-halted. Patches (and warns) only on a transition —
// SetCondition no-ops when status, reason and message are unchanged, so
// the 5s poll does not churn the NodePrep.
func (a *Agent) setSriovColdReboot(np *v1alpha1.NodePrep, active bool, msg string) {
	status, reason := "False", v1alpha1.ReasonVerified
	if active {
		status, reason = "True", v1alpha1.ReasonStepsBlocked
	}
	conds := np.Status.Conditions
	if k8sutil.SetCondition(&conds, v1alpha1.ConditionColdRebootRequired, status, reason, msg, 0) {
		np.Status.Conditions = conds
		if err := a.patchStatus(context.Background(), map[string]interface{}{"conditions": conds}); err != nil {
			a.logf("ColdRebootRequired condition patch failed: %v", err)
		}
		if active {
			a.emit(context.Background(), corev1.EventTypeWarning, "ColdRebootRequired", msg)
		}
	}
}

// blockedSriovShort reports the Blocked state for a PF whose running
// firmware exposes fewer VFs than the profile wants — sriov_totalvfs short,
// or no SR-IOV PCIe capability at all (capMissing, total 0). It advances
// the sriov-nv-stage machine: holds while the apply reboot is pending,
// requests the single warm load reboot on the one boot where that is right,
// and from warmSpent on halts the reboot cycle for good (0.1.51). The
// first bool is the PF's cold-halt state — the CALLER maintains the
// ColdRebootRequired condition once per pass, so two PFs in one walk cannot
// flip it against each other (found live: PF .0 halted cold while PF .1,
// never processed in the same pass, anchored its own warm attempt and
// re-armed the reboot). The second bool is the sriovNeedsApply outcome: no
// stage is armed and the committed NV itself is below the demand — the
// raise is the mlxconfig step's to do (0.1.60's imported-walk rewind keys
// on exactly that).
func (a *Agent) blockedSriovShort(np *v1alpha1.NodePrep, nic pciDevice, want, total int, capMissing bool) (string, bool, bool) {
	shortOf := fmt.Sprintf("sriov_totalvfs=%d", total)
	if capMissing {
		shortOf = "no SR-IOV PCIe capability (no sriov_numvfs/sriov_totalvfs in sysfs)"
	}
	st := sriovStageParse(np.Annotations[sriovNvStageAnnotation])[nic.pci]
	anchored := false
	if st.State == "" || st.NV < want {
		// No usable stage. One mlxconfig query distinguishes "the
		// mlxconfig step has not applied a satisfying NUM_OF_VFS yet"
		// (NV < want — its apply reboot lands it) from "the value is
		// already committed but was never loaded" (factory or
		// out-of-band — anchor a warm load attempt here).
		if vals, err := a.mlxconfigGetAll(nic.pci); err == nil {
			if nvN, err := strconv.Atoi(vals["NUM_OF_VFS"]); err == nil && nvN >= want {
				st = sriovNvStage{NV: nvN, Reboots: np.Status.Reboots.Total, State: sriovStateLoad}
				a.setSriovStage(np, nic.pci, st)
				anchored = true
			}
		}
	}
	out, next := sriovTotalvfsOutcome(st, want, np.Status.Reboots.Total)
	if next != nil {
		a.setSriovStage(np, nic.pci, *next)
	}
	if out == sriovWarmSpent || out == sriovColdHold || out == sriovColdSpent {
		// A cold halt voids any pending warm-load request this pass (or a
		// stale earlier one) recorded: firing it would reboot a node that
		// must now wait for a manual power cycle (0.1.52; 0.1.51 issued
		// that second reboot live on bl-r1-c2-06 from a request recorded
		// against a stale reboot count).
		a.dropPendingReboots(v1alpha1.RebootMlxConfigApplied, nic.pci)
	}
	switch out {
	case sriovStagedWait:
		msg := fmt.Sprintf("%s: NUM_OF_VFS=%d staged in firmware NV; the mlxconfig apply reboot commits it — holding until that reboot lands (%s)", nic.pci, st.NV, shortOf)
		if !a.allowReboot {
			msg += " (reboots are disabled: the agent runs without -allow-reboot, so this needs a manual reboot)"
		}
		return msg, false, false
	case sriovWarmLoad:
		// Arm the pending NV for this warm reboot: the mlxfwreset firmware
		// reset between the NV apply and the reboot is what makes the warm
		// boot consume the change on firmware that otherwise loads SR-IOV
		// NV only at a real power cycle (0.1.59, validated live on the
		// CX-4 Lx mezz). It runs only on the pass that issues the load
		// fresh — the staged→load transition, or the anchor pass above —
		// never on the steady-state passes that merely re-record the
		// request while the reboot is pending (those would otherwise
		// bounce the driver every poll). Best-effort — on failure the
		// plain warm reboot runs anyway and the cold ladder stays as the
		// backstop.
		var fwMsg string
		if anchored || next != nil {
			if m := a.fwResetOncePerChip(np, nic.pci); m != "" {
				fwMsg = m + "; "
			}
		}
		a.requestRebootBg(v1alpha1.RebootMlxConfigApplied,
			fmt.Sprintf("%s: NUM_OF_VFS=%d is committed but the running firmware still exposes %s — requesting the one warm reboot that loads SR-IOV NV (if it does not land, the next step is a cold power cycle, not another reboot)", nic.pci, st.NV, shortOf), nic.pci)
		return fmt.Sprintf("%s: firmware NV carries NUM_OF_VFS=%d but the running firmware still exposes %s — %sthe one warm load reboot is requested; if the count is still short after it, the walk halts and a cold power cycle is required", nic.pci, st.NV, shortOf, fwMsg), false, false
	case sriovWarmSpent:
		return fmt.Sprintf("%s: firmware NV carries NUM_OF_VFS=%d and the warm reboot did not expose it (%s): this firmware loads SR-IOV NV changes only on a cold power cycle — power the node down and back up (MAAS/IPMI power-off, then on; a warm reboot is not enough). The reboot cycle is halted; the walk resumes automatically after the power cycle", nic.pci, st.NV, shortOf), true, false
	case sriovColdHold:
		return fmt.Sprintf("%s: firmware NV carries NUM_OF_VFS=%d but the running firmware still exposes %s — waiting for the cold power cycle asked for in the ColdRebootRequired condition; no further reboots will be issued", nic.pci, st.NV, shortOf), true, false
	case sriovColdSpent:
		return fmt.Sprintf("%s: %s is still below the %d VFs the profile wants even though a boot has run since the cold-reboot halt: if the full power cycle has not happened yet (a warm reboot does not count), power the node down and back up; if it has, this firmware image clamps the VF count below the demand and the profile's numVFs must be lowered until sriov_totalvfs converges", nic.pci, shortOf, want), true, false
	}
	// sriovNeedsApply
	return fmt.Sprintf("%s: profile wants %d VFs but the running firmware exposes %s: %s", nic.pci, want, shortOf, a.totalvfsAdvice(nic, want, capMissing)), false, true
}

// stepSriovNumVFs converges every Mellanox function's sriov_numvfs onto the
// profile value (east-west count on the rail-mapped functions, north-south
// on DPUs, 0 elsewhere — 0 = none at the OS level). A count change tears
// down first (the kernel rejects N→M while VFs exist), then writes the
// target, then waits for the count to settle. The firmware ceiling
// (sriov_totalvfs, raised by the mlxconfig step's NUM_OF_VFS) gates the
// write: too low is a Blocked run through blockedSriovShort's sriov-nv-stage
// machine — hold while the apply reboot is pending, one warm load reboot,
// then a cold halt with ColdRebootRequired (0.1.51). A function with no
// SR-IOV PCIe capability at all (no sriov_numvfs in sysfs — firmware did
// not expose VFs at power-on, found live on a Supermicro LOM, FW
// 14.32.1010) converges when the profile wants 0 and runs the same machine
// otherwise.
//
// A DOWNWARD profile change is never blocking (0.1.58): the kernel creates
// exactly the requested count under a higher firmware ceiling, so the walk
// converges and only warns that the committed NUM_OF_VFS itself moves down
// solely on a cold power cycle. The demand-satisfied PF's stage entry is
// cleared either way — an armed stage under a satisfied demand is moot (a
// landed load, or a downward change deferred to the cold cycle), and a
// stale one could fire a spurious warm load from a transient totalvfs
// read.
func stepSriovNumVFs(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !a.hasMellanox() {
		return v1alpha1.StepDone, "skipped: no Mellanox hardware present"
	}
	changed := []string{}
	var blockedMsgs []string
	var converged []string
	var down []string
	var flipped []string
	coldAny := false
	needsApplyAny := false
	a.fwResetChips = map[string]bool{} // the per-pass chip dedup of fwResetOncePerChip
	for _, nic := range a.mellanoxFns {
		if nic.rail == "dpu" && !profile.Spec.NorthSouth.OffloadEngine {
			// offloadEngine=false leaves DPUs alone — a mere zero count
			// would tear down VFs a previous profile created.
			continue
		}
		want := vfCountFor(profile, nic)
		base := "/sys/bus/pci/devices/" + nic.pci
		got, err := readSysfsInt(base + "/sriov_numvfs")
		if err != nil {
			// No SR-IOV PCIe capability (firmware exposed no VFs at
			// power-on, found live on a Supermicro LOM, FW 14.32.1010).
			// Wanting 0 is already converged; wanting more runs the same
			// stage machine as a short sriov_totalvfs — the capability
			// itself only appears when the firmware loads the NV config,
			// so committed-but-not-loaded halts on the same cold cycle.
			if want == 0 {
				continue
			}
			if !a.mutationsAllowed(profile) {
				return v1alpha1.StepBlocked, fmt.Sprintf("%s: profile wants %d VFs but the firmware exposes no SR-IOV PCIe capability (no sriov_numvfs in sysfs); %s", nic.pci, want, a.totalvfsAdvice(nic, want, true))
			}
			msg, cold, needsApply := a.blockedSriovShort(np, nic, want, 0, true)
			coldAny = coldAny || cold
			needsApplyAny = needsApplyAny || needsApply
			blockedMsgs = append(blockedMsgs, msg)
			continue
		}
		// The loaded ceiling doubles as the downsize signal: above the
		// demand it means the committed NV still carries the older, higher
		// count (0.1.58).
		total, terr := readSysfsInt(base + "/sriov_totalvfs")
		// fn_set_vfs's eswitch block (bash L625-633): under a switchdev
		// profile with an east-west VF demand on it, a ConnectX-class
		// function still in legacy eswitch is flipped BEFORE the VF count
		// lands — VFs created under legacy carry the wrong switching model
		// and the OVS rail bridges cannot steer them (0.1.68). The bash
		// sequence: sriov_numvfs to 0, eswitch mode legacy, flow_steering
		// mode hmfs, eswitch mode switchdev. The block is skipped when
		// devlink already reports switchdev (the post-boot steady state);
		// runtime eswitch state resets to legacy at every boot, so the
		// boot-transient re-open (sriovNumVFs in the re-open list) re-runs
		// this step and the flip re-fires with vfGuids re-opened behind it.
		if switchdevFlip(profile, nic) {
			mode, merr := a.eswitchMode(nic.pci)
			if merr != nil {
				// Transient (device re-probing) or tooling missing — report
				// Blocked and retry rather than burn the attempt budget.
				blockedMsgs = append(blockedMsgs, fmt.Sprintf("%s: devlink eswitch mode query failed: %v", nic.pci, merr))
				continue
			}
			if mode == "legacy" {
				if !a.mutationsAllowed(profile) {
					blockedMsgs = append(blockedMsgs, fmt.Sprintf("%s: eswitch is legacy, profile wants switchdev (devlink flip needs -host-mutations)", nic.pci))
					continue
				}
				// bash L629-633: teardown to 0 first, then legacy → hmfs →
				// switchdev. A flip failure fails the step: the switchdev
				// scenario cannot proceed on a function the bridges cannot
				// steer, and the retry budget re-runs the idempotent block.
				if got > 0 {
					if err := a.writeSysfs(base+"/sriov_numvfs", "0\n"); err != nil {
						return v1alpha1.StepFailed, fmt.Sprintf("tearing down VFs on %s before the eswitch flip: %v", nic.pci, err)
					}
					got = 0
				}
				if err := a.setEswitchMode(nic.pci); err != nil {
					return v1alpha1.StepFailed, fmt.Sprintf("eswitch flip to switchdev on %s: %v", nic.pci, err)
				}
				flipped = append(flipped, nic.pci)
			}
		}
		if got == want {
			if want > 0 {
				converged = append(converged, fmt.Sprintf("%s=%d", nic.pci, got))
				if terr == nil && total > want {
					down = append(down, sriovDownsizeWarning(nic.pci, total, want))
				}
			}
			// Demand satisfied at the runtime count and covered by the
			// ceiling: any armed stage for this PF is moot — drop it.
			a.clearSriovStage(np, nic.pci)
			continue
		}
		if !a.mutationsAllowed(profile) {
			return v1alpha1.StepBlocked, fmt.Sprintf("%s has %d VFs, profile wants %d (write needs -host-mutations)", nic.pci, got, want)
		}
		if terr == nil && want > total {
			msg, cold, needsApply := a.blockedSriovShort(np, nic, want, total, false)
			coldAny = coldAny || cold
			needsApplyAny = needsApplyAny || needsApply
			blockedMsgs = append(blockedMsgs, msg)
			continue
		}
		if nic.netdev == "" {
			return v1alpha1.StepFailed, fmt.Sprintf("%s has no netdev; cannot set sriov_numvfs", nic.pci)
		}
		// The bash creates VFs on an administratively up interface.
		if out, err := a.hostExec(nil, 30*time.Second, "ip", "-br", "link", "show", "dev", nic.netdev); err == nil {
			f := strings.Fields(out)
			if len(f) > 1 && f[1] != "UP" && f[1] != "UNKNOWN" {
				if _, err := a.hostExec(nil, 30*time.Second, "ip", "link", "set", nic.netdev, "up"); err != nil {
					return v1alpha1.StepFailed, fmt.Sprintf("setting %s up: %v", nic.netdev, err)
				}
			}
		}
		if got > 0 {
			// VF teardown before a resize; the fresh PF then takes the new count.
			if err := a.writeSysfs(base+"/sriov_numvfs", "0\n"); err != nil {
				return v1alpha1.StepFailed, fmt.Sprintf("tearing down VFs on %s: %v", nic.pci, err)
			}
		}
		if err := a.writeSysfs(base+"/sriov_numvfs", strconv.Itoa(want)+"\n"); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("writing sriov_numvfs=%d on %s: %v", want, nic.pci, err)
		}
		settled := false
		for i := 0; i < 30; i++ {
			if v, err := readSysfsInt(base + "/sriov_numvfs"); err == nil && v == want {
				settled = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !settled {
			return v1alpha1.StepFailed, fmt.Sprintf("sriov_numvfs on %s still not %d 15s after write", nic.pci, want)
		}
		changed = append(changed, fmt.Sprintf("%s %d→%d", nic.pci, got, want))
		if terr == nil && total > want {
			down = append(down, sriovDownsizeWarning(nic.pci, total, want))
		}
		a.clearSriovStage(np, nic.pci)
	}
	if len(blockedMsgs) > 0 {
		// One condition update per pass: any cold-halted PF sets
		// ColdRebootRequired, none clears it — per-PF updates inside the
		// loop would let PF .1's warm-anchor clear what PF .0 just raised.
		if coldAny {
			a.setSriovColdReboot(np, true, strings.Join(blockedMsgs, "; "))
		} else {
			a.setSriovColdReboot(np, false, "no Mellanox PF is cold-halted; the SR-IOV NV pipeline is in its warm-reboot stages")
		}
		// An imported walk (bash-label adoption, design §10) lands at
		// Finalizing having never run Configuring, so a VF demand above the
		// committed NV blocks forever on advice — "the mlxconfig step
		// raises it" — that names a step this walk never runs (0.1.60,
		// found live on re-adopted bl-r1-c2-06). Flagging here hands the
		// raise to that step: runStage applies the rewind to its own ledger
		// (maybeRewindImportedWalk) and flips the phase to Configuring.
		// Once per NodePrep (the sriov-rewound annotation) so a firmware
		// that can never satisfy the demand parks in Finalizing instead of
		// ping-ponging every 5s poll.
		if needsApplyAny && !coldAny && np.Status.Phase == v1alpha1.PhaseFinalizing {
			if _, rewound := np.Annotations[sriovRewoundAnnotation]; !rewound {
				a.sriovRewindRequested = true
				blockedMsgs = append(blockedMsgs,
					"the walk was imported at Finalizing and its Configuring stage never ran; re-opening Configuring so the mlxconfig step can raise NUM_OF_VFS")
			}
		}
		return v1alpha1.StepBlocked, strings.Join(blockedMsgs, "; ")
	}
	a.setSriovColdReboot(np, false, "the profile's VF demand is covered by sriov_totalvfs on every Mellanox function")
	msg := ""
	switch {
	case len(changed) > 0:
		msg = "set sriov_numvfs: " + strings.Join(changed, ", ")
	case len(converged) > 0:
		// Report the actual per-PF readbacks, not one function's demand:
		// mellanoxFns[0] sorts rail-unmapped LOMs first, whose demand is 0
		// — the message read "(0 VFs)" on nodes holding 4 VFs per rail PF
		// (0.1.56).
		msg = "VF counts match profile: " + strings.Join(converged, ", ")
	default:
		msg = fmt.Sprintf("VF counts match profile (%d VFs)", vfCountFor(profile, a.mellanoxFns[0]))
	}
	if len(flipped) > 0 {
		msg += "; eswitch flipped legacy→switchdev: " + strings.Join(flipped, ", ")
	}
	if len(down) > 0 {
		// Downsize under a higher ceiling: non-blocking by design — say so
		// once, in the ledger and as a Warning event (0.1.58).
		msg += "; warning: " + strings.Join(down, "; ")
		if prev := stepByName(np.Status.Steps, "sriovNumVFs"); prev == nil || !strings.Contains(prev.Message, "downward NUM_OF_VFS change") {
			a.emit(context.Background(), corev1.EventTypeWarning, "SriovDownsizePending", strings.Join(down, "; "))
		}
	}
	return v1alpha1.StepDone, msg
}

// sriovDownsizeWarning renders the non-blocking downsize notice (0.1.58).
// The walk DOES stage the downward NUM_OF_VFS at the Configuring stage
// (applyMlxconfig sets any differing value) and, since 0.1.59, arms the
// firmware reset so the next boot loads it — until that boot happens the
// committed ceiling still exceeds the demand, and the node runs the
// requested count regardless.
func sriovDownsizeWarning(pci string, total, want int) string {
	return fmt.Sprintf("%s: firmware ceiling sriov_totalvfs=%d still exceeds the requested %d VFs — the downward NUM_OF_VFS change is staged in firmware NV and lands on the boot that follows its firmware-reset arm (the walk's apply reboot, or the next natural boot); the node runs the requested %d VFs regardless", pci, total, want, want)
}

// switchdevFlip reports whether fn_set_vfs's eswitch block (bash L625)
// applies to this function: switchdev requested, an east-west VF demand on
// it, ConnectX/SuperNIC class. The bash gate is class + NUMVF_EW + mode;
// the controller's VF demand is rail-mapped (vfCountFor — Kevin's
// correction, 2026-09-03), so the flip follows the same mapping.
func switchdevFlip(profile *v1alpha1.NodePrepProfile, nic pciDevice) bool {
	return strings.EqualFold(profile.Spec.EastWest.EswitchMode, "switchdev") &&
		vfCountFor(profile, nic) > 0 && vfClassGUID(nic)
}

// eswitchMode reads the devlink eswitch mode of one PCI function
// ("legacy" | "switchdev").
func (a *Agent) eswitchMode(pci string) (string, error) {
	out, err := a.hostExec(nil, 30*time.Second, "devlink", "dev", "eswitch", "show", "pci/"+pci)
	if err != nil {
		return "", err
	}
	return parseEswitchMode(out), nil
}

// parseEswitchMode extracts the mode from `devlink dev eswitch show`
// output ("pci/0000:05:00.0: mode legacy inline-mode none encap-mode none").
func parseEswitchMode(out string) string {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		for i, w := range f {
			if w == "mode" && i+1 < len(f) {
				return f[i+1]
			}
		}
	}
	return ""
}

// setEswitchMode runs the bash flip sequence (fn_set_vfs L630-633): the
// mode change to legacy is a no-op when the function is already legacy but
// the bash issues it anyway, and flow_steering_mode hmfs is set between the
// two mode writes — hmfs (hardware-mode flow steering) is what the OVS
// rail bridges steer with.
func (a *Agent) setEswitchMode(pci string) error {
	steps := [][]string{
		{"devlink", "dev", "eswitch", "set", "pci/" + pci, "mode", "legacy"},
		{"devlink", "dev", "param", "set", "pci/" + pci, "name", "flow_steering_mode", "value", "hmfs", "cmode", "runtime"},
		{"devlink", "dev", "eswitch", "set", "pci/" + pci, "mode", "switchdev"},
	}
	for _, s := range steps {
		if _, err := a.hostExec(nil, 60*time.Second, s[0], s[1:]...); err != nil {
			return fmt.Errorf("%s: %v", strings.Join(s, " "), err)
		}
	}
	return nil
}

// ovsValue normalizes an `ovs-vsctl get` scalar: surrounding whitespace and
// the quotes OVS puts around string-typed columns ("300000" → 300000).
func ovsValue(out string) string {
	v := strings.TrimSpace(out)
	v = strings.Trim(v, "\"")
	return strings.TrimSpace(v)
}

// ovsRailsMTU is the switchdev bridge/VF/representor MTU: the profile MTU
// minus the 50-byte headroom the bash applies in every switchdev MTU write
// (bridges fn_set_vfs L788, ports fn_add_pfs_to_rail_bridges, VF/reps in
// fn_rename_devices). 0 when no MTU is configured.
func ovsRailsMTU(profile *v1alpha1.NodePrepProfile) int {
	if m := profile.Spec.EastWest.MTU; m > 50 {
		return m - 50
	}
	return 0
}

// ovsRunning reports whether the OVS CLI answers (ovsdb-server up and the
// ovs-vswitchd config readable). A down daemon reads as not running — the
// setup step's apply path starts it.
func (a *Agent) ovsRunning() bool {
	out, err := a.hostExec(nil, 15*time.Second, "ovs-vsctl", "get", "Open_vSwitch", ".", "_uuid")
	return err == nil && ovsValue(out) != ""
}

// ovsdbPoll backs waitOvsdb's, waitVswitchdActive's, and waitBridge's retry
// sleep, ovsdbWait / vswitchWait / bridgeWait the total budgets applyOvsSetup
// gives ovsdb-server, ovs-vswitchd, and the bridge netdevs to become ready —
// vars so tests can shrink them.
var (
	ovsdbPoll   = 2 * time.Second
	ovsdbWait   = 30 * time.Second
	vswitchWait = 60 * time.Second
	bridgeWait  = 60 * time.Second
)

// waitOvsdb polls until ovs-vsctl gets an answer out of ovsdb-server: the
// unit reports active as soon as systemd forks the daemon, but the socket —
// and a freshly created conf.db's Open_vSwitch row — can lag a few seconds,
// and a set issued into that gap fails. Each probe carries its own 2s
// ovs-vsctl timeout so a not-yet-listening server costs the poll interval,
// not the exec timeout.
func (a *Agent) waitOvsdb(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		out, err := a.hostExec(nil, 15*time.Second, "ovs-vsctl", "-t", "2", "get", "Open_vSwitch", ".", "_uuid")
		if err == nil && ovsValue(out) != "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ovsdb-server did not answer ovs-vsctl within %s", timeout)
		}
		time.Sleep(ovsdbPoll)
	}
}

// vswitchdActive reports whether ovs-vswitchd is active right now.
func (a *Agent) vswitchdActive() bool {
	out, err := a.hostExec(nil, 15*time.Second, "systemctl", "is-active", "ovs-vswitchd")
	return err == nil && strings.TrimSpace(out) == "active"
}

// waitVswitchdActive polls systemctl until ovs-vswitchd reports active:
// after a failed start the unit is Restart=on-failure, and its automatic
// second start is the one that succeeds (the first loses the SR-IOV
// operator hook's 5s race against cold DPDK init — see applyOvsSetup).
func (a *Agent) waitVswitchdActive(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if a.vswitchdActive() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ovs-vswitchd not active within %s", timeout)
		}
		time.Sleep(ovsdbPoll)
	}
}

// ovsStartHookDropIn is the systemd drop-in that defuses the SR-IOV Network
// Operator's ExecStartPre hooks on ovs-vswitchd (see defuseVswitchdStartHooks).
const ovsStartHookDropIn = `[Service]
# nodeprep: the SR-IOV Network Operator patches ExecStartPre hooks into this
# unit whose first command is a WAITING ovs-vsctl write (-t 5). A waiting
# write blocks until ovs-vswitchd processes it, and ExecStartPre runs before
# ovs-vswitchd exists — every start attempt burns the 5s alarm and fails
# before the daemon is ever exec'd, crash-looping the unit indefinitely
# (measured live: NRestarts=70, vswitchd never once started). An empty
# ExecStartPre= resets the list so the daemon starts unhooked; the settings
# the hooks re-applied live in the OVS database, which vswitchd reads at
# start (maintained by the nodeprep controller).
ExecStartPre=
`

// defuseVswitchdStartHooks writes a systemd drop-in that resets the
// ovs-vswitchd unit's ExecStartPre list and reloads the daemon config. The
// operator's hooks (live on dsx-nwo-267) open with a waiting ovs-vsctl write
// that cannot succeed before vswitchd exists — without this, every
// `systemctl start openvswitch-switch` keeps the crash loop alive. The
// drop-in is idempotent: /etc drop-ins shadow the /usr/lib unit file, so an
// operator re-patch of the unit is still cleared at the next daemon-reload.
func (a *Agent) defuseVswitchdStartHooks() error {
	dir := filepath.Join(hostToolRoot, "etc/systemd/system/ovs-vswitchd.service.d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create ovs-vswitchd drop-in dir: %v", err)
	}
	path := filepath.Join(dir, "99-nodeprep-start.conf")
	if err := os.WriteFile(path, []byte(ovsStartHookDropIn), 0o644); err != nil {
		return fmt.Errorf("write ovs-vswitchd drop-in: %v", err)
	}
	if _, err := a.hostExec(nil, 30*time.Second, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %v", err)
	}
	return nil
}

// waitBridge polls until vswitchd has materialized the bridge's kernel
// netdev. The add-br transaction commits to ovsdb-server immediately under
// --no-wait, but vswitchd creates the netdev only when it processes the
// change, and the `ip link set` after it fails against a netdev that does
// not exist yet — 0.1.87 measured the waiting add-br itself timing out
// after 30s against a vswitchd that had just recovered its failed first
// start and was still working through cold DPDK init.
func (a *Agent) waitBridge(br string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := a.hostExec(nil, 10*time.Second, "ip", "link", "show", "dev", br); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("bridge %s did not appear within %s (ovs-vswitchd down or still initializing?)", br, timeout)
		}
		time.Sleep(ovsdbPoll)
	}
}

// stepOvsSetup implements the DOCA OVS block that closes fn_set_vfs (bash
// L775-793, switchdev only): stop openvswitch-switch, reset the OVS
// database, start ovsdb-server alone, apply the hw-offload/doc other_config
// to the pristine database, start openvswitch-switch, and create one
// br-rail-rN bridge per rail (fail-mode=secure,
// datapath_type=netdev) brought up at the switchdev MTU. It runs between
// vfGuids and udevRules — the bash's position: the tail of fn_set_vfs,
// before the rename/VF bring-up; the PF ports are attached later by
// ovsBridges (fn_add_pfs_to_rail_bridges), after losslessRoce.
//
// The 0.1.97 manageOVS gate splits the step's duties (0.1.98, Kevin — the
// five other_config sets proved required even under Spectrum-X 26.7.0): when
// spec.eastWest.manageOVS is false (the default) the services, the database
// file, the bridges and the port attachment are externalized, but the five
// switchdev other_config parameters stay nodeprep's to apply —
// stepOvsOtherConfigOnly below. The full managed path is unchanged.
//
// Detect-first: when every other_config value and every bridge already
// matches, the step reports Done without touching the OVS database — the
// bash re-runs its destructive conf.db reset on every complete-stage pass,
// which a converged 5s-poll re-verify must not (a reset drops any OVS state
// outside the rails). When anything deviates the full bash sequence runs.
func stepOvsSetup(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !strings.EqualFold(profile.Spec.EastWest.EswitchMode, "switchdev") {
		return v1alpha1.StepDone, "skipped: eswitch mode is not switchdev"
	}
	if !profile.Spec.EastWest.ManageOVS {
		return stepOvsOtherConfigOnly(a, profile)
	}
	if profile.Spec.EastWest.NumVFs+dpuNSVFs(profile) == 0 {
		// The OVS block lives inside fn_set_vfs's any-VF-demand gate.
		return v1alpha1.StepDone, "skipped: no VFs requested (fn_set_vfs gate)"
	}
	if !a.hasMellanox() {
		return v1alpha1.StepDone, "skipped: no Mellanox hardware present"
	}
	rails := railFns(profile, a)
	if len(rails) == 0 {
		return v1alpha1.StepDone, "skipped: no rail NICs to bridge"
	}
	if _, err := findHostTool("ovs-vsctl"); err != nil {
		return v1alpha1.StepBlocked, fmt.Sprintf("ovs-vsctl not found on host (install the DOCA OVS / openvswitch-switch package): %v", err)
	}
	if st, msg := ovsSetupConverged(a, profile, rails); st == "" {
		return v1alpha1.StepDone, msg
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "OVS bridge setup requires -host-mutations (detect-only run)"
	}
	// A present-but-inactive unit is NOT blocked: the apply path itself
	// starts openvswitch-switch (bash L776-779 stop/rm/start), and live on
	// DSX Air DOCA ships the unit disabled — only an absent unit is a real
	// blocker.
	if out, _ := a.hostExec(nil, 15*time.Second, "systemctl", "status", "openvswitch-switch", "--no-pager"); strings.Contains(out, "could not be found") {
		return v1alpha1.StepBlocked, "openvswitch-switch unit not present on host (install the DOCA OVS / openvswitch-switch package)"
	}
	if err := a.applyOvsSetup(profile, rails); err != nil {
		return v1alpha1.StepFailed, err.Error()
	}
	if st, msg := ovsSetupConverged(a, profile, rails); st == "" {
		return v1alpha1.StepDone, msg
	}
	return v1alpha1.StepFailed, "OVS setup ran but the other_config/bridge readback still diverges from the profile"
}

// stepOvsOtherConfigOnly is stepOvsSetup's eastWest.manageOVS=false path
// (0.1.98, Kevin/Spectrum-X 26.7.0): the five other_config parameters are
// still nodeprep's to apply — the switchdev datapath requires them
// regardless of who owns OVS — while every other interaction is
// externalized: no conf.db reset, no openvswitch-switch/ovsdb-server
// service management, no ExecStartPre patching, no rail bridges, no port
// attachment, no ownership record (the external_ids write of the managed
// path is Spectrum-X's business now). When ovsdb-server is not answering
// there is nothing to write to and nothing nodeprep may start: the step
// Blocks and retries on the poll cadence until the external manager brings
// OVS up. Unlike the managed path there is no fn_set_vfs any-VF-demand
// gate — the sets ride the switchdev mode alone.
func stepOvsOtherConfigOnly(a *Agent, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !a.hasMellanox() {
		return v1alpha1.StepDone, "skipped: no Mellanox hardware present"
	}
	rails := railFns(profile, a)
	if len(rails) == 0 {
		return v1alpha1.StepDone, "skipped: no rail NICs to bridge"
	}
	if _, err := findHostTool("ovs-vsctl"); err != nil {
		return v1alpha1.StepBlocked, fmt.Sprintf("ovs-vsctl not found on host (install the DOCA OVS / openvswitch-switch package): %v", err)
	}
	if !a.ovsRunning() {
		return v1alpha1.StepBlocked, "OVS is not answering ovs-vsctl (eastWest.manageOVS=false: OVS is managed externally; waiting for it to come up)"
	}
	if st, _ := ovsOtherConfigConverged(a, len(rails)); st == "" {
		return v1alpha1.StepDone, fmt.Sprintf("ovs other_config verified on externally-managed OVS (eastWest.manageOVS=false): doca-init, hw-offload, hw-offload-ct-size, max-idle, doca-eswitch-max=%d", len(rails))
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "ovs other_config apply requires -host-mutations (detect-only run)"
	}
	if err := applyOvsOtherConfig(a, len(rails)); err != nil {
		return v1alpha1.StepFailed, err.Error()
	}
	if st, _ := ovsOtherConfigConverged(a, len(rails)); st == "" {
		return v1alpha1.StepDone, fmt.Sprintf("ovs other_config applied on externally-managed OVS (eastWest.manageOVS=false): doca-init, hw-offload, hw-offload-ct-size, max-idle, doca-eswitch-max=%d", len(rails))
	}
	return v1alpha1.StepFailed, "ovs other_config ran but the readback still diverges from the profile"
}

// ovsOtherConfigSets is the five other_config key/value pairs nodeprep
// applies to the Open_vSwitch table — the bash's sets, required even when
// Spectrum-X 26.7.0 owns OVS (eastWest.manageOVS=false, Kevin): only the
// services, the database file, the bridges and the port attachment are
// externalized, never these values.
func ovsOtherConfigSets(numRails int) [][2]string {
	return [][2]string{
		{"doca-init", "true"},
		{"hw-offload", "true"},
		{"hw-offload-ct-size", "0"},
		{"max-idle", "300000"},
		{"doca-eswitch-max", strconv.Itoa(numRails)},
	}
}

// applyOvsOtherConfig writes the five other_config values onto the
// Open_vSwitch table, every write --no-wait (0.1.86: a waiting write blocks
// until ovs-vswitchd processes the change, and vswitchd may be down or
// mid-churn — the commit lands on ovsdb-server immediately).
func applyOvsOtherConfig(a *Agent, numRails int) error {
	for _, kv := range ovsOtherConfigSets(numRails) {
		if _, err := a.hostExec(nil, 30*time.Second, "ovs-vsctl", "--no-wait", "set", "Open_vSwitch", ".", "other_config:"+kv[0]+"="+kv[1]); err != nil {
			return fmt.Errorf("set other_config:%s: %v", kv[0], err)
		}
	}
	return nil
}

// ovsOtherConfigConverged verifies the five other_config values the
// bash's sets manage; the first return value is "" when converged, else
// the divergence description. ovsRunning is part of the check: a silent
// ovsdb-server is divergence (the step decides what to do about it).
func ovsOtherConfigConverged(a *Agent, numRails int) (string, string) {
	if !a.ovsRunning() {
		return "divergent", "OVS is not answering ovs-vsctl"
	}
	for _, kv := range ovsOtherConfigSets(numRails) {
		out, err := a.hostExec(nil, 15*time.Second, "ovs-vsctl", "get", "Open_vSwitch", ".", "other_config:"+kv[0])
		if err != nil || ovsValue(out) != kv[1] {
			return "divergent", fmt.Sprintf("other_config:%s = %q, want %s", kv[0], ovsValue(out), kv[1])
		}
	}
	return "", ""
}

// ovsSetupConverged verifies the OVS state the setup step manages; the
// first return value is "" when converged, else the divergence description.
func ovsSetupConverged(a *Agent, profile *v1alpha1.NodePrepProfile, rails []pciDevice) (string, string) {
	if st, msg := ovsOtherConfigConverged(a, len(rails)); st != "" {
		return st, msg
	}
	numRails := len(rails)
	mtu := ovsRailsMTU(profile)
	var bridges []string
	for _, d := range sortedByPci(rails) {
		br := "br-rail-" + d.rail
		out, err := a.hostExec(nil, 15*time.Second, "ovs-vsctl", "get", "bridge", br, "fail_mode")
		if err != nil || ovsValue(out) != "secure" {
			return "divergent", fmt.Sprintf("%s fail_mode = %q, want secure", br, ovsValue(out))
		}
		out, err = a.hostExec(nil, 15*time.Second, "ovs-vsctl", "get", "bridge", br, "datapath_type")
		if err != nil || ovsValue(out) != "netdev" {
			return "divergent", fmt.Sprintf("%s datapath_type = %q, want netdev", br, ovsValue(out))
		}
		if m, err := readSysfsInt("/sys/class/net/" + br + "/mtu"); err != nil || m != mtu {
			return "divergent", fmt.Sprintf("%s mtu = %d, want %d", br, m, mtu)
		}
		if !linkIsUp(br) {
			return "divergent", fmt.Sprintf("%s is not up", br)
		}
		bridges = append(bridges, br)
	}
	return "", fmt.Sprintf("OVS rail bridges verified: %s (hw-offload, doca-eswitch-max %d)", strings.Join(bridges, ", "), numRails)
}

// applyOvsSetup brings the node's OVS state to the profile: the five
// other_config settings on the database and one br-rail-rN bridge per rail.
//
// 0.1.85 re-ordered the bash L775-793 sequence so the settings land BEFORE
// openvswitch-switch starts (live on dsx-nwo-267, vswitchd's first start
// failed whenever ovsdb-server had to materialize a fresh conf.db — its
// control process died on a 5-second alarm and took the unit down; starting
// ovsdb-server alone first gives vswitchd a warm database that already
// carries the profile's config into its first read). 0.1.86 made every
// ovs-vsctl write --no-wait: a waiting write blocks until ovs-vswitchd
// processes the change (measured live: the transaction still committed, only
// the wait hung). 0.1.87 waits out vswitchd's Restart=on-failure second
// start when the first start fails. 0.1.88 dropped the bash's post-start
// sets and restart (a restart re-cold-starts a converged vswitchd) and made
// the add-br --no-wait behind a waitBridge netdev poll.
//
// 0.1.89 restructured the apply around the measured boot behavior (live on
// dsx-nwo-267, boot #27-29): the SR-IOV Network Operator patches TWO
// ExecStartPre hooks into the host's ovs-vswitchd unit, each opening with a
// WAITING `ovs-vsctl -t 5 set … external_ids:sriov-operator-owned-keys` —
// a write that blocks until ovs-vswitchd processes it, running BEFORE
// ovs-vswitchd exists. Every systemd start attempt therefore burns the
// hook's 5s alarm and dies (exit 142) before ExecStart ever runs, and the
// unit crash-loops forever (measured: NRestarts=70, vswitchd never once
// activated). So:
//   - when ovsdb-server is ANSWERING (the common boot state — the operator
//     brings it up early, even while vswitchd crash-loops), the apply NEVER
//     stops, resets, or restarts anything: the settings and bridges are
//     --no-wait writes into the live database, vswitchd picks them up when
//     it comes up, and a running vswitchd processes them immediately. The
//     destructive reset's "drop any OVS state outside the rails" contract
//     is moot when ovsdb-server is not answering at all — there is no state
//     to drop;
//   - the destructive reset (stop both units, remove conf.db, start
//     ovsdb-server) runs only when ovsdb-server is not answering — and
//     stops ovsdb-server first, because a running-but-wedged server would
//     keep serving the removed file's inode (measured: an rm under a live
//     server leaves the writes going into a deleted database);
//   - before any start of openvswitch-switch, the operator's ExecStartPre
//     hooks are defused with a systemd drop-in (defuseVswitchdStartHooks) —
//     without it the start itself is what keeps the crash loop alive;
//   - a start that fails still waits out vswitchd's on-failure restart, and
//     only a vswitchd that never activates fails the step.
func (a *Agent) applyOvsSetup(profile *v1alpha1.NodePrepProfile, rails []pciDevice) error {
	if !a.ovsRunning() {
		if _, err := a.hostExec(nil, 60*time.Second, "systemctl", "stop", "openvswitch-switch"); err != nil {
			return fmt.Errorf("stop openvswitch-switch: %v", err)
		}
		// Stop ovsdb-server too: a running-but-wedged server would keep
		// serving the removed conf.db's inode — the sets below would land
		// in a deleted database and vanish with it.
		if _, err := a.hostExec(nil, 60*time.Second, "systemctl", "stop", "ovsdb-server"); err != nil {
			return fmt.Errorf("stop ovsdb-server: %v", err)
		}
		// The bash removes the OVS database so the DOCA other_config lands
		// on a pristine one; bridges and flows outside the rails are dropped
		// too — the bash's contract, kept (and now only reachable when the
		// database is not being served at all).
		if err := os.Remove("/host/var/lib/openvswitch/conf.db"); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("reset /var/lib/openvswitch/conf.db: %v", err)
		}
		if _, err := a.hostExec(nil, 60*time.Second, "systemctl", "start", "ovsdb-server"); err != nil {
			return fmt.Errorf("start ovsdb-server: %v", err)
		}
		// ovsdb-server is active as soon as systemd forks it, but its socket
		// (and a freshly created conf.db's Open_vSwitch row) can lag; poll
		// until ovs-vsctl answers so the sets land on the database, not the
		// void.
		if err := a.waitOvsdb(ovsdbWait); err != nil {
			return err
		}
	}
	// The profile's other_config, on the database — always, in both paths:
	// on a fresh database before vswitchd's first read (the 0.1.85 fix), and
	// on a live one where the SR-IOV operator's boot churn wipes the keys it
	// owns (the original incident). Every write carries --no-wait (measured
	// live, 0.1.86): a waiting ovs-vsctl write blocks until ovs-vswitchd
	// processes the change, and vswitchd may be down or mid-churn here —
	// every waiting set hung to its timeout while the transaction still
	// committed. --no-wait is the mode ovs-ctl itself uses for its startup
	// config; the commit lands immediately and a starting vswitchd reads the
	// settings from the database at its first read. The five sets are the
	// same ones the manageOVS=false path applies (0.1.98) — see
	// ovsOtherConfigSets.
	if err := applyOvsOtherConfig(a, len(rails)); err != nil {
		return err
	}
	// Preserve the operator's ownership record: the ExecStartPre hooks the
	// drop-in below clears also wrote external_ids:sriov-operator-owned-keys
	// (the union of this cluster's two hook lines). The config-daemon keys
	// its own cleanup cycles off that record; --no-wait, for the same reason
	// as the sets.
	owned := "doca-init hw-offload hw-offload-ct-size max-idle"
	if _, err := a.hostExec(nil, 30*time.Second, "ovs-vsctl", "--no-wait", "set", "Open_vSwitch", ".",
		"external_ids:sriov-operator-owned-keys=\""+owned+"\""); err != nil {
		return fmt.Errorf("set external_ids:sriov-operator-owned-keys: %v", err)
	}
	// The start. openvswitch-switch is a oneshot wrapper requiring
	// ovsdb-server and ovs-vswitchd, so starting it brings up whatever is
	// missing — and when vswitchd is already active it is a no-op, which is
	// the whole point of the layered structure above: a running, converged
	// OVS is never touched.
	if !a.vswitchdActive() {
		// Defuse the operator's ExecStartPre hooks BEFORE the start: each
		// hook opens with a waiting `ovs-vsctl -t 5 set …
		// external_ids:sriov-operator-owned-keys` that runs before vswitchd
		// exists and can only die on its 5s alarm — every systemd start
		// attempt fails before ExecStart runs, and the unit crash-loops
		// forever (measured live, dsx-nwo-267 boot #29: NRestarts=70 with
		// vswitchd never once reaching ExecStart). The hooks' work — the
		// ownership record and the key re-apply — is preserved by the sets
		// above; the db is the state carrier, and vswitchd reads it at
		// start.
		if err := a.defuseVswitchdStartHooks(); err != nil {
			return err
		}
		if _, err := a.hostExec(nil, 60*time.Second, "systemctl", "start", "openvswitch-switch"); err != nil {
			// vswitchd's first start can still lose its control race or
			// fail its cold DPDK init over 8 emulated CX-7s (measured live:
			// "Cannot allocate memory" while the hugepage pool was still
			// settling). The unit is Restart=on-failure — wait for its own
			// restart instead of failing the step; only a vswitchd that
			// never activates is a real failure.
			if werr := a.waitVswitchdActive(vswitchWait); werr != nil {
				return fmt.Errorf("start openvswitch-switch: %v (vswitchd did not recover: %v)", err, werr)
			}
			a.logf("start openvswitch-switch failed (%v); vswitchd recovered via its on-failure restart", err)
		}
	}
	mtu := ovsRailsMTU(profile)
	for _, d := range sortedByPci(rails) {
		br := "br-rail-" + d.rail
		// --no-wait: the add-br is a waiting write like the sets — it blocks
		// until vswitchd processes the change, and 0.1.87 measured it timing
		// out after 30s against the just-recovered, still-initializing
		// vswitchd. The transaction commits to ovsdb-server immediately;
		// waitBridge polls for the netdev vswitchd materializes when it
		// catches up, so the `ip link set` below finds it.
		if _, err := a.hostExec(nil, 30*time.Second, "ovs-vsctl", "--no-wait", "--may-exist", "add-br", br,
			"--", "set", "br", br, "fail-mode=secure", "datapath_type=netdev"); err != nil {
			return fmt.Errorf("add-br %s: %v", br, err)
		}
		if err := a.waitBridge(br, bridgeWait); err != nil {
			return err
		}
		args := []string{"link", "set", "dev", br}
		if mtu > 0 {
			args = append(args, "mtu", strconv.Itoa(mtu))
		}
		args = append(args, "up")
		if _, err := a.hostExec(nil, 15*time.Second, "ip", args...); err != nil {
			return fmt.Errorf("bring up %s: %v", br, err)
		}
	}
	return nil
}

// stepOvsBridges implements fn_add_pfs_to_rail_bridges (bash L863-874,
// switchdev only): attach every rail PF to its br-rail-rN OVS bridge as a
// DPDK interface at the switchdev MTU. It runs after losslessRoce — the
// bash's position — so the PFC/ECN/register work lands on the PF before
// OVS's PMD takes it over. Detect-first: an attached, correctly-typed,
// correctly-sized port reads as converged without touching OVS.
//
// Gated by spec.eastWest.manageOVS (0.1.97): false = the step returns
// before any OVS interaction — existing bridges and ports are left exactly
// as an external manager (Spectrum-X 26.7.0) keeps them; nothing is torn
// down. (ovsSetup keeps the five other_config sets under the same gate —
// 0.1.98 — but the bridges and port attachment stay fully externalized.)
func stepOvsBridges(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !profile.Spec.EastWest.ManageOVS {
		return v1alpha1.StepDone, "skipped by policy (eastWest.manageOVS=false)"
	}
	if !strings.EqualFold(profile.Spec.EastWest.EswitchMode, "switchdev") {
		return v1alpha1.StepDone, "skipped: eswitch mode is not switchdev"
	}
	if !a.hasMellanox() {
		return v1alpha1.StepDone, "skipped: no Mellanox hardware present"
	}
	rails := railFns(profile, a)
	if len(rails) == 0 {
		return v1alpha1.StepDone, "skipped: no rail NICs to bridge"
	}
	if _, err := findHostTool("ovs-vsctl"); err != nil {
		return v1alpha1.StepBlocked, fmt.Sprintf("ovs-vsctl not found on host (install the DOCA OVS / openvswitch-switch package): %v", err)
	}
	if !a.ovsRunning() {
		return v1alpha1.StepBlocked, "OVS is not answering ovs-vsctl (openvswitch-switch down or uninstalled)"
	}
	mtu := ovsRailsMTU(profile)
	var missing, attached []string
	for _, d := range sortedByPci(rails) {
		br, pf := "br-rail-"+d.rail, "eth_"+d.rail
		if converged, why := ovsPortConverged(a, br, pf, mtu); converged {
			attached = append(attached, pf+"→"+br)
		} else {
			missing = append(missing, why)
		}
	}
	if len(missing) == 0 {
		return v1alpha1.StepDone, "rail PFs attached to OVS bridges: " + strings.Join(attached, ", ")
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "OVS port attach requires -host-mutations (detect-only run): " + strings.Join(missing, "; ")
	}
	for _, d := range sortedByPci(rails) {
		br, pf := "br-rail-"+d.rail, "eth_"+d.rail
		// Bash-exact pair: the combined add-port/set, then the redundant
		// second mtu_request set (L867-870).
		cmd := "ovs-vsctl --may-exist add-port " + br + " " + pf + " -- set int " + pf + " mtu_request=" + strconv.Itoa(mtu) + " type=dpdk"
		if _, err := a.hostExec(nil, 30*time.Second, "sh", "-c", cmd); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("%s: %v", cmd, err)
		}
		if _, err := a.hostExec(nil, 30*time.Second, "ovs-vsctl", "set", "int", pf, "mtu_request="+strconv.Itoa(mtu)); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("set int %s mtu_request: %v", pf, err)
		}
	}
	for _, d := range sortedByPci(rails) {
		br, pf := "br-rail-"+d.rail, "eth_"+d.rail
		if ok, why := ovsPortConverged(a, br, pf, mtu); !ok {
			return v1alpha1.StepFailed, fmt.Sprintf("%s on %s: %s", pf, br, why)
		}
		attached = append(attached, pf+"→"+br)
	}
	return v1alpha1.StepDone, "rail PFs attached to OVS bridges: " + strings.Join(attached, ", ")
}

// ovsPortConverged verifies one PF's OVS port: listed on the bridge,
// interface type dpdk, mtu_request at the switchdev MTU.
func ovsPortConverged(a *Agent, br, pf string, mtu int) (bool, string) {
	out, err := a.hostExec(nil, 15*time.Second, "ovs-vsctl", "list-ports", br)
	if err != nil {
		return false, fmt.Sprintf("list-ports %s: %v", br, err)
	}
	found := false
	for _, p := range strings.Fields(out) {
		if p == pf {
			found = true
			break
		}
	}
	if !found {
		return false, fmt.Sprintf("not attached to %s", br)
	}
	out, err = a.hostExec(nil, 15*time.Second, "ovs-vsctl", "get", "interface", pf, "type")
	if err != nil || ovsValue(out) != "dpdk" {
		return false, fmt.Sprintf("interface type %q, want dpdk", ovsValue(out))
	}
	out, err = a.hostExec(nil, 15*time.Second, "ovs-vsctl", "get", "interface", pf, "mtu_request")
	if err != nil || ovsValue(out) != strconv.Itoa(mtu) {
		return false, fmt.Sprintf("mtu_request %q, want %d", ovsValue(out), mtu)
	}
	return true, ""
}

// stepKubeletState clears the kubelet CPU/Memory manager state files the way
// nodeprep-v105.sh fn_ensure_state does, guarded: never delete under a
// running kubelet — stop, delete, restart (the same sequence the boot hook
// carries into every future boot, design §6.2). The reset is one-shot per
// prep: runStage never re-opens Done steps, so a kubelet that re-persists
// fresh manager state cannot cause a reset loop.
func stepKubeletState(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	hb := profile.Spec.HostBoot
	mode := hb.KubeletStateResetMode()
	resetWanted := mode == "always" || mode == "readyCheck"
	// The boot hook carries two duties (design §6.2): the guarded kubelet
	// manager-state reset and the mlnx_interface_mgr wait. Install it when
	// either is configured — not only for the kubelet reset.
	hookWanted := hb.BootHookOn() && (resetWanted || hb.MlnxInterfaceMgr == "wait" || hb.MlnxInterfaceMgr == "disable")
	if !resetWanted && !hookWanted {
		return v1alpha1.StepDone, "skipped: no boot duties configured (kubeletStateReset off, mlnxInterfaceMgr off)"
	}
	stale := staleKubeletStateFiles(a.hostKubeletDir)
	if !a.mutationsAllowed(profile) {
		if len(stale) == 0 {
			return v1alpha1.StepDone, "kubelet manager state files absent (detect-only: boot hook not installed)"
		}
		return v1alpha1.StepDone, fmt.Sprintf("stale kubelet state %v present (detect-only; the boot hook clears it at the next boot)", stale)
	}
	hookMsg, err := a.ensureBootHook(profile)
	if err != nil {
		return v1alpha1.StepFailed, "boot hook: " + err.Error()
	}
	// No walk-time reset since 0.1.75 (Kevin's direction after the spcx live
	// walk): this step used to stop kubelet, remove the stale manager-state
	// files and restart it mid-walk — a duplication of exactly what the boot
	// hook does at every boot, Before=kubelet.service (and live, it
	// stop/started a healthy kubelet and cost the Finalizing ledger its
	// leading "; "). The hook is installed by ensureBootHook every agent
	// cycle before any stage can reboot, so stale state never survives a
	// reboot; this step keeps the duties it still owns: installing the hook
	// and reporting stale files it finds.
	switch {
	case !resetWanted && len(stale) == 0:
		return v1alpha1.StepDone, joinStepNotes(hookMsg, "kubelet manager state files absent")
	case !resetWanted:
		return v1alpha1.StepDone, joinStepNotes(hookMsg, fmt.Sprintf("stale kubelet manager state %v present; kubeletStateReset off: left in place", stale))
	case len(stale) == 0:
		return v1alpha1.StepDone, joinStepNotes(hookMsg, "kubelet manager state files absent")
	default:
		return v1alpha1.StepDone, joinStepNotes(hookMsg,
			fmt.Sprintf("stale kubelet manager state %v present; the boot hook clears it at the next boot (Before=kubelet.service)", stale))
	}
}

// joinStepNotes composes the ledger message from independent notes without
// the dangling separator the bare concatenation produced ("hook; ; tail"
// when the hook note is empty).
func joinStepNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "; ")
}

// stepNfsRdma implements the bash fn_setup_nfsrdma: ensure nfs-common,
// install the OFED-compatible mlnx-nfsrdma-dkms package (requires the DOCA
// apt repository — the aptPackages step bootstraps it in the same prep),
// load the RDMA NFS transport modules, and persist them in
// /etc/modules-load.d so every future boot loads them too. A module that
// refuses to load is the bash's WARN-and-continue case (a reboot after the
// dkms install usually settles it) — reported in the message, not a
// failure.
func stepNfsRdma(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !profile.Spec.NFSRDMA.Enabled {
		return v1alpha1.StepDone, "skipped by policy (nfsRdma disabled)"
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "NFSoRDMA installation requires -host-mutations and policy.hostMutations"
	}
	env := append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=l")
	confPath := filepath.Join(a.hostEtcDir(), "modules-load.d", "nfsrdma.conf")
	confWant := "rpcrdma\nxprtrdma\nsvcrdma\n"

	// Detect: both packages, the module, and the auto-load config.
	nfsCommon := a.pkgInstalled(env, "nfs-common")
	dkms := a.pkgInstalled(env, "mlnx-nfsrdma-dkms")
	confNow, confErr := os.ReadFile(confPath)
	confOK := confErr == nil && string(confNow) == confWant
	loaded := a.moduleLoaded("rpcrdma")
	if nfsCommon && dkms && confOK && loaded {
		return v1alpha1.StepDone, "NFSoRDMA verified: nfs-common, mlnx-nfsrdma-dkms installed; rpcrdma loaded; modules-load.d/nfsrdma.conf present"
	}

	var did []string
	if !nfsCommon {
		if _, err := a.heavyHostExec(env, 15*time.Minute, "apt-get", "install", "--yes", "nfs-common"); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("apt-get install nfs-common: %v", err)
		}
		did = append(did, "nfs-common installed")
	}
	if !dkms {
		// The package ships with the DOCA repository; without it apt fails
		// and the message points at the real cause.
		if _, err := a.heavyHostExec(env, 30*time.Minute, "apt-get", "install", "--yes", "mlnx-nfsrdma-dkms"); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("apt-get install mlnx-nfsrdma-dkms: %v (the package comes from the DOCA repo; check firmware.doca in the profile)", err)
		}
		did = append(did, "mlnx-nfsrdma-dkms installed")
	}
	if !confOK {
		if err := os.MkdirAll(filepath.Dir(confPath), 0o755); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("mkdir modules-load.d: %v", err)
		}
		if err := os.WriteFile(confPath, []byte(confWant), 0o644); err != nil {
			return v1alpha1.StepFailed, fmt.Sprintf("write %s: %v", confPath, err)
		}
		did = append(did, "modules-load.d/nfsrdma.conf written")
	}
	if !loaded {
		for _, m := range []string{"rpcrdma", "xprtrdma", "svcrdma"} {
			_, _ = a.hostExec(env, 30*time.Second, "modprobe", m) // bash: || true
		}
		if a.moduleLoaded("rpcrdma") {
			did = append(did, "rpcrdma module loaded")
		} else {
			did = append(did, "WARNING rpcrdma not loaded (may need reboot)")
		}
	}
	return v1alpha1.StepDone, "NFSoRDMA configured: " + strings.Join(did, "; ")
}

// moduleLoaded asks the host lsmod for a module.
func (a *Agent) moduleLoaded(name string) bool {
	out, err := a.hostExecQuiet(nil, 30*time.Second, "lsmod")
	if err != nil {
		return false
	}
	for _, ln := range strings.Split(out, "\n") {
		if f := strings.Fields(ln); len(f) > 0 && f[0] == name {
			return true
		}
	}
	return false
}

func stepDriverReady(a *Agent, np *v1alpha1.NodePrep, profile *v1alpha1.NodePrepProfile) (v1alpha1.StepState, string) {
	if !a.hasMellanox() {
		return v1alpha1.StepDone, "skipped: no Mellanox hardware present"
	}
	path := filepath.Join(a.hostRunDir, "mellanox/drivers/.driver-ready")
	if _, err := os.Stat(path); err == nil {
		return v1alpha1.StepDone, "driver-ready marker present"
	}
	if !a.mutationsAllowed(profile) {
		return v1alpha1.StepBlocked, "driver-ready marker requires -host-mutations"
	}
	if err := os.MkdirAll(filepath.Join(a.hostRunDir, "mellanox/drivers"), 0o755); err != nil {
		return v1alpha1.StepFailed, fmt.Sprintf("mkdir /run/mellanox/drivers: %v", err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil { // #nosec G306 -- marker file, world-readable by design
		return v1alpha1.StepFailed, fmt.Sprintf("write driver-ready: %v", err)
	}
	a.logf("wrote driver-ready marker %s (GPU Operator GDS workaround)", path)
	return v1alpha1.StepDone, "driver-ready marker written (GPU Operator GDS workaround)"
}

// hostToolRoot is the host filesystem root findHostTool probes; the test
// seam points it at a temp dir (same pattern as sysClassNetRoot).
var hostToolRoot = "/host"

// findHostTool looks for a tool on PATH or in the host mount.
func findHostTool(name string) (string, error) {
	if _, err := os.Stat(filepath.Join(hostToolRoot, "usr/bin", name)); err == nil {
		return filepath.Join(hostToolRoot, "usr/bin", name), nil
	}
	if _, err := os.Stat(filepath.Join(hostToolRoot, "usr/sbin", name)); err == nil {
		return filepath.Join(hostToolRoot, "usr/sbin", name), nil
	}
	return "", fmt.Errorf("%s not found in /host/usr/{bin,sbin}", name)
}

func readSysfsInt(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var v int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &v); err != nil {
		return 0, err
	}
	return v, nil
}

// dpuNSVFs is the north-south VF demand: the profile count when the profile
// manages DPUs (northSouth.offloadEngine, 0.1.84), else zero — a false
// boolean leaves DPUs alone, VFs included, so the demand must not leak into
// any-VF-demand gates (grub IOMMU, OVS, vfGuids, ACS exclusivity).
func dpuNSVFs(profile *v1alpha1.NodePrepProfile) int {
	if !profile.Spec.NorthSouth.OffloadEngine {
		return 0
	}
	return profile.Spec.NorthSouth.NumVFs
}

// vfCountFor is the OS-level sriov_numvfs target: east-west count for rail
// NICs, north-south for DPUs, the profile value verbatim (0 = none).
// vfCountFor maps a function to its VF target. East-west VFs land ONLY on
// the rail-mapped functions (spec.rails; the bash applied NUMVF_EW to every
// ConnectX-class function, which would touch e.g. the bond0 uplink card —
// Kevin's correction, 2026-09-03); unmapped functions and DPUs without
// north-south VFs get none. DPUs take the north-south count, gated by
// northSouth.offloadEngine (dpuNSVFs).
func vfCountFor(profile *v1alpha1.NodePrepProfile, nic pciDevice) int {
	if nic.isVF {
		return 0 // VFs do not get VFs; the PF's sriov_numvfs covers them
	}
	if nic.rail == "dpu" {
		return dpuNSVFs(profile)
	}
	if nic.rail == "" {
		return 0
	}
	return profile.Spec.EastWest.NumVFs
}

// railFns returns the Mellanox devices assigned to rails by the profile.
// Virtual functions are excluded: they share the PF's rail family but are
// never netplan/udev/lossless targets in their own right (their naming and
// GUIDs are driven through the PF by vfGuids).
func railFns(profile *v1alpha1.NodePrepProfile, a *Agent) []pciDevice {
	var out []pciDevice
	for _, nic := range a.mellanoxFns {
		if nic.isVF {
			continue
		}
		if strings.HasPrefix(nic.rail, "r") {
			out = append(out, nic)
		}
	}
	return out
}

var _ = corev1.EventTypeNormal // referenced by agent.go event emissions
var _ = k8sutil.ConditionStatus
