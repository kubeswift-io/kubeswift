# Clone from snapshot (Snapshot Phase 4)

`SwiftGuest.spec.cloneFromSnapshot` boots a guest as a **clone of a
SwiftSnapshot** — the guest resumes the captured memory state byte-for-byte
(Cloud Hypervisor `--restore`) with a per-clone hypervisor identity. Templated
on a `SwiftGuestPool`, it spins up **N VMs all cloned from one snapshot** —
seconds per clone instead of minutes-per-cloud-image-boot.

This is the ergonomic layer over the Phase 1/2/3 snapshot primitives; it adds no
new runtime mechanism (it reuses the restore-receive launcher + the s3 download).

## When to use it

- Fast horizontal scale-out from a *warmed* VM (a memory snapshot captures a
  running, post-boot, post-init state).
- A pool of identical workers cloned from one golden snapshot.

For a single disk-only clone or pool scaling from a *disk* image, use
`SwiftImage.cloneStrategy: snapshot` (Tier A) instead — that clones an image's
PVC, not a running VM's full state.

## The boot source

```yaml
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuest
spec:
  cloneFromSnapshot:
    snapshotRef:
      name: my-snapshot        # a Ready SwiftSnapshot in the same namespace
    targetNode: worker-1           # REQUIRED for a Tier C (s3) snapshot; ignored for Tier B
    regenerate:                # identity reset on the clone (default: all four)
      - macAddresses
      - hostname
      - machineId
      - sshHostKeys
```

`cloneFromSnapshot` is **mutually exclusive** with `imageRef`, `kernelRef`, and
`gpuProfileRef` (VFIO state cannot be CH-restored). `guestClassRef` is **still
required** by the CRD schema (set it to any class) but is not used for
resources — the resumed VM's CPU/memory come from the snapshot.

The snapshot's source must be a **disk-boot** guest. A clone of a kernel-boot
source (`spec.kernelRef`) fails with the reason on `Resolved`.

## How it works

```
SwiftGuest (cloneFromSnapshot)
  → controller resolves the snapshot (Ready) + the LIVE source guest
  → Tier C: a node-pinned download Job pulls the artifacts into the target node's cache
  → self-stamps the clone-mode restore annotations (per-clone MAC, runtime-dir rewrites)
  → restore-receive launcher boots: snapshot-stager stages+patches config.json,
    swiftletd runs CH --restore from the node-local cache
  → the clone resumes the captured memory; a fresh root disk is provisioned from
    the source's image
```

**The source guest must be live.** The snapshot records only a small
`CapturedGuestSpec` (CPU/mem/image-name) for validation; the clone needs the full
source spec (image / seed / class) to build its pod. A clone of a snapshot whose
source guest was deleted fails with a clear message. (Cross-cluster / source-gone
clones are a future enhancement.)

**Tier B vs Tier C:**

| Backend | Clone runs on | Notes |
|---|---|---|
| `local` (Tier B) | the **capture node** (`targetNode` ignored) | same-node only; no download |
| `s3` (Tier C) | the node named by `targetNode` | a download Job populates that node's cache first — the cross-node / pool fit |

## Pools — N clones from one snapshot

`SwiftGuestPool.spec.template.spec.cloneFromSnapshot` clones every replica from
the snapshot. The pool **pre-assigns each replica a `targetNode`** (round-robin
across schedulable worker nodes), so Tier C clones spread across the cluster.

```yaml
apiVersion: swift.kubeswift.io/v1alpha1
kind: SwiftGuestPool
spec:
  replicas: 2
  template:
    spec:
      runPolicy: Running
      cloneFromSnapshot:
        snapshotRef: {name: my-snapshot}
        regenerate: [macAddresses, hostname, machineId, sshHostKeys]
```

> ℹ️ **`replicas` may exceed the worker-node count.** When more replicas than
> nodes land on the same node from the same snapshot, they **share one Tier C
> download Job** (keyed per `(node, snapshot)`), so they no longer race on the
> shared snapshot-keyed node cache. (The earlier "keep `replicas` ≤ nodes"
> guidance is lifted.) Replicas are still round-robined across nodes for spread.

## Shared memory between clones (`memoryRestoreMode: copyonwrite`)

By default each clone pages in its own copy of the snapshot's memory
(`ondemand`). With `copyonwrite`, a clone maps the snapshot's memory file
read-only and copy-on-write: clones of one snapshot on a node share every page
none of them has written, and each clone holds only the pages it wrote.

```yaml
      cloneFromSnapshot:
        snapshotRef: {name: my-snapshot}
        memoryRestoreMode: copyonwrite
```

In a lab run, four clones of a 2 GiB snapshot that all kept reading the same
1.2 GiB used about 1.65 GiB together instead of about 8.2 GiB.

