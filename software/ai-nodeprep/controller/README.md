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
- **Taint contract** (design §6.1): `spectrocloud.com/nodeprep:NoSchedule` is
  applied at adoption and released **only** when the node reaches Ready with
  boot-verify passed on the current boot. Because taints live in etcd, a
  post-Ready reboot can't race workloads: drift or a new boot re-verifies,
  and failure re-applies the taint.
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
- **PCI passthrough (1.2.0)**: `spec.devicePassthrough` binds every PCI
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

## PCI device passthrough (1.2.0)

`spec.devicePassthrough` prepares PCI functions for userspace assignment
(KubeVirt host devices) by moving them from their host driver to `vfio-pci`:

```yaml
spec:
  devicePassthrough:
    enabled: true
    deviceIDs:
      - 10de:2bb5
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
  off` suppresses the staging, leaving the operator responsible.
- **Mutations must be allowed**: `policy.hostMutations: true` and the agent's
  `-host-mutations`.
- **An ID with no matching function does not block.** The ledger message
  names it, so one profile can cover a fleet with heterogeneous hardware.
- **`enabled: false` (the default) does not undo earlier bindings.** The step
  skips; devices a previous profile moved to vfio-pci stay there. Return a
  device with `driverctl unset-override <pci>` on the host.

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
