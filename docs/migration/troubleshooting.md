# Migration — Troubleshooting

| Symptom | Likely cause | Diagnostic / fix |
|---|---|---|
| Webhook rejects with "another SwiftMigration is already in progress" | A previous migration's `kubeswift.io/migration-in-progress` annotation is stranded on the SwiftGuest (likely from a force-deleted SwiftMigration that bypassed the finalizer) | `kubectl annotate swiftguest <name> kubeswift.io/migration-in-progress-` to clear, then resubmit. |
| Webhook rejects with "VFIO devices ... cross-node migration is not supported in Phase 1" | Guest has `gpuProfileRef` set or a `type: sriov` interface | Phase 1 doesn't ship cross-node GPU/SR-IOV migration. Phase 4+ work. |
| Webhook rejects with "default node-local bridge networking; cross-node migration would change the guest's IP" | Guest is on default networking and target ≠ source | Add `spec.allowIPChange: true` to the SwiftMigration to acknowledge the IP change, OR attach the guest to a multi-node network (Multus + macvlan, OVN-K layer-2). |
| Webhook rejects with "target node ... is cordoned" | Target node has `spec.unschedulable=true` | `kubectl uncordon <target>` or pick a different target. |
| `phase=Failed`, `failureMessage` mentions "insufficient CPU/memory headroom" | Capacity check found the target doesn't fit the guest | `kubectl describe node <target>` to see allocated resources; either pick a different target or free capacity. |
| `phase=Validating`, `phaseDetail` "waiting for terminating pods on the target node to release resources" | The target fits the guest only once pods already being deleted there are gone, typically a cancelled or failed migration's destination pod | Normal for up to about 30 s (the launcher's grace period). After 2 minutes the migration fails with "insufficient CPU/memory headroom"; a pod stuck terminating that long usually has a finalizer or an unreachable kubelet: `kubectl get pods -A --field-selector spec.nodeName=<target>`. |
| `phase=Validating`, `phaseDetail` "waiting for the guest's volumes to detach from another node" (live) | One of the guest's volumes is still attached to a node other than the source's: typically the target of a failed live attempt (the attach can complete after its destination pod is deleted, and Kubernetes detaches it minutes later), or the source of a migration that has just completed. Starting the attach to the new target now would stall. `Compatible` is `Unknown` with reason `AwaitingVolumeDetach`, and its message names the PVC, node and VolumeAttachment. | Normal for a few minutes after a failed attempt (about 4 in the lab). After 5 minutes the migration fails, naming the attachment: check it with `kubectl get volumeattachments` and the storage driver. |
| `phase=Preparing` stuck at "waiting for volume detach" for >60s on Longhorn | The CSI driver is slow to release the VolumeAttachment, OR a stale VA from a prior failed migration on a different node is referencing the same PV | Inspect: `kubectl get volumeattachment | grep <PV>`. If a stale VA exists on an unrelated node, delete it manually. Otherwise wait — Longhorn typically clears within 90s. |
| `phase=Failed`, `failureReason=DstNeverReady` (live) | The destination pod did not become Ready within 60 s. The `failureMessage` says why, from the pod's volume attachments, its status and its latest Warning events: for example `PVC "<root>" not attached to node <target> (VolumeAttachment csi-…)` (a volume still attaching; Kubernetes raises `FailedAttachVolume` only when the attach call times out, often after the 60 s), `Warning FailedAttachVolume: AttachVolume.Attach failed for volume … failed to attach to node <target>`, `not scheduled: Unschedulable: …` or `container "launcher" waiting: ImagePullBackOff: …`. The same text is recorded as a `DestinationPodNeverReady` Warning event on the SwiftMigration. | Act on the cause the message names. The destination pod is deleted when the migration fails; its events remain for an hour by default: `kubectl get events -n <ns> --field-selector involvedObject.name=<dst-pod>`. `FailedAttachVolume` on Longhorn: Longhorn does not live-migrate a volume while one of its replicas is still rebuilding (the engine lists it in mode `WO`; a new volume builds its replicas for minutes after it is created), and its attachment ticket reads "waiting for volume to migrate to node <target>". A volume that is only `degraded` because a replica cannot be scheduled does migrate. Wait until the rebuild is done (`kubectl -n longhorn-system get volumes.longhorn.io <pv>` shows `ROBUSTNESS` `healthy`, or no replica rebuilding), then migrate again. The attach to the target can still complete after the destination pod is deleted, and stays for a few minutes (about 4 in the lab) before Kubernetes detaches it; the guest on the source is unaffected. A new live migration of the guest waits for that attachment to go, in `Validating` (see the `AwaitingVolumeDetach` row). Events are quoted only when the controller's role grants `list` on events, as the chart and kustomize install do from v0.15.0. |
| `phase=Failed`, `failureReason=EligibilityMismatch` (live), message names a data disk, filesystem, hot-plugged volume, VFIO device or primary UDN | The guest cannot be live-migrated: a data disk, hot-plugged volume or PVC-backed filesystem that cannot be attached on two nodes at once (anything but `ReadWriteMany`, and `Block` for a disk), a hot-plugged volume that is not `Attached` yet or is being detached, a launcher too old to carry hot-plugged volumes (`hotplug-migration` missing; restart the guest), a GPU or SR-IOV device, a virtiofs or vhost-user backend, or a namespace on a primary user-defined network. Refused before anything is stopped; the guest keeps running. | Migrate with `mode: offline` (or `auto`, which picks offline for such guests), or put the data disks on `ReadWriteMany` + `Block` storage. See [Migratable guests](migratable-guests.md). |
| `phase=Failed`, `failureReason=ImageTagMismatch` (live) | The source launcher pod's spec was changed after the controller created it: `metadata.generation` above 1, or a container restarted (a launcher container restarts only after its spec changed). Typically a patched container or init-container image; the copy to the destination would run it. A launcher from an earlier KubeSwift release is not a mismatch. | Find who changed the pod (`kubectl get pod <launcher> -o yaml`: `metadata.generation`, `spec` images, `status.containerStatuses[].restartCount`; the API audit log names the user). The pod cannot be repaired in place: stop and start the guest to get a new launcher pod, then migrate. |
| `phase=Resuming` stuck for ~30s | Normal: the guest VM is cold-booting on the destination node (~17s typical). The controller is not stuck. | Wait. `swiftctl migration describe` includes a UX hint during this window. |
| `phase=Resuming` stuck for >5min | The destination launcher pod failed to start (image pull, scheduling failure, volume attach, kubelet error) | `kubectl describe pod <guest>` on the destination, or `kubectl logs <guest>` for swiftletd output. If `spec.timeout` runs out, the `Timeout` failure message ends with why the destination pod is not Ready (`destination pod "<guest>" is not Ready: …`), also recorded as a `DestinationPodNotReady` Warning event. |
| `phase=Completed` but the guest's IP changed | Default node-local networking + cross-node migration with `allowIPChange: true` | Expected behaviour. Operators using service discovery should rely on Service selectors, not hardcoded IPs. |
| `phase=Failed reason=MigrationFailed`, message "destination pod scheduled on X, expected Y (atomicity invariant violated)" | A race between the migration controller's combined patch and the SwiftGuest controller landed the pod on the wrong node | Should be unreachable in normal operation. Surface to maintainers; the `client.MergeFrom` patch is supposed to be atomic. |
| SwiftMigration deletion appears stuck | Controller hasn't run cleanup yet — the finalizer (`migration.kubeswift.io/cleanup`) blocks GC until the source-guest annotation is cleared and (pre-cutover) runPolicy is restored | Check controller logs. `kubectl get swiftmigration <name> -o yaml` to see the finalizer. **Do NOT remove the finalizer manually** — let the controller finish; otherwise the source guest may be left annotated + Stopped. |
| Guest left in `runPolicy=Stopped` after a Failed migration | Pre-cutover failure should have restored runPolicy=Running automatically; this is a controller bug if observed | `kubectl patch swiftguest <name> --type merge -p '{"spec":{"runPolicy":"Running"}}'` to recover. File an issue. |

## Useful commands

```bash
# List all in-flight migrations across the cluster.
swiftctl migration list -A

# Detail on a specific migration.
swiftctl migration describe <name>

# Watch progression.
kubectl get swiftmigration <name> -w

# Inspect the source SwiftGuest's annotations to confirm
# migration-in-progress state.
kubectl get swiftguest <guest> -o jsonpath='{.metadata.annotations}' | jq

# Cancel an in-flight migration (the controller's finalizer cleanup
# runs before the resource is GC'd).
swiftctl migration cancel <name>
```

## Reference

- [overview.md](overview.md) — concepts
- [offline-migration.md](offline-migration.md) — operator guide
- [networking-requirements.md](networking-requirements.md) — storage
  and networking constraints
