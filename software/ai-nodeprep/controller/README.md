# nodeprep-controller

Go implementation of [NP-CTRL-001](../design/nodeprep-controller-design.html):
a Kubernetes controller + node agent that replaces both the 979-line bash
`nodeprep-v105.sh` and the legacy `software/nodeprep-controller` Deployment.

## Architecture

Two small components, one CRD pair:

| Component | Runs as | Owns |
|---|---|---|
| **controller** | Deployment, `nodeprep-system` | Adoption (Node → NodePrep), taint contract, legacy-label mirror, worker-role label, CAPI Machine pause, flash-window & control-plane admission, profile watching |
| **agent** | privileged DaemonSet, `hostPID` | The NodePrep phase machine on its node: step ledger, hardware inventory, boot_id protocol, boot-verify |

`NodePrepProfile` (cluster-scoped) is the declarative spec — the knobs
`nodeprep-v105.sh` took as variables. `NodePrep` (cluster-scoped, node-named)
is the per-node state machine; its status is the ledger. All progress lives in
the NodePrep object, so both components are stateless across restarts.

Phases map 1:1 onto the bash label values:
`init→Provisioning → inithw→Flashing → config→Configuring → precomplete/complete→Finalizing → Ready`.

## v0.1 scope

Real, exercised end-to-end:

- **Adoption**: nodes matching a profile's selection get a NodePrep; the
  legacy `spectrocloud.com/nodeprep` label is imported and mirrored
  (`policy.labelCompat: v1`).
