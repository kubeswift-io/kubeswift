# Boot from an existing PVC

A SwiftGuest can boot from a PersistentVolumeClaim you already have, such as an
imported appliance disk. Nothing is copied, and the PVC outlives the guest.

```yaml
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuest
metadata:
  name: appliance
spec:
  rootPVCRef:
    name: appliance-disk
  guestClassRef:
    name: medium
```

`rootPVCRef` replaces `imageRef`. A guest sets exactly one of `imageRef`,
`rootPVCRef`, `kernelRef` and `cloneFromSnapshot`.

| | `imageRef` | `rootPVCRef` |
|---|---|---|
| Root disk | the guest's own copy of a SwiftImage | your PVC, as it is |
| Size and storage class | from the SwiftGuestClass | the PVC's |
| When the guest is deleted | deleted with it | kept |

KubeSwift never writes to the PVC object: no owner, label or annotation. The
field cannot be changed on an existing guest. To boot another disk, delete the
guest and create it again.

## What the PVC must hold

A bootable **raw** disk with a partition table, in the guest's namespace.

- `volumeMode: Block`: the device is the disk.
- `volumeMode: Filesystem`: the disk is a regular file `image.raw` in the root of
  the volume. `disk.img` is used when there is no `image.raw`.

The disk boots with UEFI, like an imported SwiftImage. It is not resized: to
grow it, expand the PVC (and the file, on a Filesystem volume) while the guest
is stopped, then grow the partition in the guest.

If the disk cannot be used, the launcher does not start the VM. The guest is
`Failed` and says why:

```bash
kubectl get swiftguest appliance -o jsonpath='{.status.conditions[?(@.type=="StorageReady")]}'
```

```json
{"type":"StorageReady","status":"False","reason":"RootDiskUnsupported","message":"image.raw holds a qcow2 image; the disk must be raw (convert it with qemu-img convert -O raw)"}
```

Fix the disk, then delete the guest's launcher pod. With
`runPolicy: RestartOnFailure` the guest tries again by itself.

Without an image to take it from, set `spec.osType: windows` for a Windows disk.
Set a `seedProfileRef` only if the disk runs cloud-init (or cloudbase-init).

With a seed profile, cloud-init identifies the VM by the guest's namespace and
name. A guest created again under the same name keeps its SSH host keys and does
not run first-boot setup again. Under another name, cloud-init treats the disk as
a new instance: it generates new host keys and sets the hostname. The data stays.

## One guest at a time

Two VMs on one disk destroy it, and `ReadWriteOnce` does not stop two pods on the
same node. A guest is started only when nothing else uses its PVC. Until then it
stays in `Scheduling`, with `StorageReady=False`, reason `RootDiskInUse`, and the
message names the holder:

- another SwiftGuest that boots from the PVC, or has it as a data disk or
  filesystem. The older guest wins; a guest with `runPolicy: Stopped` does not
  count, unless a migration, restore, snapshot or image publish is working on it.
- a pod that mounts the PVC and has not finished, whoever created it.
- a [SwiftVolumeAttachment](volume-hotplug.md) older than the guest. A younger
  one is refused.
- another object the PVC belongs to: a guest's own root disk or a SwiftImage's
  disk. Copy it into a PVC of your own instead (a PVC with `dataSource`, if the
  CSI driver can clone).

So you can create the replacement first and delete the old guest after: the new
one starts once the old launcher is gone.

KubeSwift cannot stop a pod of yours from mounting the PVC after the guest has
started. Use `ReadWriteOncePod` where the CSI driver supports it; live migration
needs `ReadWriteMany` instead.

A PVC that does not exist yet is not an error either: the guest waits
(`Resolved=False`, `RootDiskNotFound`) and starts when it appears.

## Other features

| Feature | With `rootPVCRef` |
|---|---|
| Stop, start, restart, GPU, seed profile, data disks | works |
| Offline migration, node drain | works if the volume can attach on the target node |
| Live migration | needs the PVC itself to be `ReadWriteMany` and `volumeMode: Block` |
| SwiftSnapshot, `cloneFromSnapshot`, SwiftImagePublish | works; the clone gets its own disk |
| SwiftRestore of a CSI snapshot to a new guest | works; the new guest and the restored PVC belong to the SwiftRestore and are deleted with it, as for any guest |
| SwiftRestore of a CSI snapshot in place | refused: it replaces the guest's PVC |
| SwiftRestore of a memory snapshot in place | works |
| SwiftRestore of a memory snapshot to a new guest | refused; use `cloneFromSnapshot` |
| SwiftGuestPool template | refused: the replicas would share a disk |
| SwiftGuestClass with `sharedBaseDisk` | refused |

## Import a disk image

```bash
swiftctl volume import appliance-disk --size 20Gi \
  --from-url https://example.com/appliance.qcow2 --sha256 "$SUM"
```

creates the PVC, writes the image to it and returns when a guest can boot from
it. The image is raw or qcow2, plain or compressed with gzip or xz.

| Flag | |
|---|---|
| `--from-url` | `https` URL, downloaded from inside the cluster. Anyone who can read Jobs in the namespace can read it, with any token in it |
| `--sha256` | checksum of the file as downloaded, before decompression |
| `--size`, `--storage-class`, `--volume-mode`, `--access-mode` | the PVC; `Block` and `ReadWriteOnce` by default |
| `--node-selector` | labels of the node to import on. With a `WaitForFirstConsumer` storage class the disk is provisioned for that node, so choose one the guest can use too |
| `--importer-image`, `--image-pull-secret` | for a registry mirror: the `swiftletd` image of the same version as `swiftctl`, which is the default |
| `--detach`, `--timeout` | do not wait, or not as long |

The import is an unprivileged Job, `appliance-disk-import`; the cluster's
KubeSwift version does not matter. A qcow2 image also needs room on the node for
the decompressed file.

It needs `create` and `get` on PersistentVolumeClaims and Jobs, `list` and
`delete` on pods, and `get` on `pods/log`. The `kubeswift-vm-editor` role is not
enough: a Job creates pods, which that role leaves out on purpose. An
administrator runs the import for such a namespace, or a SwiftImage does (the
guest then gets its own copy).

An existing PVC is never written. If the command was interrupted, the Job goes
on; run the command again to see whether the import is running, has failed (and
why) or is complete. After a failure the volume does not look like a disk: the
partition table, or the name `image.raw`, is written last, and a guest that tries
to boot it fails with `RootDiskUnsupported`.

Kubernetes keeps a PVC while a pod refers to it, even a finished one. The command
removes the pod of a completed import. After a failed or detached one, delete the
Job along with the PVC, or the PVC stays in `Terminating`:

```bash
kubectl delete job/appliance-disk-import pvc/appliance-disk
```

Then boot from it:

```bash
kubectl apply -f config/samples/storage/existing-pvc-guest.yaml
```

(put your SSH key in its seed profile first). Create the guest after the import
is complete: created together, its launcher can start before the import does and
find an empty disk.

Without `swiftctl`, [existing-pvc-import.yaml](../../config/samples/storage/existing-pvc-import.yaml)
is a Job that does the same, without the checks.
