# Changelog

All notable changes to KubeSwift are documented here.

---

## [v0.36.0] — 2026-12-31

`swiftctl sandbox exec`, `sandbox attach` and `debug` no longer need pod exec into the
privileged launcher, so they work in namespaces under the launcher exec gate.

### Upgrade

- No CRD, chart value or image added or changed. No launcher restarts. As after every
  chart upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- `swiftctl debug`, `sandbox exec` and `sandbox attach` prefer the subresources API, which
  needs swiftctl and controller-manager v0.36.0 and `webhook.enabled`. Users who hold
  `create pods/exec` keep working as before. Otherwise grant `get swiftguests/debug` and
  `get swiftsandboxes/exec` in `subresources.kubeswift.io`; `kubeswift-vm-editor` has
  both.
- `launcherSAGate.labelLauncherNamespaces` stays off by default. Before you turn it on,
  update swiftctl: `sandbox exec`, `sandbox attach` and `debug` of an earlier swiftctl are
  refused in an enforced namespace.

### Added

- `swiftctl sandbox exec`, `sandbox attach` and `debug` go through
  `subresources.kubeswift.io`, so they need no pod exec into the privileged launcher and
  work in a namespace labelled `kubeswift.io/launcher-isolation=enforced` (#1105).
  `swiftctl debug --shell` is a root shell on the node; it stays on pod exec and is
  refused there.
- `swiftctl debug` also finds the QEMU process of a guest that runs on QEMU.

## [v0.35.3] — 2026-12-30

Under migration mTLS, a pod that received a guest no longer keeps a node's migration key,
and the guest can live-migrate again after a kubelet restart.

### Upgrade

- No CRD, chart value or image added or changed. No launcher restarts. As after every
  chart upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- With `migration.mtls.enabled`, a guest that last live-migrated under v0.35.2 or earlier
  keeps the problem fixed below until its next live migration or a stop/start. If the
  kubelet on its node has restarted since, its next live migration fails, the guest
  unharmed. Restart the guest, or repair the pod in place: see "Pods migrated by v0.35.2 or
  earlier" in `docs/migration/phase-3c.md`.

### Security

- Under migration mTLS, a node's migration key no longer stays mounted in the launcher pod
  that received a guest (#1103). It was deleted from the namespace when the migration ended, but
  the pod kept its copy for as long as it ran.

### Fixed

- Under migration mTLS, a guest can live-migrate again after the kubelet on its node has
  restarted (#1103). A pod that had received a guest got no more probes or annotation updates
  after a kubelet restart, so the next live migration or drain failed.
- Such pods no longer get repeated `FailedMount` events for `migration-tls`.

## [v0.35.2] — 2026-12-30

A drain or live migration no longer fails because the destination node is still pulling
the launcher image.

### Upgrade

- No CRD, chart value or image added or changed. No launcher restarts. As after every
  chart upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- A pull that keeps failing now fails a live migration after 10 minutes instead of 60 s.
  `phaseDetail` shows the error meanwhile.
- If a drain on an earlier version already failed with `DstNeverReady`, delete that
  SwiftMigration after the upgrade. The drain then creates a new one.

### Fixed

- A live migration no longer fails with `DstNeverReady` because the destination node is
  still pulling the launcher image (#1101). Pull time is not counted against the 60 s the
  destination pod has to become Ready; it has its own limit of 10 minutes, and a shorter
  `spec.timeout` still applies. The first drain after a chart upgrade could fail this
  way, and then waited until the failed SwiftMigration was deleted.

## [v0.35.1] — 2026-12-30

Guests can live-migrate repeatedly with migration mTLS on, and a node can be drained
again when guests have come back to it.

### Upgrade

- No CRD, chart value or image added or changed. No launcher restarts. As after every
  chart upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- **With `migration.mtls.enabled`, a guest that last live-migrated under v0.35.0 or
  earlier needs one restart** (stop/start) before it can live-migrate again. Until then
  its next live migration fails with `SourceSidecarNotReady`, the guest unharmed, and a
  drain of its node waits. If a drain already created a migration that failed this way,
  delete that SwiftMigration after the restart.
- With mTLS on, each launcher pod created by a live migration requests another 50m CPU
  and 32Mi memory.
- After a rollback, the older controller refuses to live-migrate a guest that this
  version moved, until the guest is restarted.

### Security

- The source node's migration key is removed from `<guest>-migration-identity` when the
  migration that put it there ends (#1098). It used to stay in the guest's namespace. A
  key left by an earlier version is removed when that guest's next migration ends.

### Fixed

- A guest can live-migrate any number of times under mTLS without a restart (#1098). A
  migration's destination pod could receive a guest but not send it, so the next live
  migration failed with `SourceSidecarNotReady`.
- Live migration under mTLS waits longer for the source sidecar (#1098). The ten send
  retries could be used up in about two seconds; they now take about 35.
- Draining a node again within an hour no longer stalls when a guest has come back to it
  (#1099). The drain waited on the finished migration of the first drain. That migration
  is now removed (event `DrainMigrationReplaced`) and a new one is created. This happened
  with or without mTLS.

## [v0.35.0] — 2026-12-28

A guest's only network interface can sit on a plain L2 network that has its own
DHCP server and router, and QEMU guests get only the devices KubeSwift configures.

### Upgrade

- No CRD and no chart value changed. No launcher restarts. As after every chart
  upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- **QEMU guests lose devices KubeSwift never asked for** the next time they start
  on the new launcher: a VGA card, a CD-ROM drive and, with networking off, a NIC.
  These are the HGX GPU tiers and guests with `kubeswift.io/hypervisor-override:
  qemu`. Without the VGA card the virtio devices move to lower PCI slots, so an
  interface name derived from the PCI slot can change inside the guest. The MAC
  address does not. Match interfaces by MAC in the guest's network configuration.
  Cloud Hypervisor guests and sandboxes are not affected.
- Twelve images, as in v0.34.0.

### Security

- QEMU guests start with `-nodefaults` (#1088). QEMU added a VGA card and a CD-ROM
  drive to every guest, and gave a guest with networking off a NIC with user-mode
  NAT, through which it could reach the network from the launcher pod.

### Added

- A bridge NetworkAttachmentDefinition without an `ipam` section works as a guest's
  only or primary interface (#1082, #1095). It used to fail with "primary NAD
  interface net1 has no IPv4 address". KubeSwift connects the guest to the network
  and assigns nothing: IPv4 and IPv6 come from that network's own DHCP server and
  router, or from the guest. `status.network.primaryIP` stays empty, `NetworkReady`
  is `True` with reason `ExternallyAddressed`, and the guest's MAC is in
  `status.network.interfaces`. Live and offline migration keep the MAC and the
  guest's addresses. `spec.network.ports` with the default binding is refused on
  such a guest, as there is no known address to forward to. See
  [L2-only network](docs/networking/multi-node-l2.md#l2-only-network-addresses-from-the-lan-or-the-guest).

### Fixed

- `swiftctl` prints API server warnings as `Warning: ...` (#1096). They were dropped, and
  a command running longer than 30 seconds, such as `swiftctl guest upgrade-launcher`
  on several guests, printed a stack trace instead.

### Changed

- cosign v3.1.7 in `sandbox-materialize` and `snapshot-oras` (#1087).
- `migration-stunnel` is built on Alpine 3.25 (#1078), and the other images on
  refreshed Go, Rust and Debian base images (#1089).
- Dependencies: gRPC 1.86.0, oras-go 2.7.1, kube-rs 5.3.0 and other minor updates
  (#1076, #1084, #1086, #1091, #1093).

## [v0.34.0] — 2026-12-13

Node drains now move guests to the current launcher, and the controller can put
the namespaces that run launchers under the launcher exec gate.

### Upgrade

- **Behaviour change: drains upgrade launchers.** `migration.drain.launcher` now
  defaults to `UpgradeIfCompatible` (was `Keep`), and so does the controller's
  `--drain-launcher` flag. A drain's live migrations carry each guest to the
  current launcher (swiftletd and Cloud Hypervisor) when Cloud Hypervisor can
  receive it, and keep its own launcher otherwise (`LauncherUpgrade` condition,
  `LauncherKept` event). Set `migration.drain.launcher: Keep` to keep the old
  behaviour. Migrations you create yourself are unchanged: the SwiftMigration
  field still defaults to `Keep`.
- No CRD changed. No launcher restarts. As after every chart upgrade, guests on an
  earlier launcher report `LauncherUpToDate=False`.
- One new chart value, `launcherSAGate.labelLauncherNamespaces`, off by default.
  Nothing changes unless you turn it on.
- Twelve images, as in v0.33.3.

### Added

- `launcherSAGate.labelLauncherNamespaces` (#1074). When on, the controller labels
  every namespace that runs a launcher `kubeswift.io/launcher-isolation=enforced`
  before it creates the first launcher there, and the namespaces that already run
  one. That puts them under `kubeswift-launcher-exec-gate`: only KubeSwift may
  exec, attach or port-forward into any of their pods. A namespace that already
  carries the label, with any value, is left alone, so
  `kubeswift.io/launcher-isolation=disabled` opts out. The controller gets
  `namespaces: patch`, and the new policy `kubeswift-controller-namespace-gate`
  lets it use that only to add this label. Guest console, ssh and port-forward
  keep working through `subresources.kubeswift.io`; `swiftctl sandbox exec`,
  `swiftctl sandbox attach` and `swiftctl debug` still use pod exec and stop
  working in an enforced namespace, which is why the value is off by default.
  Chart only: the kustomize manifests do not turn it on.

### Changed

- `migration.drain.launcher` and `--drain-launcher` default to
  `UpgradeIfCompatible` (#1074). See
  [Per-guest drain policy](docs/migration/phase-4.md#per-guest-drain-policy).

## [v0.33.3] — 2026-12-12

Keeps KubeSwift's eviction webhook from holding up evictions of unrelated pods.

### Upgrade

- No CRD changed, and nothing needs configuring. No launcher restarts. As after every chart upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- One new chart value, `webhook.evictionNamespaceSelector`, empty by default: every namespace, as before. If you set it, label the namespaces that hold guests **first**. A drain does not migrate guests in a namespace it leaves out; their PodDisruptionBudget blocks the eviction until you move them.
- The eviction webhook's timeout is now 3 s instead of 10 s.
- Twelve images, as in v0.33.2.

### Fixed

- The API server sends every pod eviction in the cluster to the eviction webhook,
  also on nodes without guests (#1071). If the webhook could not read the pod, it
  answered `429`, whether or not the pod had anything to do with KubeSwift. It now
  allows the eviction and logs the error: a running guest is still held by its
  PodDisruptionBudget. A webhook that does not answer delays an eviction by at most
  3 s.

### Added

- `webhook.evictionNamespaceSelector` limits which namespaces' evictions go through
  the webhook (#1071). See
  [Limiting which namespaces call the webhook](docs/migration/phase-4.md#limiting-which-namespaces-call-the-webhook).

## [v0.33.2] — 2026-12-12

Corrects what `LauncherUpToDate` says about guests that cannot live-migrate.

### Upgrade

- Some outdated guests change from `Outdated` to `RestartRequired`, and move from `upgrade="live"` to `upgrade="restart"` in `kubeswift_guests_launcher_outdated`. Check alerts that use either.
- No CRD or chart value changed. No launcher restarts. As after every chart upgrade, guests on an earlier launcher report `LauncherUpToDate=False`.
- Twelve images, as in v0.33.1.

### Fixed

- `LauncherUpToDate` looked only at the launcher (#1069). A guest with a
  ReadWriteOnce disk reported `Outdated` and promised a live migration that
  admission then refused, and the gauge kept counting it as `live` after a
  rollout. A guest that cannot live-migrate now reports `RestartRequired`, and the
  message says why: its disks, VFIO devices, node-local virtio devices,
  `sharedBaseDisk`, a primary UDN, or `spec.migration.enabled: false`. A
  hot-plugged volume does not count, because it can be detached.

## [v0.33.1] — 2026-12-12

Fixes `swiftctl volume import` in the released binaries.

### Upgrade

- Replace `swiftctl` v0.33.0 with this one. Or keep it and pass `--importer-image ghcr.io/kubeswift-io/kubeswift/swiftletd:v0.33.0`.
- Nothing changed in the cluster components, the CRDs or the chart values. No launcher restarts. After a chart upgrade, running guests report `LauncherUpToDate=False`, because the launcher image has a new tag.

### Fixed

- `swiftctl volume import` refused to run without `--importer-image` in the
  v0.33.0 release binaries, with "this swiftctl is not a release (version
  "0.33.0")". Release builds carry their version without a leading `v`, and the
  check for a release expected one.

### Docs

- `docs/releases.md`: the **Verify release** workflow checks every image, not nine.

## [v0.33.0] — 2026-12-12

Finishes the launcher upgrade by live migration: see which running guests are behind after a chart upgrade, and move them during node drains or with one command (#866). `swiftctl` can fill a PVC from a disk image for a guest to boot from (#1061), takes gzip and xz images (#1062), follows the namespace of your kubeconfig context (#1058), and says why an SSH connection failed (#1059).

### Upgrade

- **`swiftctl` without `-n` now uses the namespace of the selected kubeconfig context**, as `kubectl` does. It used to be `default`, always. Check scripts that rely on that, above all ones that stop, delete or restore: pass `-n` there.
- **A node drain no longer moves guests to a node with a `NoSchedule` or `NoExecute` taint**, such as a control-plane node. If only tainted nodes have room, the drain waits, as it does when there is no capacity.
- **One CRD changed**, `swiftmigrations`: `spec.launcher` takes a third value. Apply `crds/` before `helm upgrade`, and before you set `migration.drain.launcher: UpgradeIfCompatible`: without it the API server refuses the drain's migrations.
- **New chart value `migration.drain.launcher`** (default `Keep`, as before). No key was removed.
- After the upgrade, running guests report `LauncherUpToDate=False`. That is expected: no launcher restarts, and guests keep the one they started with until you move or restart them.
- `swiftctl volume import` runs the `swiftletd` image of `swiftctl`'s own version, v0.33.0 or later. If nodes pull from a mirror, pass `--importer-image`.
- `swiftctl ssh` can tell a refused port from other failures only with this release's controller.
- Twelve images, as in v0.32.0.

### Added

- **See which guests run an old launcher** (#866). A running SwiftGuest has the
  condition `LauncherUpToDate`: `Current`, `Outdated` (a live migration can move
  it) or `RestartRequired`, with the reason. The gauge
  `kubeswift_guests_launcher_outdated{namespace,upgrade="live"|"restart"}` counts
  them.
- **Upgrade launchers during drains** (#866): `migration.drain.launcher:
  UpgradeIfCompatible`. It uses the new SwiftMigration `spec.launcher:
  UpgradeIfCompatible`: a guest that Cloud Hypervisor cannot carry across still
  moves, on its own launcher, and the migration says why (condition
  `LauncherUpgrade`, event `LauncherKept`).
- **`swiftctl guest upgrade-launcher`** (#866), for named guests, `--node` or
  `--all-outdated`: one live migration at a time, stopping at the first that
  fails. Guests that cannot live-migrate are listed and skipped, also by
  `--dry-run`. See `docs/migration/phase-3b.md`.
- **`swiftctl volume import`** (#1061) creates a PVC and writes a disk image from
  an `https` URL to it, for `spec.rootPVCRef`: raw or qcow2, Block or Filesystem,
  with `--sha256`. An unprivileged Job does the work. An existing PVC is never
  written; run again, the command says whether the import is running, failed or
  complete. A failed or interrupted import cannot be booted: the partition table,
  or the name `image.raw`, is written last. It creates a Job, which
  `kubeswift-vm-editor` does not allow. See `docs/storage/existing-pvc.md`.
- **gzip and xz disk images** (#1062), raw or qcow2, in `swiftctl image publish`
  and `swiftctl volume import`, recognised by content. A corrupt or truncated
  file fails before anything is published.

### Changed

- `swiftctl` without `-n` uses the kubeconfig context's namespace (#1058). A
  kubeconfig that cannot be read is an error, not a fall back to `default`.
- `swiftctl ssh` ends with one line that says what failed (#1059): the guest was
  not found, the port forward was denied, the guest refused the port, or the
  tunnel broke. `ssh`'s own messages are unchanged.
- The `subresources.kubeswift.io` API answers errors with a Kubernetes `Status`.
  As plain text, some reached the client without their reason.

### Fixed

- A drain could pick a tainted node as the target of a migration: the destination
  pod is bound to its node directly, so the scheduler never checked.
- `swiftctl` printed every error twice.

## [v0.32.0] — 2026-12-12

Security release. It closes a privilege escalation in which anyone who may edit pods in a namespace could drive the privileged launcher pods running there (GHSA-qhxf-4m2p-mcvg, high), and adds what operators need to keep tenants out of those pods: console, SSH and port-forward without pod exec, and a role to bind in place of `edit`. It also boots guests from a PVC you already have (#1047) and moves running guests to a new launcher by live migration (#866).

### Upgrade

- **Upgrade if people who are not cluster admins can edit pods where guests or sandboxes run.** The fix is a ValidatingAdmissionPolicy in the chart, on by default, and it protects running launchers as soon as the chart is upgraded. It needs Kubernetes 1.30 or later: on an older cluster it is not installed, and such a namespace stays node-admin territory. Anything of yours that annotates or patches launcher pods is now refused.
- The policy does not cover `pods/exec` or creating privileged pods, which the built-in `edit` role also grants. Label namespaces that run only KubeSwift workloads `kubeswift.io/launcher-isolation: enforced`, and bind `kubeswift-vm-editor` there instead of `edit`. Neither is automatic.
- **Three CRDs changed** (`swiftguests`, `swiftguestpools`, `swiftmigrations`), all additive. Apply `crds/` before `helm upgrade`: without them the API server drops `spec.rootPVCRef` and `spec.launcher`.
- **New chart value `subresources.enabled`** (default `true`); no key was removed. With `webhook.enabled` the chart now registers the APIService `v1alpha1.subresources.kubeswift.io`, served by controller-manager. If you remove KubeSwift without `helm uninstall`, delete that APIService too: one with no backend keeps namespaces from finishing deletion.
- **controller-manager gains cluster-wide `create pods/exec`**, for that API. A policy in the chart limits it to the console and port bridges in a launcher container (Kubernetes 1.30+).
- **`swiftctl ssh` behaves differently:** it needs `ssh` installed locally, checks host keys, and `-i` has no default. See Changed.
- A federation hub whose member clusters apply `config/samples/gateway/member-rbac.yaml` by hand: re-apply it there.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher pod. The exposed-port fix (#1051) and the plaintext migration target check apply to launchers started on this release. To move a running guest without a restart, live-migrate it with `swiftctl migrate --upgrade-launcher`.
- Twelve images, as in v0.31.0.

### Security

- **Launcher pods can be changed only by KubeSwift** (GHSA-qhxf-4m2p-mcvg).
  swiftletd executes the action annotations on its own pod, and anyone allowed
  to update pods in the namespace (the built-in `edit` role) could write them:
  for example a migration `send` of a running guest's memory to a host of their
  choosing, without exec. New ValidatingAdmissionPolicy
  `kubeswift-launcher-pod-gate` (on with `launcherSAGate.enabled`, the default):
  only the controller may change a launcher pod's spec, ephemeral containers or
  `*kubeswift.io/` labels and annotations; the pod's own launcher ServiceAccount
  may change only the status annotations swiftletd reports. It protects running
  launchers as soon as the chart is upgraded. swiftletd also refuses a
  plaintext migration target other than `tcp:<IP>:6789` (new launchers only).
  `test/migration/manual/run.sh`, which annotates launcher pods by hand, no
  longer works with the gate on.
- **Exec isolation for launcher namespaces (opt-in).** In a namespace labelled
  `kubeswift.io/launcher-isolation: enforced`, the new ValidatingAdmissionPolicy
  `kubeswift-launcher-exec-gate` refuses `pods/exec`, `pods/attach` and
  `pods/portforward` from anyone but the KubeSwift controller and gateway.
  Exec into a privileged launcher is root on its node, and the built-in `edit`
  role grants it. The chart labels the pod-mode namespace
  (`sandboxMaterialize.podMode.namespace`); label your own namespaces that run
  only KubeSwift workloads.
- **New ClusterRole `kubeswift-vm-editor`**, to bind per namespace in place of
  the built-in `edit` role where launchers run: full use of the KubeSwift
  resources, read pods and logs, delete pods, PVCs/Secrets/ConfigMaps/Services;
  no pod creation or changes, exec, attach, port-forward or impersonation
  (each of which is node admin in a namespace that admits privileged pods).
- **Console, SSH and port-forward without pod exec.** New aggregated API
  `subresources.kubeswift.io/v1alpha1`, served by controller-manager
  (`subresources.enabled`, default on; needs `webhook.enabled` for its
  certificate): `swiftguests/console` and `swiftguests/portforward`, authorized
  as `get` in that group (granted by `kubeswift-vm-editor`). `swiftctl console`
  uses it; `swiftctl ssh` now runs your local `ssh` through it (`swiftctl proxy`
  as ProxyCommand: your keys, agent and `known_hosts`, host key recorded as
  `<guest>.<ns>.swiftguest`); new `swiftctl port-forward` and `swiftctl proxy`.
  On clusters without the API, they fall back to pod exec (`--pod-exec` forces
  it for the port commands); that console bridge now runs over a
  pipe, not a TTY, so it no longer stays attached to the guest's serial socket
  after swiftctl exits. controller-manager gains cluster-wide
  `create pods/exec`, held by the new `kubeswift-controller-exec-gate` to the
  console and port bridges in a launcher container; `kubeswift-pod-mode-exec-gate`
  now covers only the pod-mode namespace.

### Added

- Boot a guest from a PVC you already have (#1047): `SwiftGuest.spec.rootPVCRef`,
  a fourth boot source next to `imageRef`, `kernelRef` and `cloneFromSnapshot`.
  The disk is used as it is (Block, or a raw `image.raw`/`disk.img` on a
  Filesystem volume), nothing is copied, and KubeSwift never owns, changes or
  deletes the PVC, so it outlives the guest. One guest at a time: a guest whose
  PVC is in use waits with `StorageReady=False`, reason `RootDiskInUse`, naming
  the holder. A disk that cannot boot (qcow2, empty, no partition table) fails the
  guest with `RootDiskUnsupported`. Live migration needs the PVC itself to be
  ReadWriteMany and Block. Refused in a SwiftGuestPool template, with a
  `sharedBaseDisk` class, and for an in-place CSI restore. Guide:
  `docs/storage/existing-pvc.md`.
- Live migration can move a running guest to the controller's current
  launcher (#866): `SwiftMigration.spec.launcher: Keep | Upgrade` (default
  `Keep`, today's behaviour) and `swiftctl migrate --upgrade-launcher`. The
  destination is the verified copy of the source pod with the launcher
  containers on the current image, so a Cloud Hypervisor or swiftletd update
  reaches a guest without a restart. Refused at Validating
  (`LauncherUpgradeUnsupported`) when the source does not report its Cloud
  Hypervisor version, runs a newer one, or is more than two releases older.
  `status.launcherUpgrade` records the move; Event `LauncherUpgraded`. New
  launcher pods carry `kubeswift.io/launcher-pod-schema`.

### Fixed

- A guest that exposes a port (`spec.network.ports`) can now reach other
  hosts on that port number (#1051). The launcher's DNAT for an exposed port
  matched every packet to that port, including the guest's own outbound
  traffic, which it sent straight back to the guest. A Cluster API control-plane
  guest exposing 6443 could not reach its own control-plane endpoint Service,
  so `kubeadm init` failed at `upload-config`. The DNAT now matches only traffic
  arriving on the pod IP (`-i eth0`). It takes effect on a guest's next launcher
  start.
- The UI console no longer leaves the guest's serial port attached after the
  browser leaves. The gateway ran the console bridge over a TTY, where the end of
  the exec's input never reaches socat, so the bridge kept the serial socket
  (one client at a time) until the next console replaced it. The bridge now runs
  over a pipe (`socat - UNIX-CONNECT:...`) and exits when the session ends; the
  gateway also cancels the exec a few seconds after the browser disconnects.
  `kubeswift-gateway-exec-gate` admits the new bridge alongside the old one.
  A hub gateway falls back to the TTY bridge for a member cluster whose policy
  predates it; members that apply `config/samples/gateway/member-rbac.yaml` by
  hand should re-apply it.

### Changed

- **`swiftctl ssh` always runs your local OpenSSH client** (#1048), also on a
  cluster that does not serve `subresources.kubeswift.io`: there the connection
  is carried by pod exec. It no longer copies the private key into the launcher
  pod or turns off host-key checking, and it works with an SSH agent. New
  `-p`/`--port` for the port inside the guest. **Behaviour changes:** `ssh` must
  be installed locally; `-i` no longer defaults to `~/.ssh/id_rsa` (`ssh` picks
  the key); the first connection asks you to accept the guest's host key, and a
  guest recreated under the same name is refused until you run
  `ssh-keygen -R <guest>.<ns>.swiftguest`.
- cosign v3.1.6 (was v3.1.4) in `sandbox-materialize` and `snapshot-oras`.
  Signatures made with v2.6.5 still verify, and the other way round.
- Release candidates build and sign `kubeswift-gateway` like stable releases
  (the last part of #512). An RC chart with the gateway enabled pulled a
  gateway tag that was never published.

## [v0.31.0] — 2026-12-11

Hot-plugged volumes grow up (#645 phases 2 and 3): a guest with hot-plugged ReadWriteMany Block volumes can be live-migrated, and a Kubernetes cluster running inside SwiftGuests can have persistent volumes from the infrastructure cluster's storage through the new tenant CSI driver `csi.kubeswift.io`.

### Upgrade

- **No CRD changed.** Applying `crds/` is harmless but not needed.
- **No chart values or templates changed.** Volume hotplug stays off by default (`swiftGuest.volumeHotplug.enabled`), and both features need it on.
- **Twelve images.** The new one, `ghcr.io/kubeswift-io/kubeswift/kubeswift-csi`, is published and signed like the others. The chart does not deploy it: the Cluster API provider's `tenant-csi` flavor or the manifests in `config/csi/` do. Mirror it if you mirror the others and use the tenant CSI driver.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher pod. Live-migrating a guest with hot-plugged volumes needs a launcher started on this release (it advertises `hotplug-migration`); an older guest's migration fails at `Preparing` with `EligibilityMismatch` until the guest is restarted. Guests without hot-plugged volumes migrate as before.

### Added

- Live migration of a guest with hot-plugged volumes (#645 phase 2, #1042). Every
  `SwiftVolumeAttachment` must be `Attached` and its claim `ReadWriteMany` +
  `Block`; the live-migration check names the first volume that is not. The
  controller holds each volume on the target node with a second attachment pod
  before creating the destination, the destination launcher makes the disks'
  device nodes before it receives the VM, and the source node's pods go only
  after the source launcher is gone (the target's, after an abort, only after
  the destination launcher is gone). During a live migration a new attachment
  waits and a deleted one is not unplugged until the migration ends.
- Tenant CSI driver `csi.kubeswift.io` (#645 phase 3, #1043, #1044, #1045): a
  cluster running inside SwiftGuests uses persistent volumes from the
  infrastructure cluster. New binary and image `kubeswift-csi`. The controller
  plugin runs in the infrastructure namespace of the tenant's guests and creates
  a Block PVC and a SwiftVolumeAttachment per tenant volume; the node plugin runs
  in the tenant and formats and mounts the disk by its serial (or hands over the
  raw device for a Block volume). Only claims the driver created for its tenant
  cluster are attached or deleted, and a tenant node maps to its guest through
  the node's `kubeswift://` providerID. One tenant node per volume, at most 16
  volumes per node, and the guest agent must run in each tenant node (detach
  waits for it to report the disk free). StorageClass parameters
  `infraStorageClass` (empty means the default class) and `infraAccessMode`.
  Docs: docs/storage/tenant-csi.md.

### Changed

- The release-candidate workflow signs with the same pinned cosign v2.6.5 as
  the release workflow. It had been taking the newest cosign (3.x), which stores
  signatures under a different tag.
- The release workflows retry each cosign signing call (`hack/retry.sh`, up to
  six attempts with backoff). Sigstore's public Rekor log answered some uploads
  with HTTP 500 and failed v0.31.0-rc.1 and rc.2 after their images were pushed.

## [v0.30.2] — 2026-12-11

A guest's existing disk is never written over or deleted by the controller: a deleted seeding Job no longer re-copies the image over a running guest's disk, and a recreated guest no longer deletes its predecessor's preserved disk. Also new sandbox kernels with `CONFIG_PROC_CHILDREN`, and Go and Rust security fixes.

### Upgrade

- **No CRD changed.** Applying `crds/` is harmless but not needed.
- **No chart values or templates changed.** Images: the same eleven, rebuilt.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher pod.
- Disks provisioned before this release carry no `disk-seed` annotation. The controller records them `done` from their finished seeding Job or from the running launcher that mounts them. A stopped guest whose seeding Job was deleted reports `StorageReady=False/RootDiskStateUnknown` when started, and its disk is left untouched: annotate the PVC `swift.kubeswift.io/disk-seed=done` if it holds the guest's disk, or delete the PVC to provision a new one.
- The new kernels are opt-in: point a SwiftKernel at `kernels/sandbox:6.6.26` / `kernels/gpu-sandbox:6.6.16` to get them. A GPU image built for `ksabi1` must be rebuilt for `gpu-sandbox:6.6.16` (see Changed).

### Security

- Go 1.26.12 (module) / 1.27.5 (builder) and `golang.org/x/net` 0.64.0: GO-2026-7037, GO-2026-7039, GO-2026-7049, GO-2026-7051, GO-2026-7052 (`net/http`, `mime/multipart`, `x/net`) (#1035).
- `serde_json` 1.0.157: RUSTSEC-2026-0649, RUSTSEC-2026-0650, RUSTSEC-2026-0659; `rustix` 1.1.6: RUSTSEC-2026-0486 (#1035).

### Fixed

- **A guest's existing disk is never seeded again or deleted** (#1033, #1034). A disk PVC is written by its seeding Job (root-disk copy, image data-disk copy, full-state OCI download) only while the PVC's new `swift.kubeswift.io/disk-seed` annotation says `pending`; the Job records the PVC's UID and its success marks that PVC `done`. Deleting a finished seeding Job used to make the controller run it again, copying the image over the disk of a running guest. A PVC at a guest's disk name that the guest does not control is no longer deleted ("deleted orphaned clone PVC, will recreate"): a previous same-named guest's disk waits for garbage collection, anything else is reported as `StorageReady=False/RootDiskConflict` and left alone. To start a guest from such a preserved disk, remove the PVC's ownerReferences and annotate it `swift.kubeswift.io/adopt-by-guest=<guest>`; to give the guest a new disk, delete the PVC.

### Changed

- **Sandbox kernels enable `CONFIG_PROC_CHILDREN`** (`/proc/<pid>/task/<tid>/children`), which in-guest supervisors such as OpenShell's sandbox runtime use to find and reap orphaned workload processes. This changes the gpu-sandbox config, so its module ABI epoch moves to `ksabi2`: GPU images must rebuild their NVIDIA modules (and relabel `io.kubeswift.gpu-sandbox.module-abi=6.6.158-ksabi2`) for `kernels/gpu-sandbox:6.6.16`. Published as **`kernels/sandbox:6.6.26` / `kernels/gpu-sandbox:6.6.16`** (Linux 6.6.158; the guest agent is built with Go 1.26.12); a GPU image built for `ksabi1` is refused on 6.6.16 with `KernelModuleABIMismatch`, so stay on `gpu-sandbox:6.6.15` until it is rebuilt.
- Dependencies: Kubernetes libraries 0.37.3 (#1027), Go modules incl. `go-oidc` 3.22.0 and `x/sys` 0.51.0 (#1038), Rust crates incl. `rustls` 0.23.48 and `h2` 0.4.21 (#1036), `debian:bookworm-slim` and `rust:1.100.1` base images (#1037), CI actions (#1024, #1026, #1030).

## [v0.30.1] — 2026-11-30

A memory clone of a guest that never enabled the guest agent now says on its status why it has no IP of its own.

### Upgrade

- **No CRD changed.** Applying `crds/` is harmless but not needed.
- **No chart values or templates changed.** Images: the same eleven; only the controller's behaviour changed.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher pod.

### Fixed

- A `cloneFromSnapshot` guest whose source did not set `spec.guestAgent.enabled` keeps the source's identity and cached DHCP lease, so `status.network.primaryIP` stays empty. That was documented, but nothing on the clone said so. Once such a clone is Running it now reports `CloneIdentityRegenerated=False` with reason `GuestAgentNotEnabled` and a message explaining the missing IP (#1022).

### Docs

- The clone and identity regeneration guides tell `GuestAgentNotEnabled` (the source never opted in) apart from `GuestAgentUnreachable` (opted in, but the agent did not answer) (#1022).

## [v0.30.0] — 2026-11-29

Cloud Hypervisor v55.0. Launchers started after the upgrade run v55.0, which needs host kernel 6.8 or later. A live migration whose peer stops responding now fails after about two minutes instead of hanging, and guest timers behave after a restore. Memory snapshots taken on v54 restore and clone on v55.

### Upgrade

- **Host kernel 6.8 or later is now required** on every node that runs launchers: Cloud Hypervisor v55 raised its floor to Linux 6.8. Ubuntu 22.04 on its GA kernel (5.15) is no longer supported; Ubuntu 24.04 (6.8) is. Upgrade node kernels before the chart.
- **No CRD changed.** Applying `crds/` is harmless but not needed.
- **No chart values or templates changed** except the default `ui.image.tag`, now `v0.15.0`. Images: the same eleven.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher and so stay on Cloud Hypervisor v54.0 until their launcher pod is recreated (stop and start, offline migration, slot recycle). Live migration keeps the source's launcher image, as before.
- Memory snapshots taken on v54 restore and clone on v55 (`ondemand` and `copyonwrite`). The controller now records and expects `v55.0` for new snapshots; it still refuses only a snapshot from a newer Cloud Hypervisor than its own.

### Fixed

- A live migration's destination launcher now records `kubeswift.io/guest-hypervisor-version`, so a snapshot of a migrated guest records the hypervisor version that captured it (it recorded none) (#1019).

### Changed

- Cloud Hypervisor **v55.0** in the swiftletd image (was v54.0) (#1018). Nothing KubeSwift emits changed; v54's explicit settings (`nested=on`, virtio-net offloads, `image_type=raw`) are kept. Late guest timers and RCU stall warnings after a restore are fixed upstream. Legacy VFIO, which GPU passthrough uses, is deprecated upstream but still supported; iommufd still needs `vfio_p2p_dma=off` on a 6.8 host. CLOUDHV.fd stays `ch-13b4963ec4`. The controller's expected hypervisor version (`clonecommon.CloudHypervisorVersion`) moves to `v55.0` with it.
- Chart default `ui.image.tag` is now `v0.15.0` (#1017): kubeswift-ui adds the Image Publish form and Publish on the snapshot and image drawers. The Image Publish view needs a v0.29.0 or later gateway.

### Docs

- Host kernel 6.8+ in the operator checklists; node-runtime notes for v55 (#1018).
- Explorer guide: Image Publish form and the Publish actions (#1016).

## [v0.29.0] — 2026-11-28

Golden images published from inside the cluster, and shared memory between clones of one snapshot. A new SwiftImagePublish request publishes a CSI snapshot, a full-state oci snapshot, an existing SwiftImage or a stopped guest's root disk to an OCI registry as a signed golden image, optionally creating a SwiftImage pinned to the pushed digest. `cloneFromSnapshot.memoryRestoreMode: copyonwrite` lets clones of one snapshot on a node share every memory page none of them has written.

### Upgrade

- **CRDs changed: apply `crds/` before `helm upgrade`.** New: `swiftimagepublishes` (22 CRDs). Additive: `swiftguests` and `swiftguestpools` (`cloneFromSnapshot.memoryRestoreMode`). The controller watches SwiftImagePublish from startup, so it does not start until the new CRD exists.
- **No chart values changed.** The only template change is the controller's ClusterRole, which gains `swiftimagepublishes` and `swiftimagepublishes/status`. New controller flag `--max-concurrent-image-publishes` (default 2).
- The guest controller now honors the annotation `image.kubeswift.io/publish-hold`, set only by a SwiftImagePublish reading that guest's disk: while it is set, no launcher is started for the guest (event `LauncherHeldByImagePublish`). Nothing sets it unless a request names the guest.
- snapshot-s3 and snapshot-oras downloads write each file beside its final name (`.kubeswift-part-*`) and rename it into place; part files older than 6 h are removed on the next download into that directory.
- Chart default `ui.image.tag` stays `v0.14.0`. Images: the same eleven.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher. Only clone launchers created after the upgrade can use `copyonwrite`.

### Added

- Golden images published from the cluster (#703 phase 3): new CRD **SwiftImagePublish** (`sip`, 22 CRDs) publishes a Ready `csi-volume-snapshot` SwiftSnapshot's root disk (through a temporary PVC), a full-state `oci` SwiftSnapshot's disk artifact (copied registry to registry with new annotations, `snapshot-oras --mode=copy-image`; the source is verified when its location has a verify key), a Ready SwiftImage (`source.imageRef`: copied from its digest when pulled by digest, else read from its prepared PVC), or a stopped SwiftGuest's root disk (`source.guestRef`, read in place while the request holds the guest against restarts: annotation `image.kubeswift.io/publish-hold`, event `LauncherHeldByImagePublish`) to an OCI registry in the golden-image format, with a hardened `snapshot-oras --mode=upload-image` Job (non-root, no capabilities, read-only root, no token, no host path, 6 h deadline; at most `--max-concurrent-image-publishes`, default 2, at once). The destination is a storage location (`<repository>/<namespace>/images/<image>` for a cluster location) or an explicit repository; Secrets only from the request's namespace. Signed when the destination has a signing key (required), with provenance annotations on the manifest and signed into the signature as claims. Tags do not move (`TagInUse`) unless `destination.overwriteTag`. `createImage` makes a SwiftImage pinned to the pushed digest. One-shot: spec immutable, deleting it keeps the image. `snapshot-oras --mode=upload-image` gains `--annotation` and `--immutable-tag`, and a new `--mode=copy-image`. `swiftctl image publish` takes in-cluster sources (`--from-snapshot`, `--from-guest`, `--from-image`) and creates the request (`--wait` follows it); the gateway catalog lists `swiftimagepublishes`. Guide: [docs/registry/golden-images.md](docs/registry/golden-images.md#publish-from-the-cluster--swiftimagepublish).
- Shared memory between clones (#869): `cloneFromSnapshot.memoryRestoreMode: copyonwrite` (default `ondemand`) maps the snapshot's memory file read-only and copy-on-write (Cloud Hypervisor `memory_restore_mode=copyonwrite`), so clones of one snapshot on a node share every page none of them has written. The clone's restore launcher turns `memory.shared`/`reserve` off and links the memory file instead of staging a copy; the source and every normal boot keep `shared=on,reserve=on`. Every snapshot backend: s3/oci snapshots are mapped from the node's shared download, and the snapshot-s3 / snapshot-oras downloads now write each file beside its final name and rename it into place, so a download that runs again never rewrites a file a clone maps. Not with a hugepage class (refused before the first launcher); a live migration of such a clone is refused (`EligibilityMismatch`) until its launcher restarts. Memory requests are unchanged. New metric `kubeswift_guest_memory_bytes{namespace,guest,kind}` from the launcher's `kubeswift.io/guest-memory` report. Guide: [docs/snapshots/clone-from-snapshot.md](docs/snapshots/clone-from-snapshot.md#shared-memory-between-clones-memoryrestoremode-copyonwrite).

## [v0.28.0] — 2026-11-28

SwiftSandbox suspend and resume (`spec.operatingMode: Suspended`): a sandbox's microVM is paused, saved on its node and stopped, then restored on the same node with its memory, files and processes. In pod mode, an agent-sandbox Sandbox set to `operatingMode: Suspended` keeps its microVM the same way. Also: in-place disk rollback from a CSI snapshot (#711), a sandbox policy pack (ValidatingAdmissionPolicies, off by default), storage-location connection settings and `caBundle` for golden images and OCI snapshots (#703 phase 2), and `swiftctl volume` commands with metrics for volume hotplug.

### Upgrade

- **CRDs changed: apply `crds/` before `helm upgrade`.** Additive only: `swiftsandboxes` (`spec.operatingMode`, phases `Suspending`/`Suspended`/`Resuming`, `status.suspendedState`), `swiftrestores` (`status.rootDisk`), `swiftimages` (`source.oci.locationRef`, `source.oci.caBundle`, `status.source`, and a rule refusing `locationRef` together with explicit connection fields), `swiftsnapshots` and `swiftsnapshotschedules` (`backend.oci.caBundle`).
- **New chart values, off by default:** `sandboxPolicy` (`enabled`, `allowedNetworkModes`, `forbidGuestSecrets`, `requireNestedDisabled`, `allowedProxyImages`, `validationActions`). With it disabled the rendered chart is unchanged apart from image tags. With pod mode enabled, the chart adds a ClusterRole and binding `kubeswift-pod-mode-agent-sandbox` (`get` on `agents.x-k8s.io` `sandboxes`).
- **Behaviour change: an in-place CSI restore now runs.** A `csi-volume-snapshot` SwiftRestore onto the snapshot's own guest with `targetGuest.overwriteExisting: true` used to fail with `OverwriteUnsupported`; it now stops the guest and rolls its root disk back. After that, the guest's root disk is `swiftguest-root-<guest>-g<n>`, not `swiftguest-root-<guest>`. Tooling that finds a guest's root disk by the fixed name should select by the labels `swift.kubeswift.io/guest` and `swift.kubeswift.io/role=root-disk` instead.
- **Suspend needs new kernels:** `kernels/sandbox:6.6.25` / `kernels/gpu-sandbox:6.6.15` (bridge feature `resume-sync`). Suspend is refused on an older kernel. For pod mode, move the pod-mode namespace's SwiftKernel `sandbox` to 6.6.25 (and delete its pull Jobs: a tag change pulls nothing by itself).
- **Pod mode:** stand-ins created after the upgrade carry the label `podmode.kubeswift.io/sandbox`, and their SwiftSandbox's ingress selects by it. Pod-mode SwiftSandboxes created before keep selecting by UID; on an agent-sandbox suspend they are deleted (a cold boot on resume), as before.
- New sandbox launchers mount `/var/lib/kubeswift/sandbox-suspend` from the node and present a `br0` MAC derived from the sandbox's namespace and name. Running sandboxes and warm slots keep their launcher.
- Chart default `ui.image.tag` stays `v0.14.0`. Images: the same eleven.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher.

### Added

- SwiftSandbox suspend and resume, `spec.operatingMode: Running|Suspended`. Suspended on a running sandbox pauses its microVM, writes its memory and device state to `/var/lib/kubeswift/sandbox-suspend/<sandbox uid>/` on its node (swiftletd action `suspend`), and stops the launcher pod; the sandbox keeps its NetworkPolicy, ServiceAccount, Role, address and MAC. `Running` again restores it on the same node with the launcher image and rootfs digest it was suspended with, sets its clock and adds host entropy (guest agent `resume-sync`), and removes the saved state. New phases `Suspending`, `Suspended`, `Resuming`, condition `Suspended`, `status.suspendedState`; `spec.timeout` counts running time only. Refused at admission (and by the controller when webhooks are off) for a sandbox with a GPU, `spec.outputs`, `spec.poolRef` or `network.egress.credentials`, and on a kernel without bridge feature `resume-sync`. A lost node, a rebuilt rootfs, or a model or artifact that resolves elsewhere fails the resume with `SnapshotLost`. Deleting a suspended sandbox removes its state through a Job on that node. Every sandbox launcher mounts `/var/lib/kubeswift/sandbox-suspend`. Guide: [docs/sandbox/suspend.md](docs/sandbox/suspend.md); test: `make sandbox-suspend-test`.
- Pod mode keeps an agent-sandbox Sandbox's microVM across a suspend. When agent-sandbox deletes the Pod of a Sandbox set to `operatingMode: Suspended`, the stand-in is held until its SwiftSandbox is suspended, and the suspended SwiftSandbox outlives it while the Sandbox exists. The Pod agent-sandbox creates on resume is pinned at admission to the node holding the state and resumes the same SwiftSandbox. A microVM that cannot be suspended is deleted as before; one that cannot be resumed (node gone, Pod scheduled elsewhere, `SnapshotLost`) is replaced by a cold boot. Deleting the Sandbox deletes the suspended microVM. Stand-ins carry a new label `podmode.kubeswift.io/sandbox` naming their SwiftSandbox, and a new pod-mode SwiftSandbox's ingress selects its stand-in by it (existing ones keep selecting by UID and are not suspended). The controller reads `agents.x-k8s.io` `sandboxes` (get only, granted when pod mode is enabled). Readiness reasons `MicroVMSuspending`, `MicroVMResuming`. Guide: [docs/sandbox/pod-mode.md](docs/sandbox/pod-mode.md#agent-sandbox-suspend-and-resume).
- Sandbox policy pack, off by default (`sandboxPolicy.enabled`): ValidatingAdmissionPolicies `kubeswift-sandbox-policy` and `kubeswift-sandbox-policy-secrets` (Kubernetes 1.30+) for SwiftSandboxes and SwiftSandboxPools in namespaces labelled `kubeswift.io/sandbox-policy=enforced`. Defaults: network mode `brokered` or `proxied` (`allowedNetworkModes`), no Secret in the guest (`forbidGuestSecrets`: no `env[].valueFrom.secretKeyRef`, no `secretFiles`), `nestedVirtualization` not `Enabled` (`requireNestedDisabled`), egress proxy from a preset only (`allowedProxyImages`), `validationActions: [Deny]` (or `[Warn, Audit]`). Only creates and spec changes are checked, so an object admitted before the label can still be deleted. Guide with a Kyverno equivalent: [docs/sandbox/policy.md](docs/sandbox/policy.md); test: `make sandbox-policy-test`.
- In-place disk rollback (#711): a `csi-volume-snapshot` SwiftRestore onto the snapshot's own guest with `targetGuest.overwriteExisting: true` rolls that guest's root disk back to the snapshot, keeping the guest. It seeds a new root-disk PVC `swiftguest-root-<guest>-g<n>` from the VolumeSnapshot while the guest keeps running, stops the guest (annotation `snapshot.kubeswift.io/disk-restore` holds it), swaps it onto the new PVC, and deletes the previous PVC only once the guest runs from the restored disk (a PVC that VolumeSnapshots were taken from is kept, labelled `swift.kubeswift.io/role=root-disk-retired`, until they are deleted: Longhorn keeps a snapshot inside its source volume); a guest that fails to start goes back to its previous disk. New `status.rootDisk`, reasons `InPlaceUnsupported` (kernel boot, shared-base disk, `resumeAfterRestore: false`) and `GuestBusy` (a migration or another restore holds the guest; a migration also waits for the restore). A guest's current root disk is now the highest-generation PVC it controls with labels `swift.kubeswift.io/guest`, `swift.kubeswift.io/role=root-disk` and annotation `swift.kubeswift.io/root-disk-generation`, else `swiftguest-root-<guest>` as before; snapshots, clones, cold and live migrations resolve it that way. Before, such a restore failed with `OverwriteUnsupported` and a csi-volume-snapshot could only restore into a new guest. Guide: [docs/snapshots/csi-snapshots.md](docs/snapshots/csi-snapshots.md#roll-a-guest-back-in-place).
- Storage locations for golden images (#703 phase 2): a SwiftImage `source.oci` that sets no connection field takes the credentials Secret name, `insecure`, CA bundle and verify key from a storage location (`source.oci.locationRef`, else the namespace default, else the cluster default) when its registry host is the image's; a default for another registry applies nothing (anonymous, as before), a `locationRef` for another registry waits (`StorageLocationInvalid`), a missing credentials Secret waits (`RegistryCredentialsMissing`). New `status.source` records what the import used (`Explicit`, `<Kind>/<name>` or `None`), resolved once. `caBundle` on the explicit blocks too: `SwiftImage.spec.source.oci.caBundle` and `SwiftSnapshot.spec.backend.oci.caBundle` (recorded in `status.location`, so restores and clones trust it). Guide: [docs/registry/golden-images.md](docs/registry/golden-images.md#connection-settings-from-a-storage-location).
- Volume hotplug: `swiftctl volume attach|detach|list` (thin wrappers over SwiftVolumeAttachment; `--wait`, `--read-only`, `--force`) and metrics `kubeswift_volume_attachments{namespace,phase}`, `kubeswift_volume_attach_seconds`, `kubeswift_volume_detach_seconds`, `kubeswift_volume_detach_blocked_total{reason}`. Guide: [docs/storage/volume-hotplug.md](docs/storage/volume-hotplug.md#swiftctl).
- Guest agent op `resume-sync`: steps the guest's wall clock to the host's time and mixes host entropy into the guest's pool, for a sandbox restored from a snapshot (it resumes with the clock of the moment it was paused). Kernels `sandbox:6.6.25` / `gpu-sandbox:6.6.15` carry it (bridge feature `resume-sync`; same Linux 6.6.158, initramfs only). Groundwork for sandbox suspend and resume; nothing calls it yet.

### Changed

- A SwiftSandbox launcher's guest-facing bridge (`br0`) has a MAC derived from the sandbox's namespace and name instead of its tap device's random MAC, so every launcher of one sandbox presents the same gateway MAC to the guest. Groundwork for sandbox suspend and resume: a restored guest keeps its ARP entry for the gateway (with a random MAC it stalled about 5 s). New launchers only; running sandboxes and warm slots keep their launcher.

### Fixed

- A SwiftRestore whose restore PVC cannot be provisioned no longer waits as "not yet Bound" with no reason: the condition reason is `PVCProvisioningFailed` and the message quotes the provisioner's latest error (read from the PVC's events). The restore still waits, since provisioners retry. Seen with a Longhorn snapshot destroyed with its source volume while its VolumeSnapshot still said readyToUse.

## [v0.27.0] — 2026-11-26

Pod mode (preview, off by default): an ordinary Pod with `runtimeClassName: kubeswift-microvm`, in a namespace that opted in, runs its container in a SwiftSandbox microVM behind an unprivileged stand-in Pod. Deployments, Jobs, Services and kubernetes-sigs/agent-sandbox work unmodified; `kubectl exec` and `kubectl logs` reach the microVM; Secrets and ConfigMaps carry over. Also: a cold sandbox with a variable name the guest shell cannot set fails with a reason instead of panicking the guest, and a launcher whose dnsmasq exits at start fails at once.

### Upgrade

- **No CRD changed.** Applying `crds/` is harmless but not needed.
- **New chart values, off by default:** `sandboxMaterialize.podMode` (`enabled`, `namespace`, `image`). With pod mode disabled the rendered chart is unchanged apart from image tags. Enabling it needs `webhook.enabled`, Kubernetes 1.30+ and a SwiftKernel named `sandbox` in the pod-mode namespace (the chart does not create it), and runs the controller-manager with at least 2 replicas and a PodDisruptionBudget. See [docs/sandbox/pod-mode.md](docs/sandbox/pod-mode.md).
- **An eleventh image**, `ghcr.io/kubeswift-io/kubeswift/pod-shim`, is published and signed with this release. The chart deploys it only as the stand-in container when pod mode is enabled; mirror it if you mirror the others.
- Chart default `ui.image.tag` stays `v0.14.0`.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher.

### Security

- **kube-rs 5.2.0** (RUSTSEC-2026-0600, #989). `kube-client` before 5.2.0 with the `openssl-tls` feature also trusted OpenSSL's default CA store. swiftletd uses rustls only and was not affected; the bump keeps `cargo audit` clean.

### Added

- **Pod mode (preview, off by default): ordinary Pods in microVMs.** With `sandboxMaterialize.podMode.enabled`, a Pod that sets `runtimeClassName: kubeswift-microvm` in a namespace labelled `kubeswift.io/pod-mode=enabled` runs its container in a microVM. Admission turns it into an unprivileged stand-in Pod (one container from the new `pod-shim` image, Pod Security `restricted`) that keeps its name, labels, owner, scheduling and resource requests and forwards its TCP ports to the microVM; the microVM is a SwiftSandbox (mode `restricted`) in the pod-mode namespace (`kubeswift-sandboxes`), on the stand-in's node, deleted with the stand-in. Deployments, Jobs and kubernetes-sigs/agent-sandbox (Sandbox, SandboxTemplate, SandboxWarmPool, SandboxClaim, its SDK and router) work unmodified. Pod fields the microVM cannot honour are refused by name. It fails closed: the webhook is `failurePolicy: Fail`, a ValidatingAdmissionPolicy refuses a Pod that still names the RuntimeClass and keeps stand-ins to the shim (no ephemeral containers), and the RuntimeClass's handler exists on no node. Needs `webhook.enabled` and Kubernetes 1.30+; runs the controller-manager with at least 2 replicas and a PodDisruptionBudget; needs a SwiftKernel named `sandbox` in the pod-mode namespace. `kubectl exec` and `kubectl logs` on the stand-in reach the microVM: the `pod-shim` image has no shell (`sh`, `bash` and `env` are the shim), and the shim calls a relay in the controller-manager with the stand-in's own ServiceAccount token (audience `kubeswift-podmode`, bound to the Pod), which serves only that stand-in's microVM. Whoever may exec into the stand-in may exec into its microVM; no tenant is granted exec on a launcher, and a ValidatingAdmissionPolicy holds the controller-manager's own exec to the guest agent bridge in a pod-mode launcher. `kubectl logs` shows the guest console. New image `ghcr.io/kubeswift-io/kubeswift/pod-shim` (`sandboxMaterialize.podMode.image`). The stand-in is Ready only while its microVM runs (a readiness gate, `podmode.kubeswift.io/microvm-ready`, on top of the Pod's own probe). When the workload exits, the stand-in exits with its code, so the Pod ends `Succeeded` or `Failed` and Jobs complete or fail as usual; when `restartPolicy` restarts the container (`Always`, or `OnFailure` after a failure), the next run boots in a new microVM and the restart shows in the Pod's restart count. The workload can take environment variables from Secrets and ConfigMaps (`secretKeyRef`, `configMapKeyRef`, `envFrom`) and mount Secret and ConfigMap volumes (`items`, modes, `subPath`): when it creates each microVM, the controller copies exactly the keys the Pod references, from the Pod's own namespace, into one Secret in the pod-mode namespace that the SwiftSandbox refers to by key, so no value is written into the SwiftSandbox. A missing Secret, ConfigMap or key that is not `optional` holds the microVM (`MicroVMConfigError` on the stand-in) until it exists, as the kubelet holds a container. Files are written when the microVM starts and are not updated afterwards, and are writable in the guest. Variable names are letters, digits and `_`, as the guest sets them with its shell: another name in `env` is refused, and such an `envFrom` key is left out with an `InvalidEnvironmentVariableNames` event. Not yet: other `valueFrom` sources (`fieldRef`, `resourceFieldRef`), projected volumes, the workload's environment in `kubectl exec`, network modes other than `restricted`. Guide: [docs/sandbox/pod-mode.md](docs/sandbox/pod-mode.md); acceptance test `make sandbox-pod-mode-test`.

### Fixed

- **A SwiftSandbox variable the guest shell cannot set fails the sandbox instead of panicking the guest.** On a cold boot the guest's init sets the workload's environment with its shell, so a variable name with a `.` or `-`, or one starting with a digit (Kubernetes allows these), ended init and the guest kernel panicked, with nothing in status but a sandbox that never ran. Such a name, from `spec.env` (a value or a `secretKeyRef`) or from the image config, now fails the sandbox before a launcher is created: reason `InvalidEnvName`, naming the variable and where it came from. This includes a pooled sandbox that falls back to a cold boot. A warm checkout is unchanged, since the guest agent takes any name.
- **A launcher whose dnsmasq exits at start now fails at once, with dnsmasq's error.** The launcher entrypoint started dnsmasq in the background and never checked it, so a dnsmasq that exited (an option it refuses, its port in use, the node out of `fs.inotify.max_user_instances`) left the guest without an address while the sandbox or guest reported `Running` and the launcher Ready, until the lease poll gave up after 240 s with `guest-network-unready=DHCPTimeout`. The entrypoint now checks every dnsmasq it starts (the primary NIC on nat, UDN or NAD, and the secondary NIC) and exits 1 with dnsmasq's error as the termination message, which reaches the SwiftSandbox or SwiftGuest status. A sandbox whose launcher exited non-zero is now `Failed` at once even while its console container keeps the pod Running, and a warm slot in that state is replaced instead of waiting up to two minutes.

### Changed

- Dependencies: controller-runtime 0.25.3 (#982); golang.org/x/net 0.63.0, klauspost/compress 1.20.5, docker/cli 29.10.0 and two more (#986); http 1.5.0, bytes 1.12.2, tokio-rustls and one more in the Rust workspace (#985); distroless/static for the gateway image (#983); actions/setup-go 7.1.0 (#984).

## [v0.26.0] — 2026-11-20

Egress you control for SwiftSandbox: two new network modes and the pieces around them. `proxied` keeps the guest's NIC but sends every TCP connection to a broker or to your own egress proxy in the launcher pod. `brokered` boots the guest with no network device at all: its only way out is an HTTP proxy carried over vsock. Around them: egress proxy presets with translators (published from kubeswift-egress-adapters), credentials the guest never sees, SPIFFE identity per sandbox, an egress audit stream, and a conformance image that checks any proxy against the same guarantees. All of it is opt-in; existing sandboxes and guests behave as before. KubeSwift is now Apache-2.0.

### Upgrade

- **CRDs changed: apply `crds/` before `helm upgrade`.** `swiftsandboxes` and `swiftsandboxpools` gain `spec.network.mode` values `proxied` and `brokered`, `spec.network.egress.allow[].host` / `allow[].tls`, `spec.network.egress.proxy`, `spec.network.egress.credentials`, `spec.identity.spiffe`, `status.identity.spiffeID` on sandboxes, and `status.network.proxyUpstreams`. No new CRD (21).
- **New chart values, all off or empty by default:** `sandboxMaterialize.egressProxyImages`, `sandboxMaterialize.egressProxyPresets` and `sandboxMaterialize.spiffe` (`enabled`, `trustDomain`, `workloadAPI`, `clusterSPIFFEIDs`). With them unset the rendered chart is unchanged apart from image tags. New template `sandbox/clusterspiffeids.yaml`, rendered only with `spiffe.enabled` and `clusterSPIFFEIDs.create`. `spiffe.enabled` without `trustDomain` fails the render.
- **Kernels for mode `brokered`:** `kernels/sandbox:6.6.24` / `gpu-sandbox:6.6.14` or later (bridge feature `egress-vsock`; older kernels fail the sandbox with `KernelUnsupported`). Kernels are not chart-derived: raise your SwiftKernels yourself. **Never use `sandbox:6.6.23` / `gpu-sandbox:6.6.13`**: their bridge panics at boot for every sandbox not in mode `brokered`. Nothing else needs a new kernel.
- **A tenth image**, `ghcr.io/kubeswift-io/kubeswift/egress-conformance`, is published and signed with this release. It is not deployed by the chart.
- **Chart default `ui.image.tag` is now `v0.14.0`** (kubeswift-ui v0.14.0: design system, Secret fields in the image, kernel and sandbox forms).
- **Licence:** this and later releases are Apache-2.0; earlier releases stay AGPL-3.0.
- No launcher restarts: running guests, sandboxes and warm slots keep their launcher.

### Changed

- **KubeSwift is now licensed under the Apache License, Version 2.0** (was AGPL-3.0), so it can be used and embedded by projects and vendors that cannot take a copyleft dependency. Earlier releases stay under AGPL-3.0. Contributions are accepted under Apache-2.0 with the DCO sign-off; see [CONTRIBUTING.md](CONTRIBUTING.md) and the new [MAINTAINERS.md](MAINTAINERS.md).

### Added

- **Network mode `brokered`: a sandbox with no network device.** `spec.network.mode: brokered` boots the guest without a NIC; its workload's `HTTP_PROXY`/`HTTPS_PROXY` point at the guest agent's forwarder on `127.0.0.1:3128`, which carries each connection over vsock to the launcher. There the built-in broker parses the request (`CONNECT host:port` for any TCP, absolute `http://` URIs), applies `network.egress.allow` as in `proxied` (host rules by the requested name, which the broker resolves and connects to itself; cidr rules by IPv4 literal; `service` rules by the Service's name), and runs under the proxy uid behind the same kernel chain. With `egress.proxy` the requests are passed unchanged to the proxy's `listeners.http`, which is then required. Credentials, `allow[].tls`, SPIFFE identity, the egress audit, `EgressProxyReady` and warm pools work as in `proxied`; `network.ports` and network probes are refused. The guest has no DNS, UDP, ICMP or IPv6. Needs kernels `sandbox:6.6.24` / `gpu-sandbox:6.6.14` (else `KernelUnsupported`). `test/sandbox/egress-brokered.sh` is the acceptance test.
- **Guest-side forwarder for brokered egress (bridge feature `egress-vsock`, no API yet):** with `kubeswift.egress=<loopback addr:port>,vsock:<port>` on the kernel command line the bridge brings up loopback, starts `kubeswift-guest-agent --egress-forward`, which carries every connection to that loopback port unchanged over vsock to the host, and points the guest resolver at loopback. Groundwork for `spec.network.mode: brokered` (a sandbox with no network device). Kernels `sandbox:6.6.24` (`sha256:d8a77c63...`) / `gpu-sandbox:6.6.14` (`sha256:77149d77...`) carry it (initramfs only: `bzImage` and the module ABI are identical to 6.6.22 / 6.6.12); samples and the test scripts now default to them. Do not use the earlier `sandbox:6.6.23` / `gpu-sandbox:6.6.13`: their bridge reads an unset variable and panics at boot for every sandbox not in mode brokered. `make verify-sandbox-config` now checks that every bridge command-line variable has a default.
- **Egress intent names a service rule's Service:** a cidr rule resolved from a `service` entry carries `service: {namespace, name}` in the `egress-intent.kubeswift.io/v1` file (optional, readers ignore it), so a proxy with an HTTP listener can accept `app:8080` (and `app.<ns>`, `app.<ns>.svc[.<domain>]`) in a `CONNECT` or absolute-URI request and connect to the address without resolving the name, as the built-in broker does in mode `brokered`. The egress conformance suite runs in mode brokered too (`MODE=brokered`).
- **Egress proxy conformance image `egress-conformance`:** a driver and guest in one image (`ghcr.io/kubeswift-io/kubeswift/egress-conformance`, signed, one tag per release) that checks a `proxied` egress proxy, the built-in broker or a preset (`PROXY`): allowlisted names by server name and `Host`, and everything else refused from a root guest (other names and ports, other DNS resolvers and TXT queries, UDP, ICMP, IPv6, metadata, node and API server addresses, also behind a Service or as `cidr` rules), spoofed names never reaching another address, `EgressProxyReady`, the egress audit and a warm checkout; optional credentials and SPIFFE suites. See [Checking a proxy](docs/sandbox/overview.md#checking-a-proxy-the-conformance-suite).
- **PROXY protocol relay for egress proxies that cannot read `SO_ORIGINAL_DST`:** `listeners.proxyProtocol: v1|v2` on a preset (chart `sandboxMaterialize.egressProxyPresets`) or an image proxy. Guest connections then go to a relay in the launcher (port 15001, the proxy's uid) that connects to the proxy on 127.0.0.1 and starts each connection with a PROXY protocol header carrying the original destination; only loopback reaches the proxy's port. With config `Intent` the intent file carries `listeners.proxyProtocol` and the reader must list the new feature `proxy-protocol`. This is what lets agentgateway run as a preset (kubeswift-egress-adapters agentgateway-translator). CRDs: swiftsandboxes, swiftsandboxpools (new field). See [Proxies that cannot read the original destination](docs/sandbox/overview.md#proxies-that-cannot-read-the-original-destination).
- **`allow[].tls` with an egress proxy in config `Intent`:** the rule reaches the egress-intent file as `rule.tls` (host rules as written, cidr and service rules on their resolved entries), so a preset's proxy can originate SPIFFE mTLS. New image label `io.kubeswift.egress-intent.features`: the intent reader must list `tls-originate`, or the sandbox fails with `EgressIntentUnsupported` before any launcher starts (a pool reports it). envoy-translator v0.3.0 implements it. A `Self` proxy still refuses `allow[].tls`.
- **SPIFFE identity for `proxied` sandboxes:** `spec.identity.spiffe: Enabled` (sandbox or pool) registers the launcher with a SPIFFE ID and gives the egress proxy, and only the proxy, the Workload API socket (`SPIFFE_ENDPOINT_SOCKET`, `/run/spiffe`) and, with config `Intent`, the ID in the egress-intent file. A warm slot is registered as `spiffe://<td>/ns/<ns>/pool/<pool>/slot/<slot>` when it boots and the claiming sandbox keeps it, so a checkout waits for nothing; a cold launcher is `spiffe://<td>/ns/<ns>[/pool/<poolRef>]/sandbox/<name>`. The ID is in the new `status.identity.spiffeID`. Needs an egress proxy and chart `sandboxMaterialize.spiffe` (`enabled`, `trustDomain`; the chart creates two SPIRE `ClusterSPIFFEID`s). Without an egress proxy the built-in broker holds the SVID and originates TLS for `allow[].tls: {originate: SPIFFE}` rules: the guest speaks plaintext, the broker presents the SVID and accepts only an upstream SVID of the same trust domain (`tls=spiffe` in the egress audit); with a proxy, `allow[].tls` is refused. CRDs: swiftsandboxes, swiftsandboxpools (new status field, descriptions). See [SPIFFE identity](docs/sandbox/overview.md#spiffe-identity).
- **`listeners.http` for an egress proxy:** a proxy (image or preset) may declare an explicit HTTP proxy port. The workload then gets `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` (and lowercase forms) pointing at it on the launcher bridge, cold and at a warm checkout; clients that ignore them still reach the transparent listener. Only the guest reaches the port. Presets gain `listeners.http` in `sandboxMaterialize.egressProxyPresets` (chart schema). The launcher waits for the HTTP listener too (`EgressProxyNotReady`).
- **`EgressProxyReady` condition on proxied sandboxes:** `True` (`Listening`) once the built-in broker or the egress proxy container listens, `False` with `Starting` before that, `EgressProxyNotRunning` while a proxy container has crashed or is restarting (its state and restart count in the message), and the failure reason (`EgressBrokerFailed`, `EgressProxyNotReady`) when it never came up. The launcher reports it with the pod annotation `kubeswift.io/sandbox-egress-ready`.
- **Egress audit for `proxied` sandboxes:** `kubectl logs <pod> -c egress-audit` is a JSON-lines stream of the guest's DNS queries (including names refused by the allowlist), the built-in broker's allow and deny decisions, and egress credential deliveries (names, hosts and certificate serials, never a value). It comes from a new unprivileged container that follows a file the launcher writes, like the console: no exec, `get pods/log` is enough. Bounded at 16 MiB per launcher. The same lines stay in the launcher log. Every proxied launcher gets the container (5m CPU, 8Mi memory requested). See [Mode proxied](docs/sandbox/overview.md#mode-proxied).
- **`service` entries in `spec.network.egress.proxy.upstreams`:** an egress proxy may now be allowed to reach a Service, resolved to its ClusterIP and TCP ports like a `service` allow rule. The result is in the new `status.network.proxyUpstreams`; a pool replaces warm slots when the address changes; a missing Service, or one in front of a node or the API server, keeps the sandbox Pending (`EgressServiceNotFound`, `EgressServiceReachesNode`). Upstream `cidr` ports are TCP only (UDP entries are dropped, as for the proxied allowlist). CRDs: swiftsandboxes, swiftsandboxpools (new status field).
- **Egress credentials for `proxied` sandboxes:** `spec.network.egress.credentials` keeps an API key out of the guest. The guest holds a placeholder in an environment variable; the preset's proxy terminates TLS for each listed destination with a certificate from a per-launcher CA (ECDSA P-256, 24 h, name-constrained, its key kept in swiftletd's memory) and sets the header from the Secret. swiftletd adds the CA to the image's CA bundle in the guest's writable layer and points `SSL_CERT_FILE` and friends at it. The value only reaches a memory volume shared with the proxy; the new acceptance test greps the guest's RAM for it. Warm pools get a fresh CA and the values at checkout. Needs a preset with the new `readiness` probe (chart `sandboxMaterialize.egressProxyPresets.<name>.readiness`); Envoy needs envoy-translator v0.2.0 or later. New failure reason `EgressProxyNotReady` on a warm checkout too. See [Egress credentials](docs/sandbox/overview.md#egress-credentials).
- **Egress proxy presets:** `spec.network.egress.proxy.preset` names a proxy the administrator defines in the new chart value `sandboxMaterialize.egressProxyPresets` (image, args, listeners and an optional translator). The translator runs once before the proxy and turns the egress-intent file into the proxy's own configuration, so the proxy image stays unmodified; translators are published from [kubeswift-egress-adapters](https://github.com/kubeswift-io/kubeswift-egress-adapters), starting with Envoy. The controller checks the intent reader's `io.kubeswift.egress-intent.versions` label before any launcher starts (`EgressIntentUnsupported`). See [Proxy presets](docs/sandbox/overview.md#proxy-presets).
- **Your own egress proxy for a `proxied` sandbox:** `spec.network.egress.proxy.image`, from images the administrator allows (new chart value `sandboxMaterialize.egressProxyImages`, empty by default). It runs as an unprivileged container in the launcher pod (uid 65531, no capabilities, no service account token), receives every guest TCP connection and, with `listeners.dns`, every DNS query. The kernel holds its own connections to the `restricted` rules plus `proxy.upstreams`, so even a proxy that forwards everything cannot reach nodes, the API server or private addresses. `config: Intent` mounts the `egress-intent.kubeswift.io/v1` file. A proxy whose listeners never come up fails the sandbox with `EgressProxyNotReady`. See [Your own egress proxy](docs/sandbox/overview.md#your-own-egress-proxy).
- **Network mode `proxied` with a built-in egress broker.** The guest keeps its network card but nothing it sends is forwarded: every TCP connection goes to a broker in the launcher pod, which allows it by address (`cidr`, `service` rules) or by the TLS server name or HTTP `Host` (`host` rules, only to an address the name resolves to), and DNS resolves only allowed names (NXDOMAIN for the rest). The broker runs under its own uid, to which the kernel applies the `restricted` rules, so no allow rule reaches a node, the API server or the metadata endpoint. Decisions and DNS queries are in the launcher's log and the egress audit. Warm pools work. A broker that does not start fails the sandbox with `EgressBrokerFailed`. See [Mode proxied](docs/sandbox/overview.md#mode-proxied).
- **API for proxied sandbox egress (not usable yet).** `spec.network.mode: proxied`, `spec.network.egress.allow[].host` and `allow[].tls`, `spec.network.egress.proxy`, `spec.network.egress.credentials[]` and `spec.identity.spiffe` on SwiftSandbox and SwiftSandboxPool, plus the `egress-intent.kubeswift.io/v1` file format (Go types and JSON Schema under `api/egressintent`, Apache-2.0). The webhook and the controller validate these fields and then refuse `identity.spiffe: Enabled` (a sandbox fails with `InvalidNetwork` / `InvalidIdentity`, a pool is `Degraded`) until their runtime ships. CRDs: swiftsandboxes, swiftsandboxpools.

### Fixed

- **An egress proxy listening on the IPv6 wildcard (`::`) was reported as not listening** and its sandbox failed with `EgressProxyNotReady` after 60 s: the launcher checked only the IPv4 socket table. Dual-stack proxies (busybox `nc`, many others) now count.

## [v0.25.1] — 2026-11-16

Security patch for v0.25.0's `restricted` sandbox egress: a Service in front of a node or the API server could be used to reach them (#953). Also acceptance tests for the v0.25.0 sandbox hardening (#952) and dependency updates.

### Upgrade

- **CRDs changed (descriptions only): apply `crds/` before `helm upgrade`.** `swiftsandboxes` and `swiftsandboxpools` (`network.egress.allow` description). No new field, no new CRD (21).
- No chart values change. Template: the controller's ClusterRole (below).
- **`restricted` sandboxes can no longer reach Services whose endpoints are node or API server addresses**, such as the `kubernetes` Service or a hostNetwork ingress controller's Services, by ClusterIP, external IP or load-balancer IP. A `service` allow rule naming one now keeps the sandbox (or pool) Pending with `EgressServiceReachesNode`. Running sandboxes and warm slots pick up the new deny list within about two minutes.
- The controller now lists and watches EndpointSlices cluster-wide (it read only `default/kubernetes`); the chart's ClusterRole carries the change.

### Security

- **v0.25.0's `restricted` egress block on node and API server addresses could be bypassed through a Service.** The launcher's rules see a packet's destination before kube-proxy translates it on the node, so a Service in front of a node or the API server reached them: allowed by name or by ClusterIP, or through an external IP or load-balancer IP, which `restricted` treats as public. The controller now adds the ClusterIPs, external IPs and load-balancer IPs of every Service with an endpoint on a node, API server or `restrictedEgressDeny` address to the deny list (recomputed every 30 s, so a Service repointed later is blocked within the same window as a new node), and a `service` allow rule naming such a Service waits instead of resolving. DNS to the cluster resolver is unaffected.

### Changed

- Dependencies: kube-rs 5.1.0 (#948); Go modules `golang.org/x/{crypto,sys,term,text,oauth2,sync,mod}`, `klauspost/compress` 1.20.4, `prometheus/common` 0.74.0 and others (#950); swiftletd built with Rust 1.100.0; refreshed `distroless/static` and `alpine:3.24` base image digests (#951); `azure/setup-helm` 5.1.0 in the release workflows (#949).
- New acceptance tests `make sandbox-hardening-test` (Landlock, VM Generation ID, nested virtualization default, launcher requests, run-as-user, `runAsNonRoot`, nono inside a sandbox; part of `make e2e-tests`) and `make sandbox-gpu-test` (memory snapshot refused for a GPU sandbox, which keeps running; needs a GPU node) (#952).

## [v0.25.0] — 2026-11-15

Sandbox hardening for running agents and other untrusted code. A sandbox workload runs as its image's `USER` or `spec.securityContext` (#940), `restricted` egress also blocks node addresses and the API server (#941), nested virtualization is off for sandboxes unless enabled (#942), and sandbox launcher pods request their guest's memory and CPU so the scheduler counts them (#943, #944). New sandbox kernels add Landlock and VM Generation ID (#938) and a GPU module ABI guard (#939). swiftletd refuses a memory snapshot of a VM with a passed-through device (#945).

### Upgrade

- **Sandboxes now count against node capacity.** A 1 vCPU, 512Mi sandbox requests 250m CPU and 576Mi, so a node fits fewer sandboxes and warm slots than before, and a sandbox or slot that does not fit stays `Pending`. Check free CPU before upgrading a cluster that runs many sandboxes, and set `sandboxMaterialize.launcherCPUPerVCPU` lower (or `0`) if CPU, not memory, runs out. Applies to launcher pods created after the upgrade: running sandboxes and existing warm slots keep requesting nothing until replaced.
- **Sandboxes no longer see VMX/SVM unless they set `nestedVirtualization: Enabled`.** Before, every sandbox ran with nested virtualization on. A workload that boots VMs inside a sandbox (a CI job, a nested cluster) must set `Enabled` on the sandbox, and on its pool. Running sandboxes keep what they booted with. Warm slots of a pool on the default are recycled once after the upgrade, because they were booted with it on; a pool that sets `Enabled` keeps its slots.

- **`restricted` sandboxes can no longer reach node addresses or the API server, and `network.egress.allow` cannot open them.** A sandbox that reached a service through a node address (a NodePort, something listening on the host network) must use `open`, or reach it through a ClusterIP or another address. Applies to sandboxes and warm slots created after the upgrade; running ones keep their rules until replaced. The controller now needs `get` on the `default/kubernetes` EndpointSlice (in the chart's ClusterRole).

- **A sandbox whose image names a `USER` runs as that user once its SwiftKernel is on `sandbox:6.6.22` / `gpu-sandbox:6.6.12`.** It ran as root before. A workload that needs root (for example to format and mount a scratch disk, or to write outside its home) should set `securityContext.runAsUser: 0`. On an older kernel nothing changes: the workload runs as root and the sandbox gets an `ImageUserIgnored` Warning Event; a sandbox that sets `securityContext` there fails with `KernelUnsupported`.
- **Skip `kernels/sandbox:6.6.20` / `6.6.21` and `kernels/gpu-sandbox:6.6.10` / `6.6.11`.** They were published while this release was in development and never shipped in one. In 6.6.20 / 6.6.10 the guest agent read the image's `/etc/passwd` and chowned secret files and output directories without confining symlinks to the sandbox root, so an image could point that chown at a file outside the root. In 6.6.21 / 6.6.11 the bridge still wrote secret files and created mount points through the image's symlinks (see Security). Both still list `run-as-user`, so nothing refuses them: use `6.6.22` / `6.6.12`.
- **CRDs changed: apply `crds/` before `helm upgrade`.** `swiftsandboxes` (`spec.securityContext`, `spec.nestedVirtualization`, `status.user`) and `swiftsandboxpools` (`spec.nestedVirtualization`, `status.imageUser`, `status.imageWorkingDir`). No new CRD (21).
- **New chart values:** `sandboxMaterialize.launcherCPUPerVCPU` (default `250m`) and `sandboxMaterialize.restrictedEgressDeny` (default `[]`). Templates: the controller's two matching environment variables, and `get` on the `default/kubernetes` EndpointSlice in its ClusterRole.
- A minor release: a GitOps source pinned to `"0.24.x"` does not take it. Move the range to `"0.25.x"`.
- **GPU images must rebuild their NVIDIA modules for `gpu-sandbox:6.6.9`** and should add the label `io.kubeswift.gpu-sandbox.module-abi=6.6.158-ksabi1`. 6.6.8 enabled `CONFIG_SECURITY`, which changes the layout of core kernel structures: a module built for 6.6.7 or earlier loaded on 6.6.8 (same vermagic) and then crashed the guest kernel. On 6.6.9 a stale module is refused at `insmod`, and a labelled image for another kernel fails before boot. Skip 6.6.8 for GPU sandboxes; stay on `gpu-sandbox:6.6.7` until your image is rebuilt for 6.6.9. See [GPU sandboxes](docs/sandbox/gpu-sandboxes.md).
- Samples, examples and docs pin `kernels/sandbox:6.6.22` and `kernels/gpu-sandbox:6.6.12`. A SwiftKernel's tag change pulls nothing by itself, see [SwiftKernel](docs/swiftkernel.md).

### Security

- **`restricted` sandboxes block every node address and the API server.** `restricted` dropped the metadata range and the private ranges, so on a cluster whose nodes have public addresses a guest reached the kubelet (`:10250`) and the API server (`:6443`). The controller now resolves every node's `InternalIP` and `ExternalIP` and the API server's endpoint addresses (also when the control plane is not a Node), adds the new chart value `sandboxMaterialize.restrictedEgressDeny`, and network-init drops them all before `network.egress.allow`. The list reaches the launcher as the pod annotation `sandbox.kubeswift.io/egress-deny`, read from a downward-API file; the controller recomputes it every 30 s and swiftletd replaces the rules in one `iptables-restore` transaction when it changes, so a node that joins is blocked in running sandboxes within about two minutes. DNS to the cluster resolver is still allowed.

- **The sandbox bridge and the guest agent no longer follow an image's symlinks out of the sandbox root** when they write secret files, the resolver config, and the mount points for the model, artifacts, outputs and `/proc`, `/sys`, `/dev`. They joined paths onto the root, so an image with `/hostile -> /` had a secret written to `/hostile/token` land, as root, in the guest's bridge environment instead of the workload's filesystem (cold sandboxes, and secret files and artifacts on a warm checkout). Paths now resolve as the workload sees them: an absolute link starts from the sandbox root and `..` stops there. A mount point that resolves to the sandbox root itself (an image with `/proc -> /`) fails the boot. The effect stayed inside the microVM, but matters now that workloads can run as non-root. In the guest agent and bridge init, so it ships with the kernels named under Added.

### Fixed

- **The launcher refuses a memory snapshot of a VM with a passed-through device.** Cloud Hypervisor snapshots a VFIO device without refusing and, for a device without VFIO migration support (every GPU bound to `vfio-pci`), saves no device state, so a restored guest can hang in its driver (a GPU whose driver held state hung CUDA). The admission webhook refused this only for `gpuProfileRef` and SR-IOV guests, and only when enabled. swiftletd now reads the VM's devices from Cloud Hypervisor before pausing and fails the capture if any VFIO device is attached, whatever put it there (including a DRA GPU claim): the guest keeps running, the destination is not touched, and the SwiftSnapshot fails with `capture failed: memory snapshot refused: ...` naming the device and its driver. Applies to guests started after the upgrade (running guests keep their launcher).
- **A warm checkout starts in the pool image's `WORKDIR`** when it sets no `spec.workingDir`, as a cold sandbox does. It started in `/`. The pool records the image's `WORKDIR` as `status.imageWorkingDir`; a pool created before the upgrade picks it up on its next reconcile.

### Added

- **`nestedVirtualization` on SwiftSandbox and SwiftSandboxPool** (`Enabled` or `Disabled`, the SwiftGuestClass values), **Disabled by default**. A sandbox runs untrusted code, and nested KVM is host attack surface reachable from the guest. A pool's slots boot with the pool's value, and a checkout must resolve to the same value or it boots cold (`PoolColdFallback` names `nestedVirtualization`).

- **Sandbox kernels with Landlock and VM Generation ID: `kernels/sandbox:6.6.19`, `kernels/gpu-sandbox:6.6.8`** (Linux 6.6.158, unchanged). The guest kernel now enables `CONFIG_SECURITY_LANDLOCK` (ABI v3), `CONFIG_SECURITYFS` and `CONFIG_VMGENID`. Landlock-based tools such as nono run inside a sandbox (read-only workspace, blocked write and `--block-net` verified); a guest restored from a Cloud Hypervisor snapshot reseeds its RNG, where two restores of one snapshot used to produce the same `/dev/urandom` bytes. Bridge and guest agent are unchanged (`bridge-features` is the same).
- **GPU module ABI guard: `kernels/gpu-sandbox:6.6.9`.** A module built for another gpu-sandbox kernel is now refused instead of loading. The kernel release names a module ABI epoch (`uname -r` is `6.6.158-ksabi1`), `CONFIG_MODVERSIONS` checks symbol versions, and the artifact carries a `module-abi` file. A GPU image declares the ABI it was built for with the label `io.kubeswift.gpu-sandbox.module-abi`; the controller compares the two before any launcher starts and fails a GPU sandbox, or degrades a warm GPU pool before it allocates a GPU, with `KernelModuleABIMismatch`. An image without the label boots with a `ModuleABIUndeclared` Warning Event. `make verify-sandbox-config` fails when the kernel config changes without a new epoch.

- **Sandbox workloads run as the image `USER`, and `spec.securityContext` on SwiftSandbox** (`runAsUser`, `runAsGroup`, `runAsNonRoot`, `allowPrivilegeEscalation`, with the Pod field names) sets who the workload runs as inside the microVM. User and group names resolve in the image's `/etc/passwd` and `/etc/group` in the guest, with supplementary groups; `allowPrivilegeEscalation: false` sets no_new_privs; secret files and `spec.outputs` directories are given to the workload user; `swiftctl sandbox exec`/`attach` run as the workload user, on a cold sandbox and on a warm checkout. `status.user` shows the result, `SwiftSandboxPool` `status.imageUser` the pool image's `USER`. `runAsNonRoot` over a root user the controller can see fails before boot with `RunAsNonRootViolation`; a name that resolves to uid 0 is refused in the guest (exit 126). Needs **`kernels/sandbox:6.6.22` / `kernels/gpu-sandbox:6.6.12`** (bridge feature `run-as-user`, Linux 6.6.158 and module ABI `ksabi1` unchanged), which also mount securityfs at `/sys/kernel/security` and list `landlock` and `vmgenid` in `bridge-features`.

- **Sandbox launcher pods request their guest's memory and CPU.** The launcher container requests the guest memory plus 64Mi and 250m CPU per vCPU; it requested nothing, so the scheduler counted a sandbox as its console container's 8Mi and could place more sandboxes on a node than its memory holds. The 64Mi covers Cloud Hypervisor, swiftletd, dnsmasq, virtiofsd and guest page tables, measured at 10 to 25Mi above guest memory with the guest's memory filled. New chart value `sandboxMaterialize.launcherCPUPerVCPU` (default `250m`) sets the CPU request per vCPU: four vCPUs per requested core, since sandboxes are mostly idle and no CPU limit is set (a vCPU still uses a whole core when one is free). Set `1` to reserve a core per vCPU, or `0` to request no CPU. No limits are set. Warm pool slots get the same requests. A sandbox whose launcher pod no node can take is now `Pending` with the scheduler's reason in `status.message` ("waiting for a node: 0/3 nodes are available: 3 Insufficient memory") and an `Unschedulable` Warning Event; it showed `Materializing`. A pool whose warm slots no node can take is `Degraded` (`Warm=False`, reason `Unschedulable`, the scheduler's message); it stayed `Warming`.

### Docs

- **GPU sandboxes: a worked Pascal image.** `docs/sandbox/gpu-sandboxes.md` now walks
  through building driver 580.95.05 against the `gpu-sandbox` kernel tree, a CUDA 12.x
  `sm_61` image with the module ABI label, its entrypoint, and pushing to a registry that
  accepts OCI media types only.

## [v0.24.1] — 2026-11-13

A patch release. A pool no longer drops below its availability floor when its template is reverted or changed mid-rollout (#934), and the `sandbox-materialize` and `snapshot-oras` images ship cosign v3.1.4.

### Upgrade

- **No CRD change.** Nothing in `crds/` changed since v0.24.0; applying it is harmless but not needed.
- **No chart values or template change.** Only the image tags move. `ui.image.tag` stays `v0.13.1`.
- Running guests and sandboxes keep their launcher; nothing is restarted by the upgrade.
- Scaling a SwiftGuestPool down while a rollout is in flight can now keep one extra, serving replica (within `maxSurge`) until the rollout finishes.

### Security

- **cosign v3.1.4** in the `sandbox-materialize` and `snapshot-oras` images (was v3.1.3). Fixable CVEs in the bundled binary drop from 49 (25 high) to 5 (1 high), all in cosign's own dependencies. `hack/cosign-interop.sh` passes: v2.6.5 and v3.1.4 verify each other's signatures, v3.1.4 signs with no transparency-log entry, and both reject a foreign key.

### Fixed

- **A pool keeps serving when its template changes mid-rollout (#934).** Reverting or changing a SwiftGuestPool's template while a rolling update was in flight deleted the rollout's surge replicas at once, serving or not, while the replicas it had already replaced were rebooting: a `maxUnavailable: 0` pool of 3 dropped to 2 ready endpoints for over a minute (1 serving replica in the worst case). A serving surge replica on the old template now stays until the in-range replicas are current and serving. Scaling a pool down mid-rollout can therefore keep one extra replica (within `maxSurge`) until the rollout finishes.

## [v0.24.0] — 2026-11-11

Volumes can be hot-plugged into a running guest (#645, phase 1, off by default): a new `SwiftVolumeAttachment` attaches a Block, CSI-backed PVC to a running SwiftGuest and detaches it once the guest has let go of it. A guest keeps its IP across an in-guest reboot (#922), and a pool rollout waits for a replica's ports to answer before counting it available (#931). Every Go binary is built with Go 1.27.4 (GO-2026-6859).

### Upgrade

- **CRDs changed: apply `crds/` before `helm upgrade`.** New CRD `swiftvolumeattachments` (21 CRDs) and a new status field on swiftguests (`status.hotplugVolumes`).
- **New chart values:** `swiftGuest.volumeHotplug.enabled` (default `false`) and `swiftGuest.volumeHotplug.kubeletRootDir` (default `/var/lib/kubelet`). Templates: two controller flags, controller RBAC for `swiftvolumeattachments` and read-only `persistentvolumes`, and a validating webhook entry for SwiftVolumeAttachment, registered whether or not the feature is on (with it off, every create is refused with a message saying so).
- A minor release: a GitOps source pinned to `"0.23.x"` does not take it. Move the range to `"0.24.x"`.
- **Running guests keep their launcher.** The DHCP lease fix (#922) applies to launchers started after the upgrade. Hot-plug needs a launcher started while `swiftGuest.volumeHotplug.enabled` is `true` (it mounts kubelet's CSI `volumeDevices` directory read-only) and a guest running the guest agent from this release's swiftletd image: restart a guest after turning the feature on. Set `kubeletRootDir` when kubelet does not use `/var/lib/kubelet`.
- **Pool rollouts can take longer** (#931). When a pool's replicas expose ports, a rolling update now waits for each new replica's launcher pod to be Ready (its readiness probe reaches the first TCP port in the guest) before it counts the replica as available and retires an old one.

### Security

- Every Go binary is built with Go 1.27.4 (builder image `golang:1.27-bookworm`, re-pinned by digest), and `go.mod` requires Go 1.26.11: GO-2026-6859, an HTTP/1 server could crash on a race between `http.MaxBytesReader` and header handling (fixed in Go 1.26.11 / 1.27.4). v0.23.0 binaries were built with Go 1.27.3.

### Fixed

- **A `maxUnavailable: 0` rollout of a pool with a Service could leave it with no ready endpoints (#931).** The pool counted a replica as available once `GuestRunning` was true, which is when the VM starts, not when the guest has booted and its ports answer. A rollout could retire every old replica while the new ones were still booting, and the pool Service had no ready endpoints for as long as the boot took. When the replicas expose ports (`spec.service`, or `spec.network.ports` on a nat template), a replica now also needs its launcher pod Ready before a rolling update counts it as available. `status.readyReplicas` is unchanged.
- **A guest's IP in status went stale after an in-guest reboot (#922).** The launcher's DHCP server keyed leases on the guest's DHCP client identifier, which systemd-networkd guests derive from the interface (IAID) and can change across a reboot. The guest then got a new address while `status.network.primaryIP`, `swiftctl ssh` and the migration health check kept the old one. Leases are now keyed on the guest's MAC (`--dhcp-ignore-clid`), so a guest keeps its address for the life of its launcher. Applies to launchers created after the upgrade.

### Added

- **Hot-plugged volumes (#645, phase 1, off by default).** New CRD `SwiftVolumeAttachment` (`sva`, group `swift.kubeswift.io`) attaches a Block, CSI-backed PVC to a running SwiftGuest as a virtio-blk disk (`/dev/disk/by-id/virtio-<status.serial>`) and detaches it on delete, held by the `kubeswift.io/volume-detach` finalizer until the guest has let go of it. The controller puts the volume on the guest's node with an unprivileged attachment pod and writes the guest's desired set onto its launcher pod (`kubeswift.io/hotplug-volumes`). swiftletd plugs those disks into Cloud Hypervisor (`vm.add-disk`) and out of it (`vm.remove-device`), reading each device from what kubelet published for the attachment pod, never from an annotation; it checks for a free PCI slot first and gives every attempt a new device id (on Cloud Hypervisor v54 a failed add burns its id). Before unplugging it asks the guest agent's new read-only `block-in-use` op whether the guest still mounts, swaps on, stacks a device on, or holds the disk open; while it does, the attachment reports `InUse` and stays (annotation `kubeswift.io/force-detach: "true"` overrides). Requires `spec.guestAgent.enabled`, Cloud Hypervisor, no GPU; at most 16 per guest; a claim on two guests only if it is ReadWriteMany and every attachment is `readOnly`. The guest reports what its launcher has in `status.hotplugVolumes`; the launcher advertises feature `hotplug-volumes`. Live migration and memory snapshots of a guest with an attachment are refused for now (`HotplugVolumesAttached`); offline migration and stop/start re-attach. Guide: `docs/storage/volume-hotplug.md`.

## [v0.23.0] — 2026-11-04

Guests boot from MBR disks and hybrid installer ISOs (#912), report `StorageReady=False` while their root disk is still attaching (#909), and can have nested virtualization turned off per class or guest (#874). Memory snapshots record the Cloud Hypervisor that captured them and a restore refuses only a newer one (#871). Signed snapshots now sign their disk artifacts too, and restores and clones verify every artifact before pulling it (#703). SwiftImage can be made from a PVC (#902), a sandbox's console is bounded (#855), and an offline migration no longer fails when GitOps writes `runPolicy` back (#899).

### Upgrade

- **CRDs changed: apply `crds/` before `helm upgrade`.** New fields on swiftguestclasses, swiftguests and swiftguestpools (`nestedVirtualization`) and swiftsnapshots (`status.location.verifyKey`); swiftimages field descriptions. Without the new CRDs the API server silently drops `nestedVirtualization` and the recorded verify key.
- No chart value or template change.
- A minor release: a GitOps source pinned to `"0.22.x"` does not take it. Move the range to `"0.23.x"`.
- **Running guests keep their launcher.** The launcher's Cloud Hypervisor version annotation (#871) and `nestedVirtualization` (#874) take effect for launchers started after the upgrade; the console bound (#855) for sandboxes started after it.
- **Snapshot restores and clones now verify signatures** when the snapshot's storage location has a `verifyKey` (#703). A snapshot taken after the upgrade under such a location records the key, and its restore or clone fails if an artifact is unsigned, signed with another key, or served by a plaintext (`insecure`) registry. Snapshots taken before the upgrade carry no key and are not verified. Keep `snapshotORAS.image.tag` on the release: an older snapshot-oras image ignores the key and pulls unverified.
- **`StorageReady` can be `False` at guest start** (#909), with `RootDiskAttaching` or `RootDiskMounting`, until the kubelet has mounted the root disk. Scripts that waited for `StorageReady=True` as "storage done" now wait for the disk to be usable, which can take longer.
- **A restore or clone of a memory snapshot captured by a newer Cloud Hypervisor than the launcher ships is refused** (`HypervisorVersionIncompatible`, #871). This release ships v54.0; `kubeswift.io/skip-hypervisor-version-check: "true"` overrides.

### Fixed

- **An offline migration failed when something wrote `runPolicy: Running` back while it moved the guest** (#899). A GitOps controller correcting drift, or a `kubectl apply` of the original manifest, does this. The guest controller recreated the launcher on the source node, and the two controllers fought over the pod for about two minutes. The migration then failed with `atomicity invariant violated`, leaving the guest running on the source while `spec.nodeName` named the target. Now, while an offline migration holds the guest and has not cut over, the guest controller does not start a launcher, whatever `runPolicy` says (Event `LauncherHeldByMigration`). The guest starts on the target at cutover, or on its node again if the migration fails. Live migration was not affected.
- A primary-on-NAD guest whose NAD's IPAM installs no default route (for example whereabouts without `routes`) got the bridge helper as its router. The launcher now falls back to the gateway in the NAD's IPAM config. The gateway is used only if it is an IPv4 address inside the interface's subnet (#845, #846).
- The SwiftMigration controller no longer logs a `remove finalizer: ... not found` reconciler error after a SwiftMigration is deleted.
- **A sandbox's guest console had no bound** (#855). Cloud Hypervisor wrote it straight to a file on an emptyDir without a size limit, so a guest that writes to its console without end filled the node's disk. Cloud Hypervisor now writes the console to a FIFO, and swiftletd copies it into the same file. It keeps the first 16 MiB (`KUBESWIFT_CONSOLE_MAX_BYTES`, the bound the warm workload log already uses), then a notice, and once the guest stops the last 64 KiB, which hold the exit-code marker. The copy never holds the guest up. This covers cold sandboxes and warm slots' boot consoles. Applies to sandboxes started after the upgrade.
- **A guest could not boot from an MBR disk image or a hybrid installer ISO** (#912). Every root disk clone step ran `sgdisk -e` to move the GPT backup header to the end of the grown disk, and failed the clone when there was no GPT to fix: `sgdisk` exits 3 on an MBR disk or an xorriso hybrid ISO and 2 ("Invalid partition data") on an isohybrid ISO such as Alpine's. The guest stayed in `Scheduling` with `RootDiskCloneFailed`. sgdisk writes nothing in those cases, so the disk is now left as it is and the clone continues; any other failure still fails it, after the one retry from #875. Applies to Block and Filesystem root disks, the copy Job and `clone-grow-init`.
- **A guest reported `StorageReady=True` while its root disk was not usable yet** (#909). With `cloneStrategy: snapshot` on Longhorn, the clone PVC binds at once and the storage copies the data afterwards, refusing to attach the volume until it has. The launcher pod waited `Pending` for about two minutes with nothing on the guest saying why. While a scheduled launcher waits for its root disk, `StorageReady` is now `False` with `RootDiskAttaching` (no attached VolumeAttachment on the node yet; the attach error is quoted) or `RootDiskMounting` (attached, the kubelet has not mounted it yet), and turns `True` once the kubelet has mounted the volumes. Applies to every root disk PVC, whatever the clone strategy; a storage pre-flight failure stays the reported reason.
- **The restore hypervisor-version check never ran, and its rule was wrong** (#871). Snapshots did not record `status.hypervisorVersion` and the controller never knew its own Cloud Hypervisor version, so every restore passed. Had it run, it would have refused a v53 snapshot on v54, which works, and is the normal case while running guests keep their older launcher during an upgrade. The launcher now reports its Cloud Hypervisor version (pod annotation `kubeswift.io/guest-hypervisor-version`), a memory snapshot records it at capture, and SwiftRestore (local, s3, oci) and `cloneFromSnapshot` refuse only a snapshot from a later Cloud Hypervisor than the launcher image ships (`HypervisorVersionIncompatible`). Snapshots of guests whose launcher started before the upgrade carry no version and are not checked. `kubeswift.io/skip-hypervisor-version-check` still overrides.

### Added

- **SwiftImage `source.pvcClone`** (#902): make an image from a disk already in the cluster, such as a stopped guest's root disk, with no web server or registry round trip. A Block PVC is the disk; a Filesystem PVC holds it as `image.raw` at its root. The disk is copied, read-only from the source, so the image is independent of it once `Ready`. Only a PVC in the image's own namespace is accepted (webhook and controller). While a pod that has not finished uses the PVC, the image waits `Pending` with `SourceReady=False` (`SourceInUse`, naming the pod; also `SourceNotFound` and `SourceNotBound`). Before, the field was refused at creation (#715). CRD: swiftimages field descriptions only.
- **`nestedVirtualization` on SwiftGuestClass and SwiftGuest** (#874). `Enabled` (the default, unchanged behaviour) exposes VMX/SVM so a guest can run its own hypervisor; `Disabled` hides it: Cloud Hypervisor `--cpus nested=off`, QEMU `-cpu host,vmx=off,svm=off`. Nested KVM is host attack surface reachable from inside the guest, which is why Cloud Hypervisor v54 turned it off by default; disable it for guests that do not run VMs. The guest's field overrides the class's. It applies when a launcher starts: running guests keep what they booted with, through live migration and restore, until they restart. CRDs: swiftguestclasses, swiftguests, swiftguestpools (new field).
- **Signed snapshots are signed throughout and verified on the way back** (#703, Phase 2). A storage location with `signingKeySecretName` now signs each full-state (`includeDisk`) disk artifact as well as the memory artifact; the disks were pushed unsigned. A location's `verifyKey` is recorded on the snapshot (`status.location.verifyKey`) and every restore and `cloneFromSnapshot` download, memory and disks, cosign-verifies the artifact before it pulls a byte, pulling by the verified digest. A missing or wrong signature fails the download Job and the restore or clone with it. Verification needs a TLS registry; a plaintext (`insecure`) one fails the download. Snapshots recorded before the upgrade carry no key and are not verified. CRD: swiftsnapshots (new status field).

### Changed

- **swiftletd: kube 5.0 with k8s-openapi 0.29** (#905). A major version of the Kubernetes client the launcher uses for its pod annotations and its own pod watch; no source change was needed.
- Dependencies: oras-go 2.7.0, golang.org/x/net 0.62.0, Kubernetes Go modules 0.37.2, go-uuid 1.0.4, go-abnf 0.5.4, sha2 0.11, tokio 1.54, refreshed base image digests (#858, #859, #860, #900, #906, #907, #908).

### Docs

- `docs/gitops/`: `runPolicy` is safe to keep in Git across an offline migration.
- `docs/snapshots/clone-from-snapshot.md`: load `vmgenid` in a snapshot's source so clones reseed their RNG on resume; on Ubuntu 24.04 it needs `linux-modules-extra` (#870).
- `docs/images/clone-strategies.md`: measured `copy` vs `snapshot` times. On Longhorn `snapshot` was slower (keep `copy`); on Rook Ceph RBD it was about 2× faster for one guest and 2.7× for four (Filesystem root disks only) (#910).

## [v0.22.0] — 2026-10-31

Live migration uses Cloud Hypervisor v54's migration events and its migration cancel (#895), and every way a live migration can be given up before it commits now stops the transfer on the source before the destination is removed (#893, #896). Before, a migration that hit `spec.timeout`, was deleted, or failed while Cloud Hypervisor was still sending could have its destination deleted while the transfer went on and then finished: the guest ended up running nowhere.

### Upgrade

- **No CRD, chart value or template change.** Applying `crds/` is not needed.
- A minor release: a GitOps source pinned to `"0.21.x"` does not take it. Move the range to `"0.22.x"`.
- **Running guests keep their launcher**, and with it the behaviour they had: a guest started on v0.21.x (Cloud Hypervisor v54, no `migration-cancel` launcher feature) or on a v53 launcher is still cancelled through its destination, as before. The new source-side cancel applies to guests started after the upgrade; a live migration keeps the source's launcher image, so migrating an older guest does not move it to the new launcher (stop and start it to do so).
- **A SwiftMigration that is deleted, times out or fails during a transfer can now take up to about 90 s to finish**, while the source answers the cancel (60 s) or, failing that, the destination does (30 s). Its `status.phaseDetail` says what it is waiting for. The finalizer is always released afterwards; do not remove it by hand.
- `kubeswift_migration_cancel_total` gains a `trigger` label (`explicit`, `deadline`, `deletion`, `failure`) next to `path` and `outcome`. Queries that sum over the metric are unaffected.

### Fixed

- **A live migration given up before its commit point could leave no running guest** (#893). `spec.timeout`, deleting the SwiftMigration, and any other failure before cutover deleted the destination at once, while the source could still be sending; when that send then completed, the source stopped and the guest ran on no node. Every such path now goes through one step that cancels the send on the source (or, on older launchers, the receive on the destination) and waits for the answer: if the send ended without completing, the source keeps the guest and the destination is removed; if it already committed, the migration completes (Event `AbortIgnored`, or `CancelIgnored` for an explicit cancel) instead of being turned into a failure. If neither side answers, the previous behaviour applies and the Event `TransferOutcomeUnknown` says so. `spec.timeout` keeps its meaning (from the migration's start); after the send has started, reaching it requests the cancel rather than failing at once.
- **A send that reached its 600 s launcher deadline was reported failed while Cloud Hypervisor kept migrating.** On a launcher with Cloud Hypervisor v54 it is now cancelled in Cloud Hypervisor and reported as it actually ended.

### Changed

- **Migration events.** Each Cloud Hypervisor process reports its migration events over a pipe only it holds (`--event-monitor fd=`); a send ends on its own finished, cancelled or failed event. `vm.info` polling during a send drops from every 200 ms to every 2 s and `/proc/net/tcp` is no longer read. The previous checks stay as fallbacks: the source exiting without a failure event still counts as success, and the connection watch takes over when no events arrive or the stream ends early.
- **Explicit cancel on the source.** `spec.cancelRequested` on a launcher that advertises `migration-cancel` calls Cloud Hypervisor's `vm.cancel-migration` through a new `cancel-send` launcher action; the controller acts only on what the source then reports. Cancel request to Cancelled went from about 3.5 s to about 1 s on the lab. Launchers advertise `migration-events` and `migration-cancel` in `kubeswift.io/launcher-features`.

### Docs

- `docs/migration/phase-3a.md`: "Timeouts, deletion and failures stop the transfer first"; `docs/migration/observability.md`: the cancel metric.

## [v0.21.3] — 2026-10-31

A patch release for one live-migration defect (#892, #894). After a cutover, the guest controller could create a second launcher for the migrated guest, booting a second VM from the same disk while the migrated guest ran on the destination. Upgrade promptly if you live-migrate guests: two VMs writing one disk can corrupt it. Only the controller changed.

### Upgrade

- **No CRD, chart value or template change.** Applying `crds/` is not needed. The other images are rebuilt at the new version but unchanged. No running guest, sandbox or warm slot is restarted.
- A guest that already has a second launcher from this defect is not repaired by the upgrade. Look for a guest with two launcher pods (the canonical `<guest>` pod and a migration destination); delete the one `status.podRef` does not name, then check the guest's filesystem.

### Fixed

- **A second VM after a live-migration cutover.** Cutover first moves the guest's `status.podRef` to the destination, then deletes the source launcher. A guest reconcile woken by that deletion but reading the guest from a cache older than the move found no launcher under the old name and created one. It was seen after a controller restart during a transfer, and a chained migration's renamed source could take the same path. The controller now re-reads the guest from the API server before creating a launcher and waits when its launcher reference has moved on.

## [v0.21.2] — 2026-10-28

A patch release for `SwiftArtifactPlacement` on warm pools (#889, #890). A placement reported `Preparing` far more often than its nodes' caches justified, so a consumer that attaches an optional artifact only while the placement is `Prepared` (a local application, a compiled cache, model files) gave some workloads none. Workloads stayed correct throughout: the artifact is optional and they fell back. Only the controller changed.

### Upgrade

- **No new CRD field.** The `swiftartifactplacements` CRD changes in one field description (`status.nodes[].reason` documents `NotATarget`); applying `crds/` updates the description and is otherwise not needed. No chart value or template changed. The other images are rebuilt at the new version but unchanged. No running guest, sandbox or warm slot is restarted.
- `minWarm: 0` pools are unchanged: they have no slots, so a placement for one still has no target and reports `NoTargetNodes`.

### Fixed

- **False `Prepared` to `Preparing` flaps.** The controller often reconciled before its own last status write had reached its cache (the deletion of a finished prepare pod triggers a pass at once). That pass saw a node it had just recorded prepared as unprepared, started another prepare pod and wrote `Preparing` over `Prepared`, and the new pod finishing started the loop again: about once per checkout on a one-slot pool. The placement is now read past the cache and its status written with an optimistic lock.
- **`Prepared` is kept during rechecks and after a controller restart.** A prepared node read `Preparing` for the length of every 15-minute recheck, and every placement read unprepared for the seconds the registry took to answer the first authorization lookups after a controller restart. A prepared node now stays `Prepared` through both; a failed recheck or a registry refusal still unprepares it. A node that was never prepared still reports `Preparing` until its preparation completes.

### Changed

- **Recently prepared non-target nodes are remembered for the existing recheck window.** When a pool's slot left a node, the placement forgot it, so a refill landing back on it (a one-slot pool alternating between two nodes) was prepared again. Such a node now stays in `status.nodes` with reason `NotATarget` (not counted as a target, no prepare pod, no effect on the condition) until its 15-minute recheck would be due or the node leaves the cluster, and a slot returning to it finds it `Prepared` at once.
- A placement's target nodes count only the pool's slots: pods the pool controls, or the SwiftSandbox that claimed them; the pool label alone no longer adds a node.

## [v0.21.1] — 2026-10-27

A patch release for snapshot cleanup. A memory snapshot's capture (the guest's RAM, written on the launcher's node) could be left on the node after its snapshot was deleted, and a snapshot could stay `Terminating` for good when its cleanup pod failed or its object-store credentials were gone. Only the controller changed.

### Upgrade

- No CRD, value or template changed; applying `crds/` is not needed. Only the controller changed; the other images are rebuilt at the new version but unchanged. No running guest, sandbox or warm slot is restarted.
- Snapshots stuck in `Terminating` because their cleanup pod failed (for example, evicted under `DiskPressure`) finish deleting after the upgrade. Capture directories left by earlier versions are not removed automatically: see [local snapshots: Directories no snapshot owns](docs/snapshots/local-snapshots.md#directories-no-snapshot-owns).

### Fixed

- **A snapshot's capture could be left on its node for good.** The launcher writes a memory capture (local, s3 or oci) into a directory on its node as soon as the controller sends it, but the controller recorded the capture node only afterwards, and added the cleanup finalizer only once the snapshot was Ready. A snapshot deleted while capturing, uploading or after it failed was removed without cleaning its node, and a status write lost after the capture was sent (a conflict, a controller restart) left a capture no object named. The finalizer and the node are now persisted before the capture is sent; snapshots an earlier version began gain the finalizer once they have a node; and a deletion waits for a running capture to end before removing its directory.
- **A failed snapshot cleanup pod held its snapshot in `Terminating` for good.** Any failed cleanup pod waited for an operator to delete it, including one the kubelet rejected before it ran (two were found evicted under `DiskPressure` three weeks earlier). It is now replaced, at once if it never ran and after five minutes if `rm` failed, with a `NodeCleanupRetry` Warning event each time. A capture node no longer in the cluster no longer holds the deletion; a `NodeCleanupSkipped` Warning event names the directory to remove if the node rejoins.
- **An s3 or oci snapshot whose credentials Secret was deleted could not be deleted.** Its purge Job mounts the Secret, so the Job's pod never started and the snapshot (and a namespace being deleted with it) stayed `Terminating`. The purge is now skipped, as when a terminating namespace refuses the Job: the Job is deleted, the finalizer removed, and a `PurgeSkipped` Warning event names what is left in the store. Cleanup pods are also kept until the finalizer goes, instead of being re-run on every pass while a purge was still in progress.

## [v0.21.0] — 2026-10-27

A minor release. The launcher moves from Cloud Hypervisor v53.0 to **v54.0**, and guests keep the behaviour they had on v53: KubeSwift now sets explicitly the two things v54 changed by default (nested virtualization, virtio-net offloads). See [Node runtime: Cloud Hypervisor](docs/architecture/node-runtime.md#cloud-hypervisor-requirements). It also fixes live migration of guests with data disks or mTLS, image-backed data disks that were shared writable, and snapshot copies left on nodes. Release candidates: rc.1, rc.2, rc.3.

### Upgrade

- **Apply `crds/`.** The `swiftsnapshots` CRD gains `status.nodeCopies`; without it the API server drops the field and downloaded snapshot copies are not removed. The `swiftrestores` CRD changes in a field description only. No other CRD changed.
- **The controller ClusterRole gains `delete` on Secrets** (mTLS node-identity cleanup, below). An mTLS migration stuck on its finalizer since an earlier version finishes by itself after the upgrade; check `kubectl get secrets -A -l app.kubernetes.io/component=migration-mtls` for node-identity copies left in guest namespaces.
- **Running guests stay on Cloud Hypervisor v53.** A chart upgrade does not change the launcher of guests that are already running; live migration and node drain keep each guest on its launcher (the v0.20.1 contract). A guest moves to v54 when its launcher pod is recreated: a stop and start, an offline migration, or a new guest. Live-migrating a running v53 guest onto v54 is not supported. New sandboxes and warm-pool slots start on v54; existing slots keep v53 until they are used or replaced. v54 restores memory snapshots taken on v53, including `cloneFromSnapshot`.
- **Image-backed data disks are now copied per guest.** A guest with `dataDiskRef` or `dataDiskRefs[].imageRef` gets its own `ReadWriteOnce` Block PVC (`<guest>-data-<name>`), filled from the SwiftImage once by a `<guest>-dataclone-<name>` Job before it boots. Guests running before the upgrade keep the image's PVC attached until their launcher pod is recreated (stop and start, offline migration), when their copy is taken from the image as it is then. SwiftImages already used this way may contain data written by guests: re-import any image that must be pristine.
- **Live migration now refuses guests whose volumes cannot move** (#877): a `ReadWriteOnce` data disk (every `blank` and image-backed one) makes a guest offline-only. `mode: live` fails at once with `EligibilityMismatch`; `mode: auto` and node drains move such guests offline.
- Snapshot copies downloaded to restore or clone nodes by earlier versions were never recorded: remove by hand the directories under `/var/lib/kubeswift/snapshots/` on each node whose snapshot no longer exists ([s3 snapshots: Deletion](docs/snapshots/s3-snapshots.md#deletion)).
- An mTLS source launcher pod created by an earlier version whose migration failed after a destination was set must be recycled (stop and start) before it can live-migrate again (`SourceSidecarNotReady`).
- The chart's `ui.image.tag` default moves to `v0.13.1` (kubeswift-ui v0.13.1). No value was added or removed.
- Live migration between nodes whose CPUs differ may now be refused by Cloud Hypervisor's stricter CPU checks; validated between identical CPUs only.

### Changed

- **Cloud Hypervisor v54.0** in the swiftletd image (checksum-pinned; the CLOUDHV.fd firmware is unchanged). v54 fixes silent guest-memory corruption after a live migration, adds VM Generation ID, and is faster at live migration (2 GiB guest: 27-29 s against 36-37 s on v53, same nodes).
- **Nested virtualization stays on:** `--cpus nested=on` for every guest (v54's default is off). Guests keep VMX/SVM and a working `/dev/kvm`, as on v53. This is compatibility behaviour; an explicit control is tracked in #874.
- **virtio-net offloads stay on:** `offload_csum=on,offload_tso=on,offload_ufo=on` on every NIC (tap and vhost-user). With v54's default (off), guest-to-pod TCP on the same node fell from about 13 Gbps to under 1 Gbps; with them, v54 measures 13.2-15.6 Gbps against 13.7-16.9 Gbps on v53.
- Both settings are part of the VM's configuration, so snapshots, restores and live migrations keep them.

### Fixed

- **Live migration with mTLS (`migration.mtls.enabled`) failed in three ways.** (1) The first send could race the source sidecar's stunnel start, and the retry meant for that never fired: since Cloud Hypervisor v53 accepts a send before it connects, the failure reads "the migration connection to 127.0.0.1:6790 never opened", which the controller did not recognise. It now retries on it. (2) The source sidecar started stunnel once, on the first destination it was given, so after a failed migration every later one from the same launcher pod tunnelled to the old destination and failed. The sidecar now restarts stunnel when its destination or identity changes; a sidecar created before this release that was already pointed at an earlier destination is refused at validation (`SourceSidecarNotReady`) with a recycle hint instead of failing later. (3) The controller could not delete the node-identity Secrets it copies into guest namespaces (the chart role lacked `delete` on Secrets, since v0.14.1), so every mTLS migration stayed on its finalizer for good once it ended and the node keys stayed in the tenant namespace. The chart now grants `delete`, and a refused delete is reported in an `IdentityCleanupFailed` event instead of holding the finalizer.
- **A running guest could report `GuestRunning=False` (`GuestStarting`) for good.** The kubelet reports a launcher pod's containers as started only once it has started them all, so with a sidecar in the pod (the live-migration mTLS stunnel) the launcher booted its VM and reported `GuestRunning=True` while the pod still showed it waiting, and the controller then cleared it as "launcher not started". swiftletd reports once, so the guest stayed not-running in its status. The controller now keeps a `GuestRunning=True` that turned true after the launcher pod was created. A guest already showing this reads correctly after its next start.
- **A SwiftRestore clone of a guest pinned with `spec.nodeName` never finished.** The clone copied the source's spec, pin included, so its launcher was bound to the source's node instead of the restore's (`spec.targetNode`, where the snapshot's memory was downloaded): it was refused there or never found its snapshot, and the restore stayed `Restoring`. A clone of a pinned source is now pinned to the restore's node; a clone of an unpinned source stays unpinned. The `spec.targetNode` description now says it applies to oci snapshots too (the `swiftrestores` CRD changes in its description only).
- **A snapshot's downloaded copies stayed on nodes after it was deleted.** A restore or clone from an s3 or oci snapshot downloads it, guest RAM included, to the node it runs on. Only the capture node's copy was removed with the snapshot; the downloads were not tracked. The snapshot now records each node in `status.nodeCopies` before its download starts, and deleting the snapshot removes every copy, side by side, before its finalizer goes.
- **A secondary NIC on a NAD showed no address in `status.network.interfaces`.** The launcher hands it a fixed address over DHCP (its own dnsmasq, since v0.12.1), but swiftletd only reported the primary NIC's lease. It now reports the secondary NIC's address once the guest has taken the lease (new launchers).
- **A guest wrote into the SwiftImage behind an image-backed data disk.** `dataDiskRef` and `dataDiskRefs[].imageRef` attached the image's own PVC to the guest, writable: a guest's writes changed the image for every guest that used it later, and while one guest ran no other guest using that image could start (Cloud Hypervisor refused the locked disk). Each guest now gets its own copy, and the image is only read.
- **A Windows root-disk clone failed on an image whose GPT backup header was not at the end of the disk** (#875). `sgdisk -e` exits 4 on such an image even though it repairs it, and the clone Job runs under `set -e`. The clone Job, clone-grow-init and the shared-base materializer now run `sgdisk -e` a second time when the first fails; the second succeeds on a repaired table and still fails on a broken one.
- **A guest whose data disks cannot move was sent on a live migration that could only fail** (#877). The live-migration storage check covered only the root disk. A guest with a `ReadWriteOnce` data disk (every `blank` data disk, every image-backed one) passed validation, its destination pod hit Multi-Attach, and the migration failed after 60 s with `DstNeverReady`. A node drain (`mode: auto`) took that live path too, so draining such a guest's node failed instead of moving it offline. Every data disk must now be `ReadWriteMany` + `Block`, and a PVC mounted as a directory or backing a filesystem `ReadWriteMany`, or the guest is offline-only: `mode: live` fails at once with `EligibilityMismatch` naming the volume, and `mode: auto` (and a drain) resolves to offline. The controller now also refuses `mode: live` itself for VFIO devices, node-local virtio backends and primary-UDN namespaces, which only auto mode and the admission webhook (off by default) checked.

### Docs

- **The in-cluster S3 sample no longer used a pullable image.** `config/samples/s3-snapshots/00-minio.yaml` ran `quay.io/minio/minio:latest`, which (like `docker.io/minio/minio`) now refuses pulls. It is replaced by `00-s3-server.yaml`: a pinned Versity S3 Gateway (`versitygw` v1.0.20, POSIX backend) in namespace `s3-demo` that also creates the samples' bucket. The s3 samples now point at `s3.s3-demo.svc:9000`.

### Validation

On a three-node KVM cluster, v53 baseline against v54: Ubuntu 24.04 disk boot and kernel boot; root, seed and data disks (`image_type=raw`, `direct=on`, O_DIRECT read/write); Windows Server 2025 (`direct=on` root disk, write and unbuffered copy, in-guest reboot, stop and start); SwiftSandbox cold and warm (console, live warm output, exit codes, refill); v53 snapshot restored and cloned on v54 (`ondemand`, identity regenerated); a v53 guest kept running across the upgrade, then live-migrated and node-drained on its v53 launcher; v54 live migrations across nodes with RAM and boot ID preserved; snapshot after migration and migration after snapshot; GTX 1080 passthrough (legacy VFIO) with the NVIDIA driver and `nvidia-smi`; DNS, Service and outbound HTTPS from guests; nested KVM (`KVM_GET_API_VERSION`) in a guest.

Before the release, on Cloud Hypervisor v54: vhost-user NICs (offloads on, ~22 Gbps guest to backend); a secondary NIC on a bridge NAD (no default route on it, 1 GiB transfer intact); hugepages, vCPU pinning and core scheduling; s3 and oci memory snapshots and cross-node restores; a full-state oci export and import; live migration with mTLS, including a second migration after a failed one; SwiftSandbox output export (`test/sandbox/outputs.sh`), warm-pool checkout (`test/sandbox/warm-pool-checkout.sh`), Secrets and an egress allowlist.

### Known issues

- v54's iommufd backend fails to map a GPU's BARs for P2P DMA unless `vfio_p2p_dma=off` (#873); KubeSwift uses legacy VFIO.
- Ubuntu cloud images do not load the VM Generation ID driver, so clones do not reseed their RNG (#870).
- GPUs that need a PCIe root port per device (HGX SXM) still run on QEMU; v54 has no hierarchical PCIe topology.
- The control-plane node gets no live-migration mTLS identity, so with mTLS on, guests there cannot be live-migrated.

## [v0.20.1] — 2026-10-26

A patch release for live migration after an upgrade. A SwiftGuest started before a KubeSwift chart upgrade could not be live-migrated after it, neither by a SwiftMigration nor by a node drain: every such migration failed with `ImageTagMismatch` (#864). It now migrates, on the launcher it was started with.

### Upgrade

- No CRD changed in a way that needs applying: one field description in the SwiftMigration CRD changed (`failureReason` `ImageTagMismatch`). No chart value or template changed. Only the controller changed; the other images are rebuilt at the new version but unchanged.
- No running guest, sandbox or warm slot is restarted.
- **Guests keep their launcher across an upgrade.** A chart upgrade does not change the launcher image (swiftletd and Cloud Hypervisor) of guests that are already running, and live-migrating one, or draining its node, keeps it on that launcher: the destination pod runs the source pod's images. A guest moves to the new launcher only when its launcher pod is recreated (a stop and start, or an offline migration). This was already the design; until this release, those guests could not live-migrate at all. Live-migrating a running guest to a newer Cloud Hypervisor is not supported.
- Guests started on v0.20.0 or earlier can be live-migrated once the controller runs v0.20.1.

### Fixed

- **Guests started before an upgrade could not be live-migrated** (#864). Validation compared the source launcher's image with the controller's current default launcher image, which every release changes, so after an upgrade every guest started before it failed with `ImageTagMismatch`, node-drain migrations included (an earlier report, #694, only gained an event). The destination pod is a copy of the source pod, so the default never mattered for what it runs. Validation now checks what the copy depends on, at Validating and again before the copy is made: the source pod is controlled by the guest, and its spec is the one the controller created (`metadata.generation` 1 and no container restarted; on API servers older than Kubernetes 1.33, which do not set a pod's generation, each image's repository matches the one the kubelet reports). A destination pod found on a retry must have the images the controller would build from the source. `ImageTagMismatch` now means the source launcher pod's spec was changed after it was created.

### Docs

- `docs/migration/phase-3b.md`: a guest migrates on the launcher it was started with; the source launcher pod must be unmodified. `docs/migration/troubleshooting.md`: `ImageTagMismatch`.

## [v0.20.0] — 2026-10-24

A minor release that makes a SwiftSandbox's console readable with the Kubernetes pod logs API (`kubectl logs <pod> -c console`) instead of an exec into its privileged launcher, and makes a warm checkout's workload output visible while it runs. See [SwiftSandbox console](docs/sandbox/console.md).

### Upgrade

- **Starting in v0.20.0, SwiftSandbox console output is exposed through the Kubernetes pod log API. Users with `pods/log` permission in the sandbox namespace, including users granted the built-in `view` role, can read the sandbox console.** This covers a cold sandbox's guest console and a warm checkout's workload stdout and stderr, live. Before, reading it took `pods/exec` on the launcher or the gateway's `swiftsandboxes/log`. Workloads should not print secrets. To keep the old behaviour, set the new chart value `sandboxMaterialize.console: false` (controller flag `--sandbox-console=false`). It is cluster-wide; there is no per-sandbox switch.
- Every sandbox launcher pod created after the upgrade has a second container, `console` (unprivileged, no service account token, the console files only, read-only). Running sandboxes and warm-pool slots keep their pods and get no console until they are replaced; the upgrade restarts none of them. `swiftctl sandbox logs` and the gateway read older pods with the exec, as before.
- Live warm-checkout output needs the new kernels **`kernels/sandbox:6.6.18`** and **`kernels/gpu-sandbox:6.6.7`** (bridge feature `workload-stream`). Point your SwiftKernels at them; a SwiftKernel's tag change pulls nothing by itself, see [SwiftKernel](docs/swiftkernel.md). On an older kernel a checked-out workload runs as before and its output appears in the console when it exits. Both artifacts carry Linux 6.6.158 and the same kernel as 6.6.17 / 6.6.6; only the guest agent and bridge changed. A GPU image's `nvidia.ko` built for 6.6.6 loads unchanged. Both were validated on a KVM cluster, `gpu-sandbox:6.6.7` on a warm GPU slot with a Pascal GPU passed through and its checkout's output streamed live.
- No CRD changed; applying `crds/` is not needed. One chart value is new: `sandboxMaterialize.console` (default `true`). The gateway's `kubeswift-gateway-console` ClusterRole gains `get pods/log`; on a member whose gateway RBAC was set up by hand (`config/samples/gateway/member-rbac.yaml`), add it, or the gateway keeps reading consoles by exec.
- Keep the controller, swiftletd and sandbox-materialize images at the same version, as the chart does: the console container runs the sandbox-materialize image and stops on a signal only this swiftletd gives.

### Added

- **SwiftSandbox console through the pod logs API** (#854). An unprivileged `console` container in every sandbox launcher pod (uid 65532, no capabilities, read-only root filesystem, RuntimeDefault seccomp, masked service account token, the console volume read-only) copies the console to its stdout. A cold sandbox's is the guest console; a warm checkout's is only its workload's output, from the dispatch on: the slot's boot console is not in it, and a slot serves one checkout. Reading needs `get pods/log` (and `get` on the SwiftSandbox and pods), no exec, attach or port-forward. Chart value `sandboxMaterialize.console`, controller flag `--sandbox-console`.
- **Live warm-checkout output.** The guest agent's streamed exec writes a checkout's secret files and binds its artifacts like the single-shot one, and reports a refusal as an error frame (bridge feature `workload-stream`, kernels/sandbox 6.6.18, gpu-sandbox 6.6.7). swiftletd dispatches a checkout streamed and writes its output to the console as it arrives, bounded at 16 MiB (`KUBESWIFT_CONSOLE_MAX_BYTES`), then one notice; the guest never waits on the console and the workload's exit code is unaffected.
- `swiftctl sandbox logs --timestamps` (the time the node received each line).

### Changed

- `swiftctl sandbox logs` reads the console container's logs. It execs into the launcher only for a pod without one, or for a caller refused `pods/log` who holds `pods/exec`; refused both, it says `pods/log` is missing (#856).
- The gateway's `/sandbox-logs` reads the console container with the pod logs API as its credential, after the same `get swiftsandboxes/log` check of the user, and falls back to its exec bridge for older pods or a credential without `pods/log` (#856).

### Docs

- `docs/sandbox/console.md`: what the console shows, how it works, the security boundary, who can read it, bounds, lifecycle, timestamps, turning it off. Do not compare a guest's wall clock with host times: a warm slot's guest clock was measured 150 to 180 ms behind its node's; use the receive times or the guest's monotonic clock.
- Samples, examples and docs pin `kernels/sandbox:6.6.18` and `kernels/gpu-sandbox:6.6.7`.

### Known issues

- A cold sandbox's guest console file is not bounded (#855). Cloud Hypervisor writes it, as in every earlier release; the run and console volumes have no size limit. The console container adds a copy in its container log, which the kubelet rotates and bounds.
- `pods/log` covers every pod in a namespace; there is no per-sandbox console permission or opt-out.
- A warm slot is deleted when its workload ends, and its console with it: read a warm sandbox's console while it runs (`-f` from the checkout).
- Stopping a console container by hand (an exec into it) is not undone: launcher pods never restart containers, and the pod turns not Ready while the sandbox runs on.

## [v0.19.3] — 2026-10-23

A patch release for cold SwiftSandbox artifacts. An optional artifact already on the node is now used however late its init container starts, as `fetchTimeout: 0s` always promised (#851). A cold sandbox's status no longer stays stale after a lost status write (#848).

### Upgrade

- No CRD changed and no chart value or template changed; applying `crds/` is not needed. The controller and sandbox-materialize changed; the launcher (swiftletd) image is rebuilt at the new version but unchanged.
- **Run the controller and sandbox-materialize at the same version.** The controller now passes sandbox-materialize a new flag, `--authorized-until`, for every optional artifact. An older sandbox-materialize refuses it, and the artifact's init container fails, failing the sandbox. The chart sets both from one release; only check this if you pin `sandboxMaterialize.image.tag` (or `KUBESWIFT_SANDBOX_MATERIALIZE_IMAGE`) separately.
- No running guest, sandbox or warm slot is restarted. Pods that already exist keep their arguments; the fix applies to launcher, fetch and placement pods created after the upgrade.

### Fixed

- **An optional artifact already on the node was skipped on a cold start** (#851). Its init container asked the registry before looking at the node cache, within the artifact's deadline (`fetchTimeout`, counted from when the launcher pod is built). An init container that started after the deadline skipped it as `FetchTimeout` even when it was cached and ready: always with `fetchTimeout: 0s`, and whenever the pod took longer to start than `fetchTimeout`, for example several cold sandboxes starting on a node at once. Such an artifact is now used without the registry when the node cache holds it exactly as a warm checkout needs it: complete, read from its own repository, verified with its key, meeting every platform policy. This is allowed while the controller's resolution of the digest with the sandbox's own credentials stands: up to `--artifact-authorization-ttl` (default 5m) after the pod is built, so the authorization behind it is at most twice that old. Anything else asks the registry as before. Required artifacts are unchanged.
- **A cold sandbox's status could stay stale** (#848). The controller created the launcher pod and then wrote `Resolved`, `status.artifacts` and phase `Materializing`; a write that lost a conflict was never repeated, so the sandbox ran with `Resolved=False` and its artifacts never reported `Mounted`. The status is now written before the pod is created.

### Docs

- `docs/sandbox/overview.md` and `docs/sandbox/warm-pool.md` describe when a cold optional artifact is taken from the node cache, and the authorization bound.

## [v0.19.2] — 2026-10-23

A patch release that restores the optional-artifact contract: an optional artifact that cannot be delivered never stops its workload from starting and becoming ready. Two cases broke it: a warm checkout that skipped an optional artifact after the claim (#843), and an optional artifact whose pull Secret could not be used (#844).

### Upgrade

- No CRD changed and no chart value or template changed; applying `crds/` is not needed. Only the controller changed: the launcher (swiftletd) and sandbox-materialize images are rebuilt at the new version but unchanged.
- No running guest, sandbox or warm slot is restarted.
- A warm sandbox already stuck before the upgrade (`WorkloadReady=False/Probing` after its optional artifact was skipped, #843) stays not ready: the old controller had cleared its launcher's readiness verdict, and the launcher reports it only when it changes. Delete it to get a ready one; new checkouts are not affected.
- An optional artifact whose pull Secret cannot be used now starts its sandbox without the artifact (`Skipped`, `PullSecretInvalid`) instead of failing it. A required artifact fails exactly as before.

### Fixed

- **A warm sandbox whose optional artifact was skipped after the checkout never became ready** (#843). When the artifact was not on the slot's node (or its fetch timed out or failed verification), the workload was dispatched again as `<sandbox UID>-<n>`, and the controller ignored that dispatch's readiness verdict: `WorkloadReady` stayed `False` (`Probing`) and the pod never became Ready, although the workload answered. A required artifact fetched at checkout was affected the same way. Every dispatch of the sandbox's workload is now accepted, still only the one on the slot. Re-dispatching also writes the sandbox's status before the slot, so a skipped artifact can no longer be reported `Mounted`.
- **An optional artifact whose pull Secret could not be used failed the sandbox** (#844). A missing Secret, one without `.dockerconfigjson`, or an unparsable one now skips the artifact (`status.artifacts[].state: Skipped`, reason `PullSecretInvalid`, a Warning Event naming the Secret) and the workload starts; nothing is asked of the registry without the credential. An optional artifact whose verify key Secret is missing or has no `cosign.pub` is skipped the same way (`VerifyKeyInvalid`); it used to keep a cold sandbox's materialize pod from starting. A required artifact fails the sandbox exactly as before.

### Known issues

- A cold sandbox's status can stay stale (`Resolved=False`, empty `status.artifacts`) when its status write after the launcher is created loses a conflict; the workload and its artifacts are unaffected (#848).

## [v0.19.1] — 2026-10-22

A patch release for SwiftSandbox. Sandbox registries behind a private CA now work: images, models, artifacts, placements and output exports, given an administrator's CA. The output-export cleanup no longer leaves a finished pod behind.

### Upgrade

- No CRD changed; applying `crds/` is not needed.
- One optional chart value is new: `sandboxMaterialize.registryCABundle` (PEM, default empty). Empty renders nothing and changes nothing. Set it only for a registry behind a private CA. Since #588 the chart rejects unknown values, so it needs this chart version.
- Once a bundle is set, pods created after that carry it: sandbox init containers, placement pods and export Jobs. Pods that already exist (running sandboxes, warm-pool slots) don't, and are not restarted; replace a warm pool's slots if they must pull from such a registry.
- No launcher pod is restarted by the upgrade. Spool cleanup is now a Job; a cleanup pod a v0.19.0 controller left running finishes and is removed when its sandbox is next cleaned. One whose sandbox is already gone: see Fixed.

### Added

- SwiftSandbox registries behind a private CA (#839). The chart value `sandboxMaterialize.registryCABundle` (PEM) is trusted on top of the system roots by every sandbox registry connection: the controller's digest resolution and authorization, the rootfs, model and artifact init containers, SwiftArtifactPlacement, output export Jobs and cosign. Empty (the default) changes nothing. It is an administrator setting; a SwiftSandbox cannot add a CA.

### Fixed

- Sandbox output cleanup left a `Completed` `<uid>-out-clean` pod in the KubeSwift namespace when a reconcile ran from a stale copy of an already-cleaned sandbox (#838). The cleanup now runs as a Job that removes itself 5 minutes after it finishes. Pods already left behind by v0.19.0 hold nothing; remove them with `kubectl -n <kubeswift-namespace> delete pod -l app.kubernetes.io/component=sandbox-output-cleanup --field-selector=status.phase=Succeeded`.

## [v0.19.0] — 2026-10-22

A minor release: trusted output export for SwiftSandbox. A workload can write files to a directory it declares in `spec.outputs`. When it exits 0, KubeSwift collects that directory, packages it deterministically and pushes it as an OCI artifact. The digest and metadata are reported in `status.outputs`. The push uses a credential the platform holds; the guest never sees it. Where an output may go, with which credential and up to what size, is an administrator's decision, made in a new cluster-scoped policy. Nothing changes for a sandbox without `spec.outputs`.

### Upgrade

- **Apply `crds/`.** One CRD is new (`swiftartifactexportpolicies.sandbox.kubeswift.io`, now 20 CRDs) and `swiftsandboxes` changed (`spec.outputs`, `status.outputs`, phase `Exporting`). An older CRD silently drops `spec.outputs`.
- No chart value changed. The controller's ClusterRole gains read access to SwiftArtifactExportPolicies; it is part of the chart.
- No running guest, sandbox or warm slot is restarted. Existing manifests behave as before.
- Outputs need the `kernels/sandbox:6.6.17` or `kernels/gpu-sandbox:6.6.6` kernel (bridge feature `outputs`). On an older kernel a sandbox with outputs fails with `KernelUnsupported`. Kernels are not part of the chart: update your SwiftKernels to use outputs.
- Outputs are refused until an administrator creates a SwiftArtifactExportPolicy and a push credential Secret in the KubeSwift namespace labelled `kubeswift.io/export-credentials=true`. See docs/sandbox/outputs.md.

### Added

- **`spec.outputs`** (#791; #829, #830, #831, #832, #835). Up to 4 outputs per sandbox, each a guest directory with optional repository, `maxSize`, `maxEntries`, `artifactType` and annotations.
  - The launcher gives each output an empty, size-capped filesystem shared into the guest.
  - Only after the workload exits 0 and the microVM is off, the output is packaged as a canonical tar. Only regular files and directories are kept; symlinks, devices, FIFOs and sockets refuse the output. Owners, extra mode bits and timestamps are dropped. The same files give the same digest.
  - The sandbox is `Exporting` while an export Job pushes each output from the node. `spec.timeout` and liveness no longer apply at that point.
  - The result is an OCI image manifest with an empty config, one `tar+gzip` layer and no timestamp. It mounts with `spec.artifacts` (`layout: unpacked`) and can be prepared by a SwiftArtifactPlacement.
  - Outputs are required: if one is not exported the sandbox fails, with the reason on the output (`OutputTooLarge`, `OutputInvalidEntry`, `RegistryUnauthorized`, `RegistryUnavailable`, `UploadTimeout`, `OutputDestinationDenied`, …).
  - A sandbox with outputs boots cold even with `poolRef`.
- **SwiftArtifactExportPolicy** (`saep`, cluster-scoped). It selects namespaces and lists the repositories they may push to, with a literal host and a `{namespace}` path segment, so each namespace gets its own path. It also sets the default repository, the credential Secret, size and entry ceilings, and the upload timeout.
  - The destination is resolved before anything runs and recorded with the policy's UID.
  - It is checked again just before the push: a changed policy fails the export (`OutputDestinationRevoked`), it never redirects it.
  - Its status reports `Ready` (`Valid`, `Invalid`, `CredentialsMissing`, with the reason) and the number of namespaces it selects; a policy that becomes unusable raises a Warning Event (#835).
- Controller flag `--max-concurrent-exports` (default 4) and metric `kubeswift_sandbox_output_exports_total{result,reason}`.
- `test/sandbox/outputs.sh`: a round trip, 16 security cases, a compile-and-run fixture and per-stage timings, on a real cluster.

### Security

- Only the export Job mounts the push credential. It runs in the KubeSwift namespace on the sandbox's node, with no service account token, a read-only root and no capabilities. It reads only that sandbox's packaged output, pushes over HTTPS only, and takes every destination and limit from the controller. The guest, the launcher pod and tenants never see the credential.
- The package is checked twice: by the launcher when it writes it, and by the export Job before it pushes.
- KubeSwift does not sign exports. To consume one as trusted, have a separate signer sign its digest and require that signature with a SwiftArtifactVerificationPolicy.

### Fixed

- A guest with a secondary NIC on a NetworkAttachmentDefinition without IPAM (a plain bridge NAD, the guest configuring itself) failed to start: network-init exited when the NAD interface had no IPv4 address, a regression from #419. It now bridges the interface as before and logs the fallback; a NAD with IPAM keeps the address hand-off (#833, #834, thanks @thebhdn). The fix is in the launcher image, so it applies to guests started after the upgrade.

### Known limitations

- The export push and artifact pulls trust the system CA roots only: a registry with a private CA is not supported yet.

### Docs

- docs/sandbox/outputs.md: the feature, the policy, credentials, status reasons, timings and testing.

## [v0.18.2] — 2026-10-22

A security patch release. A launcher takes its runtime configuration from a ConfigMap named after its sandbox, warm-pool slot or migration destination. The controllers accepted an existing ConfigMap of that name without checking who had created it or what it held. Launchers are privileged, so a ConfigMap they read must be one KubeSwift created. Now it is.

### Upgrade

- No CRD changed and no chart value or template changed; applying `crds/` is not needed.
- Upgrade the controller and the launcher (swiftletd) image together, as usual. A launcher pod created by this controller carries `KUBESWIFT_INTENT_SHA256`, and only a v0.18.2 swiftletd checks it. An older launcher image ignores it, so the digest check is lost, but nothing breaks.
- No running guest, sandbox or warm slot is restarted. Their intent ConfigMaps are already controller-owned. One that is mutable (created before v0.18.2) is replaced with an immutable copy only when a new launcher is built for it.
- An intent ConfigMap KubeSwift did not create now blocks its owner instead of being used:
  - a SwiftSandbox stays `Pending` with `IntentConfigMapConflict`;
  - a SwiftGuest stays `Pending` with the reason on `Resolved`;
  - a live migration's destination is refused.

  Delete the ConfigMap (named `<name>-runtime-intent`) to proceed.

### Security

- **Launcher intent integrity** (#827). Intent ConfigMaps for sandboxes, warm-pool slots and live-migration destinations are created `immutable` and controlled by their owner. One the owner does not control is never used or modified, and SwiftGuest no longer adopts or rewrites one. Sandbox and slot launcher pods carry the intent's SHA-256 in their pod spec (`KUBESWIFT_INTENT_SHA256`). swiftletd checks the exact bytes it parses against it, and refuses to start on a mismatch: annotation `kubeswift.io/launcher-intent-error`, sandbox reason `IntentMismatch`.

---

## [v0.18.1] — 2026-10-21

A patch release of SwiftGuest controller fixes:
- A guest can be snapshotted after a live migration, and live-migrated after a memory snapshot. Each used to wait forever or be rejected.
- A guest re-created under a deleted guest's name no longer reports that guest's VM as its own.
- Restoring or cloning a kernel-boot guest now fails with a reason, instead of hanging.

It also picks up two upstream certificate-verification fixes (Go and Rust TLS libraries).

### Upgrade

- No CRD changed and no chart value or template changed; applying `crds/` is not needed. No launcher pod is restarted by the upgrade, and none needs to be.
- On start, the controller removes snapshot and migration actions left on running launchers by operations that have ended (see #823 below). Only the pod's annotations change; no VM is touched or restarted. Guests that were migrated or snapshotted under an earlier version can then be snapshotted or migrated again.
- A SwiftGuest now treats only a pod it controls as its launcher. If a pod named like the guest exists and is not the guest's, the guest stays `Pending` and doesn't start (`PodScheduled=False`, reason `LauncherPodConflict`); it used to report that pod's state. Every launcher KubeSwift creates is controlled by its guest, live-migration destinations included, so this only affects a pod created by something else.
- A `cloneFromSnapshot` guest or SwiftRestore of a kernel-boot guest that is waiting at upgrade fails with the reason, instead of staying `Pending`.
- The Rust fix below is in the launcher (swiftletd). A running launcher keeps the swiftletd it started with until its guest or sandbox is restarted; new launchers get the fixed one.

### Security

- Every Go binary is built with Go 1.27.3 (builder image `golang:1.27-bookworm`, re-pinned by digest), and `go.mod` requires Go 1.26.10: GO-2026-6809, `crypto/x509` accepted certificates chaining through compromised intermediates that should be distrusted (fixed in Go 1.26.10 / 1.27.3).
- swiftletd uses `rustls-webpki` 0.103.16: RUSTSEC-2026-0382, certificate verification could accept distrusted intermediates. swiftletd verifies the Kubernetes API server's certificate with it. `webpki-root-certs` is updated to 1.0.10 (RUSTSEC-2026-0383) in `Cargo.lock`; it is not compiled into the Linux images.

### Fixed

- **Snapshot after a live migration** (#824). The snapshot and restore controllers looked for the launcher pod named like the guest. After a live migration the launcher is the renamed destination pod (`<guest>-mig-<id>`, in `status.podRef`). As a result:
  - a SwiftSnapshot of a migrated guest stayed `Pending` with `launcher pod for SwiftGuest <name> not yet present`;
  - an in-place SwiftRestore of a migrated guest deleted nothing and left the migrated VM running.

  Both now find the launcher the way the SwiftGuest controller does. The snapshot controller's pod watch now matches launchers by their guest label, so a migrated launcher's events reach its snapshots.
- **Live migration after a memory snapshot** (#823). The launcher (swiftletd) counts its snapshot or migration slot as busy while that slot's action annotation is set. It rejects both when a snapshot action and a migration action are set together and neither is running, and nothing cleared a finished action. So:
  - after a capture, the guest's next live migration failed with `concurrent action with snapshot rejected`, and the rejection overwrote the snapshot's status on the pod with `rejected`;
  - after a migration, the receive action left on the destination pod blocked the next capture the same way.

  Now:
  - a terminal SwiftSnapshot clears its capture action, and clears the resume queued behind an abandoned capture once it has run;
  - a completed SwiftMigration clears its receive action;
  - a capture waits for a SwiftMigration of the same guest that is still running (`waiting for SwiftMigration <name> …`), and removes a migration action no running migration owns;
  - a migration writing its action drops a snapshot action the launcher has finished.
- **A re-created guest reported its predecessor's VM** (#819, #821). A SwiftGuest deleted and re-created under the same name found the old guest's still-stopping launcher by name, and treated it as its own:
  - it reported `Running` with the old VM's IP, for as long as that pod took to stop;
  - it then went `Failed`, and only then created its own launcher;
  - a guest set `Stopped` would also delete such a pod.

  A pod the guest doesn't control is now never its launcher. The guest waits `Pending` with reason `PreviousLauncherStopping` while the old pod stops, then starts its own launcher.
- **Kernel-boot restore hung** (#818, #822). The restore launcher serves disk-boot guests only: it always mounts a root-disk volume and never the kernel. For a kernel-boot guest:
  - a `cloneFromSnapshot` clone sat `Pending` forever on a volume that is never created;
  - a SwiftRestore did the same, and in place it first stopped the running guest.

  The clone now fails with the reason on `Resolved`. The SwiftRestore fails with `KernelBootUnsupported` before it stamps or stops anything. Capturing a memory snapshot of a kernel-boot guest still works.

### Docs

- `config/samples/fast-path/`: the quickest path to a running SwiftGuest (a direct-kernel-boot microVM, about 5 s) and to a running SwiftSandbox (a warm-pool checkout, about half a second), each with a prepare step (#817).
- The GPU warm-pool samples' checkouts now set the pool's `network.mode`, so they take a warm slot instead of booting cold (#811).
- `docs/snapshots/`: a kernel-boot guest can be captured but not restored.
- ADOPTERS: Clastix (#816).

### Dependencies

- Go: `minio-go` v7.4.1, `external-snapshotter/client` v8.7.0, `oras-go` v2.6.3, `connect` v1.21.1, `golang.org/x/{net,crypto,term,text}`, and others (#814).
- Rust: `tokio` 1.53.3, `serde_json` 1.0.154 (#813); the swiftletd builder image is on Rust 1.99.1 (#812).
- CI: CodeQL action (#815).

---

## [v0.18.0] — 2026-10-18

Platform-controlled artifact verification, and sandbox fixes.

- **SwiftArtifactVerificationPolicy** (new cluster-scoped CRD). An
  administrator decides, per namespace and repository, which public keys and
  which signed claims the artifacts sandboxes mount must carry. A workload
  cannot choose, skip or weaken it, and a cache entry verified under one
  policy never satisfies another. Warm checkouts of prepared artifacts keep
  their millisecond claim-to-dispatch.
- **Sandboxes without `spec.network` start again.** Since v0.16.3 such a
  sandbox never started on a cluster with the webhook enabled (#768).
- **Warm slots boot about 3 s faster**: the guest's first DHCP request is
  answered (#780).
- A warm slot whose guest agent never answers is replaced (#781); update
  conflicts are no longer logged as errors (#758).

### Upgrade

- CRDs changed: the new cluster-scoped `swiftartifactverificationpolicies`;
  `swiftsandboxes` and `swiftartifactplacements` (artifact `claims` and
  `requirePlatformVerification`, policy references in status, a node's
  `requirements` in placement status). Apply `crds/` before `helm upgrade`.
  The controller's ClusterRole gains read access to the policies and write
  access to their status only. No chart values changed.
- Nothing changes until an administrator creates a policy: with none, every
  artifact behaves as in v0.17.
- Warm slots started before the upgrade cannot check policy records, so a
  checkout of an artifact a policy governs never goes to one: a required
  artifact boots cold, an optional one starts without it
  (`LauncherUnsupported`), until the pool has replaced those slots.
- **Behaviour change:** a warm slot that waits for its guest agent and has
  not got it 5 minutes after its launcher started is now deleted and
  replaced (Warning Event `SlotNotReady`), backing off up to an hour per
  pool. Set the new controller flag `--warm-slot-ready-timeout` (default
  `5m`, `0` disables) if slots legitimately take longer. Slots started
  before v0.16.4 are never replaced this way.
- Running sandboxes, warm slots and guests are not restarted by the upgrade.

### Added

- **SwiftArtifactVerificationPolicy** (#790; new cluster-scoped CRD, `savp`):
  an administrator's rule that, in the namespaces its selector matches,
  artifacts from the repositories it governs must carry a signature by one
  of its public keys with its signed claims (cosign annotations, read from
  the payload that key verified) before they are materialized. Which
  policies apply depends only on namespace labels and the artifact's
  repository; no workload field can choose, skip or weaken one, and every
  governing policy and the artifact's own `verifyKeySecretRef` must pass.
  `otherRepositories: Deny` refuses artifacts no policy governs;
  `digestPinning: Required` (default) refuses tags. Claim values are fixed,
  one of a set, the consumer's namespace, or supplied by the artifact
  (`claims`, `fromArtifact`). Verification is recorded per policy, key,
  claims, repository and digest, so a record never satisfies another policy
  and adding a key re-verifies nothing; warm checkouts check records on the
  node with no network or cryptography. An optional artifact that fails is
  skipped, never mounted. Placements verify under the same policies and
  prepare a node again when a policy change alters what it needs. Reasons
  `ArtifactPolicyDenied`, `ArtifactVerificationFailed`,
  `ArtifactClaimMismatch` (and `PolicyDenied`, `ClaimMismatch` for skipped
  artifacts and placements) with Warning Events; metric
  `kubeswift_artifact_policy_decisions_total{path,result}`.
  See `docs/sandbox/artifact-verification-policy.md`.
- `spec.artifacts[].requirePlatformVerification` refuses an artifact no
  policy governs.

### Fixed

- A SwiftSandbox created without `spec.network` never started when the
  webhook was enabled: finalizers were added with a full-object update that
  wrote `spec.network` back as `{}`, the API server defaulted it, and the
  webhook refused the "spec change". It hit native-GPU sandboxes (#768) and,
  since v0.16.3, every sandbox without `spec.network`. Every SwiftSandbox and
  SwiftSandboxPool finalizer is now added and removed with a metadata-only
  patch (#806).
- A warm slot whose guest agent never answered stayed in
  `status.warmingReplicas` forever, in place of a working slot; it is now
  replaced (#781, #808).
- A placement prepare pod built before every artifact was authorized
  reported the later artifacts "did not run" and backed off; they are now
  pending (#805).
- Write conflicts that the controller retries were logged as
  `Reconciler error` at error level; they are now a debug-level requeue, and
  placement status is written as a patch (#758, #807).

### Changed

- The launcher's dnsmasq answers the guest's first DHCP request instead of
  pinging the address and waiting up to 3 s (`--no-ping`; the bridge is the
  pod's own). Warm slot launcher start to guest agent ready went from about
  5.2 s to 2.1 s on a lab node (#780, #809).

---

## [v0.17.0] — 2026-10-17

Trusted checkout artifacts for warm SwiftSandbox slots: a sandbox can mark an
artifact optional and start without it, a pool's nodes can hold artifacts
before any checkout asks for them, the node artifact cache can be bounded,
and a warm checkout no longer waits on the registry to re-authorize an
artifact it already uses.

- **Optional artifacts.** An artifact marked `optional` that cannot be
  resolved, fetched or verified within its `fetchTimeout` is left out: the
  workload starts with nothing mounted at `mountPath`. Verification is never
  skipped, and required artifacts, the default, behave as in v0.16.
- **SwiftArtifactPlacement** (new CRD). Prepares digest-pinned artifacts on
  every node that runs a slot of a SwiftSandboxPool. A checkout of a prepared
  artifact needs no fetch: on a test cluster, the median claim-to-dispatch
  time of a node's first checkout of a small artifact went from 8 s (a fetch
  pod) to 2 ms.
- **Per-artifact status.** Each artifact reports its state (Resolved,
  Fetching, Dispatched, Mounted, Skipped, Failed) with Events and metrics.
- **Node artifact cache limits**, off by default.

Out of this release and still open: a cluster-scoped artifact verification
policy (#790) and exporting a guest directory as an artifact (#791).

### Upgrade

- CRDs changed: `swiftsandboxes` (optional artifacts, artifact status) and
  the new `swiftartifactplacements` (18 CRDs across 10 groups). Apply
  `crds/` before `helm upgrade`: Helm does not update CRDs. The controller's
  ClusterRole gains `swiftartifactplacements`.
- Running sandboxes and warm slots are not restarted. A warm slot started
  before the upgrade serves checkouts as before, optional artifacts included:
  the controller decides what a checkout mounts.
- New chart values `sandboxMaterialize.artifactCache.{maxBytes,maxPercent,
  minAge,evictLegacy}`; the defaults set no limit, so the node artifact cache
  behaves as in v0.16. Materializer containers and sandbox launchers gain a
  `sandbox-artifacts-use` hostPath beside the cache; running launchers are
  not restarted. Turn limits on only once no pre-v0.17 sandbox launcher runs
  (they take no use locks).
- Existing artifacts stay required and behave as in v0.16; nothing becomes
  optional unless its spec says so.

### Security

- rustls 0.23.46 in swiftletd and the Rust crates, for RUSTSEC-2026-0346,
  RUSTSEC-2026-0347, RUSTSEC-2026-0348 and RUSTSEC-2026-0349 (#800).

### Added

- **Optional artifacts** (#795): `spec.artifacts[].optional: true` marks an
  artifact the workload can run without, such as a cache. When it cannot be
  resolved, fetched or verified within `fetchTimeout` (default 10s, at most
  5m, counted from the sandbox's creation) the workload starts without it:
  nothing is mounted at `mountPath`, and the workload can tell by whether
  `mountPath` is a mount point. Verification is never skipped. A required
  artifact (the default, and every artifact from before) behaves exactly as
  in v0.16. A warm fetch that outlives the deadline keeps running (up to 10
  minutes) and fills the node cache for the next checkout.
- **SwiftArtifactPlacement** (new CRD, `sap`, #799): prepares digest-pinned OCI
  artifacts in the node cache of every node that runs a slot of a
  SwiftSandboxPool, so a checkout that mounts one needs no fetch. Each
  artifact is authorized with the placement's own credentials, fetched and
  verified by the same materializer as a checkout's fetch pod, and rechecked
  every 15 minutes; status reports each node and artifact and a `Prepared`
  condition. A checkout prefers a warm slot on a prepared node. Pools and
  slots are not changed. Metric `kubeswift_artifact_prepares_total{result}`.
- `status.artifacts[]` gains `state` (Resolved, Fetching, Dispatched,
  Mounted, Skipped, Failed), `reason`, `message` and `optional`. A required
  artifact that fails the sandbox reads Failed with the sandbox's reason.
  Warning Events `ArtifactSkipped` and `ArtifactVerificationFailed`, metric
  `kubeswift_sandbox_artifacts_total{path,optional,result,reason}`, and a
  pool condition `CheckoutArtifacts` (how many ready slots can mount
  artifacts at checkout).
- **Node artifact cache limits** (#797, off by default):
  `sandboxMaterialize.artifactCache.maxBytes` / `maxPercent` bound the node
  artifact cache, and the materializer evicts least recently used entries
  after it writes one. An entry a launcher is serving (it holds a use lock in
  the new `sandbox-artifacts-use` hostPath) or used within `minAge` (default
  10m) is never evicted. When entries in use keep the cache over the limit,
  the new entry is refused: a required artifact fails
  `ArtifactMaterializeFailed`, an optional one is skipped. Entries from
  before this release are counted but kept unless `evictLegacy: true`; older
  launchers take no use locks, so enable limits, and `evictLegacy`, only once
  no pre-v0.17 sandbox launcher runs. Metrics
  `kubeswift_sandbox_artifact_cache_bytes{node,kind}`,
  `kubeswift_sandbox_artifact_cache_evictions_total{node}`,
  `kubeswift_sandbox_artifact_cache_over_limit{node}`.

### Changed

- A warm checkout no longer waits for the registry when an artifact's
  authorization expires (#794). The controller keeps a digest reference's
  answer for `--artifact-authorization-ttl` (default 5m, at least 30s) per set
  of credentials and renews it in the background once it is half that old
  (`--artifact-authorization-refresh`, default 0.5), so a digest in steady
  use is renewed before it expires. A sandbox's registry requests (image,
  model, every artifact) now start together and are waited for together.
  New metrics: `kubeswift_registry_lookups_total{answer}`,
  `kubeswift_registry_requests_total{reason,outcome}`,
  `kubeswift_registry_request_seconds{reason}`.

- Dependencies: Debian base images refreshed and the swiftletd build image
  on Rust 1.99.0 (#782); tokio 1.53.2, libc 0.2.190, futures 0.3.34 (#783);
  prometheus client_golang 1.25.0, docker/cli 29.9.0, golang.org/x/sys
  0.49.0, golang.org/x/sync 0.24.0 (#784); CodeQL action 4.38.3 (#785).

### Docs

- `docs/sandbox/warm-pool.md`: optional artifacts, how a workload tells a
  mounted artifact from an absent one, preparing artifacts before checkout,
  and cache limits. `docs/crds.md` documents SwiftArtifactPlacement.

---

## [v0.16.5] — 2026-10-13

A patch release that hardens how sandbox artifacts are verified and pulled.

### Upgrade

- No CRD, chart values or template changes. Upgrading changes no running
  sandbox or warm slot.

### Security

- The artifact materializer read a cosign verify key twice: once for cosign
  and once to name the record of a successful verification. A mounted
  Secret can change between the two reads. It now reads the key once,
  verifies a private copy of those bytes, and names the record from the same
  bytes (#796).
- A pull Secret's docker config is reduced to its `auths` before the
  materializer and cosign read it: a `credsStore` or `credHelpers` it names
  is never run in the privileged materializer (#796).
- swiftletd refuses an artifact action whose repository fingerprint is not 64
  hex digits before using it in a path (#796).

---

## [v0.16.4] — 2026-10-12

A patch release that corrects when a SwiftSandboxPool slot counts as warm. A
slot used to be counted, and handed to a checkout, as soon as its launcher
container was running, while its microVM was still booting. A checkout in
those few seconds failed with `ExecFailed: GuestAgentUnreachable`. A slot is
now warm only once its guest agent answers.

### Upgrade

- A pool reports `Ready`, and counts a slot in `warmReplicas`, a few seconds
  later than on v0.16.3 (about 3.5 s per slot on the reference lab): it now
  waits for the guest to boot and its agent to answer. This is intended; the
  slots v0.16.3 reported in that interval could not take a checkout.
- Run the controller and the launcher (swiftletd) image of the same release.
  A slot created by this controller is warm only once its launcher reports
  the guest agent; an older launcher never does, so the slot stays in
  `warmingReplicas` and every checkout boots cold.
- Warm slots that exist at upgrade keep the previous rule and stay warm; they
  are not replaced.
- CRD changed: `swiftsandboxpools` (`status.warmingReplicas`). Apply `crds/`
  before the upgrade. No spec change, no chart values changed.

### Fixed

- A warm slot was handed to a checkout before its guest was ready (#777).
  The launcher container starts before the microVM boots, and the guest agent
  the workload is sent to listens about 3.5 s later (kernel boot including
  DHCP, the bridge's mounts, the agent). A checkout in that window failed with
  `ExecFailed: GuestAgentUnreachable`. Every newly created pool hit it, because
  it reported `Ready` at launcher start, and so did a refill slot checked out
  as soon as it appeared; a client that retries a failed sandbox after a
  backoff saw a first checkout take seconds instead of under two. The launcher
  of a warm slot now pings the guest agent over vsock and records
  `kubeswift.io/guest-agent-ready` on the slot pod when it answers. Only such
  slots count in `warmReplicas` and can be claimed. With no ready slot a
  checkout boots cold, as before (`PoolColdFallback`).
- A checkout skipped a ready slot, and booted cold, when the slot's launcher
  wrote to the slot pod while it was being claimed (the guest IP lands after
  the slot is ready). The claim now re-reads the slot and retries while it is
  still free (#777).

### Added

- `SwiftSandboxPool` `status.warmingReplicas`: slots that exist but cannot
  take a checkout yet (scheduling, materializing or booting). The pool message
  reads `N/M warm slots ready, K warming`.
- KVM regression test `test/sandbox/warm-pool-checkout.sh`
  (`make sandbox-warm-checkout-test`, part of `e2e-tests`) (#777, #779).

---

## [v0.16.3] — 2026-10-11

A patch release with two SwiftSandbox security fixes. Node caches of sandbox
images and models are bound to the repository that served them. A deleted
sandbox's NetworkPolicy now stays until its launcher has stopped, and deletion
follows a defined order: out of Service endpoints, a bounded drain, then the
microVM is stopped. A sandbox re-created under the same name no longer takes
over the previous one's launcher.

### Upgrade

- Rootfs and model entries cached before this release have no record of the
  repository they came from. The first sandbox per repository and cached image
  reads that image's layers from its registry once (a download, no
  unpacking); later ones use the cache as before. Expect the first start of
  each image on each node to take about as long as a pull.
- Deleting a running sandbox no longer leaves its workload running for the
  launcher pod's 30 s grace period, which ended `Failed`. A sandbox that
  exposes `network.ports` now drains for 5 s (`spec.termination.drainPeriod`)
  and one that does not stops at once; the launcher pod ends `Succeeded`
  (#774).
- The controller adds two finalizers: `kubeswift.io/sandbox-termination` on
  every SwiftSandbox and `kubeswift.io/launcher-isolation` on every sandbox
  launcher NetworkPolicy, including those that exist at upgrade. An older
  controller does not remove them. Before downgrading, remove them, or
  deleting those objects (and their namespaces) waits forever:
  `kubectl patch <object> --type=json -p '[{"op":"remove","path":"/metadata/finalizers"}]'`.
- CRD changed: `swiftsandboxes` (`spec.termination`). Apply `crds/` before
  the upgrade. No chart values changed.

### Security

- **A sandbox could boot, or mount as its model, a cached image its own
  repository never served** (#773). The rootfs cache
  (`/var/lib/kubeswift/sandbox-rootfs`) and the model cache
  (`/var/lib/kubeswift/sandbox-models`) are shared by every namespace on a node
  and keyed by digest, and a cache hit read no layer from the registry.
  Someone holding a copy of another tenant's manifest and config could host
  them in their own repository, resolve the same digest, and get that tenant's
  image from the node's cache. Every entry is now used for a repository only
  once that repository has served its content, as artifacts already were
  (#765). A repository that does not serve the layers fails the sandbox
  (`RootfsMaterializeFailed`, or the model init container).
- A deleted sandbox's NetworkPolicy is kept until its launcher pod has
  stopped (#774). It used to be deleted together with the sandbox while the
  launcher pod was still within its grace period.

### Fixed

- A SwiftSandbox re-created under the name of one whose launcher pod had not
  gone yet took that pod over: it reported the old workload's state, then
  failed or completed with it, and never started its own (#772). A sandbox
  now uses only a launcher pod it controls; it waits for a previous one to go
  (`Resolved=False`, `PreviousLauncherStopping`) and does not adopt a live pod
  that is not its own (`LauncherPodConflict`) (#775).

### Added

- **`spec.termination.drainPeriod`** on SwiftSandbox (#774): deleting a sandbox
  takes it out of Service endpoints, keeps the workload running for the
  drain, then stops the microVM. The `Terminating` condition reports each
  step (`Draining`, `Stopping`). Works for cold sandboxes and warm-pool
  checkouts alike.

### Changed

- A sandbox launcher's NetworkPolicy is created before its pod.

---

## [v0.16.2] — 2026-10-10

A patch release: guest kernels that no longer drop network packets, a
SwiftSandbox readiness path that reaches the pod in one write with an
optional fast first probe, and warm-pool checkouts that take OCI artifacts.

- **Guest kernels move to Linux 6.6.158** (#766, #767). Every published
  sandbox, gpu-sandbox and faas kernel so far carried Linux 6.6.44. Its
  virtio-net driver drops valid large (GSO) packets as "bad gso", and each
  drop stalls TCP into the guest by a retransmission timeout (about 200 ms).
  New artifacts, built from #767:

  | Artifact | Linux | Digest |
  |---|---|---|
  | `ghcr.io/kubeswift-io/kubeswift/kernels/sandbox:6.6.16` | 6.6.158 | `sha256:4305c3b3ba46c1a3a1c751a6976cbb7c9f0af443879a628d7fb55518ae93d633` |
  | `ghcr.io/kubeswift-io/kubeswift/kernels/gpu-sandbox:6.6.5` | 6.6.158 | `sha256:bb23afe7cb43cd0abe8d90733d7cfff6f9113e45758cdaccf893247409af1cb5` |
  | `ghcr.io/kubeswift-io/kubeswift/kernels/faas:6.6.4` | 6.6.158 | `sha256:27e88761b65c48af2c65423f4ef0bab323ad172470168c2a866f7be56e304a06` |

  The tag is the version of the KubeSwift artifact, not of Linux:
  `kernels/sandbox:6.6.16` carries Linux 6.6.158 (`uname -r` in the guest).
  In 600 test downloads into a sandbox on the new kernel, the guest dropped
  no frame; on 6.6.44 it dropped 98 in 240.
- **A SwiftSandbox's readiness reaches its launcher pod in one write** (#770).
  swiftletd writes the readiness probe's verdict to the pod's readiness gate
  itself, and a warm checkout makes no other pod write before it. Before,
  the claim, the workload, a "running" status, a readiness annotation and the
  controller's copy of it to the gate were separate pod writes. After each
  one the kubelet waits for its next relist (up to 1 s) before it recomputes
  `Ready` for the next, so the pod turned Ready 1 to 2 s after the workload.
  The readiness gate now reaches `Ready` in tens of milliseconds, with an
  occasional wait for one kubelet relist.
- **`spec.readinessStartup`** (new, opt-in): the readiness probe starts with
  the workload and is retried every `interval` until it first passes, so a
  workload ready in a fraction of a second is found ready then rather than
  at a whole-second probe time.
- **Warm-pool checkouts take `spec.artifacts`** (#765). A sandbox with OCI
  artifacts can claim an already-booted slot. The slot needs a kernel whose
  bridge has the `warm-mounts` feature: `kernels/sandbox:6.6.15` and
  `kernels/gpu-sandbox:6.6.4` or later, which includes the new 6.6.16 and
  6.6.5.

As evidence, not a guarantee: on a three-node lab cluster, a fast warm
workload (a Spin app answering about 400 ms after creation) was ready, with
its pod Ready, in under a second; how soon a Service routes to it also
depends on the workload's own start and on kube-proxy (see Upgrade).

**CRDs changed this release:** `swiftsandboxes.sandbox.kubeswift.io` gains
`spec.readinessStartup`. Apply `crds/` before upgrading the chart.

### Upgrade

```bash
kubectl apply -f charts/kubeswift/crds/        # from the v0.16.2 chart
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.16.2 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

If your values pin `*.image.tag`, move the pins to `v0.16.2`.

- **Kernels are not upgraded by the chart.** Point your SwiftKernels at the
  new artifacts. Changing `spec.ociRef.image` on an existing SwiftKernel
  pulls nothing by itself: delete its pull Jobs
  (`kubectl -n <ns> delete job -l kubeswift.io/swiftkernel=<name>`), or create
  a SwiftKernel under a new name. See "Moving to a new kernel artifact" in
  `docs/swiftkernel.md`.
- **Running sandboxes and warm slots keep the kernel they booted with**, and
  stay exposed to the packet drops until they are recreated. Recreate
  sandboxes; delete a pool's warm slot pods and it refills them on the new
  kernel.
- **GPU guest images:** NVIDIA kernel modules built for Linux 6.6.44 (the
  earlier gpu-sandbox artifacts) do not load on `gpu-sandbox:6.6.5`. Build
  them against the 6.6.158 kernel tree before moving GPU sandboxes.
- **New ValidatingAdmissionPolicy** `kubeswift-sandbox-launcher-status-gate`,
  rendered with the existing `launcherSAGate` (Kubernetes 1.30 or later).
  With it, sandbox launcher pods built by this release report readiness on
  their pod's readiness gate; each launcher's own Role gains `patch` on its
  own `pods/status`, which the policy limits to that one condition. Without
  the policy (gate off, or no VAP API), launchers keep reporting through
  annotations and nothing else changes.
- **Pods from before the upgrade keep the annotation path** until they are
  replaced; mixed pods are handled.
- **Downgrading the controller** while launcher pods built by this release
  run stalls their readiness: the older controller does not know the new
  reporting and sets their gate False. Recreate those sandboxes after a
  downgrade.
- **Turning `launcherSAGate` off** (or losing the ValidatingAdmissionPolicy
  API) after sandboxes were launched with it removes those launchers'
  `pods/status` grant, so their readiness stops updating. Recreate those
  sandboxes after turning the gate off.
- **kube-proxy is unchanged and needs no change.** kube-proxy's
  `minSyncPeriod` (default 1 s) spaces its syncs, so a workload that is ready
  within a second of its Service being created can wait up to that interval
  for routing. Lowering it is an operator tuning decision; KubeSwift does not
  require it and does not change it.
- **A registry that fails transiently no longer fails a sandbox** (#763): the
  sandbox stays `Pending` with reason `RegistryUnavailable` and retries; only
  a refusal fails it.
- **Artifact cache entries** published by an earlier release are repaired to
  read-only modes on their next use (#762), and each is re-read once to record
  its repository (#765).
- **From v0.16.0 or earlier:** read v0.16.1's Upgrade section first.

### Fixed

- **Sandbox guests dropped valid network packets** ("bad gso") on Linux
  6.6.44, stalling TCP receive (#766, #767). The kernels are pinned to Linux
  6.6.158 with a checked tarball hash; CI refuses Buildroot's frozen "latest
  LTS" and the affected 6.6.44/6.6.45. The published kernels no longer carry
  the builder's login and hostname.
- **A Service routed to a ready sandbox 1 to 2 s late** (#770), from the
  sequence of pod writes above.
- **One unresponsive registry could stop every SwiftSandbox from
  reconciling** (#763). Registry requests are bounded (dial 5 s, TLS 10 s,
  response headers 20 s) and run off the reconcile workers.
- **An unprivileged guest workload could not read a cached OCI-layout
  artifact** (#762): layer blobs were `0600 root`. Cached artifacts are now
  read-only for everyone.

### Added

- `spec.readinessStartup` on SwiftSandbox:
  - `interval`: default `100ms`, from `10ms` to `1s`.
  - `window`: default `30s`, from `1s` to `10m`.
  - Requires `spec.readinessProbe`.
  - The probe starts when the workload starts (`initialDelaySeconds` does not
    apply) and is retried every `interval`. Attempts never overlap, and one
    that hangs waits for `timeoutSeconds`.
  - Failures before the first pass are not reported and do not count toward
    `failureThreshold`. `successThreshold` still applies.
  - After the first pass, or once `window` has passed without one, the probe
    runs every `periodSeconds` with the usual thresholds, and the fast start
    never resumes.
  - Unset, nothing changes.
- Warm-pool checkout of `spec.artifacts` (#765), described above.
- `make sandbox-tcp-receive-test`: downloads into a SwiftSandbox from the same
  node and another node, and fails on any dropped guest frame (needs a KVM
  kernel node).

### Security

- The readiness verdict is written by swiftletd, never by the guest: the
  guest has no Kubernetes credentials and can only make the probe pass or
  fail.
- The verdict names the workload it belongs to (`workload <action id>:`); the
  controller counts it only for the sandbox the slot runs and clears a True
  that names another workload. Warm slots are single-use.
- `pods/status` patch is granted only to a launcher's own ServiceAccount, on
  its own pod, and only where the admission policy is installed. The policy
  denies any change to another condition (`Ready`, `ContainersReady`), the
  phase, container statuses, pod or host IPs, start time, QoS class, resize
  or resource claim statuses.

### Changed

- swiftletd no longer writes `exec-status=running` before a sandbox workload;
  only the final status is written (the controller never read the other).
- A warm checkout without Secrets puts the workload in the claim's own write.
- Go 1.26.9, `golang.org/x/net` v0.60.0, golang 1.27.2 base images (#764).

### Docs

- `docs/swiftkernel.md`: the Linux version next to each artifact tag, and
  how to move to a new kernel artifact.
- `docs/sandbox/overview.md`: `readinessStartup`, readiness reporting, and
  how kube-proxy affects Service routing.
- `docs/sandbox/gpu-sandboxes.md`: NVIDIA modules must match the kernel's
  Linux version.

### Known issues

- Recreating a cold SwiftSandbox under the same name while its previous
  launcher pod is still terminating may report the old pod's exit (observed
  once in testing, not yet reproduced).
- The gpu-sandbox kernel builds the virtio RNG driver as a module that is not
  shipped, so GPU sandboxes have no virtio-rng device (since its first
  release).
- A native-GPU SwiftSandbox without `spec.network` never starts (#768); set
  `network.mode` explicitly.
- Readiness reporting follow-ups (not regressions): after a liveness failure
  the readiness gate keeps its last value until the controller deletes the
  launcher; swiftletd's status writes have no request timeout of their own;
  the launcher status policy does not yet compare `status.observedGeneration`
  and `extendedResourceClaimStatus`.

---

## [v0.16.1] — 2026-10-07

A patch release: faster warm-pool checkout. No API, CRD or chart value
changes.

- **swiftletd watches its own launcher pod instead of reading it every 2 s**
  (#759). An action the controller writes on the pod (a warm-pool checkout's
  workload, a snapshot, a migration, an identity regeneration) starts as soon
  as the API server delivers it. Warm checkout, slot claimed to workload
  dispatched, on a three-node lab cluster over 50 runs: p50 903 → 49 ms, p95
  1911 → 78 ms.

**CRDs changed this release:** none. Applying `crds/` is harmless but not
needed.

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.16.1 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

If your values pin `*.image.tag` (`controllerManager`, `swiftletd` and the
rest), move the pins to `v0.16.1`; otherwise the upgrade keeps the v0.16.0
images.

- **From v0.16.0:** nothing else needs action. The chart's values and
  ClusterRoles are unchanged (one comment in each changed).
- **The per-pod launcher Role gains `watch` on the launcher's own pod.** The
  controller writes that Role, not the chart, and it already holds `watch` on
  pods, so it needs no new permission. It updates the Roles of existing
  launchers on their next reconcile.
- **Running launchers are not restarted** and keep v0.16.0's swiftletd, which
  reads its pod every 2 s. That includes warm slots booted before the upgrade:
  a pool's speedup arrives as those slots are checked out and replaced.
- **Version skew is safe both ways.** A v0.16.1 swiftletd whose Role lacks
  `watch` reads its pod every 2 s, as before, and logs
  `action_loop_watch_unavailable`.
- **From v0.15.x or earlier:** read v0.16.0's Upgrade section first.

### Changed

- **swiftletd's action loop watches its launcher pod** (#760).
  - It starts from a GET, which reads etcd, then opens a watch without a
    resourceVersion, so no resourceVersion can expire (410 Gone).
  - Snapshots are handed on in resourceVersion order. A watch is served from
    the API server's watch cache, which can lag etcd, so a reopened watch
    could otherwise hand back an older state and re-run a finished action.
  - The watch is replaced every 24 to 30 s as a resync, and after each
    finished action.
  - A watch counts as working only once it has delivered an event and stayed
    open for 5 s. A refused, failing, empty, silent or unreachable watch falls
    back to reading the pod every 2 s and retries the watch with a backoff of
    1 to 60 s.
  - Request rate per launcher: about one watch open per 24 to 30 s when
    healthy, down from one GET every 2 s.
- **The decision logic is unchanged.** It still decides from the whole
  current state, idempotent by action id. The mutual-rejection write
  (snapshot and migration both requested) is skipped when already present,
  and retried after 2 s when it fails.

### Security

- The new `watch` is on the launcher's own pod only (`resourceNames`), which
  Kubernetes allows only with the matching `metadata.name` field selector. No
  `list`.

### Docs

- `docs/sandbox/warm-pool.md` describes dispatch and the measurements.
- `docs/migration/phase-3a.md`: a migration cancel is dispatched when the
  watch delivers it, not within a 2 s poll.

---

## [v0.16.0] — 2026-10-05

Storage locations, and SwiftSandbox for real workloads.

**Storage locations** (#703). A cluster default, and per-namespace overrides,
for where snapshots go. A SwiftClusterStorageLocation (cluster-scoped, for the
admin) or a SwiftStorageLocation (namespaced, for the tenant) names an OCI
registry and a default VolumeSnapshotClass. The registry entry carries its
CA bundle, the name of the credentials Secret each namespace provides, and a
signing key. An `oci` SwiftSnapshot may now leave out `backend.oci` and take
the location. What it resolved is recorded in its status, so changing or
deleting a location never moves a snapshot already taken. The UI's new
Settings page (kubeswift-ui v0.13.0) manages them.

**SwiftSandbox** gains what a server, or a job that talks to an authenticated
service, needs (#729 to #733):
- named destinations under restricted egress;
- guest ports, ingress peers and labels for the launcher pod, so a Service can
  front a sandbox;
- readiness and liveness probes;
- Secrets as environment variables and as files, read by the launcher's own
  ServiceAccount and never written into a KubeSwift object;
- OCI artifacts (bundles, plugins, datasets, WebAssembly applications) pulled,
  verified and cached by the node, and mounted read-only;
- a warm-pool checkout that honours the whole sandbox, not just its image.

Secret files and artifacts need new sandbox kernels:
`kernels/sandbox:6.6.14` and `kernels/gpu-sandbox:6.6.3`, already published.

**Also fixed:**
- **Snapshots:**
  - an OCI artifact is deleted by its recorded digest, never by a tag that
    may name another snapshot's;
  - two snapshots on one tag are refused;
  - a snapshot's spec is immutable;
  - a failed transfer says why;
  - two snapshots of one guest no longer lose a capture.
- **Restores:** a full-state snapshot's disk is checked too, and the refusals
  give advice that works.
- **Migrations:**
  - every failure is a Warning event;
  - a live migration waits for a volume still attached to another node.
- **Kernels:** a kernel pulls from a private registry, and a deleted kernel's
  files leave its nodes.
- **Images:** an image pulled from a registry honours
  `importStorageClassName`.
- **Gateway and UI:** guest classes can be created from the UI, and roles
  written by an earlier release are reported and updated.

**CRDs changed this release:**
- **Two new kinds** in a new group, `storage.kubeswift.io`:
  `swiftclusterstoragelocations` and `swiftstoragelocations`.
- **Changed:**
  - `swiftsnapshots`: `backend.locationRef`, `status.location`, a spec
    immutability rule, and descriptions;
  - `swiftsnapshotschedules`: the template's `locationRef` and a `Reason`
    column;
  - `swiftsandboxes`: `network.egress.allow`, `network.ports`,
    `network.ingress`, `podMetadata`, the two probes, `secretFiles`,
    `artifacts`, and their status fields;
  - `swiftsandboxpools`: the network fields;
  - `swiftkernels` and `swiftimages`: descriptions only.

**Apply them before upgrading. The controller watches the two new kinds and
does not start without them.**

### Upgrade

```bash
kubectl apply -f charts/kubeswift/crds/
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.16.0 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

The chart's values are unchanged. Its templates add RBAC for the new kinds,
their validating webhooks, and the launcher ServiceAccount gate's new prefix
(below).

These may need action:

**Apply the CRDs first.** `helm upgrade` does not touch `crds/`. Without the two
storage-location kinds the controller cannot start its watches and exits.

**The UI moves to kubeswift-ui v0.13.0**, the chart's new `ui.image.tag`
default. Its Settings page and the Access tab's role updates need this
release's gateway. A values file that pins `ui.image.tag` keeps what it pins:
raise it to `v0.13.0` to get them.

**Every warm pool recycles its warm slots once.** A slot's profile now records
the slot's whole shape (cpu, memory, kernel, node selector, network, GPU, model
and the rest), not just its image, network and verification key. A slot made by
an earlier release carries the old profile, so the pool replaces it with a
fresh one, as it does after a pool edit. A pool with many warm GPU slots
releases and re-takes their GPUs.

**Sandbox launchers run as their own ServiceAccounts** (#746). Each sandbox
launcher pod, cold or warm slot, runs as `kubeswift-sandbox-launcher-<pod>`,
which the controller creates and owns. Before, every launcher in a namespace
shared one account.
- **Before upgrading:**
  - **RBAC.** The controller's ClusterRole gains `update` on `serviceaccounts`.
    The chart and the kustomize manifests carry it.
  - **The admission gate.** `launcherSAGate` refuses pods, token Secrets and
    TokenRequests for every name under that prefix, as for the shared names.
- **Running launchers** keep the shared account until they end. Guest
  launchers are unchanged.
- **Your own RBAC or audit rules:** anything matching on
  `kubeswift-sandbox-launcher` should expect the per-pod names.
- **A planted account blocks its sandbox.** An account of that form that
  KubeSwift did not create keeps its sandbox `Pending` (reason
  `LauncherAccountConflict`), and a pool `Degraded`.

**Secret files and OCI artifacts need the new sandbox kernels.**
- **Which:** `kernels/sandbox:6.6.14` and `kernels/gpu-sandbox:6.6.3`.
- **On an older kernel**, a sandbox asking for either fails as
  `KernelUnsupported` before it boots, instead of running without them.
  Everything else keeps working on the older kernels.
- **Changing an existing SwiftKernel's tag pulls nothing by itself.** Delete
  its pull Jobs afterwards:

  ```bash
  kubectl -n <namespace> delete job -l kubeswift.io/swiftkernel=<name>
  ```

Behaviour changes visible after the upgrade:

- **A SwiftSnapshot's spec is immutable** except `deletionPolicy` and `ttl`, and
  the CRD enforces it with the webhook off (#707). An edit to any other field
  of an existing snapshot is refused. Restore and clone read the backend from
  it, so an edit used to point them somewhere else.
- **Two `oci` SwiftSnapshots may not share a `repository:tag`** (#705). The
  second fails with `TagInUse`, naming the first.
  - **Schedules:** a template's `oci.tag` is dropped, each scheduled snapshot
    gets its own `<namespace>-<name>` tag, and the webhook refuses a template
    that sets one.
  - **Deletion** is by the digest recorded at push time. An artifact with no
    recorded digest is left in the registry and named in a `PurgeIncomplete`
    event, rather than deleted by a tag that may name another snapshot's.
- **Transfer Jobs keep each failed attempt's pod** (#752). Every snapshot-s3 and
  snapshot-oras Job runs with `restartPolicy: Never`, so a failing transfer
  shows one failed pod per attempt until the Job goes with its owner.
- **A failed S3 purge emits a `PurgeFailed` Warning event**, and keeps the
  snapshot's finalizer as before.
- **An in-place restore of a full-state (`includeDisk`) snapshot is refused**
  (`DiskDiverged`) when the guest was started again after the export (#755).
  Clone it into a new guest instead (`spec.cloneFromSnapshot`).
- **A second memory snapshot of a guest waits** (`Pending`, `CaptureInProgress`)
  while another is capturing (#754).
- **A live migration waits in `Validating`** (`AwaitingVolumeDetach`, up to
  5 minutes) while a volume of the guest is still attached to another node
  (#756).
- **Deleting a SwiftKernel removes its files from the nodes it was pulled to**
  (#722). The deletion waits while a running pod uses the kernel
  (`KernelInUse`).
- **SwiftImage `source.pvcClone` is refused** (#715). It was never implemented:
  every such image went `Failed`.
- **A sandbox's `env` refuses `valueFrom` sources other than `secretKeyRef`**
  (`InvalidEnv`). They used to be dropped, leaving the variable empty.

### Security

- **A Secret a sandbox reads reaches that sandbox's launcher only** (#746,
  #747, #750). RBAC is additive, so a grant on the shared launcher account was
  held by every launcher in the namespace.
  - Each launcher runs as its own ServiceAccount, and only that account is
    granted `get` on exactly the Secrets its sandbox references.
  - The values go from the API server to swiftletd to the guest, and never into
    the RuntimeIntent, an annotation, the sandbox's status or a log.
  - On a cold boot they sit on a memory-backed volume.
- **Roles written by an earlier release are brought up to date** (#741). v0.15.0
  removed `pods/exec` from the console capability (G9), but a role created
  before it kept granting exec into privileged launchers.
  - The gateway now reports such a role as outdated, naming the rules it
    grants and should not, or lacks.
  - `SyncRole` rewrites it.
  - Assigning a role updates it first and refuses if that fails.
  - All of it runs as the signed-in user: the gateway holds no RBAC-writing
    credential.
- **A restricted sandbox's allowlist cannot open the metadata endpoint** (#743).
  The allow rules come after the 169.254/16 DROP, and a CIDR inside it is
  refused.

### Added

- **Storage locations** (#703; #728, #734, #736, #738, #739, #740).
  `SwiftClusterStorageLocation` and `SwiftStorageLocation` share one spec:
  `default`, an `oci` registry (repository prefix, `insecure`, `caBundle`, the
  credentials Secret name or `anonymous`, a signing key, a cosign verify key)
  and an optional `csi` VolumeSnapshotClass.
  - **Status:** the controller sets `Valid` and `Ready` (`AmbiguousDefault`
    when a level has two defaults). It probes a cluster location's registry
    every 10 minutes (`Reachable`); a namespace's location is never probed.
  - **Resolution, once, before the guest is touched:** an `oci` snapshot
    without `backend.oci` resolves its registry from `backend.locationRef`,
    else the namespace's default, else the cluster's. A `csi-volume-snapshot`
    with no class resolves a class the same way.
  - **Where snapshots go:** under `<repository>/<namespace>/snapshots` for a
    cluster location and `<repository>/snapshots` for a namespace's, tagged
    `<name>-<uid8>`.
  - **What is recorded:** repository, tag, CA bundle and Secret names, in
    `status.location`, which every later step reads.
  - **Waiting:** a snapshot waits, `Pending`, with `NoStorageLocation`,
    `StorageLocationNotFound`, `StorageLocationInvalid`,
    `AmbiguousStorageLocation`, `RegistryCredentialsMissing` or
    `SigningKeyMissing`. Secrets are read only in the snapshot's own namespace.
    A schedule reports its waiting snapshot's reason in its own `Ready`
    condition and a new `Reason` column.
  - **CA bundles:** transfer Jobs trust the recorded bundle, plus the
    location's current one when they differ, so a CA rotated after the push
    still works.
  - **Gateway and CLI:** the gateway catalog lists both kinds. A new
    `manage-storage-locations` capability (in the predefined Admin role)
    writes them. `swiftctl snapshot create` and `schedule create` take
    `--backend oci --location NAME | cluster/NAME`.
- **SwiftSandbox egress allowlist** (#732, #743). Under restricted egress,
  `spec.network.egress.allow[]` adds Services (any namespace) or IPv4 CIDRs,
  optionally narrowed to TCP/UDP ports.
  - The controller resolves Services to their ClusterIPs when it creates the
    launcher. A missing, headless or IPv6-only one waits, naming it.
  - `status.network.egressAllowed` records what is enforced.
  - Pools re-resolve every pass, and replace a slot that allows an address a
    Service no longer has.
- **SwiftSandbox ports and pod metadata** (#729, #744).
  - `spec.network.ports` exposes named guest TCP ports on the launcher pod, and
    the sandbox's NetworkPolicy admits them from `spec.network.ingress.from`,
    or from anywhere.
  - `spec.podMetadata` adds labels and annotations, so a Service of yours
    selects the sandbox. KubeSwift's own keys and the pod-network annotations
    are refused.
- **SwiftSandbox probes** (#729, #745).
  - **Shape:** `spec.readinessProbe` and `spec.livenessProbe` are `httpGet` or
    `tcpSocket`, with the kubelet's thresholds and defaults.
  - **Where they run:** in swiftletd, against the guest's address.
  - **What they report:** a `WorkloadReady` condition, and a readiness gate on
    a launcher that exposes ports, so Service endpoints follow the workload.
  - **Liveness:** a failure fails the sandbox (`LivenessProbeFailed`).
- **SwiftSandbox Secrets** (#730; #747, #750).
  - `spec.env[].valueFrom.secretKeyRef`.
  - `spec.secretFiles` writes Secret keys into the guest as files (mode per
    item, entry, or 0400; 2 MiB in all), before the workload starts.
  - **A missing Secret or key** keeps the sandbox `Pending`
    (`SecretNotFound`, `SecretKeyNotFound`) unless the reference is optional.
  - **Both paths:** a cold boot and a warm-pool checkout.
- **SwiftSandbox OCI artifacts** (#731, #751). `spec.artifacts[]` pulls any OCI
  artifact on the node, by digest (`status.artifacts`), cosign-verified when a
  key is given.
  - **Cache:** `/var/lib/kubeswift/sandbox-artifacts`, shared by the node's
    sandboxes.
  - **In the guest:** mounted read-only over virtio-fs.
  - **Layouts:** `oci` (default) keeps the manifest exactly as pushed, as an
    OCI image layout; `unpacked` extracts its layers.
  - **Credentials:** the pull Secret never enters the guest, and
    `network: none` works.
  - **Warm pools:** a sandbox with artifacts boots cold.
- **Sandbox kernels 6.6.14 and gpu-sandbox 6.6.3.**
  - **What is new:** the bridge writes files and mounts artifact shares, and
    reports a failure with exit code 125.
  - **How swiftletd checks:** a `bridge-features` file beside the kernel lists
    what it supports, and swiftletd refuses a feature the kernel does not list.
- **The gateway catalog lists VolumeSnapshotClasses** (#712, #724), so the UI
  offers them in the snapshot dialog.
- **`SyncRole`**, and `outdated` / `outdated_reason` on `ListRoles` (#741).

### Fixed

- **Deleting an `oci` snapshot could delete another snapshot's artifact**
  (#705, #717, #718). It resolved the tag at deletion time. It now deletes by
  the recorded digest, and a second snapshot on a tag in use is refused.
- **An `s3` or `oci` snapshot with no destination** captured the guest and then
  failed on every reconcile (#706, #719). It now fails before capturing.
- **A SwiftSnapshot's backend could be edited after the capture** (#707, #720),
  pointing restores and clones at another registry or turning off the
  divergence check.
- **A SwiftKernel in a private registry could not be pulled** (#708, #721).
  `ociRef.pullSecret` reached only the oras image's pull, not the artifact's.
- **A deleted SwiftKernel left its files on every node** (#722, #723), and a
  later kernel of the same name found them.
- **An image pulled from a registry ignored `importStorageClassName`** (#714,
  #725), pinning its guests to the default StorageClass.
- **A failed SwiftImage import start looped on status errors** (#715, #726). Its
  condition reason carried the error text.
- **Creating or editing a SwiftGuestClass from the UI failed with NotFound**
  (#704, #716). The catalog called it namespaced.
- **A storage location could lose its `Reachable` condition** for up to
  10 minutes (#738).
- **A warm-pool checkout ran in a slot smaller than the sandbox asked for**
  (#733, #742), or on another node or kernel. Checkout now compares the whole
  shape and names every difference in its `PoolColdFallback` event.
- **A checkout whose inject failed after its claim never ran** (#747).
- **A failed transfer Job said only "backoff limit"** (#737, #752). The error
  is now in the snapshot's, restore's, clone's or image's message, for example
  an untrusted registry certificate.
- **A migration refused at validation recorded no event** (#694, #753).
- **Two memory snapshots of one guest started together lost a capture** (#735,
  #754). One failed at its deadline, after 10 minutes.
- **An in-place restore of a full-state snapshot skipped the divergence check**
  (#710, #755).
- **The `DiskDiverged` and CSI refusals recommended restores that cannot work**
  (#711, #755). The in-place disk rollback #711 asks for is still open.
- **A live migration right after a failed one could stall on the volume's
  attachment** (#692, #756).

### Changed

- `sigs.k8s.io/controller-runtime` 0.25.2 and Go minor/patch updates (#748,
  #749).
- Transfer Jobs run with `restartPolicy: Never` and
  `terminationMessagePolicy: FallbackToLogsOnError` (#752).

### Docs

- Four snapshot and image API descriptions corrected (#709, #713, #727).
- `docs/sandbox/overview.md` covers allowlists, ports, probes, Secrets, secret
  files and artifacts. `docs/sandbox/warm-pool.md` covers which fields a warm
  slot honours.
- The CSI snapshot troubleshooting rows, the full-state export rows, and the
  migration troubleshooting table cover the new waits and refusals.
- The SwiftKernel samples and docs point at the new sandbox kernels.

---

## [v0.15.1] — 2026-10-01

A patch release: four fixes found by a regression run of v0.15.0 on the three
lab clusters. That run found no regression in v0.15.0 itself. No new features.

- **A guest whose launcher has exited no longer rewrites its status every
  30 seconds.**
- **`swiftctl start` and the UI's Start bring back a guest that was shut down
  from inside.**
- **A storage block without `accessMode` is accepted.**
- **Deleting a namespace no longer floods the controller log.**

**CRDs changed this release:** `swiftguests`, `swiftguestclasses` and
`swiftguestpools`, in one validation rule (the storage rule below). Apply them
before upgrading. Without them, the old rule stays in force and nothing else is
affected.

### Upgrade

```bash
kubectl apply -f charts/kubeswift/crds/
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.15.1 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

- **From v0.15.0:** nothing else needs action. The chart's templates, values
  and RBAC are unchanged.
- **From v0.14.x:** read v0.15.0's Upgrade section first. In particular,
  `/metrics` becomes HTTPS and authorized by default. An upgrade that passes
  the saved values, as above, takes the new default unless the values set
  `controllerManager.metrics.secure`. `--reuse-values` keeps what the release
  had.

Two behaviour changes are visible, both toward what the documentation already
said:

- **A guest shut down from inside now reads `PodScheduled=False`**
  (`LauncherExited`), like one whose launcher failed. It used to read `True`,
  "Pod is scheduled and running".
- **`swiftctl start`, and the UI's Start, delete an exited launcher pod** so
  the controller creates a new one. A caller that may patch the guest but not
  list pods gets the old behaviour: the patch alone. The UI's Manage VMs
  capability already grants what is needed.

### Fixed

- **A guest whose launcher had exited rewrote its status about every 30 s**
  (#696).
  - **Seen with:** a failed or succeeded launcher pod that still existed, for
    example one the kubelet evicted.
  - **Cause, `EgressReady`:** the pod still carried swiftletd's
    `egress-cluster-reachable=true`. Each pass set `EgressReady` True from it,
    then the run-state clear set it back to False, moving its
    `lastTransitionTime`.
  - **Cause, `PodScheduled`:** for a guest shut down from inside, it flipped
    the same way.
  - **Effect:** about 110 status writes an hour per guest, and a transition
    time that meant nothing. The lab's two evicted CAPI guests churned like
    this.
  - Since v0.14.0.
- **`swiftctl start` did not start a guest that had shut down from inside**
  (#697).
  - With `runPolicy: Running` already set, it changed nothing, and it still
    printed "controller will recreate the pod". The UI's Start used the same
    code.
  - `start` now deletes the exited launcher pod, and the controller creates a
    new one.
  - It leaves alone a running launcher (that is `restart`) and a source
    launcher that handed its VM to a live migration.
- **A storage block without `accessMode` was refused** (#698).
  - The error was `spec.storage: Invalid value: "object": no such key:
    accessMode`.
  - **Cause:** the rule that rejects `ReadWriteMany` with `Filesystem`
    compared `accessMode` without checking it was set. CEL fails on an absent
    field rather than reading it as unset.
  - **Affected:** any guest, class or pool template whose `storage` set, for
    example, only `storageClassName`, unless it also set `volumeMode: Block`.
    One example is `test/migration/migration-test.sh --mode offline
    --storage-class …`.
  - What the rule rejects is unchanged. Since v0.13.
- **Deleting a namespace that held guests logged 10–30 reconciler errors**
  (#699).
  - Each was a create the API server refused because the namespace was being
    deleted: launcher pods, ServiceAccounts, RoleBindings, ConfigMaps and
    kernel pull Jobs.
  - The guest, sandbox, sandbox pool and kernel controllers now build nothing
    in a namespace being deleted.
  - Their deletion paths, which must still run there, are unchanged.

### Dependencies

- `k8s.io/api`, `apimachinery`, `client-go`, `dynamic-resource-allocation`,
  `apiextensions-apiserver` and `kubelet` 0.37.0 → 0.37.1 (#688).
- `github.com/go-openapi/jsonpointer` 1.0.2 and `go.etcd.io/etcd/client/pkg/v3`
  3.7.2, both indirect (#689).

### CI

- **gitleaks no longer flags the SSH key fingerprint that `git tag -v` prints**
  (#700).
  - The fingerprint is the hash of a public key. It was flagged because it
    follows the word "key".
  - The v0.15.0 release report quoted it, which failed the Secrets check on
    every branch.
  - The allowlist entry matches only that whole phrase at the end of a line.

### Docs

- `docs/swiftctl.md` said `start` deletes the existing pod in any case. It now
  describes what `start` does.
- `docs/swiftguest-reconcile.md` said a guest shut down from inside reads
  `PodScheduled=True`. It now says `False`.

## [v0.15.0] — 2026-09-28

A security release, with live-migration fixes found while validating it on
three lab clusters.

The UI's console, sandbox shell and sandbox logs no longer grant `pods/exec`
in the privileged launcher, which was root on every node running a VM (G9).
The controller's `/metrics` is HTTPS and authorized by default (G15). A
namespace can no longer delete, overwrite or boot another namespace's
snapshots on a node, a TokenRequest can no longer mint a launcher
ServiceAccount token, and every image's base is pinned by digest.

A live migration no longer deletes the only running copy of its guest when a
completed transfer outruns its timeout. A cancel stops the transfer
gracefully, frees the source for the next migration within seconds instead of
ten minutes, and leaves no send behind to run later. An in-place restore
resumes the snapshot, with its address, instead of booting the guest cold.

**Also fixed by the validation rounds:**
- A migration whose destination never becomes Ready says why.
- `runPolicy: Stopped` stops a running guest.
- A guest waits for a missing, importing or pulling image or kernel instead
  of reading `Failed`.
- A namespace holding a local snapshot finishes deleting.
- Warm pools free the GPU of a failed slot, boot GPU slots on `gpu-sandbox`,
  and never run a slot without its kernel.
- Guests report their pod IP next to the guest IP.

**CRDs changed this release**: `swiftsnapshots` (`status.guestSpec.primaryIP`,
and the local backend's `hostPath`, now derived), `swiftguests`
(`status.network.podIP`, `status.network.primaryIPScope`, and the printer
columns), `swiftsandboxes` (the same two fields, and its printer columns) and
description-only changes to `swiftsnapshotschedules`. Apply them before
upgrading. Without the new `swiftsnapshots` schema,
`status.guestSpec.primaryIP` is pruned, and a guest restored in place reports
no address until its next DHCP lease. Without the new `swiftguests` and
`swiftsandboxes` schemas, the two new fields are pruned.

### Upgrade

```bash
kubectl apply -f charts/kubeswift/crds/
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.15.0 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

Seven changes may need action:

**A local snapshot's directory is now derived, not chosen.**
`spec.backend.local.hostPath` must be omitted or be
`/var/lib/kubeswift/snapshots/<namespace>_<name>`; any other value fails the
snapshot before it captures (and is rejected at admission when the webhook is
on). Drop `hostPath` from local SwiftSnapshot manifests and from `swiftctl
snapshot create --hostpath`. A SwiftSnapshotSchedule template may no longer set
it, and `swiftctl schedule create --hostpath` is refused. With the webhook on,
an existing schedule whose template sets one must drop it before its next
edit; the controller already ignores it. Snapshots already captured are
unaffected: they keep the directory they were captured into.

**The UI's console, sandbox shell and sandbox logs no longer use the user's
`pods/exec`.** The user needs `create swiftguests/console`, `create
swiftsandboxes/exec` or `get swiftsandboxes/log` instead; the gateway runs the
exec as its own member credential. On an edge member and a self-federating hub
the chart updates `kubeswift-vm-reader` and adds the credential's grant and its
`kubeswift-gateway-exec-gate` policy (Kubernetes 1.30+; without
ValidatingAdmissionPolicy the grant is not made and the console refuses). A
member set up by hand from `config/samples/gateway/member-rbac.yaml` needs the
changed section 2 and the new section 4. Roles created in the UI's Access
editor keep `pods/exec` until updated, and their console refuses until then;
as a cluster admin on each member (it grants the new rules):

```sh
for r in $(kubectl get clusterroles -l kubeswift.io/role=true -o name); do
  kubectl get "$r" -o json | jq '
    if any(.rules[]; .resources == ["pods/exec"]) then
      .rules = [.rules[] | select(.resources != ["pods/exec"])] + [
        {apiGroups: ["swift.kubeswift.io"], resources: ["swiftguests/console"], verbs: ["create"]},
        {apiGroups: ["sandbox.kubeswift.io"], resources: ["swiftsandboxes/exec"], verbs: ["create"]},
        {apiGroups: ["sandbox.kubeswift.io"], resources: ["swiftsandboxes/log"], verbs: ["get"]}]
    else . end' | kubectl replace -f -
done
```

`swiftctl console` and `swiftctl sandbox exec` are unchanged: they exec with
the caller's own credentials.

**The controller's `/metrics` is HTTPS and authorized by default.**
`controllerManager.metrics.secure` (and the binary's `--metrics-secure`) now
defaults to `true`. A scraper needs `https`, a ServiceAccount token, and a
binding to the `kubeswift-metrics-reader` ClusterRole; without the binding it
gets `403` and the dashboards and alerts go quiet. Bind Prometheus with
`controllerManager.metrics.readers` (new) or `kubectl create clusterrolebinding
kubeswift-metrics-reader --clusterrole=kubeswift-metrics-reader
--serviceaccount=<ns>:<sa>`. The chart's ServiceMonitor and
`config/grafana/servicemonitor.yaml` scrape with https and Prometheus's token.
`secure: false` keeps plain HTTP. An upgrade with `--reuse-values` keeps the
setting it had; the command above, which re-applies only your own values,
takes the new default.

**`spec.runPolicy: Stopped` stops a running guest.** The controller used to
only keep a stopped guest's launcher from being recreated, so a guest set
Stopped with `kubectl` or from Git kept running, with no event, until someone
deleted its launcher pod; only `swiftctl stop` and the UI's Stop, which also
delete the pod, stopped it. The controller now deletes the launcher pod
itself, with its default grace period, so the guest shuts down over ACPI as
with `swiftctl stop`, and records a `Stopping` event on the guest. While a
migration, a restore or a snapshot capture of the guest is in flight it waits,
and records a `StopDeferred` event naming the operation. Any guest whose spec
says Stopped but that still runs stops on the upgrade. That includes a guest
whose GitOps manifest carries `runPolicy: Stopped` and that someone started by
hand: Flux or Argo CD put Stopped back in its spec, which used to leave it
running. To keep such a guest running, set `runPolicy: Running` in its
manifest before upgrading. To list the guests that will stop:

```sh
kubectl get swiftguests -A -o json | jq -r '.items[]
  | select(.spec.runPolicy == "Stopped" and .status.phase == "Running")
  | "\(.metadata.namespace)/\(.metadata.name)"'
```

**Snapshot cleanup pods now run in the controller's namespace.**
- The pod that removes a local snapshot's directory from its node used to
  run in the snapshot's namespace. It now runs in the controller's own
  namespace (`kubeswift-system` by default).
- That namespace must admit a hostPath pod: Pod Security `privileged`,
  which is the default when a namespace has no `pod-security.kubernetes.io`
  labels.
- If you enforce `baseline` or `restricted` there, the cleanup pod is
  refused. The snapshot then keeps its finalizer, and its namespace stays
  `Terminating`.
- To check: `kubectl get ns kubeswift-system --show-labels`.

**The controller's ClusterRole gains `list` on `events`.**
- The controller reads a destination pod's Warning events when a migration
  fails, so the failure can say why.
- The chart and `config/manager/controller-manager-rbac.yaml` add the
  permission. An install that manages the controller's RBAC by hand should
  add it.
- Without it, the message gives only the pod's status.

**A guest now waits for a reference that does not exist yet.** This covers
its SwiftImage, SwiftGuestClass, SwiftSeedProfile, SwiftKernel, and a data
disk's image or PVC.
- The guest stays `Pending` with `Resolved=False` "… not found: …". It is no
  longer marked `Failed`.
- A reference with a typo therefore shows as a guest stuck in `Pending`.
- Automation that watched for `Failed` to catch such a guest should check
  the `Resolved` condition instead.
- A `Failed` image or kernel still fails the guest, now with its own failure
  message and a `ResolutionFailed` event.

### Security

- **The Console capability was root on every node running a VM (G9).** The
  UI's console, sandbox shell and sandbox log view exec'd in the launcher as
  the user, so the capability, and the edge `kubeswift-vm-reader` role, granted
  `create pods/exec`. The launcher is privileged: a user could exec anything in
  it, not only the console bridge, and a role bound cluster-wide reached every
  pod in the cluster, kube-system included. The gateway now asks the member
  whether the user may open the console (`create swiftguests/console`) or the
  sandbox (`create swiftsandboxes/exec`, `get swiftsandboxes/log`), then
  resolves the launcher from the object's `status.podRef`, labelled as its
  own, and execs the bridge as its member credential. That credential holds
  `pods/exec`, and the `kubeswift-gateway-exec-gate` ValidatingAdmissionPolicy
  admits its exec only in a launcher container and only for the four bridge
  commands, whose only variable part is a runtime directory named after DNS
  names. Verified against a 1.35 API server: the gateway's commands pass, and
  an appended command, a path out of the runtime directory, a command
  substitution, another shell, another container and the default container are
  refused.

- **The controller served its metrics to anyone who could reach it (G15).**
  `/metrics` on port 8080 was plain HTTP with no authentication, and the
  metrics name every tenant's guests, images and namespaces. Serving them over
  HTTPS to authenticated, authorized callers was opt-in; it is now the default,
  for the chart and the binary (so the kustomize install too).

- **One namespace could delete, or read, another namespace's snapshots on a
  node.** A local snapshot was captured into whatever single directory under
  `/var/lib/kubeswift/snapshots/` its author named. swiftletd empties that
  directory before a capture and the cleanup Job removes it when the snapshot
  is deleted, so naming another tenant's directory destroyed that snapshot. The
  s3 and oci caches used `<namespace>-<name>`, which is ambiguous (namespace
  `team` + `a-db` and `team-a` + `db` share one), so two tenants' snapshots
  could overwrite each other. And a restore mounts the directory named by an
  annotation on the target SwiftGuest, which a tenant can set, so any snapshot
  directory on the node could be booted, memory and secrets included, in the
  tenant's own VM. Every snapshot is now captured into
  `<namespace>_<name>`: `_` occurs in neither a namespace nor an object name, so
  the directory is unique and names its namespace. The directory is recorded in
  `status.memorySnapshot.handle` when the capture begins, and restores, clones,
  uploads and cleanup read that record rather than the spec. A snapshot that
  never began capturing has nothing removed. A restore path must be a
  `<namespace>_` directory of the guest's own namespace, or, for a snapshot an
  earlier version captured, the recorded directory of a SwiftSnapshot in that
  namespace; otherwise the guest fails with the reason on `Resolved`, like a
  disallowed host path. One segment, not `<namespace>/<name>`: guests still
  running a v0.14.1 launcher accept only a single segment below the root.

- **A TokenRequest could mint a launcher ServiceAccount token.** The
  launcher-SA gate stopped pods and legacy token Secrets from obtaining the
  launcher credential, but `create serviceaccounts/token`, which the built-in
  `edit` and `admin` roles grant, minted one directly: a token that can patch
  the privileged launcher, which is node root. A third ValidatingAdmissionPolicy
  under the same `launcherSAGate` switch now refuses a TokenRequest for a
  launcher ServiceAccount unless the requester is the kubelet (group
  `system:nodes`, which mints the projected token every launcher pod mounts)
  or the controller. Verified against a real kube-apiserver (envtest 1.35): the
  kubelet and the controller get tokens, a tenant is refused for both launcher
  ServiceAccounts and still gets its own, and the existing pod and Secret gates
  hold. Impersonation and `pods/exec` into a launcher remain open;
  `docs/security-audit.md` says so.

- **Base images were pinned by tag only.** Every published image was built
  `FROM` a mutable tag (`debian:bookworm-slim`, `golang:1.27-bookworm`,
  `rust:1.98.0-bookworm`, `alpine:3.24`, distroless), so each build used
  whatever the upstream registry served that day, and the release then
  signed and attested it. swiftletd's base runs privileged on every node. All
  18 `FROM` lines are now `<image>:<tag>@sha256:<digest>`, and
  `hack/verify-base-image-pins.sh` fails CI on one that is not. New digests
  arrive through Dependabot's docker ecosystem, which updates tag and digest
  together, grouped into one PR so a rebuilt `debian:bookworm-slim` (the base
  of six images) is not six.

### Fixed

- **A cancelled or failed live migration's send could run later, against
  the deleted destination.** swiftletd leaves an action that arrives while
  another is running waiting, and takes it up when the running one finishes.
  A migration that ended before its source launcher got to its send left the
  send on the source pod. The launcher took it up minutes later (7.5 in the
  lab) and connected to the destination pod's old IP, where any pod that had
  taken the IP and listened on the migration port would have received the
  guest's memory. A cancel or a pre-cutover failure now takes the send off the
  source pod. Until the source launcher has taken a send up, the migration no
  longer reports `transferring guest state`: it reports `waiting for the source
  launcher to finish a previous send` while the launcher is busy. Its
  `transferProgress` no longer starts from the previous send's last estimate.

- **Cancelling a live migration mid-transfer force-deleted the destination at
  once.** The controller gives swiftletd 30 s to stop the receive before it
  force-deletes the destination pod, but it timed those 30 s from the
  destination pod's creation, and a migration is always further into its
  transfer than that. So every cancel skipped swiftletd, and the destination
  vanished without closing its connection: the source's send then hung until
  TCP gave up (about 16 minutes in the lab), and the guest could not be
  migrated again until it did. The 30 s now run from the cancel itself,
  recorded on the destination pod (`kubeswift.io/migration-cancel-issued-at`).
  A cancel's final status is also no longer overwritten by a later pass that
  reported "destination pod was never created".

- **An in-place restore of a running guest reported Ready and booted the guest
  cold.** The restore force-deletes the guest's launcher and waits for
  GuestRunning, but the guest still carried the replaced launcher's status,
  which said GuestRunning=True: the VM the snapshot left paused. The restore
  went straight to resume, and the replaced launcher's swiftletd, still alive
  for a moment and polling its pod by name, found the resume action on the new
  pod, resumed its own paused VM and reported it done. The restore was Ready
  in seconds and removed its annotations, so the new launcher read an intent
  with no restore in it and booted the guest from its disk, memory lost. The
  restore now waits for its own launcher: a restore-receive pod created after
  the restore started, which the guest's `status.podRef` names; it sends the
  resume action to that pod's UID only. swiftletd exits when its pod has been
  replaced by another of the same name, rather than act on it. Found by the
  kind e2e (local-roundtrip), which failed on it once the restore's address
  was fixed.

- **A guest restored in place reported no address** (a regression from #641
  in v0.14.0). A restore resumes the guest's memory, network configuration
  included, so the guest never asks DHCP for an address and the launcher's
  lease poller has none to report. Since #641 a new launcher clears the
  address the last one reported, so `status.network.primaryIP` stayed empty
  after every in-place restore until the guest renewed its lease, and anything
  that reaches the guest by it (`swiftctl ssh`, the nightly local-roundtrip
  e2e) could not. A capture now records the guest's address in
  `status.guestSpec.primaryIP`, and the restore launcher is created with it,
  as a migration destination is with its source's. A later lease still
  replaces it. A clone takes a lease of its own and is unchanged. Snapshots
  captured before this version have no recorded address, and restore as
  before.

- **A live migration whose destination pod never became Ready did not say
  why.** It failed `DstNeverReady` with only "destination pod … never reached
  Ready within 1m0s budget". In the lab the cause was the storage: Longhorn
  does not live-migrate a volume while one of its replicas is rebuilding, so
  it would not attach the volume to the target node, and only the pod's
  `FailedAttachVolume` event and
  Longhorn's attachment ticket said so. The failure message now says why the
  pod was not Ready:
  - **a volume not attached to the target node yet**, from its
    VolumeAttachment, with the driver's attach error once there is one.
    Kubernetes raises `FailedAttachVolume` only when the attach call times
    out, which in the lab came 34 s after the 60 s budget;
  - the scheduler's message for an unschedulable pod;
  - the containers that did not start and why (`ImagePullBackOff`,
    `CreateContainerConfigError`, a failed init container);
  - the pod's latest Warning events, such as `FailedAttachVolume` or
    `FailedMount`.

  Each message is cut at 300 characters. The same text is recorded as a
  `DestinationPodNeverReady` Warning event on the SwiftMigration. An offline
  migration that runs into `spec.timeout` waiting on its destination pod says
  the same in its `Timeout` message. To read the pod's events the controller's
  ClusterRole gains `list` on events, used uncached and for that one pod; with
  a role that lacks it, the message carries the pod's status alone. The 60 s
  budget and the `DstNeverReady` reason are unchanged.

- **A live-migrated guest pinned to its node went back to the source.** An
  offline migration moves a guest's `spec.nodeName` to the target along with
  the guest, but a live migration moved only the VM: a guest pinned with
  `spec.nodeName` stayed pinned to the source, and its next launcher (a
  restart, a crash under `RestartOnFailure`) started there, away from the node
  it had been migrated to. The live cutover now moves the pin to the target
  too. An unpinned guest stays unpinned. Found while fixing the migration
  test script for lab validation.

- **A live-migrated guest's launcher reported its status to the wrong
  object.** swiftletd patched the SwiftGuest named like its pod, but a live
  migration's destination pod, which becomes the guest's launcher, is named
  `<guest>-mig-<uid>`. Its reports that the VM stopped or failed went to a
  SwiftGuest that does not exist (`report_failed … not found`), so a migrated
  guest that later shut down or crashed was not marked so by its launcher.
  Launchers now carry the guest's name (`KUBESWIFT_GUEST_NAME`), and a
  migration's destination pod gets it even when its source pod predates this
  version. Launchers started before the upgrade keep the old behaviour until
  they are recreated.

- **After a cancelled or failed live migration, the guest could not be
  migrated again for 10 minutes.** Cloud Hypervisor v53 gives the source no
  failure signal, since a failed transfer resumes the guest there, so
  swiftletd waited out its 600 s action deadline even when the transfer had
  failed seconds in. A migration started meanwhile did not run until then.
  swiftletd now also watches the transfer's connection in the pod's socket
  table. Once that connection has been gone for 20 s and the guest still runs
  on the source, it reports the send failed. The deadline remains the
  backstop, and the watch never fails a send while the tables cannot be
  read. The progress estimate on the source pod now names its send
  (`kubeswift.io/migration-progress-estimate-id`), so a new migration no
  longer shows the previous send's last value.

- **A migration started right after a cancelled one to the same node failed
  at once.** The capacity check in Validating counts the pods already being
  deleted on the target node, as the scheduler does until they are gone, and
  the cancelled migration's destination pod was still terminating. In the lab
  a live migration created 0.7 s after the cancel failed with `insufficient
  CPU headroom: need 2, have 290m`, on a node with room for it once that pod
  was gone. A target that fits only once its terminating pods are gone is now
  waited for: the migration stays in Validating with phaseDetail `waiting for
  terminating pods on the target node to release resources` and `Compatible`
  `Unknown`, and fails with the same message if the node still does not fit
  after 2 minutes. A target that would not fit even without those pods fails
  at once, as before. The drain controller does not pick such a node until
  the pods are gone, and `swiftctl migrate --check` says why it does not fit.

- **A cancelled live migration could destroy the guest it migrated.**
  swiftletd ran each action on its action loop and waited for it, and a
  receive lasts the whole migration, so the destination saw a cancel only
  after its receive returned. A cancel written mid-transfer was therefore
  processed after the receive succeeded: it SIGKILLed the destination's Cloud
  Hypervisor, by then the only copy of the guest, since the source's exits
  after a successful send. The controller ignores a cancel once the migration
  is past its commit point, but the annotation it had already written stayed on
  the destination pod. The destination now refuses a cancel once its VM is
  Running, and writes no status for it.

- **swiftletd's action loop was held by every action it ran.** A migration
  cancel could never interrupt the receive it was meant to stop, so it took
  effect only through the controller's 30-second force-delete fallback. A long
  sandbox exec held up the pod's snapshot and migration actions. Each dispatch
  now runs on a thread of its own and the loop keeps polling: a cancel kills
  the receiving Cloud Hypervisor within a poll interval, and its
  `failed`/`cancelled` acknowledgement is not overwritten by the interrupted
  receive's own failure. The order actions ran in is kept. An action written
  while another runs in its namespace, or while snapshot, migration and
  identity actions (which all act on the same VM) run, waits and then runs,
  rather than being rejected, which a controller treats as failure. A sandbox
  exec runs independently. A cancel interrupts only a receive; during a send
  it waits, as before.

- **A finishing sandbox went back to `Materializing` before it completed.**
  The kubelet reports the launcher container's exit before it marks the pod
  `Succeeded` or `Failed`: it keeps the pod `Running` until it has finished
  stopping it. The controller took a `Running` pod whose launcher was not
  running for one still coming up, so a one-shot sandbox read `Running`, then
  `Materializing` for about 4 seconds in the lab, then `Completed`. The
  sandbox now keeps its phase until the pod is terminal, and the terminal pod
  still decides `Completed` or `Failed`.

- **A failed warm-pool slot kept its GPU, so the pool could not warm a
  replacement.** Nothing deleted a warm slot whose launcher pod had ended: the
  pool skipped it when counting its slots, and garbage collection removes slot
  pods only with their pool. The pool freed a slot's GPU only once its pod was
  gone, so a failed slot kept its GPU for good. In the lab, a single-GPU
  node's GPU stayed with a slot that had failed a day earlier ("Cannot open
  initramfs file", below). The pool now deletes a warm slot whose pod is
  `Failed` or `Succeeded`, with a `SlotEnded` event that gives the reason, and
  a slot pod in either phase no longer holds its GPU (the kubelet reports them
  only once the pod's containers have stopped). Both happen on every pass,
  before the kernel and image checks, so a `Degraded` pool (the lab's could
  not resolve its image under Docker Hub's pull limit) still returns the GPU,
  and warms a replacement once the image resolves. A slot pod that is running
  or terminating keeps its GPU. Failed slots left by earlier versions are
  deleted on the pool's first pass after the upgrade.
  - **The event now says why the pod failed.** The launcher writes no
    termination message, so the event read only "launcher pod failed". It
    now falls back to what the kubelet recorded: a failed init container, or
    the launcher's exit code and reason, for example `launcher exited 137
    (OOMKilled)`.
  - **A cold sandbox's `Failed` message** gets the same fallback.
  - **The launcher's log is not copied in.** It can hold the workload's
    output, which only `swiftsandboxes/log` may read.

- **A checked-out sandbox whose slot died stayed `Running`.** A sandbox that
  claims a warm slot learns its outcome from the exec status swiftletd writes
  on the slot pod, and the controller never looked at the pod itself. When the
  slot pod ended before that status was written, swiftletd went with it, and
  the sandbox stayed `Running` until `spec.timeout`, or for good without one.
  It now fails with reason `SlotEnded` and a message that names the pod, how
  it ended and the launcher's exit code and message. The pod is kept for its
  logs, as a cold sandbox's launcher is, and the pool returns a GPU slot's GPU
  on its next pass. A slot pod that is gone fails the sandbox with `SlotLost`,
  as before, and the message now names the pod. An exec status the workload
  did report still decides the outcome, so a checkout that completed before
  its slot pod ended is still `Completed`.

- **A warm GPU pool booted its slots on the base `sandbox` kernel.** That
  kernel has no `CONFIG_MODULES`, so a slot could not load the NVIDIA driver
  its image ships, which is what the `gpu-sandbox` kernel exists for. A
  standalone GPU sandbox with no `kernelProfileRef` gets `gpu-sandbox`, but the
  pool read only its own `kernelProfileRef`. A pool with `gpuProfileRef` now
  picks its kernel by the same rule as a sandbox, and an explicit
  `kernelProfileRef` still wins. Slots already warm keep the kernel they booted
  with; delete them and the pool warms replacements.

- **A sandbox whose SwiftKernel did not exist was launched anyway, and failed
  in the hypervisor.** The launcher mounts the kernel directory with
  `DirectoryOrCreate`, so when the namespace had no SwiftKernel of that name,
  or it had not finished pulling, the pod started on an empty directory and
  Cloud Hypervisor failed with "Cannot open initramfs file". The sandbox
  reported launcher exit 1, and nothing named the kernel. The controller now
  looks the SwiftKernel up before it creates a launcher pod, as the kernel-boot
  SwiftGuest path does. Until the kernel exists and is `Ready` (on the
  sandbox's node, when the sandbox is pinned to one), the sandbox stays
  `Pending` with no pod and `Resolved=False` with reason `KernelNotFound` or
  `KernelNotReady`, and is checked again every 10 seconds. A warm pool checks
  the kernel before it creates slots, and before a GPU pool allocates a slot's
  GPU: it reports `Degraded` with those reasons and creates none, where it used
  to create slots that failed and were replaced by more that failed the same
  way.

- **Making room for a shared base evicted the bases running guests used.**
  Eviction went strictly least recently used first, and could not tell a base
  that guests on the node were snapshotted from from one nothing used. dm-thin
  frees only blocks nothing else references, so deleting a base its guests
  share frees almost nothing, yet still costs the next guest of that image a
  full rebuild. An old base every running guest shared went first. The node
  now records which base device each guest's disk was snapshotted from, and
  eviction takes unshared bases first, keeping shared ones as the last resort;
  a build that still does not fit says how many of the bases it tried were
  shared. Guests created by an earlier version have no record and are not
  counted.

- **After an upgrade to v0.14.1, kernel-boot guests and sandboxes could not
  boot** (#658). v0.14.1 moved each kernel's directory on the nodes from
  `/var/lib/kubeswift/kernels/<namespace>-<name>` to `<namespace>/<name>`, but
  nothing pulled the kernel into the new one: a node counted as Ready once its
  pull Job had succeeded, and the Job from before the upgrade had. The
  SwiftKernel stayed `Ready`, guest and sandbox pods mounted the new
  directory, which the kubelet created empty, and the VM failed with `Cannot
  open initramfs file`. A pull Job's name now carries a hash of its node and
  of the directory it pulls into, so a node is Ready only once a pull into the
  current directory has succeeded. After the upgrade to v0.15.0 every kernel
  pulls again into `<namespace>/<name>` by itself and reports `Pulling` until
  it has, and the Jobs from before the upgrade are deleted once their
  replacements exist. The workaround, deleting those Jobs by hand, is no
  longer needed. The old `<namespace>-<name>` directories stay on the nodes:
  remove them by hand once no launcher started before v0.14.1 is still
  running. A kernel-boot SwiftGuest now waits for a pulling kernel instead of
  failing: a new guest stays `Pending`, and a running one keeps its phase. It
  used to be marked `Failed`, running or not, so while a kernel pulled (also
  after a node was newly labeled) a SwiftGuestPool could delete its running
  replicas to replace them. A SwiftSandbox does not check its kernel, so one
  started on a node before the pull reaches it still fails. The hash also
  stops two kernels in a namespace sharing a Job, as kernel `a-b` on node `c`
  and kernel `a` on node `b-c` did, one reading the other's pull as its own.
  Pull Jobs are now named `swiftkernel-pull-<name>-<node>-<hash>` and labeled
  `kubeswift.io/swiftkernel=<name>`.

- **A guest created with, or before, its SwiftImage read `Failed` until the
  import finished.** A SwiftImage that was not yet `Ready`, or did not exist
  yet, failed the guest's resolution. The guest went `Failed` while the image
  imported, then went on to boot once the image was `Ready`. A SwiftGuestPool
  deletes `Failed` replicas, so a pool created with its image churned through
  them.
  - **A guest now waits** for an image that is still importing or not yet
    created, as for a pulling kernel. A new guest stays `Pending`, a running
    guest keeps its phase, and a guest that already went `Failed` this way
    returns to `Pending`. It shows `Resolved=False` "SwiftImage not Ready" or
    "SwiftImage not found: …", and it is checked again every 10 seconds.
  - **Other missing references** are waited for the same way: the
    SwiftGuestClass, the SwiftSeedProfile, the SwiftKernel, and a data disk's
    image or PVC. A guest can be applied before, or in the same apply as,
    what it references.
  - **Only a `Failed` image or kernel fails the guest,** and the guest now
    says so. It shows `Resolved=False` "SwiftImage failed: <the image's
    failure message>" and gets a `ResolutionFailed` Warning event, where
    before it showed "SwiftImage not Ready" as if the import were still
    running.

  Found by lab validation of v0.15.0.

- **One failed import pod failed the SwiftImage for good.** The import Job
  retries a failed pod up to its backoff limit, but the controller marked the
  image `Failed` (`ImportFailed`) as soon as the first pod failed. `Failed` is
  final, so a transient failure (a download interrupted, a volume slow to
  attach) left the image failed even when a retry then succeeded, and its guests
  failed with it. The image now stays `Importing` until the Job itself fails.
  The size-measurement Job and the SwiftKernel pull Job had the same defect: one
  failed pull pod on one node failed the kernel. Delete and recreate an image
  or kernel that failed this way.

- **A namespace holding a local snapshot never finished deleting.** The
  snapshot's `kubeswift.io/snapshot-hostpath-cleanup` finalizer removes its
  directory on the capture node with a one-shot pod, which the controller
  created in the snapshot's own namespace. A namespace being deleted refuses
  new pods, so the controller retried forever (`create cleanup pod: pods
  "swift-snap-cleanup-<name>" is forbidden: unable to create new content in
  namespace <ns> because it is being terminated`) and the namespace stayed
  `Terminating`. This predates v0.15.0; lab validation found it on three
  clusters. The cleanup pod now runs in the controller's namespace
  (`POD_NAMESPACE`, `kubeswift-system` by default), which must admit a
  hostPath pod (Pod Security `privileged`), and the controller deletes it once
  it has succeeded or its snapshot is gone. The s3 and oci backends remove
  their capture-node copy the same way. Their purge Job reads the tenant's
  credentials Secret, so it still runs in the snapshot's namespace; when that
  namespace is being deleted and refuses the Job, the finalizer is dropped
  without the purge, and the controller logs the S3 prefix or OCI artifacts
  that may remain (a `PurgeSkipped` Warning event is attempted too, but the
  terminating namespace refuses it). Namespaces already stuck this way finish
  deleting after the upgrade, with no manual step.

- **Scheduled local snapshots overwrote each other.** Every snapshot of a
  schedule copied the template's `hostPath`, so each capture emptied the
  directory holding the previous snapshot, and pruning the oldest removed the
  directory all of them shared. The docs said not to schedule the local
  backend. Each scheduled snapshot now gets its own directory, and the
  controller drops a template `hostPath` that an existing schedule carries.

- **A live migration could delete the only running copy of the guest.** On a
  launcher whose earlier migration send had failed or been cancelled, a later
  send that completed let the source launcher exit before it wrote
  `migration-status: complete`: the earlier send had left the exit signal
  set. The controller, which took only the source's `complete` as the commit
  point, then saw no progress, and the migration's `spec.timeout` failed it as
  pre-cutover and deleted the destination pod, which ran the guest. The source
  launcher now waits for its own send's write, and the controller also takes
  the destination's report that the guest runs there (`migration-status:
  running`) as the commit point: past it, a timeout, a cancel, a deletion, a
  missing source pod or a source failure report no longer tears the
  destination down, and the migration cuts over. It first waits up to 30 s
  (phaseDetail `destination running; waiting for the source's report`) for
  a live source launcher's own report, which normally follows within
  seconds and carries the pause window (`observedTransferDuration`); a
  `SourceCompleteMissing` warning event marks a cutover without it. A
  migration past cutover whose guest already runs on the destination now
  completes instead of failing on a timeout that expired meanwhile. A
  migration's destination runs its source's launcher image, so the swiftletd
  half reaches a guest only once its launcher has been recreated on this
  version; the controller half protects every guest from the upgrade on.

### Changed

- **A guest reports its launcher pod's IP and where its own address can be
  reached (`status.network.podIP`, `status.network.primaryIPScope`).** Every
  nat launcher runs its own bridge (`br0`, 192.168.99.1/24) and hands out
  192.168.99.10–20, so nat guests routinely reported the same
  `status.network.primaryIP`, an address reachable only inside each guest's
  own launcher pod. `kubectl get swiftguest -A`, the UI, swiftctl and anything
  else keyed on it could not tell the guests apart, and nothing said the
  address was pod-local. `primaryIP` stays the guest's own address (`swiftctl
  ssh`, migration and restore read it). `podIP` is the IP of the launcher pod
  running the guest, where a nat guest's declared ports are reachable; it
  follows the guest to a new launcher and, at a live migration's cutover, to
  the destination pod, and is cleared with the rest of the run state.
  `primaryIPScope` is `Pod` for a nat address and `Network` for one on a
  multi-node NAD primary or an OVN-Kubernetes primary UDN. The `IP` column is
  now `Guest IP`, next to a new `Pod IP`; `-o wide` adds `IP Scope`.
  SwiftSandbox reports the same two fields (its scope is always `Pod`) and
  shows `Guest IP` and `Pod IP` too, `swiftctl describe` prints both, and the
  gateway's `Guest` message carries them as `pod_ip` and `primary_ip_scope`.

### Docs

- **Examples and docs describe v0.15.0.** The docs for the v0.15.0 changes now
  describe the new behaviour:
  - HTTPS, authorized metrics, in every scrape example;
  - the `Guest IP` and `Pod IP` columns;
  - `runPolicy: Stopped` stopping a running guest;
  - guests waiting for missing references;
  - GPU pools booting `gpu-sandbox`;
  - the migration cancel commit point.
- **Standalone manifests.** `config/dra-driver/dra-driver.yaml` and
  `config/daemonset/gpu-discovery.yaml` pin `v0.15.0`; they pinned v0.11.0 and
  a dev build. `make deploy`'s gpu-discovery tag substitution now matches any
  tag.
- **Sample fixes:**
  - `config/samples/model-a` failed to apply: its SwiftSeedProfile used the
    wrong API group.
  - The gateway member RBAC sample now says its console section needs
    ValidatingAdmissionPolicy (Kubernetes 1.30+).
- **Validation summary.** [`docs/validation/v0.15.0-release-validation.md`](docs/validation/v0.15.0-release-validation.md)
  summarises the seven lab validation rounds behind this release.

### CI

- **`test/migration/migration-test.sh` runs on a shared cluster.** It no
  longer fails to pick nodes on kubectl 1.32 (a negated jsonpath filter) or
  counts an untainted control plane as a worker; it creates its own guest
  class instead of expecting `default`, takes the SSH identity from
  `--identity` rather than a hard-coded key, and uncordons only the nodes it
  cordoned rather than every node. `--mode live` runs a live migration and
  checks that a tmpfs file and the guest's uptime survive it; `--source`,
  `--target`, `--guest-class`, `--storage-class` and `--no-cleanup` are new.
- **`test/migration/migration-test.sh` puts its guest on the source node.**
  It cordoned only the target, so on a cluster with a third schedulable node
  the scheduler could place the guest there, and the run failed with "guest
  landed on ..., expected ...". It now cordons every other schedulable node
  while the guest is created and uncordons them as soon as its launcher is
  scheduled, so the guest it migrates is an unpinned one, as most are.
- **`test/migration/migration-test.sh --mode live` waits for a healthy
  Longhorn volume.** It migrated as soon as the guest booted. Longhorn will
  not live-migrate a volume while one of its replicas is rebuilding, and a
  new volume rebuilds its replicas for minutes, so the run failed with
  `DstNeverReady`. It now waits for each of the guest's Longhorn volumes to
  be `healthy` first, for up to `LONGHORN_HEALTHY_WAIT_MIN` minutes
  (default 15). Volumes of other drivers are not checked.
- **The smoke test runs in `$NAMESPACE` and deletes only what it created.**
  `make smoke-test` with `NAMESPACE` set failed at once, because the samples
  it applies name `namespace: default`; it now drops that line. Objects it
  creates are labelled `kubeswift.io/smoke-test=<namespace>`; an object that
  already exists, such as a shared `ubuntu-noble` SwiftImage or the
  `default` SwiftGuestClass, is used as it is, and neither the run nor
  `make smoke-test-cleanup` changes or deletes it. Cleanup used to delete
  such objects by name.
- **The smoke test no longer warns `GuestRunning=` and `hypervisor=` on a
  healthy guest.** It read the GuestRunning condition and
  `status.runtime.hypervisor` the moment `phase=Running` landed, before
  either is written. It now waits up to 60 s for them.
- **`test/snapshot/local-clone-identity-test.sh` compares real MACs.** It
  read `/sys/class/net/eth0/address`, and Ubuntu Noble names its NIC `ens3`,
  so the MAC was `missing` on the source and both clones and the MAC check
  failed. It now reads the MAC of the interface holding the default route,
  else of the first interface other than `lo`.
- **`test/clonestrategy/clonestrategy-test.sh` passes on a full-copy CSI
  driver.** It failed unless snapshot cloning was at least 3x faster than
  copy, and Longhorn implements VolumeSnapshot + `dataSource` as a full copy,
  so it failed there although the snapshot path worked. The speedup is now
  printed with a note, and fails the test only with `--require-speedup [N]`
  (N defaults to 3). The test now checks that the image publishes a
  VolumeSnapshot clone seed and that each snapshot-strategy guest's root PVC
  is cloned from one, so a silent fall back to copy still fails it.
- **The smoke `gpu-alloc` scenario can pass.** Since v0.14.1 allocation takes
  only a VFIO-ready SwiftGPUNode whose Node exists and is not cordoned, so the
  scenario's `mock-gpu-node` was always refused (`NoCapacity`). The mock is
  now named after a real Node that has no GPU and no SwiftGPUNode, and is
  VFIO-ready. The test guest is `runPolicy: Stopped` and pinned to that Node:
  allocation does not depend on runPolicy, and a Stopped guest never gets a
  launcher, whose gpu-init would bind the mock's PCI address to vfio-pci on a
  host without the GPU. The scenario is skipped when no Node qualifies, or
  when another SwiftGuest in the cluster waits for a GPU and could be given
  the mock one.

---

## [v0.14.1] — 2026-09-24

A security and correctness release: the fixes from a full review of the
codebase (#647), and the v0.14.0 live-migration hang (#646). No new features.

Several routes from namespace-level access to node root are closed: an
annotation that mounted any node path into the privileged launcher, a snapshot
`hostPath` that deleted every namespace's snapshots on a node, an image import
that followed symlinks or qcow2 backing files out of the image, a vhost-user
socket path that attached a host disk, and a legacy token Secret that minted a
launcher ServiceAccount token. The gateway rejects member kubeconfigs that
would leak its own token, requires `email_verified` in OIDC mode, and audits
console and exec sessions.

Several fixes are about not losing data. Stopping, deleting or draining a guest
killed its VM instead of shutting it down, because swiftletd ignored SIGTERM. A
live migration could boot a second copy of a VM or destroy the only running
one. An in-place restore could resume old RAM over a newer disk. Deleting an S3
snapshot deleted its siblings, and deleting a SwiftGuestPool deleted every
replica's data disk.

**CRDs changed this release**: `swiftsnapshots` (`status.captureStartedAt`),
`swiftguestpools` (a rule rejecting `maxUnavailable` and `maxSurge` both 0, and
a minimum vhost-user queue size), `swiftguests` (the same minimum), plus
description-only changes to `swiftrestores`, `swiftmigrations` and
`swiftsnapshotschedules`. Apply them before upgrading. Without the new
`swiftsnapshots` schema, `captureStartedAt` is pruned and the capture deadline
silently keeps counting from the snapshot's creation.

### Upgrade

```bash
kubectl apply -f charts/kubeswift/crds/
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.14.1 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

Most of this release changes nothing you have to act on. These may:

- **Gateway: member kubeconfigs with file or plugin references are refused.** A
  member `Cluster` whose credential Secret uses `tokenFile`, `exec`, an
  auth-provider, or a client cert/key/CA *file path* goes unreachable. Use
  inline data instead (`token`, `client-certificate-data`,
  `certificate-authority-data`).
- **Gateway: a remote member needs `spec.prometheusEndpoint` for VM charts.**
  Prometheus auto-discovery now serves only the local cluster. Set a URL the
  hub can reach. The member's `PrometheusEndpointResolved` condition says when
  it is missing.
- **Gateway, OIDC: `email_verified=true` is required** when the username claim
  is `email` (the default). An IdP that does not send the claim needs it
  turned on, or a different username claim.
- **Gateway, `authMode: insecure`: browsers are accepted only from listed
  origins**, or same-origin through localhost or an IP address (a
  port-forward). A UI served under a DNS name must be listed in
  `gateway.corsAllowOrigin`. Authenticated modes are unchanged.
- **Stopping a guest now shuts it down.** A guest gets an ACPI power-off and has
  the pod's grace period to shut down, so a stop, delete or drain takes as long
  as the guest's shutdown. A guest that ignores ACPI is killed at the end of the
  grace period, as before.
- **Deleting a SwiftGuestPool keeps its replicas' PVCs.** Existing PVCs lose the
  pool's owner reference on the next reconcile. Delete them by hand when the
  data is no longer wanted.
- **An in-place memory restore over a diverged disk is refused** with reason
  `DiskDiverged`. This covers a guest that kept running after the capture or
  was relaunched since. Set `snapshot.kubeswift.io/accept-disk-divergence:
  "true"` on the SwiftRestore only if you know the disk is safe. Any restore
  onto an existing guest other than an in-place memory restore now fails with
  `OverwriteUnsupported` instead of reporting Ready with nothing restored.
- **Offline migrations now time out** at `spec.timeout`.
  `timeoutStrategy: ignore` disables that, for live and offline alike.
- **A SwiftGuestPool can no longer set both `maxUnavailable` and `maxSurge`
  to 0.** It could never roll out. An existing pool set that way reports a
  `RolloutBlocked` event until the strategy is changed.
- **Warm sandbox slots are recycled once** after the upgrade, because each slot
  now records the image, network mode and verification key it booted with.
- **Kernels move to `/var/lib/kubeswift/kernels/<namespace>/<name>`, but are
  not re-pulled there** (#658). This entry said they re-pull once; they do
  not. A kernel pulled before the upgrade stays `Ready` with the new directory
  empty, so kernel-boot guests and sandboxes started after the upgrade fail
  with `Cannot open initramfs file`. v0.15.0 re-pulls them by itself. On
  v0.14.1, re-pull each kernel by deleting its pull Jobs, for every kernel
  and node: `kubectl -n <ns> delete job swiftkernel-pull-<kernel>-<node>`.
  The old `<namespace>-<name>` directories are left on the nodes. Remove them
  once no launcher started before the upgrade is still running.
- **`gpu-init` refuses a GPU whose IOMMU group holds an unrelated device**, such
  as the node's NIC or NVMe controller, instead of taking that device from the
  host. It names the device.
- **The kustomize install (`make deploy`) needs Kubernetes 1.30+**, for the
  ValidatingAdmissionPolicy it now installs. The Helm chart is unchanged there:
  it installs the policy only where the API exists.
- **Controller probes.** The controller serves `/healthz` and `/readyz` on
  `:8081`, and the chart wires them up. `controllerManager.metrics.secure=true`
  serves `/metrics` over HTTPS to authorized scrapers only. It is off by
  default. Before turning it on, bind `kubeswift-metrics-reader` to your
  scraper.
- **A live migration already hung in `Resuming` (#646) stays hung** until its
  timeout. Its guest reads `GuestRunning=False` while running until its launcher
  next restarts.
- **kube-ovn guests now keep their address** through a stop and start. A
  running guest's address is recorded on the upgrade. A guest stopped while on
  v0.14.0 has none recorded, so it gets a new address when it next starts.

`ui.image.tag` stays at `v0.12.4`, still kubeswift-ui's latest release.

### Security

- **The privileged image-import Job ran whatever a mutable tag served.** The
  import, OCI-import and measure Jobs used `ubuntu:22.04` and `apt-get
  install`ed curl, qemu-utils and util-linux on every run, as root and (for
  Linux images) privileged, pulling from whatever the tag and the package
  mirror served that day. They now run the launcher image, which already
  carries those tools and is on every node that runs guests, the same way
  the root-disk clone Job does. CI's raw tool downloads (kind, trivy,
  kubeconform, kube-linter, gitleaks) are now checked against pinned sha256
  sums.

- **Gateway console and sandbox-exec sessions left no audit record.** The
  raw WebSocket routes bypass the Connect audit interceptor, so opening a
  console into a (privileged) launcher, or running a command in a sandbox,
  logged nothing naming who did it. Each session now logs `ws session opened`
  and `ws session closed` lines with the user, cluster, namespace, target,
  pod, duration and, for sandbox exec, the command (truncated at 512 bytes).

- **The controller's metrics can now be served to authorized scrapers
  only.** `/metrics` is plain HTTP to anyone who can reach the pod, and it
  names every tenant's guests, images and namespaces.
  `controllerManager.metrics.secure=true` (flag `--metrics-secure`) serves it
  over HTTPS and only to callers the API server authenticates (TokenReview)
  and authorizes to `get /metrics` (SubjectAccessReview). Bind the new
  `kubeswift-metrics-reader` ClusterRole to your scraper; the ServiceMonitor
  follows the setting. It is off by default because it changes how every
  scraper connects. The controller also gained `/healthz` and `/readyz`
  probes. Readiness waits for the webhook server when webhooks are enabled,
  since their `failurePolicy: Fail` made a Ready-but-not-serving pod fail
  every guarded write.

- **The kustomize install (`make deploy`, the local-cluster quickstart, e2e)
  lagged the Helm chart's security hardening.** Its controller ClusterRole
  still granted what the chart had removed (writes to `swiftgpuprofiles`,
  create/delete on `swiftgpunodes`, write verbs on `pods/log`). Its launcher
  reporter role carried extra `update` verbs. It never installed the sandbox
  reporter role or the launcher-ServiceAccount admission gate, and the
  controller Deployment had no securityContext. The controller RBAC and the
  admission gate are now generated from the chart templates by `make
  generate` (`hack/sync-kustomize.sh`), and CI fails if they drift. The
  Deployment gets the chart's non-root, read-only, no-capabilities context.
  `config/default` now includes a ValidatingAdmissionPolicy, which needs
  Kubernetes 1.30+.

- **swiftletd wiped whatever directory a snapshot capture named.** Before a
  capture, swiftletd empties the destination directory, and it took that
  path from the launcher pod's `snapshot-action-args` annotation without
  checking it. Every launcher mounts the node-wide
  `/var/lib/kubeswift/snapshots` read-write, so anyone who could patch a
  launcher pod could point a capture at that root and delete every
  namespace's snapshots on the node. swiftletd now accepts only
  `file:///var/lib/kubeswift/snapshots/<name>/`, with `<name>` a single safe
  segment, which is the rule the controller already applies.

- **A checked-out warm-pool sandbox ran with no ingress isolation.** A warm
  slot's deny-ingress NetworkPolicy selected the pod by its sandbox label, and
  checkout rewrites that label to the claiming sandbox's name. From the moment
  of checkout the policy matched nothing, and the workload accepted inbound
  traffic from the whole cluster. Slot pods now carry a stable slot-name label
  that the policy selects on. At checkout the slot's NetworkPolicy and intent
  ConfigMap move to the claiming sandbox, as its pod does, so they are removed
  with it instead of piling up until the pool is deleted.

- **A legacy token Secret could mint a launcher ServiceAccount token.** The
  launcher-SA admission gate stops a pod from naming a launcher ServiceAccount,
  but creating a `kubernetes.io/service-account-token` Secret annotated with
  that ServiceAccount still had the token controller mint a long-lived token
  for it, with no pod involved. That token can patch the privileged launcher,
  which is node root. Anyone who can create Secrets in the namespace (the
  built-in `edit` role) could do it. A second ValidatingAdmissionPolicy under
  the same `launcherSAGate` switch now rejects such Secrets unless the
  controller creates them. `docs/security-audit.md` no longer claims the
  escalation is closed. It lists the routes still open (TokenRequest,
  impersonation, and `pods/exec` into the launcher, all in `edit`/`admin`) and
  says to treat those roles as node-admin in launcher namespaces.

- **GPU passthrough could take a host NIC or disk away from the node.**
  `gpu-init` bound every non-bridge device in the GPU's IOMMU group to
  vfio-pci. On a board without ACS that group can also hold another card, such
  as the node's NIC or NVMe controller, which was then unbound from its host
  driver. The node lost its network or disk, and the device was handed to the
  guest. A peer is now bound only if it is another function of the same card,
  another GPU allocated to the guest, or already on vfio-pci. Any other device
  in the group makes `gpu-init` refuse before touching anything, naming the
  device.

- **Release signature checks accepted a signature from any branch.** The
  documented and CI `cosign verify` commands matched the signing workflow's
  identity with `…release-(stable|rc).yaml@.*`, so a signature produced by that
  workflow file on any ref, a branch included, verified as a release. Releases
  are only built from tag pushes, so the identity is now pinned to
  `@refs/tags/v.*` (anchored, with dots escaped) in the release and verify
  workflows and in `docs/releases.md`. CI's generated-code check now also
  covers `charts/kubeswift/crds`, the CRD copy operators actually install.

- **With `auth-mode=insecure`, any web page could drive the gateway.** There is
  no token in that mode, yet the Connect API answered every origin with
  `Access-Control-Allow-Origin: *`, mutating RPCs included. The WebSocket
  origin check also accepted any request whose Origin host matched its Host
  header, which a DNS-rebinding page satisfies. A page the operator visited
  could therefore delete VMs or open a console or sandbox shell. In insecure
  mode, browser requests to both the RPC and WebSocket surfaces are now
  accepted only from explicitly listed origins, or same-origin via localhost or
  an IP address (a port-forward). A same-origin DNS name must be listed in
  `gateway.corsAllowOrigin`. Authenticated modes are unchanged.

- **A vhost-user socket path could attach a host disk to the guest.** Cloud
  Hypervisor takes each device as one comma-separated `key=value` string, and
  swiftletd wrote the guest's vhost-user socket paths, virtiofs tags and
  generic-device `virtioId` into those strings unescaped. A socket such as
  `/srv/vm/x,path=/dev/sda` passes the host-path allowlist, yet made CH attach
  the node's `/dev/sda` to the guest. These values are now restricted to a safe
  character set by the SwiftGuest controller (the webhook is optional), the
  webhook and, as a last check before launch, swiftletd.

- **A pooled sandbox could run with the pool's network access and without
  its image verification.** Checking a SwiftSandbox out of a warm pool ignored
  the sandbox's own `network.mode`, `verifyKeySecretRef` and `image`. A
  `restricted` sandbox claiming a slot of an `open` pool got open egress, a
  sandbox that required a verified image ran the pool's image unverified, and
  slots warmed before a pool edit kept the old settings until claimed. Each
  warm slot now records the image, network mode and verification key it booted
  with. A sandbox claims only a slot that matches its own, and otherwise boots
  cold. The pool replaces warm slots booted under different settings, so
  existing warm slots are recycled once after upgrading.

- **The source node's migration private key was copied into the tenant
  namespace unnecessarily.** With live-migration mTLS enabled, Validating copied
  both participating nodes' identity Secrets — cert **and** private key — into
  the guest's namespace, but only the destination node's copy is ever mounted
  (by the destination pod's stunnel server). The source pod reads the per-guest
  Secret instead, so the source node's full identity in the tenant namespace was
  dead weight that widened exposure of a node-wide private key to anyone who can
  read Secrets there. Only the destination node's identity is copied now; the
  source node's identity is still required to exist (the per-guest copy fails if
  it is not provisioned). The destination node's identity copy is now reclaimed
  when the migration ends (at the terminal transition, and on mid-flight
  deletion), guarded so a copy another active migration in the namespace still
  needs is kept — previously these copies carried no owner and were never
  cleaned up, so a node private key sat in the tenant namespace indefinitely.

- **`swiftctl ssh` leaked the user's private key into logs.** The key was
  embedded in the pod-exec command, which the Kubernetes apiserver records in
  its audit log's request URI and which appears in `/proc/<pid>/cmdline` of the
  `sh` process for the whole session — readable by anyone with exec ("console")
  into the privileged launcher. The key is now streamed over the exec's stdin
  into a mode-0600 temp file (stdin content is not logged that way) and ssh runs
  `ssh -i <path>`, removing the file on exit via a trap. The guest's `primaryIP`
  (an unvalidated pod annotation) and the SSH user are now passed as quoted
  positional args instead of being spliced into the script, closing a shell
  injection through a hostile annotation.

- **A member kubeconfig could exfiltrate the gateway's own token or run code as
  the gateway.** A member `Cluster`'s credential Secret is supplied by whoever
  registers it, and the gateway loaded its kubeconfig with every field honoured,
  so one with `tokenFile: /var/run/secrets/.../token` and an attacker-controlled
  `server` made the gateway send its own ServiceAccount token to the attacker,
  and an `exec`/auth-provider plugin ran as the gateway process. The gateway now
  rejects a member kubeconfig that references gateway-local files or plugins
  (`tokenFile`, `exec`, auth-provider, client cert/key/CA file paths); inline
  credential data is unaffected.

- **OIDC mode did not require `email_verified`.** The default username claim is
  `email`, but the gateway never checked `email_verified`, so on an IdP that lets
  a user set or change their own email an attacker could claim a privileged
  operator's address and be impersonated as them on every federated member. The
  gateway now requires `email_verified=true` when the username claim is `email`,
  matching kube-apiserver's OIDC authenticator.

- **An unauthenticated request could OOM the gateway.** The Connect service
  handlers had no read-size cap, and Connect reads and decompresses a request
  message in full before the handler — and therefore before authentication —
  runs, so a single small gzip body could inflate to gigabytes and exhaust the
  gateway (chart memory limit 256Mi). Every Connect handler now caps the
  decompressed request at 4 MiB (`connect.WithReadMaxBytes`), and the raw
  WebSocket planes (`/console`, `/sandbox-exec`) cap a single inbound message at
  1 MiB (`SetReadLimit`), which gorilla otherwise leaves unbounded.

- **The controller no longer caches every Secret in the cluster.** The default
  cached client backs each typed read with an informer, so a single Secret read
  made controller-runtime watch and hold every Secret in the cluster in the
  controller's memory — seed data, migration mTLS keys, registry credentials and
  every unrelated tenant Secret — under the manager's 512Mi limit, an OOM risk
  on large clusters and a large exposure if the controller is compromised.
  Secrets are now read directly from the apiserver (no controller watches or
  owns them, so nothing relies on a cached Secret watch), which also removes
  read-after-write staleness for the seed and cert Secrets the controllers
  create and re-read.

- **Kernel artifacts collided across namespaces on a node.** The per-node
  kernel directory was `/var/lib/kubeswift/kernels/<namespace>-<name>`, and
  since both a namespace and a name can contain `-`, the join was ambiguous:
  namespace `team` + kernel `a-prod` and namespace `team-a` + kernel `prod`
  mapped to the same directory. One tenant's pull Job would then overwrite the
  other tenant's kernel and initramfs, which the victim's guests and sandboxes
  boot. The namespace and name are now separate path segments
  (`/var/lib/kubeswift/kernels/<namespace>/<name>`); neither can contain `/`, so
  the mapping is unambiguous. Existing kernels are not re-pulled into the new
  layout, although this entry said they were: see Upgrade (#658).

- **A virtio-fs sandbox could poison the node's shared rootfs cache.** The
  launcher container — which runs the untrusted guest — mounted the node rootfs
  cache (`/var/lib/kubeswift/sandbox-rootfs`) read-write. That cache is shared,
  keyed only by image digest, and reused as-is on a cache hit, and for a
  virtiofs sandbox virtiofsd shares whatever it can reach, so guest code that
  remounted the share or escaped its chroot to the lower layer could write into
  the cache and every later sandbox of that image on the node — in any namespace
  — would then boot the tampered rootfs, defeating cosign verify-before-boot.
  The launcher now mounts the cache read-only (the materialize init container
  keeps it read-write to populate it); block-mode rootfs was already opened
  `readonly=on` by Cloud Hypervisor. The read-only bind mount is authoritative —
  virtiofsd gets `EROFS` on any write regardless of its own flags.

- **A SwiftGuest annotation could mount an arbitrary node path into the
  privileged launcher.** Restore mode is selected by the
  `snapshot.kubeswift.io/active-restore` annotation, and
  `snapshot.kubeswift.io/restore-snapshot-path` was mounted into the privileged
  restore launcher as a hostPath verbatim. The controller host-path allowlist
  (`checkHostPaths`) validates `spec.filesystems[].source.hostPath` but never
  saw this annotation-sourced path, so a tenant who can patch their own
  SwiftGuest could set `active-restore` plus `restore-snapshot-path: /` and get
  the host root — or any node path — mounted into a privileged pod, i.e. node
  root. The restore snapshot path is now constrained to the snapshot base
  (`/var/lib/kubeswift/snapshots/`) plus one safe segment at the same controller
  chokepoint, matching the only values the SwiftRestore and cloneFromSnapshot
  controllers ever write (the snapshot's node-local dir). A guest carrying an
  out-of-bounds restore path now fails loudly instead of building the launcher.

- **A local-backend SwiftSnapshot could delete every namespace's snapshots on
  a node.** `spec.backend.local.hostPath` is mounted into a privileged Job and
  handed to `rm -rf` (cleanup) and swiftletd's `remove_dir_all` (capture), but
  the guard only checked the prefix and rejected `..`. The prefix itself
  (`/var/lib/kubeswift/snapshots/`) passed, so pointing a snapshot at the shared
  root and deleting it wiped every namespace's snapshots and s3/oci caches on
  the node; a segment like `*` or one carrying `;`/`$`/spaces passed too, and
  the cleanup Pod ran it through `sh -c` unquoted. The hostPath is now
  constrained to the prefix plus exactly one `[A-Za-z0-9._-]` segment (rejecting
  the shared root, globs, shell metacharacters and nested paths), enforced by
  the same validator in the webhook and — because `webhook.enabled` defaults to
  false — in the controller before any capture, and again before cleanup. The
  cleanup Pod no longer uses a shell: the path is passed as an argv operand to
  `rm`. The controller only ever generates `<ns>-<name>` names, so no legitimate
  snapshot is affected.

- **A SwiftImage import could reach data outside the image it named.** The
  import Job runs privileged (Linux images need a loop-mount to patch GRUB for
  the serial console), and it processed the tenant-supplied disk two ways that
  did not stay inside that disk. The GRUB patch mounted the image's partitions
  and rewrote `grub.cfg` with `sed`/`mv`; a symlink planted in the image (say
  `boot/grub/grub.cfg.tmp` → a host device, or `grub.cfg` itself → a host path)
  redirected that write out of the image, because the mount followed symlinks.
  And for a qcow2 source, `qemu-img convert` transparently follows a backing
  file or external data file named in the header, so an image referencing a
  host path or another tenant's file copied those bytes into the imported raw,
  where the booted guest could read them. Anyone able to create a SwiftImage in
  their own namespace could use either. The GRUB loop-mount now uses
  `nosymfollow,nodev,nosuid,noexec`, so the kernel refuses to follow any symlink
  on it (the patch of a real `grub.cfg` is unchanged; a redirected write fails
  closed and is skipped), and the qcow2 path now refuses any image whose header
  declares a backing or external data file before it converts. The launcher pod
  remains a node-level trust boundary by design; this closes two paths that let
  the *import* Job, not the launcher, act on data the operator never allow-listed.

### Fixed

- **A remote member's VM charts could show the hub's metrics.** Prometheus
  auto-discovery produced an in-cluster Service address
  (`prometheus-operated.monitoring.svc`) for every member. The hub cannot
  reach that address on a remote cluster. The query either failed, or the
  name resolved to the hub's own Prometheus, whose data was then charted as
  the member's. Discovery now serves only the local cluster (`spec.local`).
  A remote member needs `spec.prometheusEndpoint` set to a URL the hub can
  reach, and its `PrometheusEndpointResolved` condition says so. The docs'
  and sample's `*.svc` example for a remote member is replaced.

- **A shared base could be evicted while a guest was being created from
  it.** Creating a shared-base guest's disk checked that the base was ready
  and then snapshotted it, without holding the base's lock. A build of
  another image could evict the base in between, failing the guest's first
  attempt. The base's lock is now held until the snapshot exists, and
  eviction skips a locked base.

- **QEMU vCPU pinning was skipped for the large GPU guests it exists for.**
  QEMU answers QMP only after hugepage preallocation and VFIO DMA mapping,
  which for a guest with hundreds of GiB of RAM takes minutes. swiftletd
  queried it once with a 5 s timeout, logged a warning and never retried, so
  the guest ran unpinned. Pins were also applied to the controller's chosen
  CPUs as given. Under the kubelet's static CPU Manager those are often
  outside the pod's cpuset, which the kernel rejects, and pinning stopped at
  the first rejection. Pinning now runs on its own thread, waiting up to 15
  minutes for QMP. Pins outside the pod's cpuset move to free allowed CPUs,
  on the same NUMA node when possible, and every pin is attempted.

- **Building a shared base could evict other bases for nothing, or overfill
  the pool.** Making room for a new base asked the pool for the image's full
  raw size, although only its non-zero blocks are written. A 10 GiB image
  holding 1.5 GiB of data demanded 10 GiB free and evicted cached bases to
  get it. The requirement is now the pool blocks the image file's data
  extents touch, an upper bound on what the write allocates. The free-space
  check was also not reserved. Two builds of different images could each see
  room, both write, and together fill the pool, which stalls and then fails
  every guest on the node. A build now reserves its space in the node
  registry, other builds don't count it as free, and it is released when the
  write finishes (or lapses after six hours if the build died).

- **The gateway probed slow member clusters about once a second, forever.**
  Every Cluster update re-probed the member, and every probe wrote
  `status.lastConnected`, which is itself an update. The loop stopped only
  when two probes finished within the same second, which never happened for
  a member more than about a second away. Each iteration cost roughly ten
  member API calls, a hub status write, and a WatchClusters event to every
  UI. Status-only updates no longer trigger a probe. Instead every member is
  re-probed every two minutes, which also keeps Ready/Reachable current for
  members whose loop used to end at once.

- **Rebuilding an unfinished shared base could leak its thin device.** A base
  whose population never finished is thrown away and rebuilt under the same
  id. Failures to unmap or delete the old device were ignored. If it was
  still busy, `create_thin` then found the id in the pool, and the
  "registry fell behind" recovery forgot the id. That left the old device,
  up to the image's full size, in the pool with nothing naming it. The
  rebuild now stops on such a failure and retries on the next attempt.

- **A checked-out sandbox's workload output could vanish from its logs.**
  swiftletd appended the output of a workload run in a claimed warm slot to
  the console log. Cloud Hypervisor writes that file at its own offset (it
  does not open it for append), so the next console line overwrote the
  appended output. The output now goes to `workload.log` in the run
  directory. `swiftctl sandbox logs` and the gateway print it after the
  console, and follow both files.

- **A successful live migration could be reported as failed on some Cloud
  Hypervisor builds.** swiftletd picks between CH v52's blocking
  send-migration and v53's non-blocking one from the CH version. It read
  git-describe or dirty builds (`v53.0-3-gabc1234`, `v53.0-dirty`) as
  unparseable and assumed v52. On v53 it then saw the guest still running
  right after the send was accepted and wrote `migration-status: failed`,
  while the migration completed in the background. The version's minor
  component is now read up to its first non-digit, and a failed probe is
  retried before the v52 assumption is used.

- **A guest could grow swiftletd's memory, or stall it, through the vsock
  agent reply.** swiftletd read the in-guest agent's reply (identity
  regeneration, warm-slot exec) until a newline, with no size limit and a
  timeout that restarted on every read. A guest that never ended its reply
  grew swiftletd's memory without bound, and one that sent a byte at a time
  held the action loop indefinitely. Replies are now capped at 16 MiB, and
  the timeout covers the whole reply.

- **A vhost-user queue size below 1 kept the launcher from starting.**
  `vhostUserDevices[].queueSizes` is signed in the API but read as unsigned by
  swiftletd, so a negative entry made the whole runtime intent unreadable and
  the launcher exited before it could report why. The CRD now requires each
  size to be at least 1, and the controller refuses such a guest (covering
  objects written before the schema change).

- **Long SwiftSnapshot, SwiftRestore, SwiftGuest or SwiftImage names broke
  their Jobs.** Derived Job names (`<snapshot>-s3-upload`, `-oci-push`,
  `-oci-disk-<disk>`, `<restore>-oci-download`, `swiftguest-rootclone-<guest>`,
  `<guest>-datafill-<disk>` and others) and name-bearing labels could exceed
  the 63-character limit Kubernetes puts on Job names and label values, so
  every Job create failed. A snapshot then failed later with a misleading
  "capture deadline exceeded", and a restore sat Pending. Names over the
  limit are now shortened with a hash of the full name, which keeps them
  deterministic and distinct. Names that already fit are unchanged.

- **An OCI snapshot could go Ready without the digest every restore needs.**
  The manifest digest of a pushed memory or disk artifact was read,
  best-effort, from the push pod's termination message. When that wasn't
  readable (the pod's status trailing the Job's in the cache, or the pod
  gone), the snapshot still went Ready with an empty digest, and every restore
  and clone of it was then refused. The controller now waits for the report
  and fails the snapshot, naming why, if it is still missing two minutes
  after the push completed. The report is also taken only from a Succeeded
  pod the Job controls. Any pod labelled `job-name: <job>` used to be able to
  supply it, and with it the digest a restore would pull.

- **A failed root-disk clone was never reported.** Every error from
  preparing a disk-boot guest's root disk, including a clone or download Job
  that had failed for good, was dropped on requeue. The guest sat in
  Scheduling with nothing naming the cause. `StorageReady` is now False with
  reason `RootDiskCloning` while the disk is being prepared, or
  `RootDiskCloneFailed` with the Job's failure message when retrying won't
  help. A storage pre-flight failure already on the condition takes
  precedence.

- **The SwiftGuest controller sent a status patch on every reconcile.** Its
  "nothing changed" check compared the stored status with a pointer, which
  never matched. With the optimistic lock added in this release, a stale
  cached read turned that no-op patch into a conflict and an extra reconcile.
  An unchanged status is no longer patched.

- **A stopped guest kept its last run's pid, console socket and interface
  addresses.** Clearing the run state when a launcher goes away dropped the
  conditions and the primary IP but left `status.runtime.pid`,
  `status.console`, `status.network.interfaces`, `status.network.ready` and
  `status.network.egress`, so `swiftctl describe` showed a process, a serial
  socket and network state that no longer existed. They are now cleared as
  well. `status.runtime.hypervisor` is kept,
  since it describes the guest rather than the run.

- **A stopping guest could briefly get a new launcher.** If its launcher
  finished terminating between the controller's stop check and its launcher
  lookup in the same pass, the controller created a fresh launcher, which
  exited at once. It now waits for the next pass, which records the guest
  Stopped.

- **A sandbox pool could delete a slot a checkout had just claimed.**
  Scale-down, stale-slot recycling and pool deletion delete warm slots from a
  list read earlier. A checkout that claimed one of those slots in between
  lost it, and the sandbox failed with `SlotLost`. The pool now deletes a warm
  slot only if it is unchanged since it was read.

- **Deleting a SwiftGuestPool deleted every replica's data disk.** PVCs from
  `volumeClaimTemplates` had the pool as their controller owner, so garbage
  collection removed them with the pool. The pool guide says they survive
  pool deletion and are cleaned up by hand. They now carry no owner
  reference, and existing PVCs have the pool's reference removed on the next
  reconcile. A replica also adopted any existing PVC with its name, and names
  can collide across pools (template `data-web` in pool `x`, template `data`
  in pool `web-x`), so two pools' replicas could share one disk. A PVC is now
  reused only if its `swift.kubeswift.io/pool` label names the pool. The docs
  also had the PVC name order backwards: it is
  `<template-name>-<pool-name>-<index>`.

- **A live migration could boot a second copy of the VM, or hang in
  Resuming.** After a successful send, the source Cloud Hypervisor exits and,
  with plaintext transport, the source launcher pod exits 0. Until cutover
  moved the guest to the destination pod, the SwiftGuest controller read that
  exit as a guest shutdown. With `runPolicy: Always` it deleted the launcher
  and started a new one, a second VM on the same disk as the migrated one.
  With any run policy it marked the guest Stopped and cleared the
  `GuestRunning=True` that the destination had written once, so the
  migration waited in Resuming until `spec.timeout`. A launcher that has
  reported `migration-status: complete` is now left alone. Separately,
  deleting a live SwiftMigration after the source reported complete kept the
  destination pod but never cut over to it. The VM ran in a pod nothing
  tracked while the guest pointed at the exited source. Such a deletion now
  finishes the cutover before the object goes.

- **The one-live-migration-per-source-node admission check ignored `mode:
  auto` peers.** It compared `spec.mode` only, so a migration created as `auto`
  (the default for `swiftctl` and node drain) that had gone live was never
  counted, and an explicit live migration from the same node was admitted
  alongside it. Peers are now compared by the mode they resolved to. An `auto`
  migration is still not checked when it is admitted, since its mode is not
  known yet.

- **A native GPU could be allocated on a node its workload could never run
  on.** The allocator took the first SwiftGPUNode with enough free GPUs. It did
  not check `vfioReady` (which the API docs said it did) or the discovery
  phase, whether the Kubernetes Node was cordoned or gone, a SwiftGuest's
  `spec.nodeName`, or a sandbox's `nodeSelector` and kernel-node requirement.
  The launcher is pinned to the GPU's node, so it sat Pending (or failed
  gpu-init) holding GPUs another node could have supplied. New allocations now
  skip such nodes. An allocation a workload already holds is left where it is.

- **GPU discovery could erase an allocation and let a GPU be handed out
  twice.** Each discovery cycle read the SwiftGPUNode, merged in the hardware
  it found, and patched status without a `resourceVersion`. `status.gpus` is an
  atomic list, so when the list changed (a driver rebind, for instance), the
  patch resent all of it from the earlier read. An allocation the controller
  made in between was reverted to free. Discovery's status write is now
  optimistically locked and, on a conflict, re-reads and re-merges.

- **The legacy seed-ConfigMap cleanup could delete a ConfigMap KubeSwift did
  not create.** Retiring the pre-v0.12 plaintext seed ConfigMap deleted any
  ConfigMap named `<guest>-seed` that no pod was mounting, including one the
  user or another tool owned. Only the ConfigMap the guest controls is removed
  now.

- **A refused sandbox exec hung forever in the gateway and in `swiftctl`.** When
  the exec into the launcher was refused (no `pods/exec` permission, pod not
  running), the stream ended without reading stdin, and the vsock handshake
  write into the stdin pipe blocked forever. Every refused console/exec
  attempt leaked a gateway handler, its goroutines and the client connection,
  and `swiftctl sandbox exec` hung instead of reporting the refusal. The pipes
  are now closed with the stream's error when it ends, and the refusal is
  returned to the caller.

- **Deleting an s3 or oci snapshot left the guest's RAM on the capture node,
  and oci artifacts were never deleted.** An s3/oci capture writes the full
  memory image to a node-local directory before uploading it, and nothing
  removed that directory: every such snapshot's RAM, secrets included, stayed
  on the node's disk after the snapshot was deleted. oci snapshots also had no
  cleanup at all, so `deletionPolicy: Delete` left every pushed artifact in the
  registry. Deleting an s3/oci snapshot now removes the capture-node copy
  (under either policy), and deleting an oci snapshot with `Delete` removes
  its memory, disk and data-disk artifacts from the registry. A registry that
  refuses deletes leaves the artifact in place rather than blocking the
  deletion. Download caches written on other nodes by restores and clones are
  still not tracked.

- **With scoped launcher RBAC, a live-migrated guest lost its API access when
  its migration was deleted.** After a live migration the guest runs in the
  renamed destination pod, whose per-pod grant was owned by the
  SwiftMigration. Deleting the migration (a drain migration's 1h TTL does)
  garbage-collected the grant, and the running launcher could no longer report
  status, its IP or action results. The SwiftGuest controller now takes that
  grant over onto the guest.

- **A snapshot schedule burst out stale snapshots after an outage.** The
  catch-up walked forward from the last fire and stopped after 100 ticks,
  firing that tick rather than the latest one. The snapshot it created
  re-triggered the reconcile, which fired the next stale tick, and so on: a
  frequent schedule produced a snapshot per reconcile, each named for a
  long-past time, until it caught up. It now fires only the most recent missed
  tick, found by searching back from the current time.

- **A crash while creating a thin-pool backing file blocked the node's pool
  until someone deleted the file by hand.** The file was created at its final
  path and then preallocated, so a crash in between left a short file there,
  which every later attempt refused as smaller than the configured size. It
  is now built beside the final path and renamed into place only once fully
  allocated and synced. Creation and loop-device attachment also run under a
  per-file lock, so two creators on a node cannot each attach their own file.

- **A memory snapshot could fail right after pausing the guest.** The capture
  deadline (600s by default) ran from the snapshot's creation, so time spent
  Pending (waiting for the guest to come up) counted against it. A snapshot
  that had waited that long failed on its first Capturing poll, after the
  capture had been sent and the guest paused. For a full-state (`includeDisk`)
  capture, which leaves the guest paused for the disk export, the guest was
  then left paused with nothing to export or terminate it. The deadline now
  runs from the new `status.captureStartedAt`, and a full-state capture that
  does exceed it queues a resume so the guest is not left paused.

- **A guest with SR-IOV NICs on two different resources lost the second NIC.**
  swiftletd took each VF's PCI address from its resource's `PCIDEVICE_*` list
  using one counter shared across all resources, so the first NIC on a second
  resource asked for index 1 of a one-entry list, found nothing, and was
  dropped with only a log line. Addresses are now counted per resource.

- **A GPU sandbox released its GPU while still using it, and never released it
  when it finished.** Deleting a native-GPU SwiftSandbox freed its GPU at once,
  but its launcher pod is garbage-collected only after the sandbox is gone, so
  the running Cloud Hypervisor still held the VFIO group and the next
  consumer's bind failed with "Resource busy" (the race already fixed for
  SwiftGuests). A Completed or Failed sandbox, meanwhile, kept its GPU reserved
  until it was deleted, which is never without a TTL. Deletion now deletes the
  launcher and releases the GPU once it is gone, and a finished sandbox
  returns its GPU as soon as its launcher has exited.

- **An offline migration could hang forever and block every later migration
  and drain of its guest.** `spec.timeout` was enforced only for live
  migrations. An offline migration stuck in Preparing (a volume that never
  detached) or Resuming (a target that never boots) kept the guest's
  migration-in-progress marker indefinitely. Offline migrations now fail at
  `spec.timeout`: before the cutover the guest is restarted where it was, and
  after it the guest stays on the target; the marker is released either way.
  `timeoutStrategy: ignore`, which was accepted but never read, now disables
  the timeout (live and offline).

- **A powered-off guest blocked node drains.** The eviction webhook denied the
  eviction of every SwiftGuest launcher and marked the guest for migration,
  including a launcher that had already exited (a stopped or failed guest).
  The drain then waited on a migration that either timed out or powered the
  stopped guest on at the target. An exited launcher is now evicted normally
  (it runs no VM), and the drain controller clears a drain marker on a
  `Stopped`/`Failed` guest instead of migrating it.

- **Deleting a guest or snapshot could hang in `Terminating` when the webhook
  was enabled.** The validating webhooks re-checked the whole spec on every
  update, including the controllers' finalizer removals. After the rules
  tightened (a narrower hostPath allowlist, an upgrade), or the source guest
  changed (a GPU added after a memory snapshot was taken), a SwiftGuest's or
  SwiftSnapshot's finalizer could no longer be removed, and it stayed
  `Terminating` along with its namespace. Updates to an object being deleted,
  and updates that leave its spec unchanged, are no longer re-validated
  (SwiftGuest, SwiftSnapshot, SwiftRestore, SwiftMigration). Spec changes are
  still validated, and immutable specs remain immutable.

- **swiftletd's `GuestRunning` report wiped the guest's other conditions.**
  `status.conditions` is an atomic list, so swiftletd's merge patch of just
  `[GuestRunning]` replaced the whole list, dropping `GPUAllocated`,
  `StorageReady` and the rest, and a running GPU guest then read as Pending.
  In the other direction, the SwiftGuest and GPU controllers' status patches
  resent the full list from a possibly stale read and could put back a
  `GuestRunning` that swiftletd had just changed. swiftletd now reads the
  conditions, updates only `GuestRunning` (keeping its transition time unless
  the status changes), and writes them back with the `resourceVersion` it read,
  retrying on conflict. Both controllers' status patches are optimistically
  locked, and a conflict is retried promptly from a fresh read.

- **A kube-ovn guest got a new IP after a stop/start.** The kube-ovn IP pin was
  taken from `status.network.primaryIP`, which is now correctly cleared when
  the launcher goes away (stop, poweroff, offline migration). Every restarted
  guest was therefore unpinned and handed a fresh address, breaking the
  documented stable static IP. The IP kube-ovn assigns is now recorded on the
  guest as `swift.kubeswift.io/kube-ovn-ip` and pinned from there. Remove the
  annotation to release the pin.

- **A running guest that never reported an IP had no drain protection.** While
  waiting for the guest's IP, the controller returned early every 5 seconds,
  skipping the per-guest Service and the PodDisruptionBudget that keeps a drain
  from evicting the VM. A guest that never reports one (static address, SR-IOV,
  DHCP timeout) therefore never got either, and was polled every 5 seconds
  forever. It now gets both, and the IP is looked for again every 30 seconds
  (the pod watch delivers it sooner).

- **Every guest's status was rewritten on every reconcile.** The SwiftGuest
  controller writes status only when it changed, but its condition helper
  restamped `lastTransitionTime` on every call, so the status always differed:
  each 30s resync of each guest was an apiserver write (and a watch event to
  every client), and the timestamps no longer said when anything happened.
  `lastTransitionTime` now moves only when the condition's status changes.

- **An in-place memory restore could resume old RAM over a newer disk.** A
  local/s3/oci memory snapshot captures memory and device state, not the disk,
  and the in-place restore reopens the guest's live disk. When the guest kept
  running after the capture (`resumeAfterSnapshot: true`, the default) or was
  relaunched from its disk since, the restored kernel's page cache and
  filesystem state were older than the disk underneath, and writing them back
  silently corrupts the filesystem. The documented disaster-recovery walkthrough
  did exactly this. The in-place restore now refuses such a guest with reason
  `DiskDiverged` unless the SwiftRestore carries the annotation
  `snapshot.kubeswift.io/accept-disk-divergence: "true"`. A full-state OCI
  capture (`includeDisk`) is unaffected. The samples, the round-trip e2e test
  and the walkthrough now capture with `resumeAfterSnapshot: false` and let the
  restore replace the paused launcher, rather than killing it (which boots the
  guest from its disk) first.

- **`overwriteExisting: true` restored nothing and reported Ready.** Over an
  existing guest, the csi-volume-snapshot restore found the root-disk PVC and
  the guest already present and skipped both. A memory clone restore returned
  the existing guest unchanged and "resumed" it. Either way the restore went
  `Ready` ("restore complete") with nothing restored. Only the in-place memory
  restore can replace an existing guest's state; any other restore onto an
  existing guest now fails with reason `OverwriteUnsupported`.

- **A failed in-place restore left the guest unable to boot normally.** The
  restore annotations route every launcher the guest gets to the snapshot, and
  they were only removed on success. After a failure, every relaunch retried the
  failed restore, and the guest never booted from its disk again until someone
  removed the annotations by hand. They are now removed when the restore fails.

- **`resumeAfterRestore: false` hung memory clone restores and was ignored by
  in-place ones.** A clone target was created `Stopped`, so it had no launcher
  and the restore waited for one forever. The in-place path resumed the VM
  anyway. Both now bring the launcher up with the snapshot loaded, go `Ready`,
  and leave the VM paused.

- **SwiftGuestPool rolling updates could take the whole pool down, or never
  finish.** Availability was counted from the replicas that existed rather than
  the ones serving, so a replacement created in the same pass (still booting)
  counted as available: with 2 replicas and `maxUnavailable: 1` the second
  replica was deleted while the first one's replacement was still starting, and
  both were down at once. `maxSurge` only filled missing indices below the
  desired count, of which a rollout has none, so the documented zero-downtime
  setting `maxUnavailable: 0, maxSurge: 1` never replaced anything. And rolling
  back a rollout whose new replicas never became ready deadlocked: the broken
  replicas were the unavailable ones, so the budget was spent and none could be
  replaced. A replica now counts as available only while it is `Running` with
  `GuestRunning=True` and not terminating. Outdated replicas that are not
  serving are replaced first, outside the budget. `maxSurge` brings up
  current-template replicas above the desired count (the next indices), which
  are removed once the rollout is done and every replica is serving. The CRD now
  rejects `maxUnavailable` and `maxSurge` both 0, which could never make
  progress. An existing pool set that way reports a `RolloutBlocked` event
  instead of stalling silently. The docs no longer claim percentage values,
  which the integer fields never accepted.

- **A running guest could be stuck reporting `GuestRunning=False`.** The
  controller cleared a guest's run state whenever its launcher pod was
  `Pending`, on the premise that a Pending pod has started nothing. But a pod
  stays Pending while *any* container is still waiting, so a launcher already
  running next to a sidecar that is still starting (the migration mTLS stunnel
  server) read the same. swiftletd reports `GuestRunning=True` only once, so the
  clear stuck: the guest read not-running with no address, and migration
  Resuming, restores and pool rollouts waited on it until they timed out. The
  run state is now cleared only when the launcher container itself is not
  running.

- **A warm GPU pool could free GPUs that were still in use.** The pool's slot
  GPU cleanup matched allocations by the bare `<pool>-slot-` name prefix, so it
  also freed the GPU of a standalone SwiftSandbox named like a slot and of every
  slot of a pool whose own name began with `<pool>-slot-`. Deleting the pool
  released every slot's GPU outright, including those of claimed slots whose
  checkouts were still running. The set of live slot pods also came from the
  informer cache, where a slot created moments earlier might not appear yet. In
  each case the device was handed to the next consumer while a VM still had it.
  The cleanup now matches only this pool's exact slot-name shape, never frees a
  GPU a SwiftSandbox by that name still owns, and reads the live pods uncached.
  Pool deletion removes idle warm slots and then waits, holding its finalizer,
  until the pods of claimed slots are gone before releasing their GPUs.

- **Editing a guest's GPU request could leak the GPU and wedge the guest in
  `Terminating`.** `gpuProfileRef` and `gpuResourceClaim` are mutable, but the
  GPU controller chose what to do from the current spec. Removing the ref after
  allocation made it return early: on delete the finalizer was never removed, so
  the guest stayed `Terminating` forever and its GPU stayed allocated to it.
  Switching from the native backend to DRA ran DRA's no-op release and leaked the
  native GPUs the same way. Release now follows the allocation recorded on the
  SwiftGPUNodes rather than the spec: deletion frees everything the guest holds,
  and a guest that no longer requests native GPUs gets them returned once its
  launcher has let go of the VFIO group, with its stale GPU status cleared. The
  native release also no longer skips a guest whose `status.gpu` is missing,
  which leaked the reservation when the status write after allocation failed.

- **A failed sandbox workload could be reported `Completed` with exit code 0.**
  swiftletd recovers the workload's exit code from the console log, but two bugs
  lost it and let the SwiftSandbox controller fall back to the launcher's own
  exit code (0). The recovery was gated on the block-rootfs path, which a
  `rootfsMode: virtiofs` sandbox does not have, so it never ran for them; and the
  log was read as strict UTF-8, so any non-UTF-8 byte the workload printed failed
  the read. The recovery now runs for every sandbox and reads the log's last
  64 KiB lossily (bounded, so a workload that logged gigabytes no longer makes
  swiftletd load all of it); the last exit-code marker still wins, so a workload
  cannot spoof the real one.

- **A shared-base guest could be left permanently unable to boot.** The node
  recorded a guest's thin device id before creating its snapshot, so a snapshot
  that failed (for example, its base evicted by another build at the same
  moment) or a materialise Job killed between the two left the guest recorded
  against a device that did not exist. Every later attempt took the reactivate
  path and failed with "thin device N does not exist in pool" until the guest was
  deleted. Guests now have the same two-phase record bases already had: a guest is
  marked created only after its snapshot exists. An allocated-but-never-created
  guest never received a disk, so it is created afresh (with a new id — never by
  activating the old one, which could belong to another guest if the registry is
  behind the pool); a created guest whose device is gone still fails loudly, as
  before. Registries written by earlier versions are read with every guest
  treated as created.

- **Deleting an S3 snapshot could delete other snapshots' data.** The delete
  Job listed objects by the snapshot's key prefix with no trailing `/`, and an S3
  prefix list is a plain string match, so deleting snapshot `db` also removed
  every object of `db-1700000000`, `db2` and any other snapshot whose name starts
  with `db` in the same bucket path. A scheduled snapshot's keep-N pruning of its
  oldest snapshot therefore wiped its newer siblings, which stayed `Ready` but
  could no longer be restored. The delete is now scoped to `<prefix>/<ns>/<name>/`.

- **Stopping, deleting or draining a guest killed its VM instead of shutting it
  down.** swiftletd runs as PID 1 in the launcher container and installed no
  SIGTERM handler, and the kernel drops a signal sent to a PID-namespace init
  with no handler. So every launcher-pod deletion — `runPolicy: Stopped`, guest
  delete, node drain, and the source teardown of an offline migration — sent a
  SIGTERM that was silently ignored, and the kubelet SIGKILLed Cloud
  Hypervisor/QEMU at the end of the grace period. The guest never received an
  ACPI power-off and lost its dirty page cache, leaving filesystems needing
  journal replay or damaged (worst for Windows/NTFS), including the disk an
  offline migration then booted on the target. swiftletd now handles SIGTERM by
  pressing the guest's ACPI power button (Cloud Hypervisor `vm.power-button`,
  QEMU `system_powerdown`); the guest shuts down cleanly within the pod's grace
  period and swiftletd reports `VmStopped`. A guest that ignores ACPI is killed
  at the end of the grace period as before.

- **Draining a node could hang on a guest with ordinary storage.** Every drain
  migration uses `mode: auto`, and auto resolution never checked storage, so a
  default disk-boot guest (ReadWriteOnce/Filesystem) resolved to live; its
  destination pod hit Multi-Attach, the migration failed `DstNeverReady`, and
  the drain stayed blocked instead of falling back to offline as documented. Its
  comment assumed Validating-live would reject incapable storage, but no such
  check existed in the controller — only in the webhook, which is off by
  default and only applied to explicit `mode: live`. The storage rule
  (kernel-boot, or ReadWriteMany+Block root storage) now lives in one shared
  helper used by the webhook, by auto resolution (incapable storage resolves
  offline), and by Validating-live (explicit `mode: live` on incapable storage
  fails with `EligibilityMismatch`, the reason defined for exactly this).

- **The gateway UI froze on a member cluster after about an hour, with no
  error.** A multi-cluster guest or migration stream ran one watch per member,
  and when the apiserver ended a member's watch — its routine watch timeout, a
  dropped connection, or a 410 once the resume point was compacted — that
  member's watch just returned while the stream stayed open on the others. The
  UI kept showing the member's last state indefinitely. Member watches now
  re-establish themselves: a routine close resumes from the last resourceVersion
  seen (with bookmarks), so nothing in the gap is lost; an expired
  resourceVersion restarts from current state and reports a per-cluster error
  (deletions inside the gap cannot be replayed); a transient start failure is
  reported and retried with capped backoff.

- **A live-migration cancel or timeout could destroy the only running copy of
  the VM.** The controller treated cutover step 1 (the `PodRefSwapped`
  condition) as the point of no return, but the real commit point is earlier:
  when the source launcher reports `migration-status=complete`, its Cloud
  Hypervisor has already exited and the destination holds the only running copy.
  In the window between those two events a `spec.cancelRequested`, a
  `spec.timeout` expiry, or a timeout landing between cutover step 1 and step 2
  would fail the migration and delete the destination pod — losing the guest.
  The commit point is now defined as "source reported complete" (in one helper)
  and honoured by both the cancel handler (a cancel past it is ignored and the
  migration completes) and the StopAndCopy timeout (not enforced once the source
  has completed or cutover has begun; the migration only moves forward). A cancel
  or timeout *before* the commit point still aborts as before.

- **Deleting a live SwiftMigration mid-transfer could orphan the destination or
  split-brain the guest.** The deletion (finalizer) handler decided pre- vs
  post-cutover by phase, treating all of StopAndCopy as post-cutover: it left
  the destination pod — which the SwiftGuest owns, so it is not garbage-collected
  with the migration — receiving into an orphan that nothing would cut over to,
  and with `runPolicy: Always` the SwiftGuest controller then booted a second
  copy from the same disk. Deletion now uses the same commit point: before it
  (source still running) the deletion is an abort that restores the source and
  deletes the destination pod; after it the destination is preserved as the
  running guest. Offline deletion is unchanged (its commit point is the
  `spec.nodeName` patch).

- **Live migrations hung in `Resuming` until their timeout** (#646,
  regression from #641 in v0.14.0). The cutover pointed the guest's
  `status.podRef` at the destination launcher by name but kept the source
  launcher's UID. Since #641 the guest controller reads a launcher whose UID
  differs from `podRef.uid` as a new run and clears its run state, and the
  destination launcher had already reported `GuestRunning=True` — once, before
  the cutover. The migration then waited for a condition nothing would write
  again until `spec.timeout` (30m by default) failed it; with one in-flight live
  migration allowed per source node, nothing else could live-migrate or drain
  off that node meanwhile. The VM itself had moved and kept running. The
  cutover now sets the UID as well: a live migration carries the same run.
  Offline migration was not affected, nor were guests on a primary UDN, whose
  `GuestRunning` the controller derives itself. A migration already hung when the
  controller is upgraded stays hung until its timeout, and its guest reports
  `GuestRunning=False` while running until its launcher next restarts.

- **A guest whose launcher had not started still reported itself running**
  (#643, follow-up to #634). v0.14.0 clears a guest's run state when its
  launcher changes, which covers a restart but not the state a PREVIOUS
  controller left behind: after an upgrade `status.podRef` can already name the
  current pod, so nothing re-evaluates it. Found while upgrading the fleet to
  v0.14.0, on a guest stuck Pending against a volume that would not attach: it
  reported `GuestRunning=True` with an address, because the launcher that
  reported them was two pods ago. A Pending pod whose launcher container has not
  started has no VM behind it, whatever the last launcher said (one whose
  launcher runs beside a sidecar that is still starting does; see above).
  Clearing there catches the case and heals a guest upgraded into it.
  `ClearRunState` is now idempotent as well: a condition already False for the
  same reason is left alone, so a guest sitting Pending is not rewritten, and
  does not claim a transition, on every reconcile.

### Docs

- **The GitOps example pinned `"0.13.x"`.** v0.14.0 bumped every exact install
  pin but not the Flux example's minor range, so a cluster set up from it
  stayed on 0.13.15. The example, the GitOps quickstart and troubleshooting now
  say `"0.14.x"`.

### CI

- **Minor-range pins are checked too.** `hack/verify-doc-versions.sh` now fails
  when a `"X.Y.x"` range in the README, docs or examples names a minor other
  than the chart's, as it already did for `--version` and `image.tag` pins.

---

## [v0.14.0] — 2026-09-23

Guests of one image can now share a copy-on-write base disk on their node
instead of each copying it. A second guest's first boot costs **25 MiB** of pool
space against **1.75 GiB** for a copy, and its disk is ready in 15 s instead of
55 s. Opt-in per SwiftGuestClass, on nodes that opt in too, because the disk is
node-local and cannot move.

The rest is operational correctness: a deleted GPU guest no longer frees its
device while its VM still holds it, a stopped guest no longer reports itself
running with an address, a pool that cannot resolve its image stops hammering
the registry, and creating a guest no longer runs `apt-get` on the node.

**CRDs changed this release** — `swiftguests`, `swiftguestclasses` and
`swiftimages`. Apply them before upgrading:

```bash
kubectl apply -f charts/kubeswift/crds/
```

### Upgrade

```bash
kubectl apply -f charts/kubeswift/crds/
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.14.0 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

Nothing changes for existing guests: shared-base disks are opt-in and no class
has them until you say so.

**Shared-base disks need nodes that accept them.** A pool is a large,
preallocated file of a node's own disk, so no node takes one unless it is
labelled:

```bash
kubectl label node <node> kubeswift.io/basedisk-node=true
```

A guest of a `sharedBaseDisk: true` class waits, saying so on `StorageReady`,
until a node is labelled. Size the pool with the new
`swiftGuest.sharedBaseDisk.poolSize` (default `40Gi`); it sizes a pool when it is
created, and a node refuses to create one that would leave its filesystem under
the kubelet's 10% eviction threshold.

**`SwiftImage.spec.source.upload` is gone.** It was an empty placeholder the
webhook accepted and the import path could never honour, so an image using it
sat in `Pending` forever with the explanation only in its conditions. Applying
the new CRD prunes the field. Nothing that worked stops working — nothing using
it ever worked.

**A stopped guest now reports that it is stopped.** `GuestRunning`,
`NetworkReady`, `EgressReady`, `PortsProgrammed`, `PodScheduled` and
`status.network.primaryIP` describe one launcher, and are cleared when the guest
stops, when its launcher exits, and when a new launcher starts. Two consequences
worth knowing: a `kubectl wait` on those conditions now waits for the run in
front of it rather than returning on the last one, and a rolling
`SwiftGuestPool` update counts a restarting replica unavailable until its VM is
actually up.

`ui.image.tag` stays at `v0.12.4` — kubeswift-ui cut no release this cycle.

### Added

- **Shared-base root disks** (#614, #600). `SwiftGuestClass.spec.sharedBaseDisk:
  true` gives guests of that class a root disk that is a copy-on-write snapshot
  of one node-local base per image, built by a per-guest Job on the node and
  mapped from a device-mapper thin pool. Guests pay for what they write. The
  disk is node-local, so the guest is pinned to the node holding it, and
  migration in every mode, CSI snapshots and full-state (`includeDisk`)
  snapshots are refused with the reason on the object — memory snapshots still
  work. Deleting a guest frees its disk through a release Job on its node,
  including when its whole namespace is deleted. Bases are a cache: kept while
  there is room, evicted least recently used first when a new one needs the
  space, which is also what reclaims a base whose image has been deleted. See
  [docs/shared-base-disks.md](docs/shared-base-disks.md).
- **`swiftGuest.sharedBaseDisk.poolSize`** (default `40Gi`) sizes a node's thin
  pool at creation. Validated at controller startup, so a value that does not
  parse fails the rollout instead of silently becoming the default.
- **The `faas` kernel is published** (#598). `kernels/faas:6.6.3` exists in the
  registry now; the docs previously pointed at a tag that was never published,
  in three files that disagreed about which one it was.

### Fixed

- **A deleted GPU guest freed its device while its VM still held it** (#602,
  #604). The allocation was released the moment the object had a
  `DeletionTimestamp`, but a terminating launcher's Cloud Hypervisor still holds
  the VFIO group, so `SwiftGPUNode` advertised a device that was busy and the
  next consumer failed to boot with `failed to open /dev/vfio/<group> group:
  Resource busy`. A GPU `SwiftSandboxPool` with `minWarm: 1` creates that next
  consumer by itself, so this needed no unusual timing. The allocation is now
  held until no pod carries the guest's launcher label.
- **A stopped guest reported itself running, with an address** (#634). See
  Upgrade above. The same stale values are what the migration controller already
  had to work around, gating completion on the destination pod's own state
  because the condition and IP survived the cutover pod swap.
- **A sandbox pool that could not resolve its image hammered the registry**
  (#603, #605). Every reconcile issued a manifest GET — which a registry counts
  as a pull — at the 10 s poll interval: ~360 an hour against Docker Hub's
  anonymous allowance of 100, forever, recoverable only by removing the demand
  by hand. Resolve failures now back off per pool, 10 s doubling to 10 m,
  cleared on the first success.
- **Creating a guest ran `apt-get` on the node** (#607, #616). The root-disk
  clone Job, the data-disk fill Job and `clone-grow-init` all ran `ubuntu:22.04`
  and installed `qemu-utils` and `gdisk` before doing any work — a network
  round-trip and a reachable apt mirror in the path of creating a guest, and an
  outright failure on nodes with neither. They now run the launcher image, which
  is on every node that runs guests by definition and ships both tools.
- **Golden-image import wrote zeros as allocated blocks** (#608). Only all-zero
  windows are skipped when a golden image is pushed, so a stored window holding
  a few MiB of data was mostly zeros and the import materialised them: 10.75 GiB
  written for 5.69 GiB of real data on a 30 GiB image, and every per-guest clone
  then copied all of it. Zero blocks inside a stored window are now left as
  holes; block devices are still written densely.

### Changed

- **`SwiftImage.spec.source.upload` removed** (#623). See Upgrade.

### Security

- **rustls advisory in the launcher's TLS stack** (#601). RUSTSEC-2026-0285
  (TLS 1.3 handshake messages accepted across encryption level boundaries)
  reached swiftletd through `kube-client`. `cargo update` alone lands on
  0.23.43, one short of the fix; pinned to 0.23.45.
- **grpc 1.84.0 is not proposed any more** (#615). `govulncheck` finds
  GO-2026-6443 reachable from `cmd/kubeswift-dra-driver`, and the fix exists
  only in a v1.85.0 pre-release, so Dependabot re-proposed a version that failed
  the gate every week — the kind of weekly red that teaches people to click past
  it.
- **A flaky `gosec` install stopped marking the tool broken** (#599). When
  `go install` could not reach `sum.golang.org`, the SARIF upload ran anyway on
  a file that was never written, registering a configuration error against gosec
  in the Security tab that outlived the run.

### Docs

- **Shared-base root disks** — what they cost a node, which nodes may hold a
  pool, what they refuse and why, what happens when a guest is deleted, and how
  to read the state on a node.
- **`role: edge` no longer says edge onboarding has not shipped** (#622).
  `values.yaml` said it lands in a follow-up PR while the block twelve lines
  below documented the feature the chart already implements.

### CI

- **The chart README's values table is verified against `values.yaml`** (#624).
  v0.13.14 shipped a stale `ui.image.tag` default in that table, caught by
  reading ~60 rows by hand during a release sweep — exactly the step that gets
  skipped on the release where it matters.

---

## [v0.13.15] — 2026-09-14

A bug-fix and hardening release. Three of these turned an ordinary operational
action into a false failure: draining a node marked the VMs running on it
Failed, a pool then deleted and recreated those replicas in a tight loop, and a
rejected host path was never reported on the guest at all. Also clears two HIGH
CVEs carried in the Debian-based images, and adds a schema that rejects values
keys the chart does not read.

**No CRD changed this release.** `kubectl apply -f charts/kubeswift/crds/` is
harmless but not required — unlike v0.13.14, which added a print column.

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.15 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
```

**`helm upgrade` can now FAIL where it previously succeeded.** The chart ships a
`values.schema.json` that rejects keys it does not read, so a values file
carrying a misspelt key is refused instead of silently ignoring it. If the
upgrade errors with a schema message naming a key, remove that key: it was never
doing anything. This is the intended behaviour — a mistyped `snapshotOras` (the
real key is `snapshotORAS`) is exactly how an image pin can sit four releases
stale while the values file looks current.

No values keys were added or removed, and `ui.image.tag` stays at `v0.12.4`.

### Security

- **Two HIGH CVEs in the six Debian-based images** (#594) — `libpcre2-8-0`
  CVE-2026-86145 (out-of-bounds write) and CVE-2026-89161 (memory corruption),
  fixed in 10.42-1+deb12u1. `debian:bookworm-slim` still ships the vulnerable
  build and `apt-get install` never upgrades what the base already carries, so
  rebuilding alone would not have cleared it — the images now upgrade base
  packages at build. The distroless and Alpine images were never affected.

### Fixed

- **A cordon marked running guests Failed, and pools deleted them** (#592). A
  guest pinning `spec.nodeName` was checked against its node's taints on every
  reconcile, before anything looked at its launcher, and any hit was terminal:
  `Phase=Failed`, no requeue. So `kubectl cordon` — which adds
  `node.kubernetes.io/unschedulable:NoSchedule` — failed every running guest
  pinned to that node while its VM kept running, froze the guest's status, and
  counted a VM failure. A SwiftGuestPool deletes Failed guests to replace them,
  so a pooled pinned VM was deleted outright. Any taint under a running launcher
  did the same: memory pressure, disk pressure, NotReady. Placement now gates
  creating a launcher, never a running one.

- **A pool replaced a failing replica in a tight loop** (#593). Replacement
  deleted and recreated the same index in the same pass with no delay, so a
  failure a new copy also hits — a missing SwiftImage, class or kernel, or a
  rejected host path — became a delete/create loop, each turn recreating the
  replica's owned objects and bumping `kubeswift_vm_failures_total`. It also hid
  the failure, since the replica was gone before anyone could look. Replacement
  now backs off like the kubelet does for a crashing container: 10s doubling to
  a 5m cap, reset for a replica that lived 10m.

- **A disallowed host path was never reported on the guest** (#591). With the
  webhook off — the chart default — the allowlist was enforced only inside
  `buildPod`, whose errors are logged and retried but never written to status. A
  kernel-boot guest had no phase and no conditions at all; a disk-boot guest
  first provisioned a full root-disk clone, then sat in Scheduling with
  `Resolved=True` for good. The allowlist is now checked before the clone, and
  sets the `Resolved=False` condition that was already promised.

- **A schedule naming a date that never occurs spun the controller** (#586,
  contributed by @dantonioluigi). Cron accepts `0 0 31 4 *` — 31 is a valid day
  and 4 a valid month — and only discovers they never coincide while searching
  forward, after which it returns the ZERO time rather than an error. The zero
  time precedes every "now", so the tick always looked due: a snapshot named for
  year 1, recreated a second after an operator deleted it, a requeue every
  second, and a `Ready=True` saying it was all fine. Exactly six expressions are
  impossible (30 and 31 February, and the 31st of April, June, September and
  November); 29 February is not one of them and keeps working. The reconcile
  loop also guards the zero time directly, since 29 February searched from 2097
  genuinely has no next occurrence inside cron's five-year horizon.

- **A CI check failed when it passed** (#590). `verify-render-coverage.sh` piped
  a ~160 KB render into `grep -q`, which exits at its first match; under
  `pipefail` the writer took SIGPIPE and the pipeline reported 141 for a check
  that had matched, turning Render + validate red at random.

### Added

- **`charts/kubeswift/values.schema.json`** (#588) — Helm now rejects values keys
  the chart does not read, at both the top level and inside each component
  block. See the upgrade note above.

### Changed

- Dependencies: `connectrpc.com/connect` 1.21.0, `golang.org/x/net` 0.59.0,
  `x/sys` 0.48.0, `x/term` 0.46.0 and 21 indirect updates (#595); the
  codeql-action pins move to v4.38.0 (#596). govulncheck reports no reachable
  vulnerabilities.

### Docs

- Chart documentation corrected where it had drifted from the chart (#589):
  `gateway.authMode` has defaulted to `oidc` since the gateway became secure by
  default, not `insecure`; the hub one-liner did not actually render, because
  `role=hub` turns the gateway on and OIDC then requires an issuer and client
  ID; and the auth guide told operators to add raw `--oidc-*` flags that the
  chart's own guard rejects. Missing values rows filled in.
- Install pins swept to 0.13.15, including the GitOps examples, which had sat on
  0.13.11. `hack/verify-doc-versions.sh` now scans `examples/` as well as
  `README.md` and `docs/`.

---

## [v0.13.14] — 2026-09-11

A bug-fix release for scheduled snapshots. Three separate defects in
`SwiftSnapshotSchedule`, each of which let a schedule stop doing its job without
saying so: a cron expression evaluated in the wrong timezone, a parser panic on
one input shape, and an unparseable schedule that was logged and discarded.

Also moves the chart's console to kubeswift-ui v0.12.4, which clears every
outstanding npm advisory in the UI (27 to 0, including an Angular i18n XSS and a
cache-key ambiguity that leaked responses across requests).

**One CRD gains a print column.** No new fields, so a stale schema drops
nothing -- but `kubectl get sss` will not show READY until you apply the CRDs.

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.14 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # for the READY column on schedules
```

`ui.image.tag` moves from `v0.12.3` to `v0.12.4`. No values keys were added or
removed.

### Fixed

- **Schedules ran on the pod's local wall-clock, not UTC** (#580).
  `spec.schedule` is documented as UTC in the Go type, `docs/crds.md` and the
  guide, but `cron.ParseStandard` leaves an unzoned expression at `time.Local`
  and `metav1.Time` decodes to local, so `Next()` evaluated every schedule
  locally. Under `Europe/Rome`, `0 2 * * *` fired at 00:00 UTC and shifted again
  across DST; with `startingDeadlineSeconds` set, a displaced tick is skipped --
  so the snapshot is not late, it is missing. The shipped distroless image
  carries no tzdata and resolves `time.Local` to UTC, so a default install was
  unaffected; a mounted `/etc/localtime`, a different base image, or running
  outside a container was not. A `CRON_TZ=`/`TZ=` prefix still selects another
  zone.

- **A `TZ=` prefix with no cron fields panicked the controller** (#583).
  cron v3.0.1 extracts the zone with `spec[eq+1:i]`, where `i` is the index of
  the first space; with no space `i` is -1 and the slice panics with
  `slice bounds out of range [:-1]`. `spec.schedule` is user-supplied, so
  `TZ=Europe/Rome` with nothing after it reached that line straight from a CR.
  The controller and the webhook now parse through one guarded helper, so a
  check added to one cannot miss the other. Reported upstream as
  `robfig/cron#470` (also `robfig/cron#566`, `robfig/cron#574`), all still open,
  with the project last pushed in July 2024 -- so guarding locally is the fix,
  not a stopgap.

- **An unparseable schedule was logged and dropped** (#584). The reconciler
  returned without touching status, so the object read as healthy under
  `kubectl get` -- schedule, suspend, guest and age all populated -- and simply
  never fired. A schedule now reports a `Ready` condition (`Scheduled`,
  `InvalidSchedule` or `Suspended`) carrying the parse error in its message,
  surfaced as a `READY` print column. The `Conditions` field and its `Ready`
  constant had been declared and documented since the kind shipped, and
  populated nowhere.

### Changed

- `ui.image.tag` now defaults to `v0.12.4` (was `v0.12.3`).
- `sigs.k8s.io/controller-runtime` 0.24.1 to 0.25.0 (#577); and
  `go-containerregistry` 0.22.1, `docker/cli` 29.8.0, `go-jose/v4` 4.1.5,
  `golang.org/x/crypto` 0.56.0 (#578). govulncheck reports no reachable
  vulnerabilities and the image scan is clean.

### Docs

- `ADOPTERS.md` and `CONTRIBUTING.md` (#579).
- The UTC wording on `spec.schedule` is now unambiguous and the `CRON_TZ=`
  escape hatch is documented (#582).
- Install commands are checked against the chart version by
  `hack/verify-doc-versions.sh`, after the README and eight pages sat three
  releases behind (#576).
- `docs/snapshots/scheduled-snapshots.md` gains a Status section for the new
  condition, and the claim that the webhook validates the cron expression up
  front is corrected -- that holds only when `webhook.enabled` is on, which by
  default it is not.

---

## [v0.13.13] — 2026-09-05

A feature release: guests can now be pinned to dedicated host CPUs and backed
by hugepages, both set on the guest class. Also clears the two fixable HIGH
CVEs that had failed the nightly image scan every night since 2026-08-30, and
moves the whole build onto Go 1.27.

**Two new SwiftGuestClass fields, so `helm upgrade` alone does not deliver
them.** Helm treats `crds/` as install-only.

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.13 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # REQUIRED this release — the new fields live here
```

One CRD gains fields (`swiftguestclasses.swift.kubeswift.io`). No values keys
added or removed. Every new field defaults to today's behaviour, so existing
guest classes are unchanged and need no edit: `cpuPinning` defaults to `none`
and `hugepages` to unset, which emit byte-identical Cloud Hypervisor arguments
to v0.13.12.

### Added

- **vCPU pinning and SMT placement** (#566). `SwiftGuestClass.spec.cpuPinning:
  static` pins each vCPU to one host CPU, and `smtPolicy` (`spread`/`pack`)
  chooses which hyper-thread siblings it uses — rendered as Cloud Hypervisor
  `--cpus affinity=`.

  The map is computed in swiftletd from the **launcher pod's own effective
  cpuset**, not controller-side from node topology. Under the kubelet CPU
  Manager `static` policy a pod's exclusive CPUs are assigned at admission,
  after the controller has written the runtime intent, so a CPU chosen earlier
  falls outside the pod's cgroup and is clamped or rejected — the guest would
  run unpinned while still reporting as pinned. Reading the cpuset at launch is
  correct under both policies. A cpuset smaller than the vCPU count fails the
  launch with an explicit message rather than pinning partially.
  [`docs/performance/cpu-pinning.md`](docs/performance/cpu-pinning.md).

- **Hugepage-backed guest memory** (#569). `SwiftGuestClass.spec.hugepages`
  (`2Mi`/`1Gi`) backs guest RAM with hugepages via `--memory hugepages=on`.

  Guest RAM **moves** to the `hugepages-<size>` resource rather than being
  requested twice: the kubelet already subtracts reserved hugepages from the
  node's allocatable memory, so a pod booking both would consume twice the
  guest's RAM and stop scheduling long before the pages ran out. The launcher
  requests the guest's memory as hugepages plus only its own overhead as
  ordinary memory, and gets a size-qualified `emptyDir` at `/dev/hugepages`.
  A class requesting a size the node has not reserved does not schedule — the
  failure is visible, and it happens before any VM starts.
  [`docs/performance/hugepages.md`](docs/performance/hugepages.md).

- **`cosign freshness` CI job** (#574). Checks the pinned cosign against the
  latest upstream release and that the images agree with each other.
  `COSIGN_VERSION` is a Containerfile `ARG`, invisible to Dependabot, so the
  pin previously had no watcher at all.

### Fixed

- **Two fixable HIGH CVEs that had failed the nightly image scan since
  2026-08-30** (#567). `kubeswift-dra-driver` carried
  `google.golang.org/grpc` CVE-2026-84304, and `migration-stunnel` carried
  `libcrypto3`/`libssl3` CVE-2026-14456.

  Neither would have fixed itself. grpc is an **indirect** requirement, and
  Dependabot only proposed direct ones. libcrypto3 lives in the **base layer**,
  outside stunnel's dependency closure, and `apk add` leaves an
  already-installed package at whatever version the base image froze — the
  fixed package sat in the Alpine repo the whole time and no rebuild would ever
  have picked it up. The image now runs `apk upgrade` before installing, which
  closes the class rather than the instance.

- **DRA driver did not compile against k8s.io 0.37** (#568).
  `kubeletplugin.DRAPlugin` gained `WatchHealthStatus`. The driver declines
  health reporting with `ErrHealthNotSupported` rather than reporting a
  hardcoded `Healthy`: answering that call promises the kubelet a fresh report
  inside each device's `HealthCheckTimeout`, so a GPU whose vfio-pci binding
  had gone would keep reading as usable. A compile-time interface assertion now
  makes the next such change fail on the type rather than at a call site.

- **`golang.org/x/mod` CVE-2026-56864/56865** (#568), pulled in transitively by
  the k8s 0.37 bump.

### Changed

- **All nine images build on Go 1.27** (#549–#556), and swiftletd's Rust
  builder moves to 1.98 (#563).
- **Dependabot can see indirect Go dependencies, and the `kubernetes` group
  actually fires** (#570). That group had existed since Phase 1 without ever
  producing a PR — every `k8s.io` bump arrived inside `go-minor-patch`
  instead, so an API-breaking Kubernetes minor shipped alongside routine
  patches. Both catch-all groups now exclude what their paired specific group
  owns, which is correct regardless of group evaluation order.
- **Trivy's report pass skips the vendored cosign binary** (#574). It was
  uploading 16 permanently-unactionable alerts describing sigstore's build
  rather than ours — the clearest being an `x/crypto` CRITICAL reporting
  v0.53.0 while KubeSwift's own module graph was already on the fixed v0.55.0.
  The gate had skipped that file all along.
- Third-party project references removed across the tree (#548, #560). CRD
  descriptions only; no schema change.

## [v0.13.12] — 2026-08-24

A bug-fix release, and the headline is that a documented feature has never
worked on any released version. `SwiftSeedProfile.spec.userDataFrom` — the
Secret-backed seed path, which is what the docs tell you to use so cloud-init
credentials stay out of Git — was rejected by the apiserver on every version up
to and including v0.13.11.

**The fix is a CRD schema change, so `helm upgrade` alone does not deliver it.**
Helm treats `crds/` as install-only, with no flag to change that.

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.12 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # REQUIRED this release — the CRD *is* the fix
```

One CRD changes (`swiftseedprofiles.seed.kubeswift.io`). No values keys added or
removed, no controller behaviour change, no image changes beyond the routine
dependency bumps below. The schema change only *relaxes* a constraint, so
existing SwiftSeedProfiles remain valid and need no edit.

### Fixed
- **`SwiftSeedProfile.spec.userDataFrom` was impossible to use** (#546).
  `UserData` was a bare required field in the schema, so the apiserver rejected
  every `userDataFrom`-only profile with `spec.userData: Required value` —
  *before* admission ran, which meant the validating webhook's own (correct)
  either-or check never saw the object. The path was implemented end to end
  (`internal/seed/render.go`, `internal/resolved/merge.go`), shipped a sample,
  and is what `docs/gitops/secrets.md` recommends; none of it was reachable. The
  Go type had said so since it was written: `// Inline; use UserDataFrom for
  ref`.

  `userData` becomes optional and the either-or moves into a CEL
  `XValidation` rule on the spec, so it is enforced in-tree by the apiserver
  rather than by the webhook — which matters because `webhook.enabled` is
  `false` by default, and a rule that only holds when the webhook is on is not a
  rule. Verified on a cluster in all four cases: neither field rejected,
  `userData` alone accepted, `userDataFrom` alone accepted (previously
  impossible), and `userData: ""` rejected.

  Found by validating every shipped manifest against the CRD schemas
  *client-side*. That is the configuration the defect lives in: `kubectl apply
  --dry-run=server` against a webhook-enabled cluster cannot see this class,
  because the defaulting webhook papers over it.

- **The chart rendered image tags as `vv0.13.11` when used from a checkout**
  (#545). `Chart.yaml` carried `appVersion: "v0.13.11"` and `kubeswift.imageTag`
  prepends `v`, producing a tag that was never published — for the controller
  and for the five launcher images it passes on by env var, so an affected
  install would fail to start VMs, not merely fail to start. **Released charts
  were never affected**: the release workflows package with
  `--app-version "${TAG#v}"`, and the flag wins over the file. Only
  `helm install ./charts/kubeswift`, `helm template` for review, and
  install-from-source were hit, which is how it survived several releases.

  Fixed in three places, because the value alone would be correct only until the
  next hand-edit: the value is bare with the constraint written at the point of
  edit, `imageTag` trims a stray leading `v`, and `hack/verify-image-tags.sh`
  fails the build on any rendered tag that is not `vX.Y.Z`, `sha-<hex>` or
  `latest`. Nothing else in the manifests job covered this — kubeconform checks
  schema, kube-linter checks policy, and a nonexistent tag is valid under both.

- **`config/samples/golden-image/swiftimage-oci.yaml` could not apply without
  the webhook** (#546). It omitted `spec.format`, which is required in the
  schema and supplied only by the defaulting webhook, so it worked on a default
  install and was rejected wherever `webhook.enabled=false`. Now set explicitly.

### Changed
- `golang.org/x/net` 0.57.0 → 0.58.0 and `google.golang.org/protobuf` to the
  1.36.12 release (#536, #537). Routine grouped bumps, no security advisory;
  govulncheck reports no affecting vulnerabilities.
- CI action pins moved forward (#538, #539, #542, #543). The
  `github/codeql-action/*` sub-actions are now grouped for Dependabot: they must
  share a version or `analyze` refuses the config `init` wrote, and ungrouped
  they arrived one at a time, red on arrival. Twice.

### Documentation
- **GitOps docs refreshed for v0.13.x** (#544), having last been written at
  v0.5. The three-layer model covered six of the fifteen CRDs; it now covers all
  of them, plus the inverse — the kinds that must *not* be committed, because
  roughly half the CRD surface is one-shot or controller-owned and Git-managing
  it produces a reconcile loop rather than a mess.
- **`docs/gitops/oci-artifacts.md`** — the registry as the artifact store. Four
  artifact types come out of one registry: the chart, a golden VM disk
  (`SwiftImage.spec.source.oci`), a kernel (`SwiftKernel.spec.ociRef`), and VM
  snapshots pushed back out (`SwiftSnapshot` `backend.type: oci`). Digest-pin
  them for the same reason you pin the chart.
- The Flux reference repo gains a golden OCI image, a kernel, snapshot schedules
  (CSI and OCI) and a warm sandbox pool, and its chart pin moves off
  `semver: ">=0.1.0"` — which on a pre-1.0 project with `v1alpha1` APIs let a
  reconciler roll the platform across a breaking minor unattended.

## [v0.13.11] — 2026-08-16

### Fixed
- **Rook Ceph RBD is usable end to end** (#532). Two defects, both of which left
  a guest broken while reporting nothing wrong. Neither is Ceph-specific in
  origin — Ceph *enforces* where Longhorn tolerates, so it is the driver that
  exposed them.
  - `cloneStrategy: snapshot` silently produced an **unbootable Block root
    disk**. A CSI VolumeSnapshot clones the source *volume*, and the SwiftImage
    import PVC is Filesystem-mode holding the disk as a file inside it, so
    cloning it into a Block root disk yields a block device whose content is a
    filesystem. `clone-grow-init`'s `sgdisk -e` then found no GPT and wrote a
    fresh empty one. Drivers honouring `allow-volume-mode-change` bind the PVC
    happily, so the guest reached `Running` with `StorageReady=True` and never
    booted. The clone path now compares the image PVC's volumeMode against the
    resolved root-disk volumeMode and falls back to the copy path when they
    differ, logging why. Matching modes keep the CoW path. This had made every
    RWX+Block class — the shape live migration requires — unusable with a
    snapshot-strategy image.
  - **Restore always provisioned RWO+Filesystem** regardless of the source disk,
    so restoring a Block+RWX guest asked the driver to reinterpret the snapshot
    bytes. Ceph refuses the mode change and the PVC never bound, leaving
    `SwiftRestore` in `Restoring` indefinitely; once forced past that the
    launcher failed permanently with `volume root-disk has volumeMode
    Filesystem, but is specified in volumeDevices`. The restore now reproduces
    the source disk's accessMode, volumeMode and storageClass.

### Added
- **`SwiftImage.spec.importStorageClassName`** (#534, closes #533) — selects the
  storage class for the import PVC. Empty keeps the previous behaviour (cluster
  default StorageClass), so existing images are unaffected. Without it an image
  was pinned to the default backend, and since `cloneStorageClassName` defaults
  to the import PVC's class, so were its guests — the only workaround was
  flipping the cluster-wide default around the import. Immutable once the import
  has started, since a bound PVC's storage class cannot change.

### Changed
- Clone-strategy compatibility matrix records Rook Ceph RBD as validated, with
  the Block-mode caveat (#531).

## [v0.13.10] — 2026-08-14

An observability-and-hygiene release. A guest that never gets an IP now says why
instead of looking healthy forever; per-launcher-pod RBAC covers every launcher
class; swiftletd moves four majors of kube-rs and sheds 26 crates.

No CRD schema changes, no API changes. One new values key
(`scopedLauncherRBAC.enabled`, default `false`).

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.10 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # helm does not upgrade CRDs
```

The controller ClusterRole gains `roles` and `delete` on `rolebindings` (needed
by `scopedLauncherRBAC`). `helm upgrade` applies it; a controller image newer
than its ClusterRole logs the failure and keeps running rather than blocking
workloads.

### Fixed

- **A guest that never gets an IP now says so** (#527). `NetworkReady=False` with
  reason `DHCPTimeout` appears on the SwiftGuest once swiftletd's lease poller
  gives up, instead of the guest sitting at `Running` / `GuestRunning=True` with
  an empty `status.network.primaryIP` indefinitely.

  Previously the timeout was a single `log::warn!("lease_poll_timeout")` in the
  launcher and nothing else — nothing on the CR distinguished "never going to get
  an IP" from "still booting", so diagnosing it meant reading launcher logs and
  attaching to a serial console.

  The condition message names the likely cause. The common one is knowable from
  the spec: a **disk-boot guest with no `seedProfileRef` gets no NoCloud seed**,
  so cloud-init finds no datasource, never writes netplan, and the interface is
  never configured — the guest boots fine to `multi-user.target` and simply never
  sends a DHCP request. That case now reads:

  > no DHCP lease after 240s; the guest booted but never requested one. This
  > guest is disk-boot with no seedProfileRef, so it gets no NoCloud seed:
  > cloud-init finds no datasource, never writes netplan, and the interface is
  > never configured. Set spec.seedProfileRef, or use an image that configures
  > its own networking

  The condition recovers to `True` if a lease arrives late, so it never latches
  false. Deliberately **not** a webhook rejection of "disk-boot without a seed" —
  an image that self-configures is a valid shape; the goal is visibility, not
  prohibition. No CRD schema change (conditions are not schema).

### Changed

- **Lab infrastructure names replaced with placeholders across tests, samples
  and docs** (#529). Node names are now `worker-1` / `worker-2` / `cp-1`, fleet
  members `edge-1` / `edge-2` / `edge-3`, and the external-API-server example
  `k8s-api.example.com`. 95 files, 800 insertions and 800 deletions — a pure
  rename with no behaviour, logic or schema change. Affects nothing at run time;
  listed because sample manifests and docs an operator copies from now use the
  placeholder names.

- **swiftletd: kube-rs 0.92 → 4.2, k8s-openapi 0.22 → 0.28** (#499, #501). Four
  majors of kube-rs, no source changes required: swiftletd only uses the stable
  core of the client — `Api::namespaced`, `patch`, `patch_status`, a
  `DynamicObject` for the one `GuestRunning` status patch, and
  `Config::incluster_dns` — and none of those changed signature.

  The `runtime` and `derive` features were enabled but never used by a single
  line; swiftletd is a launcher, not a controller. Dropping them removes
  `kube-runtime`, `kube-derive`, `schemars`, `serde_yaml`, `json-patch`,
  `parking_lot`, `rand`, `backoff` and their subtrees — **237 → 211 unique
  crates** (51 removed, 25 added).

  `k8s-openapi` moves to the `v1_34` feature, matching the fleet, instead of
  trailing it by six minors on `v1_28`. Only `core/v1 Pod` is used.

  Two behaviour notes, neither of which affects the shipped path: kube 4.x adds
  an OS-native trust-store fallback via `rustls-platform-verifier`, which engages
  only when no CA is configured — `incluster_dns` always supplies the
  service-account CA, so the shipped path is unchanged. And `Client::try_from`
  now requires a Tokio reactor; `create_client` is async, so it always has one.
  A unit test pins both, plus the rustls-0.23 crypto-provider trap that would
  otherwise be a runtime panic on first status write.

### Security

- **Per-launcher-pod scoped RBAC** (#515), behind `scopedLauncherRBAC.enabled`
  (default `false`). Every launcher pod — SwiftGuest, migration target,
  SwiftSandbox, and warm pool slot — now gets its own Role + RoleBinding
  granting `pods: get,patch` on **exactly its own pod** (and, for a guest,
  `swiftguests/status` on its own CR). Enabling the gate retires the shared
  namespace-wide RoleBinding, leaving those per-pod grants as the only access.

  This is **defence in depth, not the fix for #443**. RBAC is additive and the
  launcher ServiceAccount is shared, so scoping alone cannot stop an attacker who
  obtains the SA — the ValidatingAdmissionPolicy (`launcherSAGate`, v0.13.8) is
  what does. This bounds what the token is worth if it leaks another way.

  Scope was validated before the mechanism was built: a guest ran its full
  lifecycle on a live cluster under a hand-made self-only Role — boot, IP
  discovery, status reporting, stop — with zero RBAC denials, while
  `patch pod/<other>` was denied.

  A sandbox launcher is granted **no** `swiftguests/status`: it runs untrusted
  code and has no SwiftGuest CR to report to, so granting it would let an escaped
  sandbox forge guest status.

  Warm pool slots take two phases, because a slot pod is created by the pool but
  re-parented to a SwiftSandbox on checkout, so neither CR owns it for its whole
  life. The pool creates the grant owned by itself (the pod does not exist yet,
  and the grant must precede it), then hands ownership to the slot pod, which is
  the only owner whose lifetime matches. A pool also converges grants for slots
  it already has, so enabling the gate on a running pool does not cut off live
  slots.

  Object cost is two per launcher pod, garbage-collected with it. Failure to
  retire the shared binding is logged at ERROR and never blocks a workload from
  booting — the exposure in that case is exactly the pre-change posture.

  Requires `roles` and `delete` on `rolebindings` in the controller ClusterRole;
  `helm upgrade` covers this, but a controller image newer than its ClusterRole
  will log the failure and keep running.

---

## [v0.13.9] — 2026-08-14

A supply-chain release. Both cosign-bearing images drop from **48 fixable CVEs
(1 critical, 24 high) to 4 (0 critical, 3 high)**, the Go toolchain picks up 7
standard-library fixes, and a signing behaviour that could have leaked private
artifact digests is now caught by a test rather than shipped quietly.

No CRD schema changes, no API changes, no values changes.

### Upgrade

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.9 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # helm does not upgrade CRDs
```

### Security

- **cosign 2.6.5 → 3.1.3 in `sandbox-materialize` and `snapshot-oras`** (#486).
  48 fixable CVEs → 4 on each image, measured on the built images; the critical
  is gone. The four that remain are inside cosign's own build.

  Both images were pinned to 2.x because 3.x rejects `--tlog-upload=false`, the
  flag used to sign offline. **Dropping that flag is not the fix**: cosign 3.x
  then signs successfully, exits 0, and uploads the artifact digest to the
  **public Rekor**. For a private VM snapshot or an air-gapped golden image that
  is a disclosure. The signer now passes a signing-config declaring no
  transparency-log service, selects the dialect from the cosign major found at
  run time (so `swiftctl image publish` still works against an operator's own
  2.x install), and **refuses to sign** rather than falling back to the
  silent-upload form.

  Existing v2.6.5 signatures keep verifying. `hack/cosign-interop.sh` proves it
  across both majors in both directions, with negative controls, and fails on
  any transparency-log entry.

- **go 1.26.5 → 1.26.6** — 7 standard-library advisories reachable from our code
  (`net/url`, `html/template`, `crypto/tls`, `net/http`, `encoding/xml`,
  `encoding/asn1`). Not a regression from any change here: the same commit
  passed `govulncheck` and then failed it hours later on a database update.

### Fixed

- **swiftletd no longer logs a 403 at every sandbox exit** (#519). It was trying
  to patch a `SwiftGuest` CR that does not exist for a sandbox. Cosmetic —
  sandbox status was always reported correctly — but it named an RBAC denial on
  every run, which invites granting the privileged launcher ServiceAccount
  `swiftguests/status`. The existing `KUBESWIFT_REPORT_GUEST_CR` switch was
  applied to one of the three places that write the CR; it now covers all three.
  No RBAC change.

### Documentation

- The manual golden-image verify command was **wrong** and would have looked like
  an invalid signature: it omitted `--insecure-ignore-tlog=true`, which offline
  signatures require. Corrected, with an explanation of why the flag is not a
  weakening here.

---

## [v0.13.8] — 2026-08-13

Closes a privilege escalation. Anyone who could create an ordinary Pod in a
namespace where a guest or sandbox ran could reach **node root** — no SwiftGuest
required, no CRD access needed. If you run multi-tenant namespaces, this is the
release to take.

### Upgrade

Drop-in from v0.13.7 — no CRD schema changes, no API changes, no values changes
required.

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.8 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # helm does not upgrade CRDs
```

The new admission policy is **on by default** and cluster-scoped. It renders
only where the cluster serves `admissionregistration.k8s.io/v1
ValidatingAdmissionPolicy` (Kubernetes **1.30+**); on older clusters it is
silently skipped and nothing changes. Disable with
`launcherSAGate.enabled=false` if a policy engine of your own enforces the same
rule — but read the trust-boundary note in `docs/security-audit.md` first,
because turning it off restores the escalation.

### Fixed

- **A tenant who can create a Pod can no longer reach node root** (#443, #514).

  Launcher pods run `privileged: true` and are a node-level trust boundary.
  swiftletd needs `pods: patch` to report status, so the launcher
  ServiceAccounts carry it — and **Kubernetes has no RBAC gate on which
  ServiceAccount a pod may name**. So anyone able to create an ordinary Pod
  could write `serviceAccountName: kubeswift-launcher`, receive that token,
  patch the privileged launcher's `image`, and get node root. kubelet restarts a
  container whose spec hash changed regardless of `restartPolicy: Never`.

  v0.13.6's dedicated ServiceAccounts removed *incidental* inheritance and made
  the grant auditable, but did not close this. Neither would `resourceNames`
  scoping, which is what the issue originally proposed: RBAC is additive and the
  ServiceAccount is shared, so an attacker still inherits the union of every
  launcher pod name in the namespace. Both were tested on a live cluster before
  being ruled out.

  What closes it is a `ValidatingAdmissionPolicy` supplying the missing gate:
  only the KubeSwift controller may create a Pod naming a launcher
  ServiceAccount. A policy rather than a webhook deliberately — the rule matches
  every Pod CREATE, and a webhook with `failurePolicy: Fail` would make all pod
  creation in the cluster depend on our webhook server being up. Admission
  policies are evaluated in-tree.

  Validated on three clusters and two CNIs with the gate live: guest boot, GPU
  guest, live migration (including the `<guest>-mig-<uid>` destination pod),
  sandbox, and warm-pool slots (whose names are random) all admitted normally;
  both launcher ServiceAccounts refused to an ordinary pod. Zero unintended
  denials across the whole exercise.

- **RC releases were publishing an unsigned image** (#512, #513). `release-rc`
  still signed from a hand-written list of seven while building eight, so every
  RC shipped `sandbox-materialize` unsigned — the identical defect #497 fixed in
  `release-stable`, which had shipped it unsigned for five releases. RC now
  derives its sign list from the same digest-pinned refs the build emits and
  verifies its own signatures before publishing. Its pre-release body had
  drifted the same way, listing six of eight.

### Changed

- **The manifest policy checks render through one script**
  (`hack/render-lint-profile.sh`). `helm template` has no
  ValidatingAdmissionPolicy in its default capability set, so a
  capability-guarded template renders to nothing — CI would have linted the new
  security control without being able to see it, while reporting green. Both the
  coverage check and the workflow now share one render, and the coverage check
  asserts the policy is present.

- `sigstore/cosign-installer` v3 → v4 (#502). The explicit
  `cosign-release: 'v2.6.5'` pin is retained deliberately: v4 defaults to cosign
  3.0.5, which rejects `--tlog-upload=false` at runtime — the flag the offline
  artifact-signing path needs.

### Known issues

- **45 fixable CVEs (1 critical, 23 high) remain in the vendored `cosign`
  binary** shipped inside `snapshot-oras` and `sandbox-materialize` (#486).
  They are **not** in KubeSwift code and not in the VM runtime: they are in a
  signing helper's frozen dependency tree, which nothing in our tooling can
  bump. v2.6.5 is the newest 2.x, and 3.x needs the offline signing contract
  redesigned.

  Measured: linking cosign as a Go library instead of vendoring the binary would
  resolve **30 of the 45, including the only critical**, because Go's minimal
  version selection would build those packages at the newer versions this
  repository already carries. The remaining 15 are cosign's own sigstore
  dependencies. That work is gated on proving signature interop with signatures
  already in users' registries, so it is tracked rather than rushed.

---

## [v0.13.7] — 2026-08-11

A supply-chain release. Not one line of Go or Rust changed between v0.13.6 and
v0.13.7 — the diff is workflows, the chart, docs and dependency lockfiles. What
changed is how much of the release you have to take on trust: every prior
version asked you to believe that the images in the registry are what this
repository built, and this one proves it in the same job that publishes them.
Building that proof immediately turned up an image that had never been signed
at all.

### Upgrade

**`ui.image.tag` must be `v0.12.3` or newer**, and the chart now ships pinned to
it rather than tracking `latest`. The UI Deployment sets
`readOnlyRootFilesystem: true`, which earlier UI images cannot survive: they
generate their runtime config inside the web root, a directory no volume can make
writable without hiding the application. An older tag fails closed and loudly:

```
30-kubeswift-config-js.sh: can't create /usr/share/nginx/html/config.js: Read-only file system
```

If you override `ui.image.tag`, raise it in the same step as the chart upgrade.
The tag is still not chart-derived — kubeswift-ui releases on its own cadence, so
a chart upgrade will not move it for you.

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.7 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml) \
  --set ui.image.tag=v0.12.3
kubectl apply -f charts/kubeswift/crds/    # helm does not upgrade CRDs
```

Otherwise this is a drop-in upgrade from v0.13.6: no CRD schema changes, no API
changes, and no KubeSwift source changes at all. The binaries are rebuilt, so
they do carry the dependency updates and toolchain pins below, but no KubeSwift
logic differs from v0.13.6.

### Fixed

- **`sandbox-materialize` was shipping unsigned, and had been since it entered
  the release set** (#497). The sign list in `release-stable.yaml` was written by
  hand and covered eight of the nine published images. Probing the registry
  directly at v0.12.0, v0.13.0, v0.13.2, v0.13.4 and v0.13.6 finds no signature
  at any of them, while every other image at those same tags verifies — so
  anyone running `cosign verify` across the full set has been getting a failure
  on that one image for five releases, and every release job reported success.

  The sign list is now derived from the same digest-pinned refs the build step
  emits, so an image cannot be published without also being signed; and the
  release **verifies its own signatures and attestations before finishing**, so a
  signing failure now fails the release instead of producing a quietly unsigned
  artifact. v0.13.7 is the first release in which all nine images are signed.

  Re-verify any deployment that pinned digests on the assumption the whole set
  was signed. The images themselves were never in question — only the signatures.

- **The image scan queued 117 jobs on a single push** (#489). `paths:` filtering
  was applied to the `pull_request` trigger but not to `push`, so every merge to
  `main` re-scanned all nine images regardless of whether anything in them
  changed. Both triggers now carry the same filter.

### Added

- **The CI security programme (#466) is complete — five phases, four of them
  gating.** Each answers a different question, and they are deliberately gated
  differently, because a scanner that cries wolf gets deleted rather than tuned:

  | Phase | Asks | Gate |
  |---|---|---|
  | 1 — dependencies + secrets (#467) | is something we depend on known-vulnerable? is a credential committed? | fails the build |
  | 2 — images (#480) | is something *in the published image* vulnerable? | fails on **fixable** findings only |
  | 3 — SAST (#487) | did we write a bug? | **report-only** |
  | 4 — manifests + chart (#494, #495, #496) | would this chart render something we would reject in review? | fails the build |
  | 5 — signing + attestation (#497) | is what we published what we built? | fails the release |

  Phase 3 is report-only on purpose: gosec reports 86 findings on the current
  tree, all triaged and recorded as a baseline in the workflow header. Turning
  that red on day one would mean 86 things to clear before anyone could merge.

  Phase 4's policy baseline lives as per-object
  `ignore-check.kube-linter.io/<check>` annotations rather than a config-level
  `exclude:`, so a suppression is visible next to the object it excuses and
  applies only there. Each was verified by removing it and confirming the check
  actually fires. It also asserts what it renders: a default `helm template`
  covers one of five workloads, so a coverage check fails if a new workload is
  added without being linted.

- **`Verify release` workflow** — re-verify any published tag's signatures and
  attestations on demand (Actions → Verify release). Deliberately not on a
  schedule yet; see the header for why, and for what has to be true first.

- **Toolchains are pinned** — Go `1.26.5` (#488) and Rust `1.97.1` (#490),
  matching the builder images. A floating toolchain changes scanner output
  without anyone touching the repository, which makes a recorded baseline
  meaningless.

### Changed

- **The web console runs with a read-only root filesystem** (#507), with
  `emptyDir` volumes at `/tmp` and `/etc/nginx/conf.d` — the only two paths the
  image writes. See Upgrade above for the tag floor this requires.

- **The web console has its own empty ServiceAccount**, with
  `automountServiceAccountToken: false` (#495). It serves static assets; the
  browser talks to the gateway, not this pod, so it needs no Kubernetes identity
  at all. Previously it fell back to the namespace `default` ServiceAccount and
  mounted that token — verified present in the running pod before the fix.

- **`gpu-discovery` asserts `runAsNonRoot` + `RuntimeDefault` seccomp** (#495).
  The image already ran as uid 65534; the pod spec now states it, so a future
  base-image change cannot silently regress it.

- **kube and k8s-openapi are grouped for Dependabot** (#498). They are
  version-locked (kube 0.92 → k8s-openapi ^0.22, kube 4.2 → ^0.28), so ungrouped
  updates arrived as two PRs that could not build individually *and* did not
  combine into a working pair. Both were closed; the pair now travels together,
  including across a major bump.

- **The orphaned `webhook-server` image was removed** (#492). Admission webhooks
  are served by the controller-manager; nothing referenced it.

- Roughly twenty dependency updates across base images, GitHub Actions, Go and
  Rust — the routine half of Phase 1 doing its job.

---

## [v0.13.6] — 2026-08-10

A correctness release. Every item is a case where the system did the wrong thing
quietly — a seed silently discarded, a safety interlock watching the wrong field,
a controller idling while reporting healthy, an RBAC subject that outlived its
reason to exist.

### Upgrade

**Upgrade the chart, not just the image tag.** v0.13.6's controller watches
ServiceAccounts (the launcher-SA work), and that rule ships in this version's
chart RBAC. A controller image newer than its chart's RBAC cannot sync its
informer cache — and as of this release it now **exits non-zero** rather than
running idle, so the mismatch presents as CrashLoopBackOff instead of a cluster
where nothing reconciles. That is the intended behaviour, but it means an
image-only bump fails loudly where it used to fail silently.

```bash
helm upgrade kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift --version 0.13.6 \
  -n kubeswift-system -f <(helm get values kubeswift -n kubeswift-system -o yaml)
kubectl apply -f charts/kubeswift/crds/    # helm does not upgrade CRDs
```

Also note **`gateway.authMode: insecure` now refuses to render alongside any
chart-managed exposure** — `gateway.ingress`, `ui.ingress`, or a
LoadBalancer/NodePort Service for either. If you are running that combination
today you are serving an unauthenticated control plane; switch to
`authMode: oidc`, drop the exposure and use port-forward, or set
`gateway.allowInsecureIngress=true` to accept the risk deliberately.


### Fixed

- **A drained namespace now retires the legacy `default` launcher subject**
  (#443). Subject convergence only ran from a SwiftGuest or SwiftSandbox
  reconcile, so once the last guest in a namespace was deleted nothing
  reconciled there again and `default` stayed bound to the reporter ClusterRole
  forever — the namespace-wide `pods: patch` grant left behind in a namespace
  with no launcher to justify it, which is when it is least defensible. A small
  reconciler now watches the launcher RoleBindings themselves, so the object
  carrying the stale subject drives its own cleanup after every CR is gone.

- **Helper Jobs no longer mount a ServiceAccount token** (#443). Thirteen
  pod specs across image import/validate, kernel pull, root/data disk
  provisioning, snapshot s3/oci/cold-migration and clone download now set
  `automountServiceAccountToken: false`. None of them talks to the API server.
  Launcher pods are deliberately untouched — swiftletd needs its token to
  report status.

- **A NoCloud seed with no `metaData` no longer discards the operator's
  cloud-config** (#457). NoCloud is only recognised as a datasource when the
  seed disk carries a `meta-data` file; the renderer omitted the key when the
  field was empty, so cloud-init fell back to `DataSourceNone` and threw away
  `userData` entirely — no user, no SSH key, no hostname — while the guest
  booted, took a DHCP lease and reported Running/Ready. Nothing in `kubectl`
  indicated anything had gone wrong.

  The controller now synthesizes `instance-id: <namespace>-<guest>` +
  `local-hostname: <guest>` when neither `metaData` nor `metaDataFrom` is set.
  `instance-id` must be stable per guest because cloud-init keys "have I already
  run for this instance?" off it. This is what the clone path already did, which
  is why clones worked and ordinary guests did not. An explicit value always
  wins; only NoCloud is affected.

- **The chart's insecure-ingress interlock now triggers on actual reachability**
  (#459). It only checked `gateway.ingress.enabled`, while the documented way to
  publish the UI is `ui.ingress` — and the UI's nginx proxies the Connect RPCs to
  the gateway at same origin, so it exposes the identical control plane. A hub
  went out unauthenticated on a public address with the guard silent and
  `allowInsecureIngress` still `false`. The check now covers `gateway.ingress`,
  `ui.ingress`, and a `LoadBalancer`/`NodePort` Service for either — the last of
  which needs no Ingress object at all. `authMode: insecure` remains usable with
  no exposure (port-forward), and the override is unchanged.

- **A cache that never syncs is now fatal instead of silent** (#460). When RBAC
  denies a watched type, the reflector retries forever: the manager stays up, the
  pod stays Ready, and *nothing* reconciles — no controller starts until every
  informer syncs — so fresh resources sat with a completely empty `.status`, no
  pod and no event. The manager now waits a bounded 3 minutes and exits non-zero
  with the likely cause, turning an idle-but-healthy process into a
  CrashLoopBackOff next to the reflector's own `is forbidden` lines. A cancelled
  context (SIGTERM, lost leader election) is still a clean shutdown.

  Note this differs from a *missing CRD*, which already failed at informer
  construction — only the RBAC-denied case was invisible.

### Added

- **Launcher pods run as dedicated ServiceAccounts** (#456). Until now they used
  the workload namespace's `default`, and the reporter ClusterRole was bound to
  it — so every Job, sidecar, CronJob and debug pod in that namespace silently
  inherited `pods: patch` on a **privileged** launcher. Guests and sandboxes now
  get separate SAs (`kubeswift-launcher`, `kubeswift-sandbox-launcher`), and a
  sandbox launcher no longer receives `swiftguests/status` at all — it never
  needed it, and granting it would let an escaped sandbox forge conditions on any
  guest in the namespace.

  The binding *converges* rather than being created once: the new SA is always
  bound, and `default` stays bound only while a launcher pod is still running as
  it, so an in-place upgrade does not break VMs that keep their original SA until
  they next stop or migrate.

  **If you attach `imagePullSecrets` to the namespace `default` ServiceAccount**
  for a private registry, launchers no longer inherit them. Set
  `swiftletd.imagePullSecrets` so the chart puts them on the pod, where they
  apply regardless of SA — otherwise the first guest after upgrade is
  `ImagePullBackOff`.

  Read the scope honestly: Kubernetes has no RBAC gate on which ServiceAccount a
  pod may reference, so this removes *incidental* inheritance and makes the grant
  auditable — it does not stop someone who can create pods from naming the SA.
  See `docs/security-audit.md` and #443.

- **`swiftctl image publish` survives a registry rate limit** (#455). A 429 —
  or a 403 whose body says rate limit, which is how GitHub signals its secondary
  limit — aborted the whole publish and threw away every chunk already uploaded.
  It now retries with jittered exponential backoff and scales chunk size with
  artifact size. A plain 403 is still permission-denied and still fails fast;
  retrying it would just be a slow way to reach the same error.

- **Operator guide for apiserver audit logging** (#454) —
  `docs/operator/audit-logging.md`, including why a VM platform needs it and the
  k0s file-permission trap that makes the apiserver refuse to start.

- **`spec.schedulerName` on SwiftGuest**, and therefore on every SwiftGuestPool
  replica (the pool copies its template spec wholesale). It sets
  `pod.spec.schedulerName` on the launcher, which lets a guest opt into a
  kube-scheduler profile configured with the `NodeResourcesFit`
  `LeastAllocated` scoring strategy.

  This closes the gap in #418. `spreadPolicy: Spread` counts pods, so it will
  place the next replica on a node that is already nearly full as long as that
  node holds no more pods of the pool than its neighbours. The launcher has
  always requested the guest's real footprint — cpu equal to the vCPU count,
  memory equal to guest RAM plus overhead, requests equal to limits — so the
  scheduler could already score on utilization; what an operator had no way to
  express was how heavily free capacity should weigh. Naming a profile is that
  expression. The two compose: spread keeps replicas off one node,
  `LeastAllocated` breaks the tie toward the emptiest.

  `nodeName` still wins — direct binding skips the scheduler entirely, so the
  field is left unset on the pod rather than written as configuration that
  never ran. An unknown profile name leaves the pod Pending indefinitely and
  KubeSwift cannot warn about it, because the set of scheduler profiles is not
  exposed through the API; the guide says so plainly.

---

## [v0.13.5] — 2026-08-09

An incident release. Two SwiftGuests were deleted from a lab cluster and the
cause could not be established — not because the evidence was ambiguous, but
because none existed. The gateway had served traffic for 42 hours and written
three lines, all from start-up.

### Added

- **The gateway records every RPC.** Mutations are logged unconditionally with
  the service, method, impersonated user, cluster, namespace, object name and
  outcome; reads sit at `-v=1` because list/watch/telemetry poll continuously.

  Classification is *default-mutating*: a procedure counts as a read only if its
  name begins with a known read verb, so an RPC added later that nobody
  classifies is logged loudly rather than skipped silently.

  This matters more than it looks for this object. A SwiftGuest carries no
  finalizer and no owner reference, so a delete takes the object, its launcher
  pod and its events together and leaves nothing behind to inspect. The gateway
  is the only place such a call can be observed at all.

  **This records calls that go through the gateway.** A `kubectl delete` still
  leaves no KubeSwift-side trace — for that, enable apiserver audit logging.

### Fixed

- **The fleet view reported an unreachable cluster as an empty one**
  (kubeswift-ui #42). `ListGuests` is partial-fleet: a member that fails yields
  an `errors` entry while the RPC still returns OK. The UI cleared its table and
  repopulated from an empty list, then set the state to "live" — so a failed
  query rendered as a confident **"No VMs across the fleet."**, and self-healed
  on the next 3-second poll, making it near-impossible to catch in the act.

  A cluster that errors now keeps its last-known rows flagged stale, "live"
  means the whole fleet answered (a partial answer is "degraded"), and the
  "No VMs" message is only shown when every member actually replied.

- Deleting a VM from the UI now requires typing its name. The previous yes/no
  confirm was not an adequate gate for an irreversible action that leaves
  nothing behind, and afterwards is indistinguishable from a delete nobody
  performed.

### Upgrade notes

No API, CRD or chart-value changes. **kubeswift-ui v0.12.2** carries the fleet
fix; the gateway change is independent and needs no UI update.

---

## [v0.13.4] — 2026-07-28

Second security pass. A UI-focused review found a class of defect in the v0.11.0
guided forms, and closing out every remaining finding from both reviews produced
six more fixes across the gateway, controller, chart and launcher. Validated on
the dev cluster — including the two items previous releases could only unit-test.

### Action required on upgrade

- **The rendered cloud-init seed is now a Secret, not a ConfigMap.** Anything
  reading `<guest>-seed` as a ConfigMap must read the Secret instead. A guest
  that is already running keeps its ConfigMap until it is next recreated (the
  controller will not delete it out from under a live pod); guests created after
  the upgrade never get one.
- **The console and sandbox WebSocket planes now expect the bearer as a
  `Sec-WebSocket-Protocol` subprotocol.** `?token=` still works and is logged as
  deprecated, so an older UI keeps functioning — but **kubeswift-ui must be at
  v0.12.0 or later** to use the new form. Upgrade both.
- **`auth-mode=insecure` now refuses cross-origin WebSocket upgrades** even with
  `gateway.corsAllowOrigin="*"`. Set an explicit origin, or use a real auth mode.
  No change for `oidc`/`token` deployments.
- **SwiftKernel is now validated at admission.** An `ociRef.image` containing
  shell metacharacters or `..`, or a `kernelCmdline` with a newline, is rejected.
- `make deploy` (kustomize) now installs 9 webhooks instead of 7 — SwiftSnapshot
  and SwiftRestore were silently missing.

### Fixed

- **Guided forms silently rewrote fields the operator never touched**
  (kubeswift-ui #37). `hydrate()` failed to recognise a variant and `build()`
  overwrote the subtree. The PodSpec editor rebuilt from scratch, dropping
  `automountServiceAccountToken`, `initContainers`, `envFrom`, `capabilities`,
  `seccompProfile`, `affinity`, probe tuning, extended resources like
  `nvidia.com/gpu`, env `valueFrom` and volumeMount `subPath`;
  `allowPrivilegeEscalation: false` was not even expressible; unmodelled volume
  types became `emptyDir` while keeping the name, so mounts still resolved onto
  an empty tmpdir. A SwiftSnapshotSchedule on the s3 or oci backend was rewritten
  to `local`, silently redirecting offsite backups to node disk; a SwiftImage on
  the oci source lost its cosign `verifyKeySecretRef`.
- **The WebSocket bearer travelled in the query string** (#445) and so was
  written to every access log on the path — the UI's nginx and any ingress in
  front of it — leaving replayable ID tokens readable by anyone with `pods/log`.
- **`CheckOrigin` accepted every origin** (#445). Harmless under a real auth mode,
  but under `auth-mode=insecure` any page the operator visited could open a
  console or a sandbox shell.
- **Cloud-init user-data sourced from a Secret was re-materialized into a
  plaintext ConfigMap** (#446) — SSH keys, passwords and join tokens readable
  with `get configmaps`.
- **controller-manager ran with no `securityContext`** (#447), alone among the
  components this project ships.
- **Release workflows ran Actions on floating tags** while holding
  `id-token: write` for cosign keyless signing (#447).
- **SwiftKernel had no validating webhook at all** (#448), and the snapshot
  host-path guard existed only in the webhook — which is disabled by default.
- **A SwiftGuest pinned to an unschedulable node stalled silently** (#449,
  closes #444). The taint check ran after the root-disk clone Job had already
  pinned to the same node, so reconcile never reached it.
- **Sandbox `restricted` egress was bypassable by source-address spoofing**
  (#449). The policy chain was entered on `-s <subnet>`; the guest configures its
  own NIC, so a forged source did not match the jump and skipped every DROP.
  IPv6 had no rules at all.

### Changed

- `migration.mtls` stays **off** by default; its documentation now states plainly
  that a cross-node live migration streams guest RAM in the clear when it is off,
  and that enabling it is a hard cert-manager dependency.

---

## [v0.13.3] — 2026-07-26

Security release. A five-domain review (gateway auth, RBAC/chart/containers, UI,
VM runtime, supply chain) produced eight fixes. Every one carries a regression
test that was verified to fail without its source change.

### Action required on upgrade

- **`gateway.authMode` now defaults to `oidc`** (was `insecure`, which performs no
  authentication at all). The gateway is not deployed unless `gateway.enabled=true`
  or `federation.role=hub`, so a bare install is unaffected — but if you enable the
  gateway you must now configure an IdP, or set `gateway.authMode=insecure`
  deliberately. The chart also refuses `authMode=insecure` together with
  `gateway.ingress.enabled`; override with `gateway.allowInsecureIngress=true`.
- **SwiftGuest host paths are confined to an allowlist that is empty by default.**
  `spec.filesystems[].source.hostPath` and vhost-user socket directories are
  rejected until an operator opts in with `swiftGuest.allowedHostPathPrefixes`.
  `pvcRef` shares are unaffected. See `docs/virtiofs.md`.
- **`spec.interfaces[].mac` must be a canonical MAC.** Previously unvalidated.
- **The `manage-rbac` capability no longer grants `escalate`/`bind`**, so the UI's
  Admin role can no longer grant permissions its holder does not already have.

### Fixed

- **Gateway `ListClusters`/`WatchClusters` were unauthenticated** — both returned
  every member cluster's apiserver URL, version and condition messages to any
  caller that could reach the port, and `WatchClusters` streamed it live. (#434)
- **Secret redaction was bypassed by the kubectl annotation.** Only `data` and
  `stringData` were stripped, so a Secret created with `kubectl apply` still
  carried its plaintext `stringData` in
  `kubectl.kubernetes.io/last-applied-configuration`. (#434)
- **OIDC claims could assert `system:masters`.** Claim values were copied verbatim
  into the impersonation headers with no reserved-prefix guard. (#434)
- **Command injection in the image-import and kernel-pull Jobs.** `fmt.Sprintf("%q")`
  is a Go quoter, not a shell quoter — it leaves `$` and backticks intact — and the
  result was placed inside shell double quotes. A SwiftImage URL or SwiftKernel OCI
  reference containing `$(...)` executed as root in a privileged container. Values
  now ride as environment variables. (#435)
- **The Cloud Hypervisor binary was downloaded without integrity verification**,
  while the firmware beside it was already checksum-pinned. Both architectures are
  now pinned. (#436)
- **Verify-before-boot had a TOCTOU in `sandbox-materialize`** — it verified one
  digest and then re-resolved the tag, so a tag swap between the two defeated
  `verifyKeySecretRef`. It now materializes the digest it verified. (#436)
- **Unconfined SwiftGuest host paths.** `hostPath: /` mounted the node root
  read-write into a tenant's VM. (#437)
- **`spec.interfaces[].mac` reached a sourced shell file**, so a MAC containing a
  command substitution executed in the privileged launcher. (#439)
- **`spec.nodeName` bypassed the scheduler's taint check.** Direct pod binding is
  deliberate (live migration depends on it), so the taint predicate is now
  reproduced in the controller instead of changing the binding. (#439)
- oras-go bumped for GO-2026-5880; both CI workflows declare least-privilege
  `permissions`. (#436)

### Changed

- The host-path allowlist is enforced in the controller as well as the validating
  webhook, so it holds on installs running with `webhook.enabled=false`. (#441)
- `docs/security-audit.md` SEC-01/02/03 move from RESOLVED to **ACCEPTED**: the
  capability-scoped launcher was implemented and then reverted because it broke
  QEMU boot, so every launcher is privileged by design. README and the GPU and
  operator docs said otherwise and are corrected. The consequence is recorded
  plainly — the launcher pod is a node-level trust boundary. (#438)

### Known

- The launcher pod runs as the namespace `default` ServiceAccount, which is bound
  `pods: get,patch`. Anyone able to create a pod in that namespace inherits it and
  can patch the privileged launcher's image. A dedicated ServiceAccount is planned
  but does not by itself close this — Kubernetes does not gate which ServiceAccount
  a pod may reference. Tracked.

---

## [v0.13.2] — 2026-07-24

Gateway enablement for permission-aware, general-purpose Kubernetes resource CRUD
in the kubeswift-ui Explorer. **No runtime, CRD, or migration change** — the
launcher and controller behave exactly as in v0.13.1; this release is the gateway
+ docs.

### Added
- **`ResourceService.CanI`** — a batch access-review RPC. The gateway runs a
  `SelfSubjectAccessReview` per (kind, verb, namespace) check through the user's
  own impersonated client, so the UI can hide create/update/delete actions the
  user can't perform instead of firing them and surfacing a denial. Fail-closed;
  needs no extra gateway RBAC (it is a self-review).
- **Broadened explorer catalog** — the ResourceService now surfaces the common
  native kinds for browse + (RBAC-gated) CRUD: Deployments, StatefulSets,
  DaemonSets, ReplicaSets, Jobs, CronJobs, Ingresses, and a new **Access**
  category (ServiceAccounts, Roles, RoleBindings, ClusterRoles,
  ClusterRoleBindings). Every call stays impersonated and gated by the user's
  Kubernetes RBAC; Secret values remain redacted on read.

Pairs with kubeswift-ui v0.10.0 (the proactive action gating + guided
Secret / ConfigMap / Service create forms).

## [v0.13.1] — 2026-07-23

Adds the sandbox-interactivity backend for kubeswift-ui and folds in the v0.13.0
doc sweeps. **No runtime, CRD, or migration change** — the launcher and
controller behave exactly as in v0.13.0; this release is the gateway + docs.

### Added

- **Gateway sandbox logs + interactive exec/attach** — two raw-WebSocket planes
  for kubeswift-ui: `/sandbox-logs` (read-only, `tail -F` the microVM console
  log) and `/sandbox-exec` (an interactive shell: pod-exec → the in-guest vsock
  agent → the `internal/guestagent` frame protocol). Both mirror the existing
  serial-console plane — a raw WebSocket (browsers can't do bidirectional
  Connect) with the bearer token on the query string, authorized by the
  impersonating client. **No proto, RBAC, or chart change**: new routes on the
  existing gateway listener, reusing `internal/guestagent`.

### Docs

- Install snippets across the docs now pin the current chart version (the
  `helm --version` lines had lagged at 0.11.0).

The matching **kubeswift-ui v0.8.0** ships the sandbox **Logs** + interactive
**Shell**, a guided sandbox-create wizard (model preload / scratch disk / GPU
profile / warm-pool checkout), a snapshot-schedule drawer with suspend/resume,
Fabric Manager partitions in the GPU node drawer, and a kernel drawer.

---

## [v0.13.0] — 2026-07-23

Moves the runtime to **Cloud Hypervisor v53.0** and adopts the safe v53 leverage wins.
The headline is a migration-internals rework forced by v53, done so live migration is
unchanged for operators: `vm.send-migration` became non-blocking in v53, so the
source-side completion gate now polls instead of relying on the call blocking. Two v53
opportunities were investigated and **deliberately not taken** because cluster
validation proved each would regress or was impossible — see below.

### Changed

- **Cloud Hypervisor v52.0 → v53.0** in the swiftletd image. The paired `CLOUDHV.fd`
  firmware is unchanged (validated on the v53 binary). Free fixes ride along: the guest
  clock now advances across snapshot/restore/migration, post-migration GARP speeds L2
  reconvergence, the memfd private-mapping memory regression is reverted, and
  guest-triggerable VMM panics are hardened (strengthening the SwiftSandbox boundary).
- **Source-side live-migration completion detection reworked for v53's non-blocking
  `vm.send-migration`** (cloud-hypervisor#8021). `send-migration` now returns the instant
  CH accepts the migration, so swiftletd polls `vm.info` until the source CH exits
  (success) or the deadline passes (failure, guest auto-resumed). Version-gated: on CH
  ≤ v52 the historic single-probe path is byte-identical. `receive-migration` remains
  blocking, so the destination handler is unchanged. Live migration behaviour and
  downtime are unchanged for operators.
- **Generic vhost-user CLI key `virtio_id` → `device_type`** (cloud-hypervisor#8564).
  Emitted to CH only; the `virtioId` CRD/RuntimeIntent field is unchanged.

### Added

- **`reserve=on` on guest memory** (cloud-hypervisor#8350): CH reserves guest-RAM commit
  at VM creation and fails fast with `ENOMEM` instead of a later out-of-memory kill.
- **Optional `--seccomp` mode via `KUBESWIFT_SECCOMP`** (`true|false|log|errno`;
  cloud-hypervisor#8578). Unset keeps CH's default (kill on violation); `errno` returns
  `EPERM` instead of killing the VMM — a debugging aid, off by default.
- **`swiftctl console` now replays the boot log** when attached after boot — CH v53
  buffers pre-connect serial-socket output (cloud-hypervisor#8322).

### Investigated, not adopted (validated regressions)

- **Native CH migration mTLS** (cloud-hypervisor#8053) was evaluated as a replacement for
  the stunnel sidecar and **rejected**: it connects to the destination by DNS name, and
  OVN-Kubernetes primary-UDN launchers cannot resolve cluster DNS (proven on-cluster), so
  it would break live migration for multi-node guests. The stunnel transport (already
  mutual TLS, pod-to-pod, IP-based) is retained.
- **Unprivileged GPU launchers via pre-opened VFIO/iommufd FDs** (cloud-hypervisor#8287)
  was spiked on real hardware and **rejected**: CH v53's iommufd DMA-map fails (`EFAULT`)
  for the test GPU regardless of memory backing, so the privileged legacy-VFIO GPU path
  is retained. May be revisited if a future CH release fixes iommufd.

---

## [v0.12.1] — 2026-07-19

A networking patch release: give a `SwiftGuest` a second, cross-node-routable NIC on
top of its node-local NAT primary, and fix an MTU blackhole on overlay CNIs. Together
these let a guest be a node in a multi-node cluster where the primary pod network is
not itself node-routable — validated on OVN-Kubernetes and on Calico VXLAN.

### Added

- **Secondary NAD interface IP hand-off.** A guest can attach a secondary
  NetworkAttachmentDefinition interface — an OVN-Kubernetes `layer2` secondary UDN, or
  a plain bridge / VXLAN-mesh NAD — that carries its own routable, cross-node IP into
  the guest, alongside a node-local NAT primary. The launcher reads the CNI-assigned
  address off the Multus interface and hands it to the guest by MAC (fixed-lease
  dnsmasq), and the controller stamps the guest MAC and a per-interface `IPAMClaim` on
  every OVN-Kubernetes NAD interface. The secondary hands **no default gateway**
  (`--dhcp-option=option:router`), so it does not shadow the primary's default route
  with a dead end on an isolated L2 — it keeps only its on-link subnet route for
  node-to-node reachability. (#419)

### Fixed

- **NAT guests now receive the pod's overlay MTU.** The primary NAT dnsmasq never
  handed the guest an MTU, so on an overlay CNI (Geneve/VXLAN, pod MTU < 1500) the
  guest kept 1500 and silently dropped every packet larger than the path MTU — no ICMP
  fragmentation-needed reaches the guest, PMTU discovery cannot recover, and TLS
  handshakes and package downloads hang. The guest is now handed the pod egress
  interface's MTU (`--dhcp-option=option:mtu`). No-op on a 1500-MTU cluster. (#419)

---

## [v0.12.0] — 2026-07-17

GPU sandboxes graduate from a DRA-only spike to a complete feature: `SwiftSandbox`/
`SwiftSandboxPool` gain a **native SwiftGPU allocation backend** (`spec.gpuProfileRef`,
alongside the existing DRA `gpuResourceClaim`), **warm GPU pools** that hold pre-booted
GPU slots for sub-second checkout, and **model preload** (`spec.model`) so an inference
checkout starts with weights already resident. Sandboxes also gain a
**scratch/persistent block disk** (`spec.scratchDisk`) and a working
`spec.imagePullSecret`. The QEMU **Tier-2/3 HGX topology runtime** ships — Tier 2
(`hgx-shared`, host Fabric Manager) is now allocatable and boots on the full generated
topology; Tier 3 (`hgx-full`, in-guest Fabric Manager) is rejected at allocation, since
the NVSwitch-into-guest passthrough isn't wired yet. The web console's Explorer now
lists sandboxes generically, retiring the dedicated gateway `SandboxService`.

### Added

**Tier-2/3 HGX QEMU topology runtime**
- The QEMU launch path now renders the full GPU topology the controller has always
  computed (previously dropped as a documented "when hardware is available" stub,
  leaving a flat PCI layout that CUDA rejects): each SXM device behind its own
  `pcie-root-port` (unique chassis/slot per QEMU docs/pcie.txt), `x-no-mmap=true`
  large-BAR handling, per-NUMA-node shared memory backends + `-numa` bindings,
  optional 1G/2M hugepage backing, SMP sockets matching the NUMA layout, and
  post-spawn vCPU→host-CPU pinning via QMP `query-cpus-fast` + `sched_setaffinity`
  — usable today for **Tier 2** (`hgx-shared`). The builder can also emit NVSwitch
  device-passthrough args for **Tier 3** (`hgx-full`), but Tier 3 allocation is
  rejected (see Fixed below), so that path isn't reachable through the controller
  yet. Grounded in the NVIDIA HGX Shared NVSwitch Passthrough Integration Guide
  (WP-12736-002). Validated without GPU hardware by `make verify-qemu-topology`,
  which boots the builder's exact args on the shipping QEMU with emulated PCIe
  endpoints substituted on the same root ports; VFIO/NVLink/Fabric-Manager runtime
  behaviour still requires real HGX hardware.

**GPU sandboxes — two allocation backends, warm GPU pools, model preload**
- **Pass a GPU into a `SwiftSandbox` via either backend.** `spec.gpuResourceClaim`
  (DRA — the scheduler + a DRA driver allocate at pod-schedule time) or
  `spec.gpuProfileRef` (native SwiftGPU — the SwiftGPU controller allocates at
  controller time), mutually exclusive. Either way a `gpu-init` container binds
  VFIO and the sandbox boots firmware-less (mode-3) with the GPU passed through —
  an ephemeral VM boundary around GPU inference / untrusted GPU code. The NVIDIA
  driver rides the guest OCI image and loads at start; a GPU sandbox boots the
  module-capable **`gpu-sandbox`** kernel profile (selected automatically). GPU
  nodes must also be kernel nodes. Single Tier-1 GPU per sandbox; multi-GPU /
  multi-node remain scoped follow-ups (#390). Cluster-validated on a GTX 1080
  (`nvidia-smi` in the guest). Runbook: `docs/sandbox/gpu-sandboxes.md`.
- **Native SwiftGPU allocation backend for sandboxes (`spec.gpuProfileRef`).** The
  SwiftGPU controller allocates the device(s) at controller time against a
  `SwiftGPUProfile` + `SwiftGPUNode` (no ResourceClaim), stamps `status.gpu`, pins
  the sandbox to the allocated node, and `gpu-init` binds the specific BDF(s) — the
  same allocation core the native SwiftGuest path uses. `tier: pcie` only;
  `hgx-shared`/`hgx-full` are rejected at allocation (`GPUAllocated=False` reason
  `UnsupportedTier` — use a SwiftGuest for the QEMU HGX path). (#410)
- **Warm GPU pools (`SwiftSandboxPool.spec.gpuProfileRef`).** Setting
  `gpuProfileRef` on a pool makes every warm slot a GPU sandbox holding a native
  SwiftGPU allocation, pre-booted so a checkout is sub-second instead of a cold GPU
  boot. Trades an idle GPU per warm slot for latency — size `minWarm` to the free
  GPU count. GPU pools warm only on nodes that are both `gpu-node` and
  `kernel-node`; `tier: pcie` only. A checking-out `SwiftSandbox` sets `poolRef`
  alone — never a GPU field — and inherits the slot's GPU implicitly (the webhook
  rejects `poolRef` + either GPU field on a user-authored sandbox: a GPU sandbox
  always boots cold, so the slot's GPU shape, not the claimant's request, is what
  matters). (#412)
- **Model preload (`spec.model`, on both `SwiftSandbox` and
  `SwiftSandboxPool`).** Mounts a read-only, node-shared model artifact — an OCI
  image whose filesystem holds the weights — into the sandbox over virtio-fs
  (default `/model`). Materialized once per node (digest-keyed cache,
  cosign-verifiable via `verifyKeySecretRef`) and shared read-only from the host
  page cache, so a warm GPU pool with a preloaded model needs neither a cold GPU
  boot nor a cold model load on checkout. (#414)

**Sandbox scratch disks + private-registry pulls**
- **Scratch / persistent block disk (`SwiftSandbox.spec.scratchDisk`).** Attaches
  one secondary block disk to the sandbox guest — for build caches, dataset
  staging, checkpoints, or a GPU model/weight cache — beyond the ephemeral
  RAM-backed rootfs overlay. `blank` provisions a new, sandbox-owned, sized Block
  PVC (GC'd with the sandbox); `pvcRef` attaches an existing Block PVC that
  persists beyond it. Reuses the v0.4.2 blank-data-disk runtime path (raw
  `--disk`, no filesystem mount) — the workload runs `mkfs`+`mount` itself. New
  `ScratchDiskReady` condition gates boot on the PVC being Bound. (#411)
- **`spec.imagePullSecret` is now wired through the sandbox materialize path**
  (on both `SwiftSandbox` and `SwiftSandboxPool`, and for `spec.model`'s image).
  Resolves the named docker-registry Secret and attaches it to the
  materialize/pool pods so a private-registry rootfs or model image pulls
  correctly; an invalid or missing secret surfaces as `ImagePullSecretInvalid`
  rather than a generic pull failure. (#402)

**Gateway Explorer sandbox catalog**
- **The web console's Explorer replaces the dedicated gateway `SandboxService`.**
  `SwiftSandbox`/`SwiftSandboxPool` are now surfaced through the generic
  ResourceService/Explorer resource catalog (phase/image/node/IP and
  phase/warm/claimed/min columns) instead of a bespoke Connect-RPC service — one
  fewer service to keep in sync as the sandbox CRD surface grows. (#387) The
  v0.11.0 `SandboxService` is removed. (#401)

### Fixed

- **Shared-NVSwitch GPU allocation now couples GPU selection to the Fabric
  Manager partition membership.** Previously the allocator picked GPUs by NUMA
  locality and an FM partition by count *independently* — but the NVSwitch
  fabric only allows NVLink among the GPUs **within** the activated partition
  (NVIDIA WP-12736-002), and FM physical IDs do not follow lspci order, so a
  Tier-2 `hgx-shared` guest could receive one partition's GPUs while a
  *different* partition was activated: no NVLink for that tenant and a fabric
  cross-wired against the next one. The partition is now the unit of
  allocation (`findAndAllocate`, the migration `ReserveOnNode` primitive, and
  the `GPUNodeHasCapacity` pre-flight all select a free partition whose member
  GPUs are all free and hand the guest exactly those members). Proven with a
  hardware-faithful HGX H100 fixture built from the NVIDIA guide's real BDFs,
  Module-ID mapping, and partition table — the mismatch reproduced verbatim on
  the old code.

- **GPU discovery now translates Fabric Manager partition membership from GPU
  Module IDs to device indices.** `gpu-discovery` wrote
  `SwiftGPUNode.status.fabricManager.partitions[].gpuIndices` straight from the
  parsed FM partition listing, treating the values as device indices — but FM
  expresses membership in GPU physical/Module IDs (`nvidia-smi -q` "GPU Module
  Id"), which do not follow lspci order (NVIDIA WP-12736-002). The membership
  the shared-NVSwitch allocator consumes was therefore wrong on real HGX
  baseboards. Discovery now joins the Module IDs from `nvidia-smi -q` with the
  lspci BDF→index order and translates each partition into device-Index space;
  an unmapped ID is dropped (safe under-count, never a wrong-NVLink one) and an
  empty map (no `nvidia-smi`) degrades to identity with a prominent warning.
  HGX deployments must provide `nvidia-smi` to the discovery pod. No effect on
  the PCIe path (no Fabric, identity pass-through).

- **Shared-NVSwitch allocation now enforces the Fabric Manager version match.**
  `SwiftGPUProfile.spec.fabricManager.requiredVersion` (the guest driver
  version) had no consumers; per NVIDIA WP-12736-002 the host Fabric Manager
  version must exactly match the guest driver version in shared mode or the
  partition attach fails — a broken fabric, not a boot failure. The allocator,
  the migration `ReserveOnNode` reserve, and the `GPUNodeHasCapacity` pre-flight
  now reject a version-mismatched node (shared mode only; full mode runs FM in
  the guest), and the `GPUAllocated=NoCapacity` condition names the mismatch
  rather than reporting a bare "no capacity".

- **SwiftGuest GPU allocation now rejects `tier: hgx-full` (Tier 3) instead of
  silently routing it through the QEMU path.** The native SwiftGPU backend
  previously treated `hgx-full` the same as `hgx-shared` (Tier 2, host Fabric
  Manager) and would allocate a Tier 3 guest onto the same QEMU runtime — but
  the in-guest Fabric Manager / NVSwitch-into-guest passthrough isn't wired, so
  an `hgx-full` guest would fail at boot/fabric time rather than at allocation
  (a silent-failure-shaped gap, not a clean rejection). `nativeBackend.Prepare`
  now returns an `UnsupportedTierError` for `hgx-full`, surfaced as
  `GPUAllocated=False` reason `UnsupportedTier` — mirroring the SwiftSandbox
  native GPU path's existing tier gate. `tier: hgx-shared` (Tier 2) is
  unaffected and allocatable on the topology runtime above. (#416)

- **Sandbox kernel build was silently re-using a stale `.config`, shipping a
  non-monolithic kernel.** Buildroot applies `configs/sandbox-linux.config` (plus
  any profile fragment) at its `linux-configure` step and then STAMPS it, so a
  later edit was ignored on incremental builds — the `sandbox` kernel had shipped
  `CONFIG_MODULES=y` even though the config had said `=n` for months. `make build`
  now re-applies the config whenever it changed and prints the built
  `CONFIG_MODULES`. Republished `kernels/sandbox:6.6.13` (now genuinely monolithic)
  and `kernels/gpu-sandbox:6.6.2`. (#415)

- **Sandboxes without `spec.workingDir` panicked on kernel 6.6.10** (regression
  from v0.11.0's cold-path workingDir change). The bridge-initramfs runs `set -u`
  but only assigned `$WORKDIR` when a workingDir was set, so the no-workingDir case
  — the common one — hit `WORKDIR: parameter not set`, killing PID 1 ("Attempted to
  kill init"). Fixed by initialising `WORKDIR=""`; ships as sandbox kernel
  **6.6.11** (bump the `SwiftKernel sandbox` OCI ref). Operators on 6.6.10 should
  move to 6.6.11.

### Removed

- **`SwiftSandboxPool.spec.idleTTL`** — the field was accepted but never honored
  (a no-op). Scale-to-zero on a quiet pool is done via the scale subresource + an
  HPA with `minReplicas: 0` on `minWarm`, which the pool already supports; the
  dead field is removed to stop implying behaviour that didn't exist. Existing
  pools that set it are unaffected (it was ignored before and is pruned now).

---

## [v0.11.0] — 2026-07-13

MicroVM platform expansion. Surfaces **SwiftSandbox / SwiftSandboxPool in the
kubeswift-ui** (a new gateway `SandboxService` read + write plane and live UI
views), adds **image signing** and a **virtio-fs rootfs** option to sandboxes,
honors `spec.workingDir` on cold boot, and dedups warm-pool image pulls. Builds
on the v0.10.0 warm-pool arc; all cluster-validated on the dev fleet.

### Added

**MicroVM UI surfacing (SwiftSandbox / SwiftSandboxPool in the web UI)**
- A new gateway **`SandboxService`** (Connect-RPC): a fleet-fan-out read plane
  (`ListSandboxes` + a `WatchSandboxes` server-stream, `ListSandboxPools`, detail
  RPCs — per-cluster error surfacing + impersonation) and a write plane
  (`CreateSandbox`/`DeleteSandbox`, `CreateSandboxPool`/`DeleteSandboxPool` as the
  signed-in user). The kubeswift-ui gains a live **Sandboxes** view (sandbox +
  warm-pool tables) and a create drawer. The member RBAC role gains
  `sandbox.kubeswift.io` get/list/watch/create/delete.

**Sandbox virtio-fs rootfs**
- **`SwiftSandbox.spec.rootfsMode: block|virtiofs`** (and the same on
  `SwiftSandboxPool`; default `block`). `virtiofs` shares the unpacked OCI rootfs
  tree over virtio-fs (tag `sandboxroot`) instead of a read-only ext4 disk —
  skipping `mkfs.ext4` and the ext4 size floor, and sharing the host page cache.
  Same RO-base + writable tmpfs-overlay semantics as block. swiftletd gains an
  `is_sandbox` discriminator (independent of the block rootfs) so a virtio-fs
  sandbox keeps the sandbox serial-to-file / config-disk behaviour; the config
  disk moves to `/dev/vda` (no block rootfs precedes it).

**Sandbox image signing (verify before boot)**
- **`SwiftSandbox.spec.verifyKeySecretRef`** (and `SwiftSandboxPool.spec.verifyKeySecretRef`)
  — a Secret holding a cosign public key (`cosign.pub`). When set,
  `sandbox-materialize` resolves the image digest and runs `cosign verify
  <repo>@<digest>` **before** materializing a single layer; a missing or invalid
  signature fails the init container, so the sandbox goes `Failed` and never boots
  an unverified rootfs. A pool verifies every warm slot. Mirrors `SwiftImage`'s
  `spec.source.oci.verifyKeySecretRef`, reusing the proven `internal/oci.Verify`.
  Immutable after create; requires a TLS registry (cosign speaks HTTPS only).

### Changed

**Sandbox `spec.workingDir` honored on cold boot**
- The bridge-initramfs ran the workload as `chroot /newroot argv`, which cannot
  set the working directory, so `spec.workingDir` was accepted-but-ignored on the
  cold-boot path (it already worked on warm-pool checkout via the vsock agent).
  The bridge now parses the config-disk CWD and, when set, runs the workload via
  the guest agent's new one-shot mode (`kubeswift-guest-agent --run` — chroot +
  chdir + exec in one process, distroless-safe, foreground so the bridge stays
  PID 1). Ships as sandbox kernel `6.6.10` (initramfs-only; bzImage unchanged).

**Sandbox warm-pool efficiency**
- `sandbox-materialize` now takes a **node-local per-digest lock** around the
  pull+extract step, so concurrent materializes of the same image on the same
  node (warm-pool slots when `minWarm` exceeds the node count, or co-located
  sandboxes) serialize — the first pulls, the rest cache-hit — instead of N
  redundant parallel pulls of the same layers. The digest cache was already
  correct (atomic rename); this removes the wasted bandwidth.

### Docs

- Clarified the networking operations guide. Community contribution — thanks
  [@evrardjp](https://github.com/evrardjp) (#377).

---

## [v0.10.0] — 2026-07-13

Adds **SwiftSandbox warm pools** — a `SwiftSandboxPool` keeps N pre-booted,
workload-less microVMs ready so a `SwiftSandbox` with `spec.poolRef` checks out
in sub-second time instead of paying the ~15s cold materialize + boot. Built for
bursty same-image workloads (CI fan-out, AI-agent step execution). Ships the
feature complete: checkout claims a warm slot and injects the workload over
vsock (consume-and-replenish), the pool scales like a `SwiftGuestPool`, and
warming is image-independent so distroless images can be pooled. All
cluster-validated on the dev cluster.

### Added

**Warm pools (`SwiftSandboxPool`)**
- `SwiftSandboxPool` CRD + controller — maintains a warm buffer of pre-booted
  slots for one image (`minWarm`/`maxWarm`), node-spread one-per-node across
  kernel-nodes. (#363, #364)
- **`SwiftSandbox.spec.poolRef`** — checkout claims a warm slot (CAS re-parent)
  and injects the sandbox's `command`/`args`/`env` over vsock, sub-second; the
  consumed slot is destroyed and the pool replenishes. Falls back to the cold
  path on a miss (no warm slot, or no command). (#365, #366)
- **Scale subresource** — `kubectl scale sboxpool <name> --replicas=N` sets the
  warm buffer and an HPA can target it; scale-down drains excess slots, so an
  HPA with `minReplicas: 0` on the checkout cold-rate drains a quiet pool and
  re-warms on demand. (#370)
- **Image-independent warming** — a warm slot idles in the initramfs
  (`kubeswift.idle=1`) instead of running the image's `sleep`, so distroless
  images (no shell/sleep — the untrusted-code case) can be pooled. Kernel
  `kernels/sandbox:6.6.9`. (#372)
- **Image-env merge** — a checkout's injected workload gets the pool image's
  config env merged with `spec.env` (parity with a cold sandbox), resolved once
  at materialize with no per-checkout pull. (#371)

**Observability**
- `kubeswift_sandbox_checkouts_total{result}` (hit/cold), `kubeswift_sandbox_total{result}`
  (completed/failed), and state gauges `kubeswift_sandboxes` / `kubeswift_sandbox_pools`
  by phase + per-pool `kubeswift_sandbox_pool_{warm,claimed}_replicas`. New
  **Sandboxes & Warm Pools** Grafana dashboard. (#367, #373)
- `swiftctl sandbox logs`/`exec`/`attach` now target a checked-out sandbox's
  claimed slot (via `status.podRef`). (#369)

Operator guide: [`docs/sandbox/warm-pool.md`](docs/sandbox/warm-pool.md). (#368)

---

## [v0.9.0] — 2026-07-12

Adds **SwiftSandbox** — a third boot mode alongside disk boot and kernel
boot: an ephemeral, strongly-isolated microVM that runs an **OCI image as
its root filesystem** (the Firecracker/Kata model: direct-kernel boot, a
read-only ext4 built from the image, a tmpfs overlay, no PVC). Built for CI
runners, AI-agent/code-interpreter execution, serverless compute, and
untrusted code. Cluster-validated end to end — an alpine microVM boots, runs
its workload to a terminal phase, and supports interactive exec/attach over
vsock on both network modes.

### Added

**SwiftSandbox (`sandbox.kubeswift.io`)**
- `SwiftSandbox` CRD + controller — resolves an OCI image, materializes it to
  a node-local ext4 via an init container, and boots it as a direct-kernel
  microVM with a tmpfs overlay root. New `sandbox` SwiftKernel profile
  (Linux 6.6.8 + bridge-initramfs; not bootable as a plain `kernelRef`
  SwiftGuest kernel — it needs the OCI rootfs disk the controller supplies).
  `status.phase` runs `Pending → Materializing → Running →
  Completed`/`Failed`; `kubectl get sbox` short name. (#349)
- **Batch lifecycle** — the workload runs as a supervised child, so its real
  exit code surfaces as `status.exitCode` (`0` → `Completed`, non-zero →
  `Failed`); `spec.timeout` force-terminates a runaway run; `spec.ttl`
  deletes a finished sandbox's record and frees the node's rootfs-cache
  reference. (#353)
- **`spec.command`/`args`/`env`/`workingDir`** delivered to the guest over a
  per-sandbox read-only config disk — never the kernel cmdline, so env stays
  out of `/proc/cmdline` and the host's `ps`/logs. (`workingDir` is accepted
  but not honored in v1 — the workload always starts in `/`.) (#352)
- **Network modes** — `spec.network.mode: restricted` (default: deny-ingress
  plus hardened egress — DNS and the public internet are reachable, but the
  cloud metadata endpoint and RFC1918 cluster-internal ranges are blocked via
  in-pod iptables), `open` (deny-ingress, unrestricted egress), or `none` (no
  network at all). A networked sandbox resolves cluster service names and
  external names alike via injected namespace search domains. (#351, #355)
- **`swiftctl sandbox logs` / `exec` / `attach`** — `logs [-f]` streams the
  workload console; `exec <name> -- cmd [args...]` runs a command inside the
  sandbox's OCI rootfs over a host↔guest vsock channel, with stdout/stderr
  streamed back live, the exit code propagated, `-e KEY=VALUE`/`-w DIR` for
  env/workdir, and `-i`/`-t` for stdin forwarding and an interactive TTY;
  `attach` is shorthand for `exec -it -- /bin/sh` with window-resize
  propagation. (#356, #357, #358, #359, #360)

### Fixed

- **SwiftSandbox status was silently empty.** The sandbox launcher wasn't
  injecting `POD_NAME`/`POD_NAMESPACE`, so swiftletd skipped all status
  reporting; `status.runtime` and `status.network` now surface correctly.
  (#347, #350)
- Broken Cloud Hypervisor upstream link in `README.md`. (#346)

---

## [v0.8.0] — 2026-07-08

Makes multi-cluster **federation near-zero-config**. Registering the hub and its
members, and wiring per-VM
telemetry, now come from Helm values and auto-discovery instead of hand-written
`Cluster` objects and credential Secrets: a `federation.role` (hub / edge) preset,
hub **self-registration**, **edge onboarding** that mints its own join credential,
gateway **Prometheus auto-discovery**, and cert-manager **`ingress.tlsAuto`**.

### Added
- **`federation.role: standalone | hub | edge`** — `hub` presets `gateway.enabled` +
  `ui.enabled` and **self-registers** this cluster as a local fleet member (a
  `Cluster` with `spec.local: true` using the gateway's own in-cluster
  ServiceAccount, no credential Secret). `edge` mints a least-privilege member
  ServiceAccount + a long-lived token Secret + the member-RBAC, and its Helm NOTES
  print the ready-to-apply hub-side `Cluster` + `Secret` (the token is never printed
  by Helm). `standalone` (the default) is unchanged. (#335)
- **Gateway Prometheus auto-discovery** — when `Cluster.spec.prometheusEndpoint` is
  empty, the gateway discovers an in-cluster Prometheus on the member (the
  kube-prometheus-stack `prometheus-operated` Service, or any Service labeled
  `app.kubernetes.io/name=prometheus`, scanned in
  `gateway.prometheusDiscovery.namespaces`) and publishes it to
  `status.prometheusEndpoint` + a `PrometheusEndpointResolved` condition. An explicit
  endpoint always wins. (#335)
- **`ingress.tlsAuto`** — cert-manager TLS on the UI / gateway ingress from a single
  issuer value (`clusterIssuer` or `issuer`), without hand-writing the `tls[]` block
  and the cert-manager annotation. (#332)
- **Chart values reference** — `charts/kubeswift/README.md` documents every Helm
  value (and renders on the OCI registry / Artifact Hub page). (#337)

### Changed
- **`fleet.kubeswift.io` Cluster CRD**: `spec.credentialSecretRef` is now optional,
  and a new `spec.local` field boots the gateway's client from its own in-cluster
  ServiceAccount (the hub self entry). (#335)

### Fixed
- **Hub self-registration telemetry** — the gateway ServiceAccount now has
  `services get,list`, so a self-registered (`spec.local`) hub can discover its own
  in-cluster Prometheus. Previously the self entry reported
  `PrometheusEndpointResolved=DiscoveryError`. (#336)

---

## [v0.7.0] — 2026-07-03

Brings **OCI-registry-native VM artifacts** to KubeSwift. VM snapshots, golden
images, and cold / suspended-state migration can now live in any OCI registry
(Harbor / Zot / a cloud registry) — content-addressed, deduplicated,
cosign-signable, and portable across clusters and out to the edge. KubeSwift is a
registry **client**, never a registry. Headliners: a new `oci` snapshot backend,
golden-image `SwiftImage.spec.source.oci` with a first-party `swiftctl image
publish` producer and cosign **verify-on-pull**, full-state (disk + memory) cold
migration including a **source-independent cross-cluster** path, and
secondary-data-disk snapshots.

### Added

**OCI at-rest VM-disk artifacts (ORAS)**
- **`SwiftSnapshot.spec.backend.type: oci`** — capture / restore / cloneFromSnapshot
  against any OCI registry, alongside the existing `local` / `s3` backends, via a
  new `snapshot-oras` transfer image (embeds `oras-go/v2`). (#295–#299)
- **Provenance signing** — `spec.backend.oci.signingKeySecretRef` cosign-signs the
  pushed artifact; surfaced as `status.oci.signed`. (#300)
- **Golden-image `SwiftImage.spec.source.oci`** — pull a golden VM disk from an OCI
  registry, stored as sparse, zero-skipping, content-addressed **chunks** that
  dedup zero regions and unchanged cross-version blocks. (#301–#303)
- **`swiftctl image publish`** — first-party, client-side producer: chunk a local
  raw/qcow2 golden disk and push it (qcow2 auto-converted via qemu-img; optional
  `--sign-key`). (#324)
- **cosign verify-on-pull** — `SwiftImage.spec.source.oci.verifyKeySecretRef` fails
  the import if the signature is missing/invalid, so no unsigned/tampered disk is
  ever materialized. (#325)
- **Cold / suspended-state migration** — full-state (disk + memory)
  capture-then-terminate plus `cloneFromSnapshot` import; `swiftctl guest
  export/import`. (#304–#309)
- **Source-independent (cross-cluster) full-state clones** — resume from the
  captured launcher-sufficient surface even when the source guest / image / seed
  are gone. (#310–#315)
- **Secondary data-disk snapshots (SI v1.1)** — full-state capture + import of a
  guest's `blank` / `pvcRef` data disks; `swiftctl snapshot export-manifest /
  import-manifest` for cross-cluster object transfer. (#317–#320)
- **Edge registry profile** — per-site Zot mirroring of VM artifacts from a hub via
  `zot sync` (docs + samples). (#316)

### Fixed
- **cloneFromSnapshot reboot ("firmware hang")** — a memory-clone's root disk is now
  a CSI clone of the SOURCE guest's disk (matching grown geometry + real data),
  not the pristine image. The previous filesystem-larger-than-partition mismatch
  dropped the clone into the initramfs on its next reboot. (#323)
- **SwiftRestore** — the clone target no longer inherits a stopped source's
  `runPolicy` (restoring from a stopped source is the natural DR flow); resolves
  the in-guest `RemoveIPC` probe finding. (#315)
- **Nightly cluster E2E** — the snapshot scenario's guest PVC now provisions on a
  CSI (snapshot-capable) StorageClass; the hosted-runner nightly runs the disk-boot
  smoke, with the CSI-snapshot and local memory-snapshot scenarios available via
  `workflow_dispatch` and validated on the dev cluster. (#326)

### Changed
- The `snapshot-oras` transfer core (chunk / push / registry / cosign) is now a
  shared `internal/oci` package used by both the in-cluster `snapshot-oras` Job and
  the client-side `swiftctl image publish`.

---

## [v0.6.1] — 2026-06-30

Project rehomed to the **kubeswift-io** GitHub organization. **No functional
changes** — this release re-points the Go module path, container images, and the
Helm OCI chart to the new org. Old `projectbeskar` URLs and images keep working
(GitHub redirects + the old packages remain), so existing installs are unaffected
until they upgrade.

### Changed
- **Go module**: `github.com/projectbeskar/kubeswift` → `github.com/kubeswift-io/kubeswift`.
- **Images**: `ghcr.io/kubeswift-io/kubeswift/*` (controller-manager, swiftletd,
  kubeswift-gateway, gpu-discovery, snapshot-s3, migration-stunnel,
  kubeswift-dra-driver); the web console at `ghcr.io/kubeswift-io/kubeswift-ui`.
- **Helm chart**: `oci://ghcr.io/kubeswift-io/charts/kubeswift`.
- **Repos**: `github.com/kubeswift-io/{kubeswift,kubeswift-ui}`.

---

## [v0.6.0] — 2026-06-25

Adds the **KubeSwift web console** — a multi-cluster operator UI for the fleet,
served by a new in-cluster **gateway** (`kubeswift-gateway`) that federates the
registered `fleet.kubeswift.io` Cluster members and fans a read / write / telemetry
/ console plane across them **as the signed-in user**. The browser app ships from
the companion **kubeswift-io/kubeswift-ui** repo; this release adds the gateway,
the `kubeswift.v1` proto contract, and the `gateway.enabled` / `ui.enabled` Helm
surface — including end-to-end **OIDC login** (e.g. Keycloak) with per-user
Kubernetes **RBAC impersonation**, exposed behind one ingress. Cluster-validated
end-to-end on the dev hub (login → impersonation → RBAC denial surfaces).

### Added
- **Multi-cluster gateway (`kubeswift-gateway`, `gateway.enabled`)** — a
  Connect / gRPC-Web hub that watches `fleet.kubeswift.io/v1alpha1` Cluster
  objects and serves the UI: ClusterService (fleet inventory), GuestService
  (list / watch / detail / create / start / stop / delete / clone / migrate +
  events), MigrationService (list + watch), TelemetryService (per-VM CPU/mem/net
  from each member's Prometheus, + node metrics), ResourceService (an RBAC-scoped
  generic resource explorer with read + apply / delete), AccessService (an RBAC
  editor — predefined + capability ClusterRoles bound to OIDC users/groups), and a
  WebSocket serial console (exec-pipe). (#258–#288)
- **`fleet.kubeswift.io/v1alpha1` Cluster CRD** — registers a member cluster and
  its credential for the hub to federate. (#259)
- **Gateway OIDC auth (`gateway.authMode=oidc`)** — verifies the browser's
  IdP-issued ID token and impersonates the claim-derived user + groups onto each
  member, so every action authorizes against that member's own Kubernetes RBAC.
  `gateway.oidc.*` Helm values; **`--oidc-ca-file`** (`gateway.oidc.caSecret`)
  trusts a private / self-signed IdP CA for the JWKS fetch. (#278, #289)
- **Web-console Helm surface (`ui.enabled`)** — deploys the kubeswift-ui app
  (nginx); the default `ui.gateway.mode=proxy` reverse-proxies the gateway so the
  browser is single-origin (no CORS, one ingress host, one OIDC redirect).
  `ui.oidc.*` turns on the browser Authorization-Code + PKCE login. (#290)
- **`GetGuestDetail` structured spec + networking view** — Clone reads the
  structured boot source; the drawer's Networking section shows binding / exposed
  ports / Service / egress (`GuestNetwork`). (#286, #288)

### Fixed
- Gateway maps a member RBAC **403 → `PermissionDenied`** (was `Internal`) on the
  no-policy-webhook paths, so the UI can show a clean permission error. (#291)
- `StopGuest` deletes the launcher pod (not just patches `runPolicy`), matching
  `swiftctl` via the shared `internal/actions` primitives. (#267, #275)
- Node-metrics PromQL 400 (`regexp.QuoteMeta` in `=~` matchers). (#283)
- Console exec must name the launcher container. (#270)

### Operator notes
- The console requires **HTTPS** for the OIDC login (PKCE `crypto.subtle` is
  disabled on non-secure remote origins). Expose the UI and the IdP over TLS; for a
  private CA, set `gateway.oidc.caSecret`. Full Keycloak + Kubernetes-RBAC runbook:
  `docs/ui/auth.md`.
- The gateway and UI run on a **hub** cluster only; members just need KubeSwift
  installed (CRDs + controller) and to be registered as `fleet.kubeswift.io`
  Cluster objects.

---

## [v0.5.0] — 2026-06-19

Adds **Model A — namespace-native VM tenancy**: a SwiftGuest in a namespace whose
**primary** network is an OVN-Kubernetes UserDefinedNetwork rides that UDN directly —
holding a **native UDN IP**, cross-node reachable and tenant-isolated. Every pod *and*
VM in the namespace shares one tenant network, with no per-guest `networkRef`.
Cluster-validated end-to-end on a kubeadm OVN-K-primary cluster (boot → native UDN IP
`10.50.0.x` → cross-node ping). Complements the v0.4.6 **Model B** (per-guest
secondary-UDN) path.

### Added
- **Model A — guest on the namespace primary OVN-K UDN (namespace-native tenancy).**
  Detected from the `k8s.ovn.org/primary-user-defined-network` namespace label — no
  SwiftGuest spec change. The launcher datapath (`setup_primary_udn_nic`) bridge-binds
  the pod's `ovn-udn1` interface to the VM's tap so the VM adopts OVN's IP-derived MAC +
  IP (the standard bridge-binding pattern; OVN `port_security` pins them). Because the
  primary UDN is bridged to the guest and the pod's `eth0` is infrastructure-locked,
  swiftletd cannot reach the apiserver — so the **controller derives status**:
  `status.network.primaryIP` from the pod's `k8s.ovn.org/pod-networks` annotation,
  `GuestRunning` from a launcher CH-API-socket readiness probe; swiftletd skips all
  apiserver calls for these guests. Operator guide:
  [`docs/networking/udn-primary-tenancy.md`](docs/networking/udn-primary-tenancy.md);
  sample: [`config/samples/model-a/`](config/samples/model-a/).
  (PRs #252–#256.)

### Limitations
- **Model A guests are offline-only in v1.** Live migration of a primary-UDN guest is
  rejected at admission (the webhook parallels the VFIO gate; `mode: auto` resolves to
  **offline**) because the primary UDN withholds the swiftletd↔swiftletd migration
  channel from the pod (the destination pod's `eth0` is infrastructure-locked, dropping
  pod-to-pod). `kubectl drain` still evacuates Model A guests **offline** (the target
  acquires a fresh UDN IP). **Live migration + snapshot of Model A guests are a v2
  track.** For IP-preserving **live** migration today, use **Model B** (a per-guest
  secondary UDN — [`docs/networking/udn-multi-tenancy.md`](docs/networking/udn-multi-tenancy.md)).

---

## [v0.4.6] — 2026-06-18

Adds **OVN-Kubernetes as a second OVN CNI backend**: a guest's **primary** NIC on an
OVN-Kubernetes `layer2` NAD gets a portable IP with **IP-preserving live migration** —
the same capability the kube-ovn backend already delivers, now on clusters where
OVN-Kubernetes is the primary CNI. Cluster-validated end-to-end on a kubeadm
OVN-K-primary cluster (boot + `mode: live` migration, no `allowIPChange`, IP
preserved). Also hardens controller startup on clusters that lack the CSI
VolumeSnapshot CRDs, and ships a full operator-doc set (cluster setup + per-tenant
multi-tenancy recipes for both OVN substrates).

### Added
- **OVN-Kubernetes as a second OVN CNI backend (OVN-K arc P2).** `ovnKubernetesBackend`
  implements the `ovnBackend` seam for OVN-Kubernetes **layer2 primary-on-NAD** guests:
  it detects `type: ovn-k8s-cni-overlay` + `topology: layer2`, injects the guest MAC
  (the logical-switch-port identity) + an `ipam-claim-reference` into the Multus
  network-selection element, and creates+owns a per-guest `IPAMClaim` to pin the
  primary IP (OVN-K does not auto-create it). The identity mechanism — the `mac`
  field of the selection element — was confirmed on a real OVN-K cluster (a foreign
  MAC requested there comes up reachable cross-node). Live-migration IP preservation
  rides the already-carried-over Multus annotation: OVN-K allows the cross-node claim
  overlap by **default**, so no `migrationJobName`-style marker is needed (simpler
  than kube-ovn). Adds `ipamclaims` RBAC (`get,list,watch,create`; GC via owner-ref
  cascade). The `PrimaryIPPreservedCrossNode()` live-eligibility gate already covers
  it (CNI-agnostic). **Cluster-validated end-to-end** on a real OVN-Kubernetes-primary
  cluster: a RWX+Block disk-boot guest on a `layer2 allowPersistentIPs` NAD booted
  reachable cross-node, then `mode: live`-migrated with **no `allowIPChange`** in
  **2.8 s** with the IP preserved and reachable from a third node. Operator guide:
  [`docs/networking/ovn-kubernetes-install.md`](docs/networking/ovn-kubernetes-install.md).
  UDN-*secondary* networks ride this backend transparently (a generated `layer2` NAD);
  UDN-*primary* multi-tenancy is a separate later phase.

### Changed
- **Internal: pluggable OVN CNI backend seam (OVN-K arc P1).** Lifted the kube-ovn
  primary-on-NAD identity logic behind an internal `ovnBackend` interface
  (`internal/controller/swiftguest/ovn_backend.go`) — `Detect`/`Identity` per
  backend, first-match-wins, "two implementations, not a framework". The two call
  sites (the launcher-pod stamp and the live-migration dst-pod annotations) now
  dispatch through the seam, so additional OVN-based CNIs (OVN-Kubernetes next)
  plug in without touching the controller. **Behavior-preserving** — no
  user-facing change; the shipped kube-ovn IP-preserving live-migration path is
  identical and its tests pass unchanged. Foundation for OVN-Kubernetes support.

### Fixed
- **Controller no longer crash-loops on a cluster without the CSI VolumeSnapshot
  CRDs.** The snapshot controllers `Owns(VolumeSnapshot)`; when the
  external-snapshotter CRDs (`snapshot.storage.k8s.io/v1`) are absent, that watch's
  cache could never sync and the manager exited fatally — so on a bare cluster
  (e.g. one whose CSI driver doesn't bundle them) KubeSwift never started. The
  manager now does a one-time discovery check and **gates those watches** on it,
  logging a clear warning and degrading gracefully: the **core VM runtime**, the
  **local/s3 snapshot backends**, and `cloneStrategy=copy` all keep working; only
  the **CSI VolumeSnapshot backend** and `cloneStrategy=snapshot` are disabled
  until the CRDs are installed. Surfaced by the OVN-K P3 cluster validation (the
  W5 pattern — a bare cluster exposes a hard dependency unit tests can't see).

### Docs
- **OVN-Kubernetes + UDN operator guides.** A kubeadm + OVN-Kubernetes-primary
  cluster setup guide ([`kubeadm-ovn-kubernetes-setup.md`](docs/networking/kubeadm-ovn-kubernetes-setup.md)),
  the OVN-Kubernetes-primary install guide
  ([`ovn-kubernetes-install.md`](docs/networking/ovn-kubernetes-install.md)), and
  per-tenant multi-tenancy recipes for both OVN substrates
  ([`udn-multi-tenancy.md`](docs/networking/udn-multi-tenancy.md) for OVN-K,
  [`kubeovn-multi-tenancy.md`](docs/networking/kubeovn-multi-tenancy.md) for kube-ovn).

---

## [v0.4.5] — 2026-06-17

Closes the **multi-node L2 / kube-ovn primary-on-NAD** arc: a guest whose
**primary** NIC rides a kube-ovn NAD is reachable cross-node on its own IP and
**preserves that IP across a `mode: live` migration with no `allowIPChange`** —
zero-touch, no manual `ovn-nbctl`. Cluster-validated end-to-end on image
`sha-e403f4c`.

### Added

- **kube-ovn primary-on-NAD integration (IP-preserving live migration on a real
  Tier-C OVN L2).** When a SwiftGuest's **primary** interface rides a
  kube-ovn-class NAD (`config.type: kube-ovn`), KubeSwift now programs the guest's
  identity onto the OVN logical-switch port so the guest is reachable on the
  segment, and preserves its IP across a live migration — with **no manual
  `ovn-nbctl`**. Two coupled pieces:
  - **Controller (#239):** stamps `<provider>.kubernetes.io/mac_address: <guest MAC>`
    on the launcher pod (so OVN's per-port ARP responder / L2 delivery target the
    guest's bridged MAC, not the pod NIC's) and, once known,
    `<provider>.kubernetes.io/ip_address: <guest IP>` (a stable static IP across
    pod recreate). The live-migration **destination** pod additionally gets
    the migration-job annotation kube-ovn's IPAM recognises
    (`swiftguest.MigrationJobNameAnnotation`), which makes it skip the conflict
    check so the dst acquires the **same** static IP the source still holds through
    cutover. Reads NADs read-only (new
    `k8s.cni.cncf.io/network-attachment-definitions` get RBAC). No-op for every
    other networking mode (node-local bridge, non-kube-ovn NAD, SR-IOV). Composes
    with `#235`/`#236` (the NAD live-migration carry-through).
  - **Launcher datapath fix (this change):** stamping the guest MAC onto the pod
    NIC means the NIC and the guest's tap share a MAC; enslaving the NIC to `br0`
    makes the kernel add a permanent fdb entry `<guest-mac> -> NIC` that **shadows
    the tap** (the bridge sends the guest's return traffic to the NIC, not the
    guest). `network-init` now re-MACs the NIC to a dummy **before** enslaving it
    (the standard bridge-binding pattern); the OVN port keeps the guest MAC, so OVN
    still delivers the guest's frames `NIC -> br0 -> tap`. A no-op for any NAD whose
    IPAM gives the NIC its own distinct MAC.
  - **Validation.** Cluster-validated **zero-touch end-to-end** on image
    `sha-e403f4c`: a fresh kube-ovn-primary guest auto-stamps its OVN port
    identity and `network-init` auto-re-MACs the pod NIC, so the guest comes up
    reachable cross-node with its IP in `status.network.primaryIP` (no manual
    `ovn-nbctl`); a cross-node `mode: live` migration with **no `allowIPChange`**
    Completed in **~3.2 s** downtime with the IP **preserved and reachable from a
    third node**. The post-merge cluster validation of the **automated** path
    surfaced the NIC-MAC-shadow gap above (the W5 pattern: unit tests verify the
    annotation, only a cluster exercises the bridge fdb) — fixed here. **Both**
    the controller and the launcher image must carry the integration.

### Changed

- **De-experimentalized the multi-node L2 guide (#238).**
  [`docs/networking/multi-node-l2.md`](docs/networking/multi-node-l2.md) now
  carries an honest validation matrix: the primary-on-NAD datapath, offline
  migration, and **live** IP-preservation are cluster-validated on a kube-ovn
  Tier-C L2; the hand-rolled bridge/macvlan mesh validates the datapath and
  offline moves but not live migration.

### Fixed

- **Live migration of a guest on a Multus NAD no longer fails `DstNeverReady`
  (#235).** The migration **destination** pod now inherits the source's
  `k8s.v1.cni.cncf.io/networks` request annotation, so its secondary interface
  (`net1`) is plumbed by Multus before the receiver starts — previously the dst
  pod came up without the NAD attachment and the migration timed out waiting for
  a receiver that could never bind.
- **Bounded send-retry when the destination CH receiver is not yet listening on
  the migration channel (#236).** The source launcher now retries the
  live-migration send for a short bounded window instead of failing the first
  time the dst Cloud Hypervisor receiver has not finished binding the channel —
  closing a cutover race that intermittently failed otherwise-healthy
  migrations.
- **Hardened the primary-on-NAD per-pod dnsmasq for a shared flat multi-node L2
  (#237).** On a NAD that places every guest on one flat L2 segment, the per-pod
  dnsmasq now answers **only its own guest's MAC** (it will not reply to a peer
  guest's DHCP on the shared wire), hands out an **infinite lease**, and carries
  the **overlay MTU** so the guest matches the segment.

---

## [v0.4.4] — 2026-06-16

Feature release. The **in-guest vsock identity agent** — a `cloneFromSnapshot`
clone now regenerates its identity (machine-id / SSH host keys / hostname / MAC)
and re-DHCPs **in place, with no reboot**, sidestepping the Cloud-Hypervisor-v52
clone-reboot firmware hang documented in v0.4.3. Cluster-validated end-to-end.

### Added

- **In-guest identity agent over vsock.** Opt a snapshot **source** in with
  `spec.guestAgent.enabled: true`. The controller attaches a Cloud Hypervisor
  `--vsock` device and (with the `guest-agent` SwiftSeedProfile) delivers a tiny
  static agent binary onto the source's NoCloud seed disk, installed on first
  boot. The agent is captured in the memory snapshot and resumes — alive — in
  every clone. When a clone reaches `GuestRunning`, the SwiftGuest controller
  drives a one-shot regeneration over the host↔guest vsock channel: it
  regenerates the items in `cloneFromSnapshot.regenerate`, sets the per-clone
  guest-visible MAC, and re-DHCPs — all without a reboot. The result is reported
  on the new **`CloneIdentityRegenerated`** status condition (`True`, or `False`
  with reason `GuestAgentUnreachable` when the agent is absent — a loud,
  never-silent fallback), and each clone's own IP lands in
  `status.network.primaryIP` via the restore lease-poller.
  - New `cmd/kubeswift-guest-agent` (static Go AF_VSOCK listener; one
    `regenerate-identity` op; validated argv inputs; primary-interface
    detection), embedded in the swiftletd image and delivered via the seed disk.
  - New `rust/swift-vsock-client` crate (the host-side CONNECT-handshake client)
    + a swiftletd `identity` action namespace driving it.
  - `SwiftGuest.spec.guestAgent.enabled` (opt-in on the source; Linux only).
  - Operator guide:
    [`docs/snapshots/identity-regeneration.md`](docs/snapshots/identity-regeneration.md)
    + [`docs/snapshots/clone-from-snapshot.md`](docs/snapshots/clone-from-snapshot.md).
  - Cluster-validated on **Tier B** (local) memory snapshots — a 2-clone fan-out
    came up with distinct machine-id / hostname / MAC / IP per clone, no reboot.
    **Tier C** (S3) clones inherit the identical agent flow (the snapshot carries
    the agent + vsock device regardless of backend); validate in your environment.

### Notes

- No new container image or chart toggle: the agent ships inside the `swiftletd`
  image and the opt-in is a SwiftGuest field. The `swift.kubeswift.io` CRD gains
  `spec.guestAgent`; `kubectl apply`/`helm upgrade` updates it.
- Windows guests (`osType: windows`) are out of scope for the agent in this
  release (the regeneration mechanics differ); the controller skips the device.

---

## [v0.4.3] — 2026-06-15

Patch release. swiftletd lease-poller fix for cloneFromSnapshot guests, and a
documented Cloud-Hypervisor-v52 limitation surfaced validating the instant-clone
flow.

### Fixed

- **swiftletd: the lease poller no longer gives up on restore/clone guests.** A
  `cloneFromSnapshot` guest boots via CH `--restore` — it RESUMES the source's
  captured RAM (including its already-configured `eth0` lease) and does not
  re-run DHCP on start, so a fresh clone has no lease to discover. The guest only
  re-DHCPs on a later reboot, but the lease poller capped at ~4 min and then
  exited permanently (`lease_poll_timeout`) — so any post-reboot lease landed
  into a dead poller and the IP never reached `status.network.primaryIP`. The
  poll cap is now parameterized: fresh boots keep the ~4 min cap, CH `--restore`
  receivers (`intent.is_restore()`) keep polling for the pod's lifetime so the
  eventual lease is discovered. The poller still terminates immediately on the
  first successful patch. swiftletd-only; no controller/CRD change.

### Known issues

- **A cloneFromSnapshot (memory-snapshot) guest cannot reboot on Cloud
  Hypervisor v52** — rebooting a `--restore`d guest hangs in UEFI firmware (the
  EDK2 S3-resume / AP-init path freezes after `MpInitChangeApLoopCallback`),
  while a *normal* guest reboots through the same point and re-DHCPs in seconds.
  Because the documented clone-identity remedy is "reboot once to regenerate
  identity + re-DHCP", this means memory-snapshot clones currently keep the
  source's guest-visible identity and do not surface their own IP — treat them as
  warm, read-mostly replicas (collision-safe via per-pod network namespaces). It
  is a CH-`--restore`+reboot firmware interaction, not a KubeSwift defect; the
  in-guest vsock identity agent (regenerate without a reboot) is the planned real
  fix. Operator note in
  [`docs/snapshots/clone-from-snapshot.md`](docs/snapshots/clone-from-snapshot.md).

---

## [v0.4.2] — 2026-06-14

Code + chart release. Headline: **blank / raw VM data disks** — the
"give me a sized empty volume for my database" case that previously had no
first-class option — plus five fixes surfaced dogfooding the demo flows.

### Added

- **Blank / raw VM data disks (`spec.dataDiskRefs[]`).** A guest can now attach
  sized, image-less block disks that the guest formats itself — the previously
  missing empty-volume primitive.
  - `dataDiskRefs[].blank: {size, storageClassName, volumeMode}` provisions a
    guest-owned PVC (Block by default), attached to the VM as a raw `--disk`
    (CH `--disk path=/dev/...`); the guest formats and mounts it.
  - `dataDiskRefs[].attachAsDisk` attaches an **existing** Block PVC as a raw VM
    disk (vs the default filesystem-directory mount).
  - The plural `dataDiskRefs[]` is now fully real for VM disks across all three
    kinds — blank, image-backed (`imageRef`), and attached-PVC — and the
    previously dead-code `dataDiskRefs[].imageRef` now works.
  - New `status.dataDisks[]` echo (PVC / volumeMode / devicePath / bound) and a
    **`DataDisksReady`** condition: a guest never boots with a missing data disk
    — it holds in `Scheduling` and names the blocker (Principle #6).
  - Admission validation for `dataDiskRefs[]`: exactly one of
    `imageRef`/`pvcRef`/`blank` per entry, `blank.size > 0`, unique DNS-label
    names, max 8 disks, `attachAsDisk` only with `pvcRef`. Data disks compose
    with GPU.
  - Cluster-validated end to end (blank Block 20Gi: controller → Block PVC → pod
    `volumeDevice` → CH `--disk path=/dev/...` → guest `vdc 20G`; PVC GC'd with
    the guest).
  - Operator guide `docs/api/data-disks.md` + blank-disk sample. **Mount data
    disks by UUID/LABEL** — the in-guest `/dev/vdX` letter is not stable.

### Fixed

- **Snapshot Tier A could capture an empty disk (unbootable restore).** The
  CSI VolumeSnapshot (Tier A) path snapshotted the source guest's root PVC as
  soon as it was `Bound`, but the per-guest rootclone Job writes `image.raw`
  into the PVC *after* it binds — a snapshot taken alongside a fresh source
  guest captured an empty disk, and the restore cloned that empty snapshot.
  The snapshot now gates on the source guest being `Running` or `Stopped`
  (disk populated); Tier B/S3 were unaffected.
- **`swiftctl ssh <guest> -- <command>` now runs a remote command
  non-interactively.** `ssh` was interactive-only and rejected extra args
  (`accepts 1 arg(s)`); it now mirrors `ssh host <cmd>` / `kubectl exec pod --
  <cmd>` — no TTY required, streams stdout/stderr, propagates the remote exit
  code. The bare interactive form is unchanged.
- **The standalone `config/dra-driver/` manifest pinned `:latest`** (a tag the
  registry never publishes), so `kubectl apply` always `ImagePullBackOff`'d —
  and applying it over a Helm install with `dra.enabled=true` clobbered the
  chart's working version-managed image, leaving the DRA driver down and GPU
  ResourceClaims unallocatable. The manifest image is now release-pinned
  (`:v0.4.2`); prefer the chart's `dra.enabled`, which manages the version.

### Changed

- **Performance: the rootclone Job is co-located with the launcher's node.** For
  a node-pinned guest (cloneFromSnapshot with a node-local snapshot,
  `spec.nodeName`, GPU, or migration), an unpinned rootclone Job could populate
  the RWO root PVC on a different node, forcing a ~26s Longhorn detach/reattach
  bounce onto the launcher's node. The Job now carries the launcher's
  `kubernetes.io/hostname` nodeSelector when the target node is known; unpinned
  guests are unchanged.
- Docs: warned against pointing an image-backed data disk at a bootable OS image
  (its partition/FS UUIDs collide with the root disk and corrupt the boot) — now
  superseded by blank disks for the empty-volume case — and corrected the
  data-disk device letter (`/dev/vdc` on disk boot, `/dev/vdb` only on kernel
  boot).

---

## [v0.4.1] — 2026-06-13

Chart-only patch. Identical code and images to v0.4.0 (rebuilt as `v0.4.1`); the
fix is in the Helm chart.

### Fixed
- **The DRA GPU driver is now packaged in the Helm chart.** v0.4.0 shipped the
  DRA GPU allocation backend (`SwiftGuest.spec.gpuResourceClaim`) but its
  reference driver (`kubeswift-dra-driver`) was only available as standalone
  manifests under `config/dra-driver/` — a Helm install could not deploy it, so
  the DRA backend was unreachable on chart-based installs. The chart now ships
  the DRA driver behind a new **`dra.enabled`** toggle (default `false`): the
  DaemonSet on `kubeswift.io/gpu-node=true` nodes, its RBAC, and the
  `kubeswift-vfio-gpu` DeviceClass (`dra.deviceClass.create`, default `true`).
  `dra` is **independent of `gpuDiscovery`** — the DRA driver does its own GPU
  discovery (it publishes ResourceSlices), so a DRA-only cluster runs
  `dra.enabled=true` with `gpuDiscovery.enabled=false`. Enable with
  `--set dra.enabled=true`. The standalone `config/dra-driver/` manifests remain
  for kustomize installs.

---

## [v0.4.0] — 2026-06-13

Everything since v0.3.1 (PRs #198–#223): three feature arcs — **service
exposure**, **DRA GPU allocation**, and an **observability program** — plus the
in-cluster validation of Windows guests and the project's relicensing for
open source. All additive and backward-compatible (`v1alpha1`); no breaking
changes. Each arc shipped with on-cluster validation walkthroughs.

### Highlights

- **Service exposure — VMs as first-class Kubernetes Services (S0–S4).** One
  CNI-agnostic primitive (an in-pod DNAT `podIP:port → vmIP:targetPort`) makes a
  guest port a normal Kubernetes Endpoint, so the whole north-south ecosystem
  composes on top.
  - `SwiftGuest.spec.network.ports[]` exposes guest ports; `expose:
    ClusterIP|NodePort|LoadBalancer` mints one Service per guest with honest
    readiness (the endpoint joins only once the in-guest service answers).
  - `SwiftGuestPool.spec.service` fronts all replicas with **one load-balanced
    Service**; endpoints follow readiness and scale churn (the pool's `scale`
    subresource is the HPA seam). Optional headless variant for sharded serving.
  - A **VM→cluster egress reachability probe** surfaces as `status.network.egress`
    + the `EgressReady` condition — a notorious silent failure made
    `kubectl`-visible.
  - `serviceAnnotations` + `loadBalancerClass` passthrough drive the ecosystem
    (MetalLB, Gateway API, Tailscale, Istio, Linkerd) — recipes in
    `docs/networking/ecosystem-integrations.md`.
- **DRA GPU allocation (Phases 1–2).** GPU passthrough now has **two allocation
  backends** behind one runtime: the native SwiftGPU model (default) and
  Kubernetes **Dynamic Resource Allocation** via `spec.gpuResourceClaim`
  (XOR `gpuProfileRef`). Ships a pluggable two-phase `gpualloc.Backend`, a
  KubeSwift reference DRA driver (`gpu.kubeswift.io`), and the full
  ResourceSlice → scheduler → CDI-env hand-off → CH `--device` chain —
  cluster-validated end-to-end on a real GPU. NVIDIA `k8s-dra-driver-gpu` adapter
  and IMEX/MIG remain hardware-gated.
- **Observability program (O1–O4).** A complete operator observability surface:
  provisioning-native **Grafana dashboards** (six-dashboard taxonomy) gated behind
  a Helm `monitoring.*` block (ServiceMonitor + dashboards), a cache-backed
  **CR-state metrics collector** (11 gauge families), gap-fill counters
  (GPU alloc/release, drain evacuation, image-import outcome, migration
  failure-reason), and a warning-biased **PrometheusRule** starter pack + alerts
  runbook. Fixed two latent metric defects (restart-drift gauge, unbounded label).
- **Windows guests — cluster-validated.** `osType: windows` (introduced in
  v0.3.0) is now validated in-cluster end-to-end: import → CH v52 disk boot
  (`kvm_hyperv=on`, `image_type=raw`) → cloudbase-init over the NoCloud seed →
  Running with DHCP + RDP. Version-aware image-prep tooling for Windows Server
  2022/2025.

### Added

- `SwiftGuest.spec.network` (binding `nat`/`bridge`, `ports[]`,
  `serviceAnnotations`, `loadBalancerClass`); `SwiftGuestPool.spec.service`;
  `status.network.{egress,exposedPorts,serviceRef}` + `PortsProgrammed` /
  `ServiceReady` / `EgressReady` conditions; `SERVICE` / `EGRESS` printcolumns.
- `SwiftGuest.spec.gpuResourceClaim` (DRA backend) + the `kubeswift-dra-driver`
  image.
- Rich `kubectl get` printcolumns for SwiftGuest / SwiftImage / SwiftSeedProfile.
- Helm `monitoring.*` values (ServiceMonitor + dashboard ConfigMaps), shipped
  Grafana dashboards under `config/grafana/`, and a starter `PrometheusRule` pack.
- Operator docs: service exposure + ecosystem integrations, DRA GPU guide,
  fast-VM snapshots/clones guide, live-migratable guests guide, a visual
  architecture reference (Mermaid), and apply-ready samples for all of the above.

### Changed

- **Relicensed to AGPL-3.0** and prepared the repository for open source
  (README rewrite, CRD hygiene, internal development-process docs pruned, dead
  links scrubbed, AI-dev tooling kept local).
- Documentation accuracy pass: corrected the Cloud-Hypervisor-vs-QEMU framing
  (CH is the hypervisor for nearly every workload — Linux **and Windows**, disk
  and kernel boot, PCIe GPU, snapshots, live migration; QEMU is the secondary
  runtime only for HGX SXM multi-GPU topologies), resolved the "Linux only"
  self-contradiction (host x86_64+KVM vs the Linux+Windows guest matrix), and
  brought the CRD reference to all 12 CRDs incl. `spec.osType`. The shipped
  Cloud Hypervisor is **v52.0**.

### Fixed

- DRA cluster-e2e: intent `devices: null` serde, the kubeletplugin socket
  directory, and a hotfix-removal regression.
- Observability: `kubeswift_guest_running_total` restart-drift (now emitted from
  cluster state) and the `vm_failures_total` free-text label (now a bounded
  reason).

---

## [v0.3.1] — 2026-06-10

Patch release. Content is identical to v0.3.0 (images rebuilt as `v0.3.1`);
the fix is in the Helm chart.

### Fixed
- **Helm chart: `migration.mtls.enabled=true` installs were broken** — the
  chart never set `KUBESWIFT_MIGRATION_STUNNEL_IMAGE`, so the controller's
  mTLS sidecar injection fell back to the code default `:latest`, a tag that
  does not exist in the registry. Every launcher pod stuck `1/2
  ImagePullBackOff` (the VM ran, but the guest never reached
  `phase=Running`). The chart now sets the env via a new
  `migrationStunnel.image` values block, mirroring the `snapshotS3` pattern
  (tag defaults to `v<appVersion>`). Found dogfooding the released 0.3.0
  chart — the first helm-path install with mTLS enabled; the kustomize dev
  deploy sets the env via the Makefile, which masked the gap. Installs with
  `migration.mtls.enabled=false` (the default) were unaffected.

---

## [v0.3.0] — 2026-06-09

Consolidates everything since v0.1.0 (the v0.2.0-rc.1 tag from April was never
promoted and is superseded by this release). Roughly 500 commits across six
major feature arcs, each shipped with on-cluster validation walkthroughs.

### Highlights

- **VM snapshots, end to end (Phases 0–6)** — disk-only CSI snapshots,
  local memory snapshots, S3/object-storage export with zstd compression,
  boot-as-clone (`spec.cloneFromSnapshot`), cron scheduling with keep-N
  retention, Prometheus metrics + Grafana dashboard.
- **Live migration, end to end (Phases 1–5)** — offline migration for any
  guest, live migration with sub-3s observed downtime, mTLS-secured
  migration transport, `kubectl drain` integration, offline GPU
  evacuation, metrics + retention.
- **Windows guest support v1** — `osType: windows` on Cloud Hypervisor.
- **vhost-user devices** — virtiofs shared filesystems, vhost-user-net /
  -blk / generic devices (operator-provided backends).
- **Multi-node L2 networking foundation** — primary-on-NAD (experimental)
  and a corrected migration IP-preservation gate; multi-NIC support
  actually works now (three latent bugs fixed; smoke test passes 5/5).
- **Cloud Hypervisor v51.1 → v52.0** — fixes the Windows viostor bugcheck,
  resets guests in place on reboot, unlocks core-scheduling and
  restore/snapshot improvements.

### Added

**Snapshots & restore (`snapshot.kubeswift.io`)**
- SwiftSnapshot + SwiftRestore CRDs and controllers: Tier A CSI
  VolumeSnapshot (disk-only), Tier B local hostPath memory snapshots
  (CH pause/snapshot/resume), Tier C S3-compatible export/import
  (MinIO/AWS/RGW) with checksummed manifests and zstd-compressed memory
  ranges (`spec.backend.s3.compression`).
- `SwiftGuest.spec.cloneFromSnapshot`: boot N guests as clones of one
  memory snapshot (pool-templatable; per-clone hypervisor MAC; CH v52
  auto-resume + on-demand/userfaultfd memory restore).
- `SwiftImage.spec.cloneStrategy: copy|snapshot` for ≥3× faster pool scaling.
- SwiftSnapshotSchedule CRD: cron-created snapshots with `keepLast` pruning,
  reference-aware GC, `spec.ttl`, `spec.deletionPolicy: Delete|Retain` with
  prefix-scoped S3 purge.
- `swiftctl snapshot|restore|schedule` command groups; snapshot metrics,
  byte gauges, Grafana dashboard (`config/grafana/kubeswift-snapshots.json`).

**Live migration (`migration.kubeswift.io`)**
- SwiftMigration CRD + controller: offline mode (direct PVC reuse,
  ~25–70s downtime depending on CSI driver) and live mode (CH pre-copy,
  ~2–3s observed downtime, kernel-boot and RWX+Block disk-boot).
- mTLS migration transport: per-node cert-manager-issued identities,
  SAN-pinned stunnel sidecars (~1% overhead); plaintext path requires an
  explicit unsafe acknowledgement.
- `kubectl drain` integration: eviction webhook + drain controller
  auto-migrate guests per `spec.migration.drainPolicy`
  (Migrate|LiveMigrate|Block); universal per-guest `maxUnavailable: 0`
  PDB as the hard floor; VFIO/GPU guests evacuate offline via the GPU
  release-and-reallocate primitive (reserve-before-stop atomicity).
- Auto mode resolution (live when eligible, else offline), per-guest
  `spec.migration.enabled` pinning, `spec.allowIPChange` opt-in,
  `spec.timeout` (default 30m) and `spec.ttl` retention,
  `status.observedDowntime` / `status.transferProgress` /
  `status.observedTransferDuration`, typed `FailureReasonCode` taxonomy,
  migration metrics + Grafana dashboard.
- `swiftctl migrate` (with `--check` read-only preflight: target
  readiness/capacity, IP preservation, mode resolution, NFD-based CPU
  feature comparison) and `swiftctl migration list|describe|cancel`.

**Windows guests**
- `osType: windows` on SwiftImage/SwiftGuest: CH disk boot with
  `kvm_hyperv=on`, unprivileged import path, cloudbase-init provisioning
  over the existing NoCloud seed, image-prep tooling
  (`tools/windows-image-prep/`) producing virtio-ready images with
  headless BCD (EMS/SAC serial console).

**vhost-user devices**
- `SwiftGuest.spec.filesystems[]`: virtiofs shared filesystems (hostPath
  or PVC source, readOnly enforcement); swiftletd spawns virtiofsd
  (`--sandbox none`, no added capabilities) — full datapath
  cluster-validated.
- `GuestInterface.type: vhost-user` (+ `socket`, `mac`): virtio-net via an
  operator-provided DPDK/OVS backend.
- `SwiftGuest.spec.vhostUserDevices[]`: vhost-user-blk (SPDK-style) and
  generic vhost-user devices (`--generic-vhost-user`).
- Migration gate: guests with node-local virtio backends are offline-only
  (mirrors VFIO; auto resolves to offline).

**Networking**
- Multi-NIC: secondary interfaces via Multus NADs, SR-IOV VFIO NIC
  passthrough, mixed bridge+sriov guests.
- Multi-node L2 foundation: `GuestInterface.primary` lets the primary NIC
  ride a multi-node NAD (IP-preserving migration); corrected
  IP-preservation gate keyed on the primary interface; primary-on-NAD
  launcher runtime (EXPERIMENTAL — datapath pending validation on a
  multi-node L2 cluster); operator docs
  (`docs/networking/multi-node-l2.md`).
- Networking operations guide, OVN-Kubernetes integration guide, ESXi/
  Proxmox concept mapping.

**Storage**
- `spec.storage` on SwiftGuestClass/SwiftGuest: accessMode / volumeMode /
  storageClassName selection with per-field merge; RWX+Block is the
  live-migration-capable combination (RWX+Filesystem rejected at
  admission); full Block-mode runtime path (volumeDevices end to end);
  `cloneStrategy: snapshot` works across volume modes
  (allow-volume-mode-change on the clone seed).

**GPU**
- SwiftGPU Phases 1–3: SwiftGPUProfile/SwiftGPUNode CRDs, allocation
  controller (NUMA-aware, FM partitions, finalizer dealloc), QEMU path
  (Q35/OVMF/QMP) for HGX tiers, GPU discovery DaemonSet (multi-vendor,
  60s cycle), Tier 1 PCIe passthrough validated on hardware (GTX 1080),
  IOMMU-group peer auto-binding, `vfioReady` + capacity pre-flights.

**Fleet & lifecycle**
- SwiftGuestPool: ReplicaSet-style fleets with rolling updates
  (maxUnavailable/maxSurge), topology spread, PVC-per-replica, scale
  subresource, node pre-assignment for snapshot clones.
- `dataDiskRef`/`dataDiskRefs` secondary disks (/dev/vdb) on all boot paths.
- Per-class vCPU core-scheduling (`SwiftGuestClass.spec.coreScheduling:
  off|vm|vcpu`) — SMT side-channel mitigation without disabling SMT.

**Operability & docs**
- GitOps: FluxCD reference repository (`examples/gitops-flux/`, three-layer
  model) + `docs/gitops/` operator docs.
- `swiftctl` grew `ssh`, `describe`, `logs`, robust pod resolution across
  migrations, and the command groups above.
- Controller-driven per-namespace swiftletd RBAC (no manual RoleBinding);
  `make deploy-with-webhook` / `deploy-with-webhook-and-mtls` targets;
  e2e suites wired into CI on path-touch triggers; THREAT-MODEL.md.

### Changed
- **Cloud Hypervisor v51.1 → v52.0** (platform-wide; Linux regression
  passed): fixes Windows viostor `0xD1` bugcheck; guests now **reset in
  place on reboot** (the launcher pod and CH survive — reboots no longer
  churn pods or trigger runPolicy); `CLOUDHV.fd` firmware unchanged
  (`ch-13b4963ec4`). CLOUDHV.fd replaced rust-hypervisor-firmware
  earlier in the cycle (all modern distros bootable; Ubuntu Noble is the
  primary guest OS).
- Guest RAM is now mapped `shared=on` (memfd MAP_SHARED): halves the
  launcher's guest-memory footprint and fixes memory-snapshot OOMs; the
  standard backing for snapshot/migration-capable guests.
- SwiftGuestClass default memory raised to 4Gi; launcher memory limits
  include a 512MiB overhead allowance.
- Root-disk import pipeline: qemu-img resize + sgdisk -e (GPT fix);
  cloud-init growpart expands on first boot.
- `status.observedPauseWindow` renamed to `status.observedTransferDuration`
  (it measures the full transfer RPC, not the vCPU pause).

### Fixed
- **Multi-NIC was silently broken end to end** (three stacked latent bugs):
  the network-init container had no runtime-intent mount (its multi-NIC
  path was unreachable), the launcher image lacked python3 (the intent
  parser), and vhost-user NICs tripped the NIC loop. All fixed; the
  long-flaky multi-nic smoke scenario now passes (smoke suite 5/5).
- **Tier A restore data loss** (silent fresh-boot instead of restored
  disk): `EnsureRootDiskClone` ordering fixed; regression-tested.
- Migration terminal-state handling: per-operation webhook discipline
  (finalizer traps, reconcile storms), chain-migration source-pod
  identity (`status.sourcePodRef`), offline-after-live pod-name trap,
  false-success on destination boot failure, downtime metrics anchored
  on real cutover timestamps.
- vswiftimage webhook: finalizer-removal trap on deletion AND
  pointer-identity spec comparison (metadata-only edits on Ready images
  were falsely rejected) — both fixed with content equality.
- swiftletd: lease poller survives transient RBAC/API failures; stale
  socket cleanup before CH spawn; receiver-mode GuestRunning reporting.
- S3 snapshot upload resume verifies sha256 (not just size); upload Job
  runs with the permissions the root-owned capture artifacts require.
- GPU walkthrough fixes: allocation re-stamp race, premature
  scheduling-atomicity check, reservation leak on guest-delete-mid-migration.
- `swiftctl debug` /proc scan anchors on argv[0] (no self-match);
  numerous gpu-init/container hardening fixes (sysfs shadowing, explicit
  interpreters, ASCII-only scripts).

### Known limitations (v0.3.0-rc.1)
- **Primary-on-NAD runtime is EXPERIMENTAL**: the launcher datapath is
  implemented but unvalidated (the dev cluster has no working multi-node
  L2); validate on an OVN-Kubernetes cluster before relying on
  IP-preserving migration.
- **vhost-user-net/-blk/generic datapaths are asset-gated**: CH wiring is
  cluster-validated, but line-rate operation needs operator-provided
  DPDK/SPDK backends (none on dev infra). virtiofs is fully validated.
- **SR-IOV NIC passthrough and Tier 2/3 HGX GPU support** are code-complete
  but hardware-unvalidated (no SR-IOV NICs / HGX systems available).
- **Cross-node GPU migration destination boot** is not hardware-validated
  (single GPU node); the release/reserve choreography is.
- **Windows in-cluster cloudbase-init provisioning** is untested (no
  Windows license on the dev cluster); every other Windows layer is
  validated.
- All API groups remain **v1alpha1**.

---

## [v0.1.0] — SwiftKernel + Networking (March 2026)

### Added

- SwiftImage import: HTTP source, qcow2-to-raw conversion, GRUB serial console patching
- SwiftGuest lifecycle: launcher pod creation, VM boot, status reporting via pod annotations
- Networking: tap+bridge+dnsmasq, guest IP discovery, status.network.primaryIP
- swiftctl CLI: console, start, stop, restart, debug, ssh, describe, logs
- SwiftSeedProfile: NoCloud cloud-init for user-data, SSH keys, network config
- RunPolicy: Running, Stopped, RestartOnFailure, Always with exponential backoff
- Observability: Prometheus metrics (boot time, running count, failure count, import time)
- SwiftKernel: per-node OCI artifact pull, kernel boot path (bzImage + initramfs)
- faas-minimal kernel profile: Linux 6.6.44 + BusyBox musl via buildroot
- SwiftKernel networking: DHCP IP via virtio-net on kernel boot guests
- Smoke test: end-to-end boot verification

### Known Issues

See the per-release notes below for known issues and their resolutions.