- **Node selection** (§3.1): `spec.selection` picks the node set —
  `mode: labelSelector` (default) gates on `selection.nodeSelector`;
  `mode: allWorkers` adopts every non-control-plane node, no label needed;
  `mode: allNodes` also adopts control planes (gated by
  `controlPlane.prep`; quorum choreography below).
  `selection.excludeLabel ("key" or "key=value") disqualifies individual
  nodes under every mode.
- **Control-plane prep** (§6.4): with `controlPlane.prep: true` (the
  default; set `false` to keep nodeprep off CP nodes entirely),
  control-plane nodes run the same step machine, admitted through the quorum
  window — at most `expected − quorum(expected)` members mid-prep
  concurrently (1 of 3, 2 of 5), computed from the KubeadmControlPlane
  replicas (`controlPlane.expectedCount` overrides). While one member is
  mid-prep the others hold etcd quorum; `MaintenanceAdmitted=False`
  (reason `QuorumFloor`) holds the rest until it reaches Ready with boot
  verified. The admission count fails closed: an unreliable count holds
  admission rather than risking a second member. The worker-role label is
  never applied to control-plane nodes.
- **Taint contract** (design §6.1): the `spectrocloud.com/nodeprep` taint is
  applied at adoption and released **only** when the node reaches Ready with
  boot-verify passed on the current boot. While the node is held for a reboot
  — the serialized Ready-origin reboot queue or a pending `RebootRequired`
  condition — the taint uses `PreferNoSchedule` instead of `NoSchedule`, so
  new workloads are steered away but not blocked; the blocking form returns
  for the rest of the prep. Because taints live in etcd, a post-Ready reboot
  can't race workloads: drift or a new boot re-verifies, and failure
  re-applies the taint.
- **Boot protocol** (§5.2): boot_id changes are detected, counted per stage,
  and force re-verification before the taint is released.
- **Reboot checkpoint** (§5.2): a step's reboot request is recorded, fires on
  the first quiet pass, and until it fires it **blocks the stage transition** —
  a walk never carries a pending reboot into later steps or stages (the walk
  re-enters the same stage after the boot, as the bash's `NEEDREBOOT` does).
  DOCA install goes further and halts its own pass outright (bash L353:
  "rebooting now"), so no later step runs against the pre-reboot driver stack.
- **CAPI absorption** (§6.3): Machines matching `status.nodeRef.name` are
  paused (`cluster.x-k8s.io/paused`) while prepping and unpaused at Ready;
  a Failed NodePrep stays paused; de-adoption releases the Machine. Every
  pause/unpause transition is logged and emitted as an event — found in live
  testing, an applied-but-silent pause reads exactly like a missing one. No
  Machine CRD → logic skips itself (re-probed when `capiPause` is set).
- **Fleet windows** (§9.1): `maxConcurrentFlashes` flash admission and serial
  control-plane quorum admission, expressed as conditions the agent gates on.
- **Inventory**: PCI scan of GPUs (0x10de) and Mellanox (0x15b3) via sysfs,
  written to status; rail assignment from `spec.rails`.
- **Step ledger**: every step carries state/attempts/message; 10 failed
  attempts → phase Failed (recoverable with the
  `nodeprep.spectrocloud.com/resume` annotation).
- **PCI passthrough (1.2.1)**: `spec.devicePassthrough` binds every PCI
  function whose `vendor:device` ID is configured to `vfio-pci` through
  `driverctl`, persisting the override across boots. Live-verified on two
  NVIDIA `10de:2bb5` functions (see above).

Detect-first steps (report Blocked honestly rather than half-configure):
`downloads` is fully real (HTTP + sha256 + atomic rename); `ibCoreNetns`,
`udevRules`
detect current host state and compare it to the profile; flashing/
mlxconfig/lossless-RoCE steps gate on Mellanox presence and MFT
tooling. With `-host-mutations` **off** (the default, mirrored by
`policy.hostMutations`), everything stays detect-only: the agent writes
status and events but does not touch the host. Mutating steps that run for
real when mutations are on: the download cache under
`/opt/spectrocloud/spcx`, DOCA package installation (`dpkg`/`apt` on the
host via `nsenter` — heavy commands run in a host systemd transient unit
(`systemd-run --wait --pipe`) so apt/dpkg memory is accounted to the host,
not the pod cgroup; found in live testing, `apt-get install doca-all` as a
pod child OOM-killed the agent — deliberately with no Mellanox-hardware
gate). Package names may carry the one supported shell-style placeholder
`$(uname -r)` — the agent expands it from the host kernel release (e.g.
`linux-headers-$(uname -r)`), holds freshly installed `linux-headers-*`
packages (`apt-mark hold`, as the bash script does) so later kernel churn
cannot strand the running kernel, and refuses any other shell expression
instead of passing it to apt. `lldpdConfig` writes
`/etc/lldpd.d/rcp-lldpd.conf` and enables (and, when the config changed,
restarts) `lldpd`; `rshimService` daemon-reloads, enables, restarts and
verifies `rshim` (skipping nodes without the unit) so the BlueField flash
path finds a live rshim; `grubParams` renders the bash-exact
`/etc/default/grub.d/90-nodeprep.cfg` (managed keys sed-stripped then
re-appended) and runs `update-grub` — with VFs requested it adds the
vendor IOMMU (`intel_iommu=on`/`amd_iommu=on`, detected from
`/proc/cpuinfo`) and `iommu=pt`, without which SR-IOV cannot work. The
full VF pipeline is real too (bash `fn_set_vfs`): `sriovNumVFs` converges
`sriov_numvfs` per function (teardown-to-0 before a count change; the
firmware ceiling `sriov_totalvfs` gates the write — too low reports
Blocked until the `mlxconfig` step's `NUM_OF_VFS` + apply-reboot lands),
`vfGuids` synthesizes node/port GUIDs and MACs from the PF's `node_guid`
(byte-for-byte the bash formulas, written colon-formatted to
`/sys/class/infiniband/<ib>/device/sriov/<vf>/{node,port,mac,policy}`
with `Follow` policy for IB links), unbinds/rebinds only the changed VFs
through `mlx5_core`, and renders the `71-persistent-net-vf.rules` /
`61-persistent-rdma-vf.rules` rename rules (`rdma_rename` +
`cma_roce_tos -t 96`) for rail-mapped VFs. Also the
`driverReadyMarker` write to `/run/mellanox/drivers`, and `kubeletState` —
the guarded stop → rm manager-state → restart from `fn_ensure_state`, plus
the boot hook: the agent renders `nodeprep-boot.service` + its script onto
the host (content-hashed, `Before=kubelet.service`, design §6.2), carrying
the kubelet reset and the two-condition-gated `mlnx_interface_mgr` wait
into every future boot.

The switchdev branch (`spec.eastWest.eswitchMode: switchdev`) is real too,
in the bash's order. **Configuring:** `netplanMTU` writes the rail stanzas
with `ignore-carrier: true` (the PF has no carrier until OVS takes it).
**Finalizing:** `sriovNumVFs` flips a legacy eswitch to switchdev before
the VF count lands (bash L625-633: teardown to 0 → mode legacy →
`flow_steering_mode hmfs` → mode switchdev; runtime state, so the
boot-transient re-open re-flips after every boot), `vfGuids` skips the VF
MAC write (switchdev VFs take identity from the PF) and renders the
representor rename rule from the devlink port table, `ovsSetup` (the tail
of fn_set_vfs, bash L775-793) resets the OVS database, applies the
DOCA/hw-offload `other_config` (`doca-eswitch-max` = rail count), and
creates one `br-rail-rN` bridge per rail (fail-mode=secure,
datapath_type=netdev, MTU−50) — `udevRules` brings PF, VFs and VF
representors up at the switchdev MTU, and `ovsBridges`
(fn_add_pfs_to_rail_bridges) attaches each rail PF to its bridge as a
DPDK interface after `losslessRoce` has configured it — the bash's
ordering, so the PFC/ECN work lands on the PF before OVS's PMD takes it
over. OVS absence (no `ovs-vsctl`, no `openvswitch-switch` unit) reports
Blocked with the remedy rather than half-configuring.

## PCI device passthrough (1.2.1)

`spec.devicePassthrough` prepares PCI functions for userspace assignment
(KubeVirt host devices) by moving them from their host driver to `vfio-pci`:

```yaml
spec:
  devicePassthrough:
    enabled: true
    deviceIDs:
      - 10de:2bb5
    iommuPassthrough: true
