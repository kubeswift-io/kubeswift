# CRD Reference

All KubeSwift CRDs are `v1alpha1`. KubeSwift ships **22 CRDs across 10 API groups**. This document gives full field detail for the core workload CRDs (SwiftGuest, SwiftGuestClass, SwiftImage, SwiftSeedProfile, SwiftKernel, SwiftGPUProfile, SwiftGPUNode), and concise reference entries — purpose, key fields, and a link to the authoritative feature doc — for the snapshot, migration, pool, sandbox, fleet, and storage-location CRDs. For exhaustive field detail on any CRD, use `kubectl explain <crd>` against an installed cluster.

| CRD | Short | API group | Scope | Reference |
|-----|-------|-----------|-------|-----------|
| SwiftGuest | `sg` | `swift.kubeswift.io` | Namespaced | [below](#swiftguest) |
| SwiftGuestClass | `sgc` | `swift.kubeswift.io` | Cluster | [below](#swiftguestclass) |
| SwiftGuestPool | `sgpool` | `swift.kubeswift.io` | Namespaced | [below](#swiftguestpool) |
| SwiftVolumeAttachment | `sva` | `swift.kubeswift.io` | Namespaced | [below](#swiftvolumeattachment) |
| SwiftImage | `si` | `image.kubeswift.io` | Namespaced | [below](#swiftimage) |
| SwiftImagePublish | `sip` | `image.kubeswift.io` | Namespaced | [below](#swiftimagepublish) |
| SwiftSeedProfile | `ssp` | `seed.kubeswift.io` | Namespaced | [below](#swiftseedprofile) |
| SwiftKernel | `sk` | `kernel.kubeswift.io` | Namespaced | [below](#swiftkernel) |
| SwiftGPUProfile | `sgp` | `gpu.kubeswift.io` | Namespaced | [below](#swiftgpuprofile) |
| SwiftGPUNode | `sgn` | `gpu.kubeswift.io` | Cluster | [below](#swiftgpunode) |
| SwiftSnapshot | `ssnap` | `snapshot.kubeswift.io` | Namespaced | [below](#swiftsnapshot) |
| SwiftRestore | `srst` | `snapshot.kubeswift.io` | Namespaced | [below](#swiftrestore) |
| SwiftSnapshotSchedule | `sss` | `snapshot.kubeswift.io` | Namespaced | [below](#swiftsnapshotschedule) |
| SwiftMigration | `smig` | `migration.kubeswift.io` | Namespaced | [below](#swiftmigration) |
| SwiftSandbox | `sbox` | `sandbox.kubeswift.io` | Namespaced | [below](#swiftsandbox) |
| SwiftSandboxPool | `sboxpool` | `sandbox.kubeswift.io` | Namespaced | [below](#swiftsandboxpool) |
| SwiftArtifactPlacement | `sap` | `sandbox.kubeswift.io` | Namespaced | [below](#swiftartifactplacement) |
| SwiftArtifactVerificationPolicy | `savp` | `sandbox.kubeswift.io` | Cluster | [below](#swiftartifactverificationpolicy) |
| SwiftArtifactExportPolicy | `saep` | `sandbox.kubeswift.io` | Cluster | [below](#swiftartifactexportpolicy) |
| Cluster | `ksc` | `fleet.kubeswift.io` | Namespaced | [below](#cluster) |
| SwiftClusterStorageLocation | `csloc` | `storage.kubeswift.io` | Cluster | [below](#swiftclusterstoragelocation-and-swiftstoragelocation) |
| SwiftStorageLocation | `sloc` | `storage.kubeswift.io` | Namespaced | [below](#swiftclusterstoragelocation-and-swiftstoragelocation) |

## Mutual exclusivity rules

- A SwiftGuest has one boot source: exactly one of `spec.imageRef`, `spec.rootPVCRef`, `spec.kernelRef` and `spec.cloneFromSnapshot`.
- `spec.gpuProfileRef` and `spec.kernelRef` on SwiftGuest are mutually exclusive (GPU boot requires disk boot with UEFI).
- `spec.gpuProfileRef` can combine with `spec.imageRef` or `spec.rootPVCRef`.
- `spec.osType: windows` requires the disk-boot path (`imageRef` or `rootPVCRef`); it is incompatible with `kernelRef`. Windows boots on Cloud Hypervisor via the disk path — see [Windows overview](windows/overview.md).

---

## SwiftGuest

**Group:** `swift.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sg`
**Subresource:** status

Represents a running virtual machine instance.

### Spec

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `osType` | enum | No | `linux` | Guest OS family: `linux` or `windows`. `windows` requires disk boot (`imageRef` or `rootPVCRef`); it selects the Cloud Hypervisor Windows path (`--cpus boot=N,nested=on,kvm_hyperv=on`, `--disk image_type=raw`) and cloudbase-init provisioning. See [Windows overview](windows/overview.md). |
| `imageRef.name` | string | No | — | SwiftImage to boot from (disk boot). The guest gets its own copy, deleted with it. |
| `rootPVCRef.name` | string | No | — | PVC in the guest's namespace that already holds a bootable raw disk. The guest boots from it without a copy, and it outlives the guest. Immutable. See [Boot from an existing PVC](storage/existing-pvc.md). |
| `kernelRef.name` | string | No | — | SwiftKernel to boot from (kernel boot). Mutually exclusive with `gpuProfileRef`. Incompatible with `osType: windows`. |
| `kernelCmdline` | string | No | — | Per-guest kernel command line override (kernel boot only). Overrides SwiftKernel's default cmdline. |
| `guestClassRef.name` | string | Yes | — | SwiftGuestClass providing CPU, memory, and disk size. |
| `seedProfileRef.name` | string | No | — | SwiftSeedProfile for cloud-init (disk boot only). Optional. |
| `runPolicy` | enum | No | `Running` | `Running`, `Stopped`, `RestartOnFailure`, or `Always`. |
| `nestedVirtualization` | enum | No | class setting | `Enabled` or `Disabled`; overrides the class's `nestedVirtualization` for this guest. Takes effect at the next launcher start. |
| `gpuProfileRef.name` | string | No | — | SwiftGPUProfile for GPU passthrough. Mutually exclusive with `kernelRef`. |
| `schedulerName` | string | No | — | kube-scheduler profile for the launcher pod. Use a profile with the `NodeResourcesFit` `LeastAllocated` strategy to bias placement toward less-loaded nodes. Ignored when `nodeName` pins the guest. An unknown name leaves the pod Pending — KubeSwift cannot validate it, since scheduler profiles are not exposed through the API. |

**RunPolicy values:**

| Value | Behavior |
|-------|----------|
| `Running` | Controller ensures VM is running. Creates pod if absent. |
| `Stopped` | Controller does not create a pod, and deletes a running launcher pod with its grace period, so the guest shuts down over ACPI (`Stopping` event). While a migration, restore or snapshot capture is in flight it waits (`StopDeferred` event). |
| `RestartOnFailure` | Restarts on pod failure with exponential backoff. Does not restart on clean exit. |
| `Always` | Restarts on any pod exit with exponential backoff. |

### Status

| Field | Type | Description |
|-------|------|-------------|
| `phase` | string | `Pending`, `Scheduling`, `Running`, `Stopped`, or `Failed`. |
| `conditions[]` | []Condition | Kubernetes conditions. See below. |
| `nodeName` | string | Node where the launcher pod is scheduled. |
| `podRef` | ObjectReference | Reference to the launcher pod. |
| `runtime.pid` | int64 | Hypervisor process PID (set by swiftletd annotation). |
| `runtime.hypervisor` | string | `cloud-hypervisor` or `qemu`. |
| `console.serialSocket` | string | Path to serial.sock inside the launcher pod. |
| `network.primaryIP` | string | The guest's own address on its primary interface. Not unique across guests when `network.primaryIPScope` is `Pod`. |
| `network.primaryIPScope` | string | Where `primaryIP` can be reached from. `Pod`: the launcher's private nat address, from the same range in every launcher pod and reachable only from inside it. `Network`: on a network outside the pod (a multi-node NAD primary or an OVN-Kubernetes primary UDN). Set whenever `primaryIP` is. |
| `network.podIP` | string | IP of the launcher pod running the guest. A nat guest's `spec.network.ports` are reachable on it. |
| `network.interfaces[]` | []GuestNetworkInterface | Interface name + IP pairs. |
| `restartCount` | int32 | Number of times the VM has been restarted. |
| `lastRestartTime` | Time | Timestamp of the last restart. |
| `gpu.devices[]` | []string | PCI addresses of allocated GPUs. |
| `gpu.partitionId` | int | Fabric Manager partition ID. -1 means none. |
| `gpu.numaNodes[]` | []int | NUMA node IDs of allocated GPUs. |
| `gpu.hypervisor` | string | Resolved hypervisor for this guest. |
| `gpu.nodeName` | string | Node where GPUs were allocated. |

**Conditions:**

| Type | Meaning |
|------|---------|
| `Resolved` | All refs (image, kernel, class, seed) have been resolved. |
| `PodScheduled` | The launcher pod has been scheduled to a node. |
| `GuestRunning` | The VM is running (set by swiftletd via kube-rs DynamicObject patch). |
| `GPUAllocated` | GPUs have been allocated by the SwiftGPU controller. |
| `LauncherUpToDate` | Whether the running guest's launcher is the controller's current one. False with reason `Outdated` (a live migration with `launcher: Upgrade` can move it) or `RestartRequired` (only a restart can; the message says why). Absent while nothing runs. |

### Example

```yaml
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuest
metadata:
  name: sample
  namespace: default
spec:
  imageRef:
    name: ubuntu-noble
  guestClassRef:
    name: default
  seedProfileRef:
    name: ssh
  runPolicy: Running
```

---

## SwiftGuestClass

**Group:** `swift.kubeswift.io/v1alpha1`
**Scope:** Cluster
**Short name:** `sgc`

Cluster-scoped template defining default CPU, memory, and disk resources for VMs.

### Spec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `cpu` | Quantity | Yes | Number of vCPUs (e.g. `"2"`). |
| `memory` | Quantity | Yes | Memory size (e.g. `"2Gi"`). |
| `rootDisk.size` | Quantity | Yes | Root disk PVC size (e.g. `"40Gi"`). Should match SwiftImage's `rootDisk.size`. |
| `rootDisk.format` | enum | Yes | `raw` only at runtime. |
| `coreScheduling` | enum | No | `off` (default), `vm`, `vcpu` — SMT side-channel isolation: who may share a physical core. |
| `cpuPinning` | enum | No | `none` (default), `static` — pin each vCPU to one host CPU from the launcher pod's cpuset. See [CPU pinning](performance/cpu-pinning.md). |
| `smtPolicy` | enum | No | `spread` (default), `pack` — which SMT siblings a pinned guest uses. Ignored unless `cpuPinning: static`. |
| `hugepages` | enum | No | `""` (default), `2Mi`, `1Gi` — back guest RAM with hugepages instead of 4K pages. The launcher then requests `hugepages-<size>` equal to the guest's memory, so the node must have the pages reserved or the pod will not schedule. See [hugepages](performance/hugepages.md). |
| `nestedVirtualization` | enum | No | `Enabled` (default) exposes VMX/SVM so guests can run their own hypervisor; `Disabled` hides it (Cloud Hypervisor `nested=off`, QEMU `-cpu host,vmx=off,svm=off`). Nested KVM is host attack surface reachable from the guest: disable it for guests that do not run VMs. A running guest keeps its setting, through live migration and restore, until it restarts. |
| `sharedBaseDisk` | bool | No | `false` (default). `true` gives guests of this class a root disk that is a copy-on-write snapshot of a node-local base shared by every guest of that image, instead of a private copy. **Immutable**, and the disk cannot move: migration is refused in every mode, as are CSI and full-state snapshots. Nodes opt in with `kubeswift.io/basedisk-node=true`. See [shared-base root disks](shared-base-disks.md). |

### Example

```yaml
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuestClass
metadata:
  name: default
spec:
  cpu: "2"
  memory: "2Gi"
  rootDisk:
    size: "40Gi"
    format: raw
```

---

## SwiftImage

**Group:** `image.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `si`
**Subresource:** status

Represents a VM disk image. The controller imports, converts, and patches the image into a PVC.

### Spec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `source.http.url` | string | No* | HTTP(S) URL to download the image from. |
| `source.oci` | OCIImageSource | No* | Golden image in an OCI registry: `repository` plus `tag` or `digest`. Connection settings (`insecure`, `caBundle`, `credentialsSecretRef`, `verifyKeySecretRef`) as written, or, when none is set, from a storage location on the same registry host (`locationRef`, else the defaults); `status.source` records which. See [golden images](registry/golden-images.md#connection-settings-from-a-storage-location). |
| `source.pvcClone` | PVCCloneSource | No* | Copy a disk from a PVC in the image's namespace (`name`; `namespace` empty or the image's own). Block PVC = the disk; Filesystem PVC = `image.raw` at its root. Waits while a pod uses the PVC. See [SwiftImage](api/swiftimage.md#source-pvc-clone). |
| `format` | enum | Yes | Source format: `raw` or `qcow2`. Ubuntu cloud images are `qcow2`. |
| `rootDisk.size` | Quantity | No | PVC size for the imported image (defaults to 10Gi). Should match SwiftGuestClass `rootDisk.size`. |

*Exactly one source must be set.

### Status

| Field | Type | Description |
|-------|------|-------------|
| `phase` | string | `Pending`, `Importing`, `Validating`, `Preparing`, `Ready`, or `Failed`. |
| `sourceFormat` | string | Original format of the source image. |
| `preparedFormat` | string | Runtime format — always `raw`. |
| `preparedArtifact.pvcRef.name` | string | PVC containing image.raw. |
| `preparedArtifact.size` | Quantity | Measured size of image.raw. |
| `conditions[]` | []Condition | Import progress conditions. |

### Example

```yaml
apiVersion: image.kubeswift.io/v1alpha1
kind: SwiftImage
metadata:
  name: ubuntu-noble
  namespace: default
spec:
  format: qcow2
  rootDisk:
    size: "40Gi"
  source:
    http:
      url: https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
```

**Note:** Ubuntu Noble (24.04) is the primary guest OS. All modern Linux distributions are supported thanks to CLOUDHV.fd UEFI firmware.

---

## SwiftImagePublish

**Group:** `image.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sip`
**Subresource:** status

Publishes a disk in the cluster as a golden image in an OCI registry, signed when the destination has a signing key. One-shot: the spec is immutable, and deleting the request never deletes the image.

| Field | Description |
|-------|-------------|
| `source.snapshotRef` | A Ready SwiftSnapshot: a `csi-volume-snapshot` one's root disk is published through a temporary PVC; a full-state `oci` one's disk artifact is copied registry to registry. |
| `source.imageRef` | A Ready SwiftImage: copied from its digest when it was pulled by digest, else read from its prepared PVC. |
| `source.guestRef` | A stopped SwiftGuest; its root disk is read in place while the request holds the guest against restarts. |
| `destination` | `image` + `tag` under a storage location (`locationRef`, else the defaults), or an explicit `repository` + `tag` with `insecure`, `caBundle`, `credentialsSecretRef`, `signingKeySecretRef`, `verifyKeySecretRef`. `overwriteTag` allows moving a tag that names another image. |
| `osType`, `storageClassName` | Override what is taken from the source guest. |
| `createImage.name` | Also create a SwiftImage pinned to the pushed digest. |
| `status` | `phase` (Pending, Publishing, Ready, Failed), `destination`, `source`, `reference`, `digest`, `sizeBytes`, `signed`, `image`. |

See [golden images](registry/golden-images.md#publish-from-the-cluster--swiftimagepublish).

## SwiftSeedProfile

**Group:** `seed.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `ssp`

cloud-init NoCloud datasource configuration. Rendered to a seed ISO and mounted into the VM at boot.

### Spec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `datasource` | enum | Yes | Only `NoCloud` is supported. |
| `userData` | string | No | Inline cloud-config YAML. |
| `userDataFrom` | SeedDataValueFrom | No | Reference to Secret or ConfigMap key. |
| `metaData` | string | No | Inline instance metadata YAML. **Defaulted when omitted** (`instance-id: <namespace>-<guest>`, `local-hostname: <guest>`) — a NoCloud disk with no `meta-data` file is not recognised as a datasource, and cloud-init would silently discard `userData` while the guest still booted and reported Ready. Set it only to override. |
| `metaDataFrom` | SeedDataValueFrom | No | Reference to Secret or ConfigMap key. |
| `networkData` | string | No | Inline network configuration. |
| `networkDataFrom` | SeedDataValueFrom | No | Reference to Secret or ConfigMap key. |

For each data field, use either the inline `value` variant or the `valueFrom` reference variant, not both.

**SeedDataValueFrom fields:**

| Field | Description |
|-------|-------------|
| `secretKeyRef.name` | Secret name |
| `secretKeyRef.key` | Key within the Secret |
| `configMapKeyRef.name` | ConfigMap name |
| `configMapKeyRef.key` | Key within the ConfigMap |

### Example

```yaml
apiVersion: seed.kubeswift.io/v1alpha1
kind: SwiftSeedProfile
metadata:
  name: ssh
  namespace: default
spec:
  datasource: NoCloud
  userData: |
    #cloud-config
    hostname: kubeswift-guest
    users:
      - name: kubeswift
        sudo: ALL=(ALL) NOPASSWD:ALL
        lock_passwd: false
        ssh_authorized_keys:
          - ssh-ed25519 AAAA...your-public-key...
    runcmd:
      - systemctl enable --now getty@ttyS0.service
  metaData: |
    instance-id: kubeswift-001
    local-hostname: kubeswift-guest
```

The `getty@ttyS0.service` runcmd is required for `swiftctl console` to work on cloud images. Without it, the serial console is silent after boot.

---

## SwiftKernel

**Group:** `kernel.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sk`
**Subresource:** status

Manages a kernel + initramfs OCI artifact. The controller pulls artifacts to labeled nodes.

### Spec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `ociRef.image` | string | Yes | OCI artifact reference (e.g. `ghcr.io/kubeswift-io/kubeswift/kernels/faas:6.6.4`). |
| `ociRef.pullSecret` | string | No | Image pull secret name for private registries. |
| `kernelCmdline` | string | No | Default kernel command line. Can be overridden per-guest via `spec.kernelCmdline`. |
| `profile` | string | No | Informational label for the kernel profile (e.g. `faas-minimal`). |

### Status

| Field | Type | Description |
|-------|------|-------------|
| `phase` | string | `Pending`, `Pulling`, `Ready`, or `Failed`. |
| `conditions[]` | []Condition | `Ready`, `Failed`, `NoKernelNodes` conditions. |
| `nodeStatuses[]` | []NodeKernelStatus | Per-node pull progress. |
| `nodeStatuses[].nodeName` | string | Node name. |
| `nodeStatuses[].phase` | string | Pull phase for this node. |
| `kernelDigest` | string | Content digest of the bzImage layer. |
| `initramfsDigest` | string | Content digest of the rootfs.cpio.gz layer. |

The artifact path on each node is deterministic:
`/var/lib/kubeswift/kernels/<namespace>/<name>/bzImage`
`/var/lib/kubeswift/kernels/<namespace>/<name>/rootfs.cpio.gz`

This path is computed at runtime and never stored in status.

### Node labeling

The controller only pulls to nodes labeled `kubeswift.io/kernel-node=true`. If no nodes carry this label, `status.phase=Pending` with condition `NoKernelNodes`.

```bash
kubectl label node <node-name> kubeswift.io/kernel-node=true
```

### Example

```yaml
apiVersion: kernel.kubeswift.io/v1alpha1
kind: SwiftKernel
metadata:
  name: faas-minimal
  namespace: default
spec:
  ociRef:
    image: ghcr.io/kubeswift-io/kubeswift/kernels/faas:6.6.4
  kernelCmdline: "console=ttyS0 root=/dev/ram0 rdinit=/init"
  profile: faas-minimal
```

**Note:** Use tag `6.6.1`. Tag `6.6.0` has broken networking (missing `CONFIG_PCI`).

---

## SwiftGPUProfile

**Group:** `gpu.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sgp`

Defines a GPU passthrough request. Multiple SwiftGuests can reference the same profile.

### Spec

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `count` | int | Yes | — | Number of GPUs requested. Allowed values: 1, 2, 4, 8. |
| `model` | string | No | `""` | Optional GPU model filter (e.g. `"H200-SXM"`, `"A100-PCIe"`). Empty matches any. |
| `tier` | enum | Yes | `pcie` | `pcie`, `hgx-shared`, or `hgx-full`. Determines hypervisor. See tier table above. |
| `partitionMode` | enum | Yes | `isolated` | `isolated`, `shared`, or `full`. |
| `pcieTopology.rootPortPerDevice` | bool | No | `false` | Place each GPU behind a pcie-root-port (QEMU). Required for Tier 2/3. |
| `pcieTopology.gpuDirectClique` | int | No | `0` | `x_nv_gpudirect_clique` value for Cloud Hypervisor Tier 1. |
| `pcieTopology.noMmap` | bool | No | `false` | Add `x-no-mmap=true` to QEMU for GPUs with >64GB BARs. Required for B200. |
| `numaTopology.sockets` | int | No | — | Virtual CPU socket count. |
| `numaTopology.coresPerSocket` | int | No | — | Cores per virtual socket. |
| `numaTopology.threadsPerCore` | int | No | `1` | SMT threads per core. |
| `numaTopology.memoryPerSocketMi` | int64 | No | — | Memory per NUMA node in MiB. |
| `hugepages` | string | No | `""` | Hugepage size: `"1Gi"`, `"2Mi"`, or `""` (none). Required for Tier 2/3. |
| `vcpuPinning` | bool | No | `false` | Enable 1:1 vCPU-to-pCPU pinning. Requires NUMA topology. |
| `fabricManager.runInGuest` | bool | No | `false` | True for Tier 3 (FM in guest). False for Tier 2 (FM on host). |
| `fabricManager.requiredVersion` | string | No | `""` | Required nvidia-open driver version in guest. Must match host FM version. |

### Example

See [docs/gpu-passthrough.md](gpu-passthrough.md) for complete examples for each tier.

---

## SwiftGPUNode

**Group:** `gpu.kubeswift.io/v1alpha1`
**Scope:** Cluster
**Short name:** `sgn`
**Subresource:** status

Represents the GPU inventory on one node. Created and updated by the discovery DaemonSet. The `spec` is intentionally empty — all data is in `status`.

### Status

| Field | Type | Description |
|-------|------|-------------|
| `phase` | string | `Discovering`, `Ready`, or `Error`. |
| `lastDiscovery` | Time | Timestamp of last successful discovery run. |
| `gpuCount` | int | Total number of GPUs on this node. |
| `freeGPUs` | int | Unallocated GPUs. |
| `gpuModel` | string | GPU model (assumes homogeneous node). |
| `host.cpuTopology.sockets` | int | Physical CPU sockets. |
| `host.cpuTopology.coresPerSocket` | int | Cores per socket. |
| `host.cpuTopology.threadsPerCore` | int | SMT threads per core. |
| `host.cpuTopology.totalCPUs` | int | Total logical CPUs. |
| `host.numaNodes[].id` | int | NUMA node ID. |
| `host.numaNodes[].cpus` | string | CPU mask (e.g. `"0-47,96-143"`). |
| `host.numaNodes[].memoryMi` | int64 | Memory in MiB. |
| `host.iommuEnabled` | bool | Whether IOMMU is active. |
| `host.hugepages1Gi.total` | int | Total 1GiB hugepages. |
| `host.hugepages1Gi.free` | int | Free 1GiB hugepages. |
| `gpus[].index` | int | GPU index on this node (0-7). |
| `gpus[].pciAddress` | string | Full BDF (e.g. `"0000:17:00.0"`). |
| `gpus[].model` | string | Human-readable model string. |
| `gpus[].deviceId` | string | PCI vendor:device ID (e.g. `"10de:2336"`). |
| `gpus[].numaNode` | int | NUMA node this GPU is attached to. |
| `gpus[].iommuGroup` | int | IOMMU group number. |
| `gpus[].driver` | string | Bound kernel driver: `"vfio-pci"` or `"nvidia"`. |
| `gpus[].barSizes[].region` | int | BAR region index. |
| `gpus[].barSizes[].sizeMi` | int64 | BAR size in MiB. |
| `gpus[].allocated` | bool | True if allocated to a SwiftGuest. |
| `gpus[].allocatedTo` | string | `"namespace/name"` of the guest using this GPU. |
| `nvSwitches[].pciAddress` | string | NVSwitch PCI BDF. |
| `nvSwitches[].deviceId` | string | PCI vendor:device ID. |
| `nvSwitches[].numaNode` | int | NUMA node. |
| `fabricManager.installed` | bool | Whether FM is installed. |
| `fabricManager.version` | string | FM version string. |
| `fabricManager.running` | bool | Whether FM process is running. |
| `fabricManager.partitions[].id` | int | Partition ID. |
| `fabricManager.partitions[].gpuIndices` | []int | GPU indices in this partition. |
| `fabricManager.partitions[].active` | bool | Whether partition is activated. |
| `fabricManager.partitions[].allocatedTo` | string | Guest using this partition. |

### Node label

SwiftGPUNode objects are named after their nodes. The discovery DaemonSet only runs on nodes labeled:

```bash
kubectl label node <node-name> kubeswift.io/gpu-node=true
```

---

## SwiftGuestPool

**Group:** `swift.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sgpool`
**Subresource:** status, scale

Manages a fleet of identical VMs with ReplicaSet-style semantics: rolling updates, topology spread, and a PVC per replica. The `scale` subresource is the seam for HPA.

| Key field | Type | Description |
|-----------|------|-------------|
| `replicas` | int32 | Desired number of VM replicas. |
| `template` | SwiftGuestTemplateSpec | The per-replica SwiftGuest spec (boot source, class, seed, etc.). |
| `updateStrategy` | UpdateStrategy | Rolling-update parameters (e.g. `maxUnavailable`, `maxSurge`). |
| `spreadPolicy` / `topologySpreadConstraints` | string / []TopologySpreadConstraint | How replicas are spread across nodes/zones. |
| `template.spec.schedulerName` | string | Routes every replica to a named scheduler profile — the utilization-aware complement to topology spread, which only counts pods. See the [guide](swiftguestpool-guide.md). |
| `volumeClaimTemplates` | []PersistentVolumeClaimTemplate | Per-replica PVCs (owned by the pool, not the individual SwiftGuests). |
| `service` | PoolServiceSpec | One load-balanced Service across all replicas (`ports`, `type`, `headless`). See [Service exposure](networking/service-exposure.md). |

Full reference: [SwiftGuestPool API](api/swiftguestpool.md) · [SwiftGuestPool guide](swiftguestpool-guide.md).

---

## SwiftVolumeAttachment

**Group:** `swift.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sva`
**Subresource:** status

Hot-plugs a Block PVC into a running SwiftGuest as a virtio-blk disk; deleting it detaches the disk once the guest no longer uses it. Off by default (`swiftGuest.volumeHotplug.enabled`).

| Key field | Type | Description |
|-----------|------|-------------|
| `guestRef` | LocalObjectReference | The guest. Cloud Hypervisor, no GPU, `spec.guestAgent.enabled`. Immutable. |
| `pvcRef` | LocalObjectReference | The claim: `volumeMode: Block`, CSI-provisioned. Immutable. |
| `readOnly` | bool | Attach read-only. Immutable. |
| `status.serial` | string | The guest sees the disk at `/dev/disk/by-id/virtio-<serial>`. |
| `status.phase` | string | `Pending`, `Attaching`, `Attached`, `Detaching` or `Failed`; the `Ready` condition says why. |

Full reference: [Hot-plugged volumes](storage/volume-hotplug.md).

---

## SwiftSnapshot

**Group:** `snapshot.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Subresource:** status

Captures a VM snapshot: disk-only (CSI VolumeSnapshot) or memory+disk (local hostPath, S3 object storage, or an OCI registry).

| Key field | Type | Description |
|-----------|------|-------------|
| `guestRef` | SwiftSnapshotGuestRef | The SwiftGuest to snapshot. |
| `backend` | SwiftSnapshotBackend | `csi-volume-snapshot`, `local`, `s3` or `oci` (with backend-specific sub-config). An `oci` snapshot may omit `backend.oci`: a storage location supplies the registry. |
| `backend.oci.caBundle` | string | PEM CA certificates to trust for an explicit registry, in addition to the system roots. Recorded in `status.location`, so restores and clones trust it too. |
| `backend.locationRef` | StorageLocationRef | The storage location (`kind`, `name`) an `oci` snapshot is pushed to, or a `csi-volume-snapshot` snapshot takes its VolumeSnapshotClass from, instead of the defaults. Not valid with `backend.oci` or an explicit class. |
| `includeMemory` | bool | Capture guest RAM (local/S3 backends only; rejected for VFIO guests — CH cannot restore VFIO state). |
| `deletionPolicy` | enum | `Delete` (default) or `Retain` — whether to purge artifacts on deletion. |
| `ttl` | Duration | Age-based retention; the snapshot self-deletes after `ttl` unless still referenced. |

The spec is immutable after creation except `deletionPolicy` and `ttl`; the API server refuses other edits even with the webhook off. Create a new SwiftSnapshot to capture differently.

Before the capture, an `oci` or `csi-volume-snapshot` snapshot records in `status.location` where it is stored: the repository, tag, `insecure`, CA bundle, and the credentials and signing-key Secret names, or the VolumeSnapshotClass. The push, restores, clones and the deletion read only that record, so changing or deleting a location never moves a snapshot already taken. An explicit `backend.oci` is recorded as `source: Explicit`.

Without `backend.oci`, the registry comes from `locationRef`, else the namespace's default SwiftStorageLocation, else the cluster's default SwiftClusterStorageLocation. A cluster location stores snapshots under `<repository>/<namespace>/snapshots` and a namespace's under `<repository>/snapshots`, tagged `<name>-<first 8 of the UID>`. A snapshot that cannot resolve one stays `Pending`, guest untouched, with the reason: `NoStorageLocation`, `StorageLocationNotFound`, `StorageLocationInvalid`, `AmbiguousStorageLocation`, `RegistryCredentialsMissing` or `SigningKeyMissing` (the message names the Secret and namespace). A `csi-volume-snapshot` snapshot with no class, none from a location, and no default class in the cluster fails at once (`NoVolumeSnapshotClass`).

Full reference: [CSI snapshots](snapshots/csi-snapshots.md).

---

## SwiftRestore

**Group:** `snapshot.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Subresource:** status

Restores a VM from a SwiftSnapshot — in-place (same target guest) or as a clone (different target).

| Key field | Type | Description |
|-----------|------|-------------|
| `snapshotRef` | SwiftRestoreSnapshotRef | The Ready SwiftSnapshot to restore from. |
| `targetGuest` | SwiftRestoreTarget | Target SwiftGuest name. `overwriteExisting: true` is required for an in-place restore onto the snapshot's own guest: a memory restore, or a csi-volume-snapshot disk rollback ([details](snapshots/csi-snapshots.md#roll-a-guest-back-in-place)). No restore can overwrite any other existing guest (`OverwriteUnsupported`). An in-place memory restore refuses a guest that ran on its disk after the capture (`DiskDiverged`) unless annotated `snapshot.kubeswift.io/accept-disk-divergence: "true"`. |
| `targetNode` | string | Required for S3 (Tier C) restores; pins the download Job to a node. |
| `identity` | IdentityRegeneration | Optional regeneration of `hostname`, `machineId`, `sshHostKeys`, `macAddresses`. |
| `status.rootDisk` | SwiftRestoreRootDisk | In-place csi-volume-snapshot restore: `claimName` (the PVC seeded from the snapshot), `previousClaimName` (kept until `Ready`), `switched`. |

> **Note:** a memory-snapshot clone resumes captured guest state byte-for-byte — cloud-init does not re-run, so identity fields are inherited from the source unless regenerated or the clone is rebooted. See [clone-from-snapshot](snapshots/clone-from-snapshot.md).

Full reference: [CSI snapshots](snapshots/csi-snapshots.md).

---

## SwiftSnapshotSchedule

**Group:** `snapshot.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Subresource:** status

Cron-creates SwiftSnapshots of a guest and prunes to a kept count (composes with the per-snapshot age-based `ttl`).

| Key field | Type | Description |
|-----------|------|-------------|
| `schedule` | string | Standard cron expression, evaluated in UTC regardless of the controller pod's timezone. Prefix with `CRON_TZ=` to use another zone (e.g. `CRON_TZ=Europe/Rome 0 2 * * *`). |
| `suspend` | bool | Pause the schedule without deleting it. |
| `concurrencyPolicy` | enum | `Forbid` (default) skips a tick while a prior snapshot is in-flight. |
| `startingDeadlineSeconds` | int64 | Skip a missed tick older than this. |
| `retention.keepLast` | int | Keep the N most recent Ready snapshots; prune the rest. |
| `template` | SnapshotTemplate | The SwiftSnapshot spec instantiated on each tick. |

Full reference: [Scheduled snapshots](snapshots/scheduled-snapshots.md).

---

## SwiftMigration

**Group:** `migration.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Subresource:** status

Moves a SwiftGuest between nodes — offline (any storage) or live (sub-second downtime, optional mTLS).

| Key field | Type | Description |
|-----------|------|-------------|
| `guestRef` | SwiftMigrationGuestRef | The SwiftGuest to migrate. |
| `target.nodeName` | string | Destination node (exclusive with `target.nodeSelector`). |
| `mode` | enum | `auto`, `live`, or `offline`. `auto` picks `offline` for VFIO/SR-IOV guests (which cannot live-migrate). |
| `allowIPChange` | bool | Required for cross-node moves on default networking (the guest IP changes). |
| `timeout` | Duration | Total-migration cap (default `30m0s`). |
| `ttl` | Duration | Retention after the migration reaches a terminal state. |
| `reason` | string | Free-text operator note (e.g. `"node maintenance"`). |

Full reference: [Migration overview](migration/overview.md).

---

## SwiftSandbox

**Group:** `sandbox.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sbox`
**Subresource:** status

An ephemeral, strongly-isolated microVM that runs an OCI image as its root
filesystem — a third boot mode alongside disk boot and kernel boot, ephemeral
and PVC-free.

| Key field | Type | Description |
|-----------|------|--------------|
| `image` | string | OCI image to run as the root filesystem. Required; immutable after create. |
| `imagePullSecret` | string | docker-registry Secret (same namespace) for a private `image` (and `model.imageRef`, if set). |
| `verifyKeySecretRef.name` | string | Secret holding a cosign public key; cosign-verifies `image` before it materializes. |
| `rootfsMode` | enum | `block` (default, read-only ext4 disk) or `virtiofs` (unpacked tree over virtio-fs). |
| `cpu` / `memory` | int32 / Quantity | vCPUs (default `1`) and RAM (default `512Mi`). |
| `command` / `args` / `env` / `workingDir` | []string / []string / []EnvVar / string | Override or extend the image's entrypoint, environment, and working directory. |
| `securityContext` | object | `runAsUser`, `runAsGroup`, `runAsNonRoot`, `allowPrivilegeEscalation`, as in a Pod: who the workload runs as inside the microVM. Unset fields follow the image `USER`, else root. |
| `network.mode` | enum | `restricted` (default, deny-ingress + hardened egress), `open` (deny-ingress, allow-all egress), or `none`. |
| `artifacts[]` | list | OCI artifacts mounted read-only (`name`, `ref`, `mountPath`, `layout` oci/unpacked, `pullSecretRef`, `verifyKeySecretRef`, `optional`, `fetchTimeout`, `claims`, `requirePlatformVerification`), pulled and cached on the node by digest. An `optional` one the workload starts without when it cannot be had in time (never without verification). Needs `kernels/sandbox:6.6.14` / `gpu-sandbox:6.6.3` or later; with `poolRef`, taken at checkout by a slot on `6.6.15` / `6.6.4` or later, else cold. See [OCI artifacts](sandbox/overview.md#oci-artifacts). |
| `secretFiles[]` | list | Secret keys written into the guest as files (`secretName`, `items[{key, path, mode}]`, `mode`, `optional`), read by the launcher's own ServiceAccount and kept in guest memory. Needs `kernels/sandbox:6.6.14` / `gpu-sandbox:6.6.3` or later (else `KernelUnsupported`). See [Secret files](sandbox/overview.md#secret-files). |
| `env[].valueFrom.secretKeyRef` | object | A variable read from a Secret in the namespace by the launcher's own ServiceAccount; never written to an object, log or the node's disk. Other `valueFrom` sources are refused; a missing Secret or key keeps the sandbox `Pending` unless `optional`. See [Secrets](sandbox/overview.md#secrets). |
| `network.ports[]` | list | Guest ports exposed on the launcher pod (`name`, `port`; TCP), each forwarded to the same guest port and admitted by the sandbox's NetworkPolicy. Not with `mode: none`. |
| `network.ingress.from[]` | list | NetworkPolicy peers allowed to reach `network.ports`; any source when unset. |
| `readinessProbe` / `livenessProbe` | Probe | Run by swiftletd against the guest: `httpGet` (HTTP) or `tcpSocket`, port a number or a `network.ports` name. Readiness sets the `WorkloadReady` condition and the launcher's readiness gate; a liveness failure ends the sandbox `Failed` (`LivenessProbeFailed`). |
| `readinessStartup` | object | `interval` (default `100ms`, 10ms to 1s) and `window` (default `30s`, 1s to 10m): the readiness probe starts with the workload and is retried every `interval` until it first passes, failures before then not counting; afterwards it runs every `periodSeconds`. Needs `readinessProbe`. See [Fast first readiness](sandbox/overview.md#fast-first-readiness). |
| `termination.drainPeriod` | duration | How long a running workload keeps going after deletion has taken it out of Service endpoints, before the microVM stops. 0s to 10m; default `5s` when the sandbox exposes `network.ports`, else `0s`. The launcher pod's grace period is the drain plus 15 s. See [Deleting a sandbox](sandbox/overview.md#deleting-a-sandbox). |
| `operatingMode` | enum | `Running` (default) or `Suspended`. Suspended on a running sandbox pauses the microVM, writes its state to its node and stops the launcher pod; the phase goes `Suspending` then `Suspended` and `status.suspendedState` says where. Refused for a sandbox with a GPU, `outputs`, `poolRef` or `network.egress.credentials`, and (condition `Suspended=False`, `SuspendUnsupported`) on a kernel without bridge feature `resume-sync`. Created `Suspended`: not started. `Running` again restores it on the same node (phase `Resuming`). See [Suspend and resume](sandbox/suspend.md). |
| `podMetadata` | object | `labels` and `annotations` for the launcher pod; `*kubeswift.io` keys and pod-network annotations (`k8s.v1.cni.cncf.io/`, `v1.multus-cni.io/`, `k8s.ovn.org/`) refused. Applied to the claimed slot on a warm-pool checkout. |
| `network.egress.allow[]` | list | `restricted` only: destinations allowed past the cluster-range block, each `service: {name, namespace}` or `cidr`, with optional `ports: [{port, protocol}]`. `169.254.0.0/16` is never allowed. See [docs/sandbox/overview.md](sandbox/overview.md#allowing-specific-destinations-under-restricted). |
| `kernelProfileRef` | LocalObjectReference | SwiftKernel to boot; defaults to the well-known `sandbox` profile (or `gpu-sandbox` when a GPU is requested). |
| `nestedVirtualization` | enum | `Disabled` (default) or `Enabled`: whether the guest sees the host CPU's VMX/SVM. The opposite default to SwiftGuest: a sandbox runs untrusted code. |
| `nodeSelector` | map[string]string | Extra node constraints, merged with the required `kubeswift.io/kernel-node=true`. |
| `poolRef` | LocalObjectReference | Check out a pre-booted slot from a `SwiftSandboxPool` instead of the cold path; falls back to cold on a miss. Mutually exclusive with either GPU field. |
| `gpuResourceClaim` | GPUResourceClaimSpec | Pass a GPU through via Kubernetes DRA (scheduler-time allocation). Mutually exclusive with `gpuProfileRef`. |
| `gpuProfileRef` | LocalObjectReference | Pass a GPU through via the native SwiftGPU backend (controller-time allocation, `tier: pcie` only). Mutually exclusive with `gpuResourceClaim`. |
| `scratchDisk` | SandboxScratchDisk | Attaches one secondary raw block disk — `blank` (sandbox-owned, sized) or `pvcRef` (an existing Block PVC). |
| `model` | SandboxModel | Mounts a read-only, node-shared model artifact over virtio-fs (`imageRef` + `mountPath`, default `/model`). |
| `timeout` / `ttl` | Duration | Wall-clock run cap and post-terminal retention. |

The whole spec except `ttl` is immutable — recreate the sandbox to change
image, resources, command, or network.

Full reference: [Sandboxes](sandbox/overview.md) · [GPU sandboxes](sandbox/gpu-sandboxes.md) · [Scratch disks](sandbox/scratch-disks.md).

---

## SwiftSandboxPool

**Group:** `sandbox.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sboxpool`
**Subresource:** status, scale

A warm buffer of pre-booted, workload-less `SwiftSandbox` slots for one OCI
image, kept Ready so a `SwiftSandbox` with `spec.poolRef` checks out in
sub-second time instead of paying the cold materialize + boot. The `scale`
subresource (`.spec.minWarm`) is the seam for `kubectl scale` and an HPA.

| Key field | Type | Description |
|-----------|------|--------------|
| `image` | string | OCI image every warm slot boots. Required; all slots share one materialized rootfs. |
| `imagePullSecret` / `verifyKeySecretRef` / `rootfsMode` | string / SecretObjectReference / enum | Same semantics as `SwiftSandbox`, applied to every slot. |
| `cpu` / `memory` | int32 / Quantity | vCPUs (default `1`) and RAM (default `512Mi`) of each warm slot. |
| `network.mode` | enum | `restricted` (default), `open`, or `none` — applies to every slot. |
| `network.egress.allow[]` | list | As on SwiftSandbox; every slot enforces it, and a claiming sandbox must list the same destinations. |
| `network.ports[]` / `network.ingress` | list / object | As on SwiftSandbox; every slot exposes them, and a claiming sandbox must declare the same. |
| `kernelProfileRef` / `nodeSelector` | LocalObjectReference / map[string]string | SwiftKernel to boot (default `sandbox`, or `gpu-sandbox` when `gpuProfileRef` is set) and extra node constraints. |
| `nestedVirtualization` | enum | As on `SwiftSandbox`, for every slot (default `Disabled`); a claiming sandbox must resolve to the same value. |
| `gpuProfileRef` | LocalObjectReference | Makes this a **warm GPU pool**: every slot holds a native SwiftGPU allocation, pre-booted. `tier: pcie` only. |
| `model` | SandboxModel | Preloads a read-only model artifact into every slot. |
| `minWarm` | int32 | Desired Ready (unclaimed) warm slots. Default `1`. The scale-subresource target. |
| `maxWarm` | int32 | Cap on warm slots (back-pressure); `0` means no cap beyond `minWarm`. |

Full reference: [Warm pools](sandbox/warm-pool.md) · [GPU sandboxes › Warm GPU pools](sandbox/gpu-sandboxes.md#warm-gpu-pools-sub-second-inference-start).

---

## SwiftArtifactPlacement

**Group:** `sandbox.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `sap`
**Subresource:** status

Prepares OCI artifacts in the node cache of every node that runs a slot of a
`SwiftSandboxPool`, so a checkout that mounts one needs no fetch. Changes
nothing in the pool or its slots.

| Key field | Type | Description |
|-----------|------|--------------|
| `poolRef` | LocalObjectReference | The pool, in this namespace, whose slots' nodes receive the artifacts. Required. |
| `artifacts[]` | list (1-16) | `name`, `ref` (a digest reference, required), `layout` (`oci` default or `unpacked`), `pullSecretRef`, `verifyKeySecretRef`, `claims`, `requirePlatformVerification`: as on a SwiftSandbox artifact. |
| `status.targetNodes` / `status.preparedNodes` | int32 | Nodes running a slot of the pool, and how many hold every artifact. |
| `status.nodes[]` / `status.artifacts[]` | list | Per node: `prepared`, `preparedAt`, `reason`, `message`, `failures`. Per artifact: `digest`, `preparedNodes`, `reason`. |
| `status.conditions[Prepared]` | Condition | True when every node holds every artifact. |

Full reference: [Warm pools › Preparing artifacts before checkout](sandbox/warm-pool.md#preparing-artifacts-before-checkout).

---

## SwiftArtifactVerificationPolicy

**Group:** `sandbox.kubeswift.io/v1alpha1`
**Scope:** Cluster
**Short name:** `savp`
**Subresource:** status

An administrator's rule for the OCI artifacts that sandboxes and placements
mount: in the namespaces it selects, an artifact from a repository it governs
must carry a signature by one of its keys, with its signed claims, before it
is materialized. Which policies apply is decided by namespace labels and the
artifact's repository; no workload field can choose or skip one.

| Key field | Type | Description |
|-----------|------|--------------|
| `namespaceSelector` | LabelSelector | Namespaces it applies in; `{}` is all. Required. Use labels only administrators set. |
| `repositories[]` | list (1-32) | Globs over the canonical repository (`*` one segment, `**` any). |
| `otherRepositories` | string | `Allow` (default) or `Deny`: whether, in the selected namespaces, an artifact no policy governs may mount. |
| `digestPinning` | string | `Required` (default): governed artifacts must be referenced by digest. `Optional` allows tags. |
| `authorities[]` | list (1-8) | `name` + `key.publicKey` (PEM). Any one key's signature satisfies the policy. |
| `claims[]` | list (0-16) | Signed annotations the same signature must carry: `key` plus one of `value`, `values`, `fromNamespace`, `fromArtifact`. |
| `status.authorities[]` | list | Each key's `keyID` (sha256 of the SubjectPublicKeyInfo) and `algorithm`. |
| `status.conditions[Ready]` | Condition | False while the policy is invalid; governed artifacts are then refused. |

SwiftSandbox and SwiftArtifactPlacement artifacts gain `claims` (expected
values for `fromArtifact` claims) and `requirePlatformVerification`.

Full reference: [Artifact verification policy](sandbox/artifact-verification-policy.md).

---

## SwiftArtifactExportPolicy

**Group:** `sandbox.kubeswift.io/v1alpha1`
**Scope:** Cluster
**Short name:** `saep`
**Subresource:** status

An administrator's rule for SwiftSandbox `spec.outputs`: which namespaces may
export, to which repositories, and with which push credential. A workload
never names a credential. No policy: outputs are refused.

| Key field | Type | Description |
|-----------|------|--------------|
| `namespaceSelector` | LabelSelector | Namespaces that may export. Use labels only administrators set. |
| `repositories[]` | list (1-16) | Globs over the canonical repository. The host is literal; a segment that is exactly `{namespace}` is the sandbox's namespace. |
| `defaultRepository` | string | Where an output without `repository` goes (`/<output name>` appended). No globs; may contain `{namespace}`. |
| `credentialsSecretRef.name` | string | A dockerconfigjson Secret in the KubeSwift namespace labelled `kubeswift.io/export-credentials=true`. Only the export Job mounts it. |
| `maxSize` / `maxEntries` | quantity / int | Default and ceiling per output (1Gi / 100000; at most 10Gi / 1048576). |
| `uploadTimeout` | duration | Per output push (default 10m, at most 1h). |

SwiftSandbox gains `spec.outputs[]` (`name`, `path`, `repository`, `maxSize`,
`maxEntries`, `artifactType`, `annotations`; at most 4, immutable),
`status.outputs[]` and the phase `Exporting`.

Full reference: [Sandbox outputs](sandbox/outputs.md).

---

## Cluster

**Group:** `fleet.kubeswift.io/v1alpha1`
**Scope:** Namespaced
**Short name:** `ksc`
**Subresource:** status

A member cluster federated by the kubeswift-gateway hub. The gateway (not the controller-manager) reconciles it: it watches Cluster objects, builds an impersonation-capable client per member, and fans out the read/action/telemetry planes across the fleet. Objects live in the hub cluster alongside their credential Secret.

| Key field | Type | Description |
|-----------|------|-------------|
| `credentialSecretRef` | SecretReference | Secret (same namespace) with a `kubeconfig` or `token` (+ optional `ca.crt`). Required. The credential must be able to impersonate users. |
| `server` | string | Member API server URL. Optional when the credential Secret's kubeconfig names the server. |
| `displayName` | string | Human-readable name for the UI's cluster selector. Falls back to `metadata.name`. |
| `prometheusEndpoint` | string | Base URL of the member's Prometheus for per-VM telemetry. Empty degrades the telemetry panel rather than failing the view. |
| `insecureSkipTLSVerify` | bool | Disable API server cert verification for this member (UNSAFE; dev only). |

Full reference: [Gateway](ui/gateway.md).

---

## SwiftClusterStorageLocation and SwiftStorageLocation

**Group:** `storage.kubeswift.io/v1alpha1`
**Scope:** Cluster (`SwiftClusterStorageLocation`, short name `csloc`) and Namespaced (`SwiftStorageLocation`, short name `sloc`)
**Subresource:** status

Where KubeSwift keeps the artifacts it pushes to a registry, set once for the cluster and overridable per namespace. A cluster location is managed by the cluster admin; a namespace's location by its users, and only that namespace's objects use it. One location at each level may be the default; a namespace's default wins over the cluster's, for what it configures: a namespace default with only `csi` leaves `oci` snapshots on the cluster default. Snapshots use locations (see [SwiftSnapshot](#swiftsnapshot)); images and golden images follow.

| Key field | Type | Description |
|-----------|------|-------------|
| `default` | bool | The location used by objects that name none, at this level. A second default at the same level is refused at admission, and otherwise reported as `Ready=False` (`AmbiguousDefault`) on both. |
| `oci.repository` | string | Repository prefix, without a tag or digest. A cluster location adds `<namespace>/`; both add `snapshots/` or `images/<image>`. |
| `oci.insecure` | bool | Plaintext (http) registry. UNSAFE; trusted networks only. |
| `oci.caBundle` | string | PEM CA certificates to trust in addition to the system roots, for a registry behind a private CA. Every Job that pushes, pulls or deletes a snapshot's artifacts trusts the bundle the snapshot recorded; restores, clones and deletions also trust the location's current bundle, so a CA rotated after the push still works. |
| `oci.credentialsSecretName` | string | Name of the `kubernetes.io/dockerconfigjson` Secret each consuming namespace provides; never read from another namespace. Default `kubeswift-registry`. |
| `oci.anonymous` | bool | The registry needs no credentials. Excludes `credentialsSecretName`. |
| `oci.signingKeySecretName` | string | cosign key pair Secret (consumer's namespace) that signs every push: a snapshot's memory artifact and each full-state disk artifact. |
| `oci.verifyKey` | string | PEM cosign public key that pulled artifacts must be signed with. A snapshot records it in `status.location.verifyKey`; every restore or clone download (memory and disks) verifies the artifact's signature before it pulls, and fails on a missing or wrong signature. Needs a TLS registry: with `insecure: true` the download fails. |
| `csi.volumeSnapshotClassName` | string | VolumeSnapshotClass for csi-volume-snapshot snapshots that name none. |

Status conditions: `Valid` (the spec is well formed), `Ready` (valid, and not one of several defaults), and, on a cluster location only, `Reachable` (the registry answered `GET /v2/`, probed from the controller's pod every 10 minutes; the controller never probes a host a namespace chose).

