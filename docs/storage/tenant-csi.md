# Tenant CSI driver (csi.kubeswift.io)

A Kubernetes cluster running inside SwiftGuests (a tenant cluster, for
example one made by the Cluster API provider) can use persistent volumes whose
storage lives in the infrastructure cluster. The driver attaches each tenant
volume to the guest behind a tenant node as a
[hot-plugged volume](volume-hotplug.md).

It runs in two halves:

| Half | Runs in | Does |
|---|---|---|
| Controller plugin | the infrastructure cluster, in the namespace of the tenant's SwiftGuests, with the CSI provisioner and attacher sidecars | creates a Block PVC per tenant volume (`<cluster>-<volume>-<hash>`), and a SwiftVolumeAttachment to attach it to a tenant node's guest |
| Node plugin | the tenant cluster, a DaemonSet | finds the disk by its serial under `/dev/disk/by-id`, formats and mounts it for a Filesystem volume or binds the device for a Block volume |

The node plugin holds no credential for the infrastructure cluster. The
controller plugin's ServiceAccount can only create and delete PVCs and
SwiftVolumeAttachments in its namespace and read SwiftGuests: through the
driver a tenant cannot reach a guest's image, host paths, GPU or network. The
controller plugin only attaches and deletes claims it created for its tenant
cluster (label `csi.kubeswift.io/cluster`), so a tenant PersistentVolume naming
some other claim in the namespace is refused.

## Requirements

- Volume hotplug on (`swiftGuest.volumeHotplug.enabled`) and Cloud
  Hypervisor guests.
- The guest agent running in each tenant node: `spec.guestAgent.enabled: true`
  on its SwiftGuest **and** the agent installed (the `guest-agent` seed
  profile's `runcmd`, or an image that has it). Setting the field alone is not
  enough. Detaching asks the agent whether the disk is still in use; without an
  answer a tenant volume stays attached (`DetachBlocked`) until someone sets
  `kubeswift.io/force-detach=true` on its SwiftVolumeAttachment.
- An infrastructure StorageClass that provisions Block volumes through CSI.
- Each tenant Node's `spec.providerID` is `kubeswift://<namespace>/<guest>`.
  The Cluster API provider sets it. The controller plugin reads it with the
  tenant kubeconfig to find a node's guest, and refuses a guest in another
  namespace. Without `--tenant-kubeconfig` a node's name is taken as its
  guest's name.
- At most 16 volumes per tenant node (the hot-plug cap), reported to the
  scheduler as the node's attach limit.

## Install

The reference manifests are in [`config/csi/`](../../config/csi/):

- `infra-controller.yaml`: apply in the infrastructure cluster, in the tenant
  cluster's namespace. Set the namespace, the tenant cluster name (its
  kubeconfig is the Secret `<cluster>-kubeconfig`) and the image.
- `tenant-node.yaml`: apply in the tenant cluster (CSIDriver, DaemonSet).
- `tenant-storageclass.yaml`: an example tenant StorageClass.

The image is `ghcr.io/kubeswift-io/kubeswift/kubeswift-csi:<version>`.

## StorageClass parameters

| Parameter | Default | Meaning |
|---|---|---|
| `infraStorageClass` | the infrastructure default | the infrastructure claim's StorageClass (empty: the default) |
| `infraAccessMode` | `ReadWriteOnce` | `ReadWriteMany` lets the tenant node holding the volume be live-migrated (the storage must support RWX Block) |
| `csi.storage.k8s.io/fstype` | `ext4` | the filesystem of a Filesystem volume (`ext4`, `xfs`) |

A blank disk is formatted on first use; a disk with a filesystem is mounted as
it is.

## Limits

- One tenant node at a time per volume (`ReadWriteOnce` and
  `ReadWriteOncePod`); a multi-node access mode is refused.
- No snapshots, clones or online resize through the driver.
- Detaching waits for the guest to release the disk. Kubelet unmounts it
  first, so this is normally immediate; a disk still in use inside the guest
  keeps the attachment `Detaching` and the tenant VolumeAttachment pending.

## Troubleshooting

In the infrastructure namespace, `kubectl get sva -l csi.kubeswift.io/cluster=<cluster>`
lists the attachments, and `kubectl describe sva <name>` says why one is not
`Attached`. The controller plugin returns that message to the attacher, so it
also shows in the tenant's `kubectl describe volumeattachment`.

## Testing

`make tenant-csi-test` runs the driver against two real guests without a tenant
cluster: the controller plugin runs locally as the ServiceAccount from
`config/csi/infra-controller.yaml`, the node plugin runs inside each guest. It
checks create, attach, the refusals (foreign PVC, second node, delete while
attached), a filesystem moved between guests with its data, a raw block volume
and delete. It needs volume hotplug on, Go, and KVM nodes; set `NODE_A` and
`NODE_B` to put the guests on different nodes. See `test/storage/tenant-csi.sh`.
