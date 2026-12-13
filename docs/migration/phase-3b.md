# Live Migration (Phase 3b) — Operator Runbook

> Phase 3b lights up `mode: live` for SwiftMigration: guest memory and
> device state stream to the target node while the VM keeps running, with
> sub-3s operator-visible downtime.
>
> Phase 3a (offline mode) runbook: [`phase-3a.md`](phase-3a.md).

---

## 1. Quick start

```bash
swiftctl migrate <guest> --to <node>
```

With no `--preferred-mode` flag the mode defaults to `auto`: the
controller live-migrates when the guest is eligible (Section 2) and falls
back to offline otherwise. Read the resolved mode back from the
SwiftMigration:

```bash
kubectl get smig -o wide        # MODE column = status.mode (resolved)
swiftctl migration describe <name>
```

To force a mode:

```bash
swiftctl migrate <guest> --to <node> --preferred-mode live
swiftctl migrate <guest> --to <node> --preferred-mode offline
```

`--preferred-mode` maps to the CRD field `spec.mode`; the controller
writes the resolved mode to `status.mode`.

On KubeSwift's default node-local-bridge networking a cross-node
migration changes the guest IP — add `--allow-ip-change` to acknowledge
(see Section 5).

---

## 2. Is my guest live-eligible?

A guest is eligible for live migration when **all** hold:

- **Storage is live-migratable**: either a kernel-boot guest
  (`spec.kernelRef`, no root-disk PVC), or a disk-boot guest on
  **ReadWriteMany + Block** storage backed by a Longhorn StorageClass
  with `parameters.migratable: "true"`.