```

Every PCI function on the node carrying one of the `vendor:device` IDs is a
target. The `devicePassthrough` Finalizing step runs
`driverctl set-override <pci> vfio-pci`, which unbinds the current driver,
binds `vfio-pci`, and saves the override in `/etc/driverctl.d/pci-<pci>`.
driverctl's udev rule replays that override at every boot, so the binding
survives reboots without a nodeprep-initiated one. The step is critical:
boot-verify re-checks the binding every five minutes and repairs it if a host
driver wins a boot race.

Requirements and semantics:

- **driverctl must be installed on the host.** Add `driverctl` to
  `firmware.doca.packages`; without it the step reports `Blocked` with that
  remedy rather than writing sysfs itself.
- **The IOMMU must be active.** vfio-pci devices are unusable by a VM
  without it. When `/sys/kernel/iommu_groups` is empty, the step reports
  `Blocked`; the provisioning stage stages the vendor IOMMU parameter plus
  `iommu=pt` in the grub drop-in whenever the feature is on and the IOMMU is
  inactive, so the walk reboots with them before Finalizing. `hostBoot.iommu:
  off` suppresses the vendor parameter, leaving the operator responsible.
- **`iommuPassthrough`** (default `false`) adds `iommu=pt` to the managed grub
  parameters even when the IOMMU is already active; it is ignored when
  `enabled` is false. When `enabled` is true and this is false, the agent
  actively strips `iommu=pt` from the managed grub drop-in (even when VFs are
  requested) and requests a reboot if the running kernel still carries it.
  A node that was Ready before the re-walk does not reboot until the
  controller grants the one-at-a-time `RebootAdmitted` window. The admitted
  node is first cordoned and drained (controlled pods are evicted through the
  Eviction API, honoring PodDisruptionBudgets; DaemonSet and static/mirror
  pods are skipped, bare pods are left in place with a warning).
  `policy.drainTimeout` bounds the drain and lets the reboot proceed with a
  warning if it expires; `policy.rebootDelay` holds the next node back until
  that long after the previous node's reboot completed, so its workloads can
  stabilize. The agent uncordons the node after the reboot only if it
  cordoned it.
- **Mutations must be allowed**: `policy.hostMutations: true` and the agent's
  `-host-mutations`.
- **An ID with no matching function does not block.** The ledger message
  names it, so one profile can cover a fleet with heterogeneous hardware.
- **`enabled: false` (the default) does not undo earlier bindings.** The step
  skips; devices a previous profile moved to vfio-pci stay there. Return a
  device with `driverctl unset-override <pci>` on the host.

### vGPU over SR-IOV VFs (`setvGPUs`)

```yaml
spec:
  devicePassthrough:
    enabled: true
    deviceIDs: [10de:2bb5]
    iommuPassthrough: true
    setvGPUs: true
    vGPUType: DC-48C        # or a MIG-backed type such as DC-2-48C