- **Every backend:** a local snapshot is mapped where it was captured. An s3
  or oci snapshot is downloaded once per node (the shared download every clone
  on that node uses) and mapped from there. A mapped file must never change,
  so downloads write each file beside its final name and rename it into
  place: a download that runs again (a SwiftRestore on the same node, or a
  later clone after the first one's download Job was removed) replaces the
  file, and running clones keep the copy they mapped. Deleting the snapshot
  removes the node copy; running clones keep their pages until they stop.
- **Not with a hugepage class:** hugepage-backed RAM cannot be a private
  mapping of a file.
- **No live migration** of such a clone: it is refused with a reason. Use
  `mode: offline`, or restart the guest first; its next launcher boots from its
  disk as any guest. Memory snapshots of the clone work.
- **Memory requests stay at full guest RAM**, so a node fits no more clones
  than before; what you gain is free memory and less memory pressure.
  `kubeswift_guest_memory_bytes{kind="file"|"anon"}` shows each clone's share
  of the shared pages and the pages it wrote (from its launcher, every minute).
- **Security:** pages are shared only between clones of the same snapshot,
  which are in one namespace and start with the same memory anyway. A clone
  could still time another clone's accesses to shared pages, so do not use it
  to isolate mutually untrusted workloads.

## Identity (the resume-vs-boot rule)

CH `--restore` resumes byte-for-byte — **cloud-init does not re-run** — so without
intervention every clone inherits the source's identity. Two layers handle it:

- **MAC**: the controller rewrites each clone's *hypervisor* `config.net[].mac` to
  a value deterministic in `(namespace, name, iface)` — **always**, regardless of
  the `regenerate` list. Combined with each clone's own pod network namespace,
  this makes N coexisting clones collision-safe **by construction**.
- **hostname / machine-id / SSH host keys / guest-visible MAC + IP**: regenerated
  **in place, with no reboot**, by the in-guest identity agent (below).

### The in-guest identity agent (recommended)

Opt the **source** in with `spec.guestAgent.enabled: true` and install the agent
(golden image, or the `guest-agent` SwiftSeedProfile — see
[`identity-regeneration.md`](identity-regeneration.md)). The agent is then running
in the source's captured RAM and resumes in every clone. Once a clone reaches
`GuestRunning`, the controller drives a one-shot regeneration over a host↔guest
**vsock** channel: it regenerates the items in `regenerate` (machine-id / SSH host
keys / hostname), sets the per-clone guest-visible MAC, and re-DHCPs — **all
without a reboot**. The result is reported on the clone's
`CloneIdentityRegenerated` condition (`True`, or `False` with reason
`GuestAgentUnreachable` if the agent does not answer), and each clone's own IP lands in
`status.network.primaryIP` via the restore lease-poller.

Cluster-validated (2026-06-16): a 2-clone fan-out from one snapshot came up with
**distinct machine-id, hostname, MAC, and IP** per clone (e.g. `.17` and `.20`,
both different from the source's `.11`) — no reboot.

> The agent is the fix for the **CH v52 clone-reboot firmware hang**: rebooting a
> `--restore`d guest hangs in EDK2 firmware (freezes after
> `MpInitChangeApLoopCallback`), so the legacy "reboot to regenerate" path does
> not complete on CH v52.
> The agent sidesteps the reboot entirely.

**Without the agent** (no `guestAgent.enabled`, or a stock image), the clone keeps
the source's guest-visible identity and `status.network.primaryIP` stays empty —
a warm, read-mostly replica. The clone's `CloneIdentityRegenerated` condition says
so: `False` with reason `GuestAgentNotEnabled`. The legacy `kubeswift.clone=true` bootcmd path is
kept as a fallback but **does not complete on CH v52** (the reboot hangs); install
the agent to get independently-addressable clones.

### Randomness: load `vmgenid` in the source

Every clone also resumes the source's kernel random number generator state, so
clones can produce the same "random" values (TLS session keys, UUIDs, nonces)
until something reseeds them. Cloud Hypervisor gives each restored VM a new VM
Generation ID (an ACPI device, `VMGENCTR`); a guest kernel with the `vmgenid`
driver loaded sees the change on resume and reseeds at once:

```
random: crng reseeded due to virtual machine fork
```

The driver has to be loaded in the **source** before the snapshot is taken: a
clone resumes the source's kernel and never runs a module load of its own.
Ubuntu 24.04 cloud images build it as a module (`CONFIG_VMGENID=m`) that is not
in the base kernel package, so on the image or the source guest:

```bash
sudo apt-get install linux-modules-extra-$(uname -r)
echo vmgenid | sudo tee /etc/modules-load.d/vmgenid.conf   # load at every boot
sudo modprobe vmgenid
ls /sys/bus/acpi/drivers/vmgenid/                          # VMGENCTR:00 = bound
```

A kernel with `CONFIG_VMGENID=y` needs nothing. `modinfo vmgenid` failing means
the module is not installed; clones from that source do not reseed. This applies
to `cloneFromSnapshot` and SwiftRestore clones alike. SwiftSandbox kernels do not
include the driver: sandboxes are never restored from a snapshot.

## Quick start (walkthrough)

```bash
# Prereqs: in-cluster S3 server + bucket, the identity-regen seed, and s3 creds.
kubectl apply -f config/samples/s3-snapshots/00-s3-server.yaml  # creates the bucket too
kubectl apply -f config/samples/local-snapshots/01-seed-profile.yaml
kubectl apply -f config/samples/s3-snapshots/01-s3-creds.yaml

kubectl apply -f config/samples/clone-from-snapshot/02-source-guest.yaml
# (optional) write some in-VM state you want every clone to start from, then:
kubectl apply -f config/samples/clone-from-snapshot/03-snapshot.yaml
kubectl get swiftsnapshot clone-snap -w        # wait for Ready

kubectl apply -f config/samples/clone-from-snapshot/04-clone-pool.yaml
kubectl get swiftguest -l swift.kubeswift.io/pool-name=clone-pool -o wide -w
# each replica: Downloading (Tier C) → Restoring → Running, spread across nodes
```

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| Guest `Failed`, *"source SwiftGuest … no longer exists"* | The snapshot's source guest was deleted. cloneFromSnapshot needs the live source spec. |
| Guest `Failed`, *"requires spec.cloneFromSnapshot.targetNode"* | Tier C clone without a target node. In a pool the controller assigns it; a standalone clone must set it. |
| Guest stuck `Pending`, *"waiting for SwiftSnapshot … to be Ready"* | The snapshot is still Capturing/Uploading. |
| Guest stuck `Pending`, download Job present | The Tier C download is in progress (or `ImagePullBackOff` / `snapshot-s3 image not configured`). |
| All clones share hostname/machine-id | The source isn't agent-enabled. Set `spec.guestAgent.enabled: true` on the source + install the agent (see the in-guest agent section above); the controller then regenerates identity in place. Check the clone's `CloneIdentityRegenerated` condition — `False/GuestAgentNotEnabled` means the source didn't set `spec.guestAgent.enabled`; `False/GuestAgentUnreachable` means it did, but the agent isn't running in the snapshot. |
| Guest `Failed`, *"memoryRestoreMode copyonwrite … cannot back guest RAM with hugepages"* | `copyonwrite` needs a class without hugepages; use the default `ondemand` otherwise. |
| SwiftMigration `Failed`, *"restored with … copyonwrite and cannot be live-migrated"* | Use `mode: offline`, or restart the guest so it runs from its disk. |
| Clone is `Running` but `status.network.primaryIP` is empty | With the agent, the clone re-DHCPs and the IP appears automatically. If empty, check `CloneIdentityRegenerated`: `False/GuestAgentNotEnabled` (source didn't opt in) or `False/GuestAgentUnreachable` (agent not running in the snapshot) — either way the guest kept the source's cached lease and never re-ran DHCP. Enable and install the agent on the source, then take a new snapshot. (The lease poller stays alive for restore guests, v0.4.3+, so the IP lands as soon as the agent's `dhclient` runs.) |

## Cluster walkthrough

Validated on the dev cluster (k0s 1.34, CH v51.1, in-cluster MinIO, worker-2+worker-1).
A `clone-source` (rocky9) on worker-1 got a sentinel + a Tier C `clone-snap`
(Ready); a 2-replica `clone-pool` then cloned it. The walkthrough caught **two
real bugs** unit tests structurally cannot (the recurring **W5 pattern** —
fake-client tests verify control flow, not on-cluster runtime behavior); both
are fixed.

1. **The clone loaded `--restore` but stayed PAUSED.** The restore-receive
   launcher runs `CH --restore` (which loads the guest with vCPUs *stopped*) and
   reports `GuestRunning=True`, but nothing unpaused it — a cloneFromSnapshot
   guest has no SwiftRestore controller to drive a Resuming phase. On-cluster:
   `vm.info` `state=Paused`, console dead. **Fix:** the SwiftGuest controller
   sends the one-shot `kubeswift.io/snapshot-action: resume` to the clone's
   launcher pod once it is Running (idempotent), mirroring SwiftRestore.
2. **`guestClassRef` CRD-vs-webhook mismatch.** PR 2's webhook made
   `guestClassRef` optional for clones, but the CRD schema **requires** it — so
   the apiserver rejected the pool template before the webhook ran. **Fix:**
   require `guestClassRef` for every boot source (clones ignore it for resources
   but must set it).

Results after the fixes:

| | clone-pool-0 | clone-pool-1 |
|---|---|---|
| Assigned node | **worker-1** | **worker-2** (cross-node) |
| Tier C download Job | on worker-1 ✓ | on worker-2 ✓ |
| Phase | Running | Running |
| Hypervisor MAC | `52:54:00:7e:0c:47` | `52:54:00:fd:c6:1a` (distinct) |
| Sentinel `CLONE-POOL-…` | survived ✓ | survived ✓ |
| machine-id | inherited (resume-vs-boot) | inherited (resume-vs-boot) |

The 2-replica pool pre-assigned one replica per worker node, each ran its own
node-pinned download from object storage, booted as a clone via `CH --restore`,
resumed (one-shot resume action), and came up with the source's in-VM state
preserved and a distinct per-clone hypervisor MAC. (That run predated the
in-guest agent, so guest-visible identity was still inherited. With
`spec.guestAgent.enabled` on the source the agent now regenerates machine-id /
hostname / guest MAC + re-DHCPs in place — see the Identity section above.)