- **No VFIO/SR-IOV devices**: no `spec.gpuProfileRef` and no
  `type: sriov` interface. These cannot live-migrate (upstream Cloud
  Hypervisor constraint #2251) — use offline.

Check the resolved storage on the guest:

```bash
kubectl get sg <guest> -o jsonpath='{.status.storage}{"\n"}'
# live-eligible disk-boot example:
# {"accessMode":"ReadWriteMany","volumeMode":"Block","storageClassName":"longhorn-migratable"}
```

Eligibility is computed from the resolved spec at admission/validation
time (not read from status), so it is correct even immediately after a
cluster restore.

**Explicit `--preferred-mode live` for an ineligible guest is rejected**
at admission with a structured error telling you which condition failed.
`--preferred-mode auto` silently resolves such a guest to offline
instead.

---

## 3. Reading migration metrics

Two distinct timings are reported; they mean different things.

| Field (`status.`) | `kubectl get smig` column | Meaning |
|---|---|---|
| `observedDowntime` | `Downtime` | Operator-visible cluster downtime: cutover dispatch → guest healthy on the destination. **This is the SLO-relevant number.** |
| `observedTransferDuration` | `Transfer` | Full `vm.send-migration` RPC: pre-copy iterations + final stop-and-copy + finalize. The guest stays **responsive** through almost all of this; it is a capacity-planning input, not downtime. (Offline migrations leave this empty.) |

`swiftctl migration describe <name>` prints both, with an inline gloss,
and — during an in-flight live transfer — a best-effort
`Progress (estimate): N%`.

Empirical baselines (4 GiB guest, default Calico pod network,
`cloud-hypervisor v51.1`):

| Workload | `Transfer` | `Downtime` |
|---|---|---|
| No stress (cluster-validated, disk-boot RWX+Block) | ~38s | ~2.9s |
| stress-ng MED (2×256M dirtying) | ~68s | ~2.6s |
| stress-ng HIGH (50% of RAM dirtied) | ~87s | ~2.6s |

`Downtime` stays bounded ~2–3s across the whole workload range;
`Transfer` scales with the memory dirty rate. Sizing rule of thumb:

```
expected Transfer ≈ (guest_RAM × 1.05) / pod_network_bandwidth
```

For offline migrations, `Downtime` is the whole window (~36–70s on
Longhorn full-copy, ~25s on true CoW drivers) and `Transfer` is empty.

---

## 4. The progress estimate is a heuristic

`describe` surfaces `kubeswift.io/migration-progress-estimate` (emitted
by swiftletd-source every ~5s during the send RPC). It is computed from a
fixed ~108 MB/s Calico-VXLAN bandwidth baseline (spike Q4) and the guest
RAM size — **not** from Cloud Hypervisor's actual per-iteration progress
(CH v51.1 does not expose that). It is capped at 95% and can over- or
under-predict on hostile memory-dirtying workloads or on non-Calico CNIs.
Treat it as a "something is happening" signal, not a precise ETA. It is
annotation-only and not persisted to status.

---

## 5. Caveats

- **IP change cross-node.** Default node-local-bridge networking does not
  preserve guest IPs across nodes; live and offline cross-node both
  require `--allow-ip-change`. For IP preservation, attach the guest to a
  multi-node network (Multus + macvlan, or OVN-Kubernetes layer-2). See
  Tracked Follow-up #1 in `kubeswift_context.md`.
- **VFIO/SR-IOV is offline-only**, permanently (until upstream CH #2251).
  GPU and SR-IOV-NIC guests are rejected for live and must use offline.
- **CPU-feature mismatch is NOT detected.** The validation pipeline does
  not compare source/destination CPU flags. On heterogeneous-microarch
  clusters a live migration can succeed at transfer time and then fault
  in the guest when it loads an unavailable feature. **Operator
  discipline:** verify `lscpu` flag uniformity across nodes that
  participate in live migration. A `swiftctl migrate --check` pre-flight
  is tracked (Follow-up #10).
- **A guest migrates on the launcher it was started with.** The destination
  pod is a copy of the source pod, images included. A KubeSwift upgrade does
  not change the launcher image (swiftletd and Cloud Hypervisor) of guests
  that are already running, and live-migrating one, or draining its node,
  keeps it on that launcher. A guest moves to the new launcher only when its
  launcher pod is recreated (a stop and start, or an offline migration). Up
  to v0.20.0 a guest started before an upgrade could not be live-migrated
  after it (`ImageTagMismatch`). To move a running guest to the current
  launcher, see "Upgrading a guest's launcher" below.
- **Upgrading a guest's launcher** (`spec.launcher: Upgrade`, since
  v0.32.0; `swiftctl migrate <guest> --to <node> --upgrade-launcher`). The
  destination pod is still a copy of the verified source pod, but its
  launcher containers (`launcher`, `network-init` and the other init
  containers the controller builds from the launcher image) run the
  controller's current launcher image. This carries a Cloud Hypervisor or
  swiftletd update to a running guest without a restart. The controller
  decides at Validating and records the move in `status.launcherUpgrade`;
  `LauncherUpgraded` is recorded at completion. It refuses, with
  `LauncherUpgradeUnsupported` and before any destination exists:
  - a source launcher that does not report its Cloud Hypervisor version
    (`kubeswift.io/guest-hypervisor-version`; launchers before v0.23.0);
  - a source Cloud Hypervisor newer than the current launcher's (a chart
    rollback: Cloud Hypervisor never receives from a later release);
  - a source more than two Cloud Hypervisor releases older (Cloud Hypervisor
    receives from its own release and the two before it).

  The same Cloud Hypervisor version is allowed: that is a swiftletd-only
  update. A refused upgrade does not fall back to `Keep`; create the
  migration again without `launcher`, or restart the guest. `Upgrade`
  with `mode: offline` is rejected at admission (an offline migration
  always starts the current launcher). `UpgradeIfCompatible` migrates the
  guest on its own launcher instead of refusing, and reports that in the
  `LauncherUpgrade` condition.
- **The source launcher pod must be unmodified.** A live migration refuses
  (`ImageTagMismatch`) to copy a source pod whose spec was changed after the
  controller created it, such as a patched container or init-container
  image (its `metadata.generation` is above 1, or a container restarted),
  and (`Other`) a pod at the guest's launcher name that the guest does not
  control. On API servers older than Kubernetes 1.33, which do not set a
  pod's generation, each image's repository must match the one the kubelet
  reports.
- **No default `spec.timeout`.** An unset timeout means no runaway gate;
  set `--timeout` (live mode enforces a 60s floor) on workloads where a
  stuck migration must auto-fail. Cancel anytime with
  `swiftctl migration cancel <name>`.

---

## 6. Troubleshooting

- **Stuck in `PreparingLive` / "waiting for destination pod ready":**
  check the destination pod's image-pull status, the migration TCP
  listener bind, and the `kubeswift.io/migration-phase2-unsafe-plaintext: ack`
  annotation. The destination-listener timeout (~60s) drives a
  `DstNeverReady` failure if the source never connects.
- **`Failed`, `failureReason=EligibilityMismatch`:** the guest's storage
  changed to non-live-eligible between submission and reconcile (e.g. the
  PVC rebound to a non-migratable StorageClass). Reconfirm eligibility
  (Section 2) and resubmit, or use `--preferred-mode offline`.
- **`Failed`, `failureReason=RpcError`:** a Cloud Hypervisor error during
  transfer. Tail the source pod's logs for the un-sanitized message:
  `kubectl logs <guest-or-mig-pod> -n <ns>`.
- **`Failed`, `failureReason=DstScheduleFailed` / `DstNeverReady`:** the
  destination pod could not schedule or never reached receive-ready;
  check target-node capacity and the boot-type node label
  (`kubeswift.io/kernel-node=true` for kernel-boot guests). A
  `DstNeverReady` `failureMessage` says why the pod was not Ready, from its
  status and latest Warning events (for example a `FailedAttachVolume` when
  the storage would not attach the volume to the target node); see
  [troubleshooting.md](troubleshooting.md).
- **`describe` shows `Resuming` for a while:** expected — Resuming waits
  for the guest to report healthy on the destination (~17s warm cache).
  The controller is not stuck.
- **Resume after offline migration of a previously live-migrated guest:**
  fixed in TFU #18 — offline now resolves the live-renamed pod correctly.
  If you see an offline migration stuck at "waiting for volume detach"
  on an older build, that is the pre-fix symptom.

---

## 7. Validation history

- PR 1 (#61) — swiftletd send/receive + progress emitter + CRD rename;
  manual-demo walkthrough.
- PR 2 (#64/#65) — controller live-mode integration.
- PR 3 — this UX surface (`--preferred-mode`, `describe` Transfer +
  progress, `Transfer` printer column, this runbook).

## Updating running guests

A KubeSwift upgrade does not touch running guests. Each one reports whether it
still runs an older launcher:

```bash
kubectl get swiftguest -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,CURRENT:.status.conditions[?(@.type=="LauncherUpToDate")].status,WHY:.status.conditions[?(@.type=="LauncherUpToDate")].reason'
```

`Outdated` guests can move without a restart. Roll them one at a time:

```bash
swiftctl guest upgrade-launcher --all-outdated -A --dry-run
swiftctl guest upgrade-launcher --all-outdated -A --allow-ip-change
```

You can also name guests, or take every outdated one on a node with `--node`.
Each guest is live-migrated to another node, the one given with `--to` or one
with room for it. The rollout waits for each migration and stops at the first
that fails; that guest keeps running where it was. A guest whose migration is
refused is listed and skipped, with the reason. Leave out
`--allow-ip-change` to skip the guests whose IP would change.

`RestartRequired` guests move when they are restarted, and the condition's
message says why a live migration cannot do it: a launcher from before v0.23.0, a
Cloud Hypervisor the current one cannot receive from, or a guest that cannot
live-migrate at all (GPU, ReadWriteOnce or Filesystem disks, `sharedBaseDisk`,
node-local virtio devices, `spec.migration.enabled: false`). A hot-plugged volume
does not count: detach it and the guest can move.

Node drains update guests this way by default (`migration.drain.launcher`);
see [Phase 4](phase-4.md#per-guest-drain-policy).