```

`setvGPUs: true` turns the section into post-Ready NVIDIA vGPU orchestration
for the GPUs selected by `spec.devicePassthrough.deviceIDs` (Ada Lovelace and
newer). **`deviceIDs` is required for vGPU:** only GPUs whose vendor:device ID
is listed are managed, and an empty list configures no vGPU. GPU-class
functions are skipped by the vfio-pci step, while any non-GPU IDs in the list
are still bound to vfio-pci. The vgpu-manager pod owns VF creation and leaves
the VFs on the nvidia driver.

The pass runs only after the taint is released (otherwise the vgpu-manager
cannot schedule), waits for `sriov_numvfs == sriov_totalvfs` on every selected
GPU, and needs the per-node `nvidia-vgpu-manager-daemonset` pod. It then:

1. Reads `nvidia-smi vgpu -s -v` in that pod and matches `vGPUType` against the
   last token of the type name.
2. Uses the type's `Max Instances` as the number of VFs to configure per GPU.
3. If the type's `GPU Instance Profile ID` is numeric (MIG-backed), checks
   `nvidia-smi mig -lgi`; when no instances exist it runs `nvidia-smi -mig 1`
   and `nvidia-smi mig -cgi <id,id,...> -C` with `Max Instances` copies of the
   profile ID, then waits for the type to appear in `creatable_vgpu_types`.
4. Writes the decimal type ID from `creatable_vgpu_types` to the first
   `Max Instances` VFs of each GPU (`nvidia/current_vgpu_type`) and forces all
   remaining VFs to `0`.

State is reported on the `VGPUConfigured` condition and `status.vgpu`; waiting
and failure states never change the phase or re-apply the taint. A **vGPU type
change** (an active VF carries a different type) is graceful and serialized
across the fleet: only one node gets `VGPUChangeAdmitted=True`; it is drained,
its per-node vgpu-manager pod is deleted (resetting VFs, the driver and MIG
slices), the agent waits for a new Ready manager pod, recreated VFs and a clean
MIG state, then runs the normal configuration and only then uncordons the
node. The window advances when the node's swap annotations are cleared. On
`VGPUConfigured=True`, the controller also labels the node
`nvidia.com/gpu.deploy.sandbox-device-plugin=false`,
`nvidia.com/gpu.deploy.sandbox-validator=false` and
`nvidia.com/gpu.deploy.vgpu-device-manager=false`, disabling the GPU-operator
components that conflict with SR-IOV vGPU. The pass is idempotent and re-runs
after every boot. GPUs exposing `creatable_vgpu_types` are supported; older
MDEV-based GPUs (with `mdev_supported_types`) are reported `Unsupported`.

## ACS disabling and storage-facing bridges (safety)

`policy.disableACS` exists for peer-to-peer traffic (GPU/GPU, GPU/NIC). It must
**never** clear the ACS Control Register on a PCIe bridge that lies upstream of
local storage. On the lab HPE DL380a Gen12 (Xeon 6710E, VT-d translating),
clearing ACS on storage-facing bridges produced silent NVMe data corruption;
clearing it on the GPU-facing bridges only did not.

### Evidence (lab, `7.0.0-44-generic`, VT-d `Default domain type: Translated`, all NVMe `max_sectors_kb=128`)

Harness: 8 concurrent 256 MiB buffered writers, 20 rounds = 40 GB per device,
`sync` + `drop_caches` + sha256 verification. A failure appears as one 4 KiB
page of `0xFF` at offset X plus 16 pages at X + 64 KiB (a 128 KiB writeback
unit), or as an NVMe `I/O Error (sct 0x0 / sc 0x4)` on a 256-block write.

| ACS state | Boot NVMe (HPE RAID1) | Data NVMe (KIOXIA CM7) |
|---|---|---|
| `1d` (enabled) on all bridges | clean — 20 rounds / 40 GB; 60 rounds / 120 GB on a fresh install | clean — same |
| `0000` on every bridge that exposes ACS (today's step) | **corrupt** — 9/20 rounds, silent | **corrupt** — 2/20 rounds + 8 `sc 0x4` |
| `0000` only on GPU-facing bridges (`0000:af:02.0`, `0000:b1:00.0`, `0000:b1:02.0`), storage bridges left `1d` | clean — 20 rounds / 40 GB | clean — 20 rounds / 40 GB |

The tight A/B was within one boot: same kernel, packages, command line and
boot ID; only the ACS registers changed (`1d` → `0000`) and a clean run became
a corrupting one. Workarounds that hide the fault (`iommu=pt`,
`max_sectors_kb=64`) confirm the path: VT-d translated DMA of buffered
requests larger than 64 KiB.

### Safe rule

- **Never clear ACS on a bridge that is an ancestor of a local block device** —
  NVMe, SATA/SAS/RAID controllers, including the boot device (which may be an
  NVMe RAID controller; on the lab node `/` is behind `0000:3d:06.0` and the
  data LVM is behind `0000:89:02.0`, `0000:89:04.0`, `0001:89:02.0` and
  `0001:89:04.0`).
- GPU-facing bridges are safe to clear (verified).
- NIC-facing bridges are safe to clear in our test: ACS `0000` only on
  `0001:63:02.0` (the bonded `bnxt_en` NICs' root port), with the storage and
  GPU bridges left `1d`, gave 0 mismatches and 0 `sc 0x4` over 40 GB per
  device. They are still not needed for the storage fix — the rule is about
  storage-facing bridges only.
- If the topology cannot be resolved, **fail safe**: clear nothing and report
  `Blocked`/`Failed` with the reason. A blanket sweep over every device is not
  acceptable.

### Deriving the exclusion set (host sysfs)

The agent pod sees the host PCI tree through `/sys` read-only. Do **not** derive
NVMe bridges from `/sys/block/nvme*n1/device`: with NVMe multipath that link
points at the virtual subsystem (`/sys/devices/virtual/nvme-subsystem/nvme-subsysN`),
not the PCI function. Enumerate the controller class instead —
`/sys/class/nvme/nvmeX/device` resolves to the PCI function — plus SCSI/SATA
block devices via `/sys/block/sd*/device` (or
`/sys/class/scsi_host/host*/device`). Extract every PCI address component from
the resolved path; all components except the endpoint itself are bridges that
must keep ACS:

```sh
# NVMe controllers (PCI-backed), including multipath namespaces
for c in /sys/class/nvme/nvme*; do
  [ -e "$c/device" ] || continue
  p=$(readlink -f "$c/device")
  echo "$(basename "$c") -> $p"
  echo "$p" | grep -oE '[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]' | sed '$d'
