# Hot-plugged volumes

A `SwiftVolumeAttachment` attaches a PersistentVolumeClaim to a running
SwiftGuest as a virtio-blk disk, and detaches it, without restarting the
guest. The guest sees the disk at `/dev/disk/by-id/virtio-<serial>`.

The feature is off by default. Turn it on in the chart:

```yaml
swiftGuest:
  volumeHotplug:
    enabled: true
    kubeletRootDir: /var/lib/kubelet   # kubelet's --root-dir on guest nodes
```

Guests started before it was on cannot hot-plug until they restart: their
launcher pod lacks the mount it needs. Their attachments wait with
`LauncherUnsupported`.

## Requirements

- The guest runs on Cloud Hypervisor, has no GPU, and sets
  `spec.guestAgent.enabled: true`. The guest agent tells whether the guest
  still uses a disk before it is unplugged.
- The claim is `volumeMode: Block` and is provisioned by a CSI driver.
- At most 16 attachments per guest.
- A claim can be attached to two guests at once only if it is
  `ReadWriteMany` and every attachment of it is `readOnly`.

## Attach

```yaml
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftVolumeAttachment
metadata:
  name: db-data
spec:
  guestRef: {name: db-0}
  pvcRef: {name: db-data}
  readOnly: false
```

```bash
kubectl get sva db-data
```

```
NAME      GUEST   PVC       PHASE      SERIAL                 AGE
db-data   db-0    db-data   Attached   ks9f2c41d07b3e8a6c55   12s
```

In the guest:

```bash
ls -l /dev/disk/by-id/virtio-ks9f2c41d07b3e8a6c55
```

The spec is immutable. To change an attachment, delete it and create a new
one.

## Detach

Delete the attachment. It stays `Detaching` until the guest has let go of the
disk: unmount it first. While the guest still mounts it, swaps on it, has a
device-mapper or md device on it, or a process holds it open, the attachment
reports `InUse=True` with what holds it, and the disk stays attached.

```bash
kubectl delete sva db-data
kubectl get sva db-data -o jsonpath='{.status.conditions[?(@.type=="InUse")].message}'
```

For a guest whose agent no longer answers, force it. The guest loses the
disk under whatever was using it:

```bash
kubectl annotate sva db-data kubeswift.io/force-detach=true
```

## swiftctl

`swiftctl volume` wraps the same objects:

```bash
swiftctl volume attach db-0 db-data --wait      # creates SwiftVolumeAttachment db-0-db-data, waits for Attached
swiftctl volume list db-0                       # NAME GUEST PVC MODE PHASE SERIAL AGE
swiftctl volume detach db-0 db-data --wait      # by PVC or attachment name
swiftctl volume detach db-0 db-data --force     # sets kubeswift.io/force-detach first
```

`attach` takes `--name` (default `<guest>-<pvc>`) and `--read-only`; `--wait`
prints the guest's `/dev/disk/by-id/virtio-<serial>` path.

## Metrics

| Metric | What |
|---|---|
| `kubeswift_volume_attachments{namespace,phase}` | Attachments by phase, from cluster state at scrape time |
| `kubeswift_volume_attach_seconds{namespace}` | Creation to `Attached` |
| `kubeswift_volume_detach_seconds{namespace}` | Deletion to the volume being released |
| `kubeswift_volume_detach_blocked_total{namespace,reason}` | Detaches the guest blocked (`reason="InUse"`) |

## Lifecycle

| Event | What happens |
|---|---|
| Guest stopped, or its launcher restarts | The attachment goes `Pending` (`GuestNotRunning`) and the volume leaves the node. When the guest runs again the disk is plugged in again, a few seconds after boot. |
| Guest deleted | The attachment waits (`GuestNotFound`). It is not owned by the guest. |
| In-guest reboot | The disk stays. |
| Offline migration | The disk is plugged in again on the target node. |
| Live migration | Works when every attachment is `Attached` and its claim is `ReadWriteMany` and `Block`; otherwise refused, naming the volume. The disk moves with the VM; see [Live migration](#live-migration). |
| Snapshot with memory (local, s3, oci) | Refused while the guest has an attachment. A `csi-volume-snapshot` (disk only) works and does not include the hot-plugged disk. |

The guest's `status.hotplugVolumes` lists the disks its launcher has.

## How it works

The controller creates an attachment pod on the guest's node that uses the
claim, so kubelet attaches the volume through its CSI driver. The pod is
unprivileged and only sleeps. The controller then writes the guest's set of
volumes onto its launcher pod. The launcher reads the device kubelet
published for the attachment pod, under
`<kubelet root>/plugins/kubernetes.io/csi/volumeDevices/`, which it mounts
read-only, and plugs it into Cloud Hypervisor. It never takes a device number
from an annotation.

## Live migration

A guest with hot-plugged volumes live-migrates when:

- every attachment is `Attached` (not being plugged in, not being deleted);
- every attached claim is `ReadWriteMany` and `volumeMode: Block`, because
  both nodes hold it during the transfer;
- the guest's launcher started on a release that supports it (launcher
  feature `hotplug-migration`). An older one fails the migration at
  `Preparing` with `EligibilityMismatch`; restart the guest first.

While the migration is `Preparing`, the controller creates a second
attachment pod for each volume on the target node and waits until it runs.
The destination launcher makes each disk's device node, at the path the
source uses, before it receives the VM; the disk arrives with the VM, with
the same serial, so nothing changes inside the guest.

During the migration:

- a new attachment waits (`Pending`, `MigrationInProgress`) until it ends;
- deleting an attachment does not unplug the disk mid-transfer. It stays
  `Detaching` (`MigrationInProgress`) and detaches after the migration, from
  wherever the guest then runs.

After the cutover the source node's attachment pod is removed once the source
launcher is gone. If the migration is cancelled or fails, the target node's
attachment pod is removed once the destination launcher is gone, and the
guest keeps the disk on its source node.

## Troubleshooting

`kubectl describe sva <name>` shows the phase, the `Ready` reason and the
events (`VolumeAttached`, `DetachBlocked`, `ForcedDetach`, `VolumeDetached`).

| Reason | Meaning |
|---|---|
| `LauncherUnsupported` | The guest's launcher started before the feature was on. Restart the guest. |
| `AttachingToNode` | The attachment pod is not running yet: the CSI driver is attaching the volume. `kubectl describe pod <sva>-att-…` |
| `PVCNotBound` | The claim waits for its first consumer, or cannot be provisioned. |
| `VolumeUnsupported` | A requirement above is not met; the message says which. |
| `LauncherFailed` | The launcher could not plug the disk in: `NoPCISlot`, `DeviceRefused` (the published device failed a sanity check) or `AddDiskFailed` (Cloud Hypervisor's error). |
| `DetachBlocked` | The guest still uses the disk. |