done
# SCSI/SATA/SAS disks, if any
for d in /sys/block/sd*; do
  [ -e "$d/device" ] || continue
  p=$(readlink -f "$d/device")
  echo "$(basename "$d") -> $p"
  echo "$p" | grep -oE '[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]' | sed '$d'
done
```

`dm-*`, `md*`, `loop*`, `zram*` and `ram*` are virtual: skip them; their
physical devices are enumerated separately (an LVM root over NVMe is covered by
the controller entry). A fabric controller (NVMe-oF) may resolve to
`/sys/devices/virtual/...` with no PCI components — treat that as "no local
bridges", not an error.

Example for the lab node (after resolution):

| Controller | PCI path components | Bridges to exclude |
|---|---|---|
| `nvme0` (boot) | `0000:3d:06.0` / `0000:3e:00.0` | `0000:3d:06.0` |
| `nvme1` | `0001:89:04.0` / `0001:8b:00.0` | `0001:89:04.0` |
| `nvme2` | `0001:89:02.0` / `0001:8a:00.0` | `0001:89:02.0` |
| `nvme3` | `0000:89:02.0` / `0000:8a:00.0` | `0000:89:02.0` |
| `nvme4` | `0000:89:04.0` / `0000:8b:00.0` | `0000:89:04.0` |

Note the multi-domain form (`0000:` and `0001:`); normalise BDFs the same way
`lspci -d '*:*:*'` prints them. Bridges without an ACS capability (for example
`0000:b0:00.0` on the lab node) already land in the `noACS` bucket on read
error; that is not a failure and must not block the step.

### Implementation checklist

> **Implemented in 1.2.1.** `storageBridgeBDFs()` and the fail-closed
> preconditions live in `internal/agent/steps_mellanox.go`; the sweep skips
> the derived BDFs before any `setpci` read or write, and the ledger names
> them. The optional allowlist in step 6 is *not* implemented — the storage
> exclusion guard is. Live validation is recorded below.

1. `internal/agent/steps_mellanox.go`: add `storageBridgeBDFs()` that walks
   `/sys/class/nvme` (controllers) and `/sys/block/sd*` (SCSI/SATA) as above
   and returns `map[string]struct{}` of bridge BDFs. Make the sysfs roots
   overridable for tests, following the existing `sysClassNetRoot` /
   `defaultSysClassNetRoot` pattern (`writeEcnAttr`, ~L1312). Do not use
   `/sys/block/nvme*n1/device` — under multipath it is the virtual
   nvme-subsystem, not the PCI function.
2. In `stepDisableACS` (~L1342, after the `setpci` and `lspci -d '*:*:*'`
   preconditions), compute the set before the sweep. If the walk fails or
   yields nothing while local block devices exist, return `StepBlocked` with a
   clear reason instead of sweeping.
3. In the per-BDF loop (`val, err := a.setpciACS(bdf, "")`), skip any BDF in
   the set and append it to a new `skippedStorage` bucket. Do not read or write
   those devices.
4. Extend `acsSummary` (~L1400) to name the skipped bridges — "left ACS
   enabled on storage-facing bridges: …" — alongside the existing "disabled ACS
   on: …" list. The step message is the mutation record, so the exclusion must
   be visible there (and counts alone are not enough for these).
5. Keep the post-write readback check for the devices that are written; leave
   the `noACS` and `already` buckets as they are.
6. Optional, stronger design: replace the blanket sweep with an **allowlist**
   of bridges upstream of the P2P targets (`spec.devicePassthrough.deviceIDs`
   and the Mellanox rails). That automatically protects storage and avoids
   touching unrelated bridges, but shared upstream bridges must be included for
   P2P to work. If you take this route, the storage exclusion is still worth
   keeping as a guard.
7. Update the operator-facing text: `chart/nodeprep/README.md` (the
   `policy.disableACS` row, ~L142) and the CRD field description
   (`chart/nodeprep/templates/crd-nodeprepprofile.yaml`, ~L317) currently say
   "Disables PCIe ACS on adapters"; make them state the storage restriction.
8. Tests: unit-test `storageBridgeBDFs` against a temp sysfs fixture covering
   NVMe, SCSI, LVM `dm-*`, both PCI domains and a missing `device` link;
   golden-test the step message with a non-empty `skippedStorage`; and add a
   case where the topology cannot be resolved, expecting `Blocked`.

### Validation on hardware

- After the step, `setpci -s <storage bridge> ECAP_ACS+0x6.w` must still return
  its original value (`1d` on this platform) and GPU-facing bridges must read
  `0000`.
- Run the 40 GB-per-device harness (20 rounds, 8 × 256 MiB buffered writers on
  both the boot and data devices, `sync` + `drop_caches` + sha256): require 0
  mismatches and 0 `I/O Error (sct` lines; 60 rounds per device when time
  allows.
- A failure signature to look for: whole `0xFF`/`0x00` pages in the 1 + 16
  pages-at-64-KiB pattern, or `sc 0x4` on 256-block writes.

#### Live validation (1.2.1, maas-adr-211 / `bm-a-rtx6k-2`)

Same topology as the lab node: `nvme0` behind `0000:3d:06.0`, `nvme1` behind
`0001:89:04.0`, `nvme2` behind `0001:89:02.0`, `nvme3` behind
`0000:89:02.0`, `nvme4` behind `0000:89:04.0`. With `policy.disableACS: true`
temporarily enabled, the step reported:

```
no ACS changes: 56 already clear, 319 without ACS capability;
left ACS enabled on storage-facing bridges: 0000:3d:06.0, 0000:89:02.0,
0000:89:04.0, 0001:89:02.0, 0001:89:04.0
```

Readbacks afterwards: all five storage bridges still `001d`; the GPU-facing
bridges `0000:af:02.0`, `0000:b1:00.0`, `0000:b1:02.0` and the NIC bridge
`0001:63:02.0` read `0000`; `0000:b0:00.0` exposes no ACS capability (the
expected `noACS` case). The step ran no `setpci` against any excluded bridge.
The 40 GB corruption harness was not rerun on this cluster; the exclusion is
the behavior it clears the way for, and the lab A/B above remains the
corruption evidence.

### Why this happens

Clearing ACS (`1d` → `0000`) disables Source Validation, Request Redirect,
Upstream Forwarding and Egress Control on the bridge. VT-d selects the
translation context by Requester ID; with those protections off, multi-page
(128 KiB) writeback can be translated through the wrong context — writes land
in the wrong host pages (the intended LBA still reads erased `0xFF`) or the
mapping fails (`sc 0x4`). Requests at or below 64 KiB, and identity-mapped
(`iommu=pt`) requests of any size, are unaffected. The 64 KiB boundary is
`iova_rcache_range()`; `max_sectors_kb` is 128 KiB because that is the largest
IOVA range-cache class.

### References

- Lab investigation: Ubuntu bug report draft
  `ubuntu-bug-report-nvme-iommu-corruption.md` — ACS A/B, 1+16-page geometry,
  corrupted containerd blobs and Go binaries.
- Lab topology: GPUs `0000:b2:00.0`/`0000:b4:00.0` behind
  `0000:af:02.0`/`0000:b0:00.0`/`0000:b1:00.0`/`0000:b1:02.0`; storage behind
  `0000:3d:06.0` and `0000/0001:89:02.0`/`89:04.0`; NICs
  `0001:64:00.0/.1` behind `0001:63:02.0`.

## Safety model

Any host mutation requires **both**:
1. the agent DaemonSet runs with `-host-mutations` (and `-allow-reboot` for
   reboots), and
2. the profile sets `policy.hostMutations: true` (and `rebootEnabled: true`).

With either absent, steps report `Blocked` with the reason instead of
guessing. This is the v0.1 testing posture: run everything in a lab, watch
the NodePrep object describe what the bash script *would* have done.

## Verbose host-exec logging

By default the agent logs compactly: sweeps and tool queries whose output is
steady-state noise — the ACS `lspci`/`setpci` traffic over every PCI device,
`mlxconfig`/`flint` device queries (each dumps the device's full
configuration/image table), `mlnx_qos` readbacks — run quiet, and the step
message in the NodePrep status is the record ("disabled ACS on: …"). To see
every host exec in full while troubleshooting, either pass `-verbose` to the
agent or toggle it on a running cluster without touching the manifest:

```sh
kubectl -n nodeprep-system set env daemonset/nodeprep-agent NODEPREP_VERBOSE=true   # on
kubectl -n nodeprep-system set env daemonset/nodeprep-agent NODEPREP_VERBOSE-      # off
```

Both roll the agent pods; with verbose off again, quiet sweeps go silent.

## Updating a NodePrepProfile without conflicts

`kubectl apply -f profile.yaml` fails with *"the object has been modified;
please apply your changes to the latest version"* when the manifest — or the
`kubectl.kubernetes.io/last-applied-configuration` annotation recorded on
the live object by an earlier apply — carries a stale `resourceVersion`
(e.g. after exporting a profile from another cluster). The stale RV rides
into the merge patch as an optimistic-concurrency guard and the API server
rejects it.

Fix on the live object (one-time per profile):

```sh
kubectl annotate nodeprepprofile <name> \
  kubectl.kubernetes.io/last-applied-configuration-
```

Then keep profiles free of server-side metadata: strip `resourceVersion`,
`uid`, `creationTimestamp` and `generation` from exported manifests before
re-applying (or manage profiles with `kubectl apply --server-side -f ...`,
which ignores the annotation entirely).

## Cluster manifests are externally managed

On clusters where CRDs and RBAC are installed and enforced by an external
management system (GitOps/cluster-API-style drift reversion), the
`manifests/crd-*.yaml` and `manifests/rbac.yaml` files cannot be changed by
applying to the cluster directly — the external system reverts the drift,
and a reverted CRD silently **prunes** any spec fields it no longer knows
(nodes de-adopt with "no longer matches any profile"). Land CRD and RBAC
changes in the external system first; `kubectl apply` of those manifests is
a stopgap. For live profile edits prefer JSON patches
(`kubectl patch --type=json`), which never replay
`last-applied-configuration`.

## Try it (kind)

```sh
make image-controller image-agent          # docker.io/kreeuwijk/ai-nodeprep:0.1.45-{controller,agent}
kind load docker-image docker.io/kreeuwijk/ai-nodeprep:0.1.45-controller \
                        docker.io/kreeuwijk/ai-nodeprep:0.1.45-agent
make manifests-install                     # manifests reference the image tags
make sample                                # apply the example profile
kubectl label node <node> node.spectrocloud.com/ai-worker=true
```

`make image-multi` builds and pushes both images for amd64 and arm64 to
Docker Hub (run `docker login` first); `VERSION=... make image-controller`
overrides the version.

Watch it work:

```sh
kubectl get nodeprep -w          # PHASE / PROFILE / REBOOTS / Boot Verified
kubectl describe nodeprep <node> # step ledger, events, blocked reasons
kubectl get node <node> -o jsonpath='{.metadata.labels}' # legacy mirror
```

Without real Mellanox hardware the hardware steps complete as "skipped: no
Mellanox hardware present" and the node walks to Ready; with hardware and
mutations off it parks Blocked with the exact reason the bash script would
have been needed.

## Development

```sh
make build   # bin/controller, bin/agent
make test
make vet
```

Client-go v0.31 only — no controller-runtime, no codegen. Objects are read
through the dynamic client and decoded into the plain structs in
[api/v1alpha1/types.go](api/v1alpha1/types.go), so the API types need no
deepcopy machinery. The vendored dependency set is small enough to build
offline from the module cache.

Layout:

```
api/v1alpha1/        types (NodePrepProfile, NodePrep)
internal/phases/     phase machine + legacy label mapping
internal/k8sutil/    events, conditions, node taint/label patching
internal/controller/ adoption, decisions, CAPI pause
internal/agent/      poll loop, step ledger, inventory, step implementations
cmd/controller, cmd/agent
manifests/           CRDs, RBAC, Deployment, DaemonSet
samples/             example profile
```
