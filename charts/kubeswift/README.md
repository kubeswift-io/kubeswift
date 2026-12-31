# KubeSwift Helm chart

Installs the KubeSwift operator (controller-manager + CRDs) and, opt-in, the
GPU discovery / DRA driver, the multi-cluster UI backend (gateway) + web console,
observability, and admission webhooks.

```bash
helm install kubeswift oci://ghcr.io/kubeswift-io/charts/kubeswift \
  --version <version> -n kubeswift-system --create-namespace
```

The chart installs CRDs (`crds/`) on first install only; Helm does **not** upgrade
them — apply `kubectl apply -f charts/kubeswift/crds/` (the same files as
`config/crd/bases/`) **before** a chart upgrade that changes a CRD, or the API
server prunes the new fields.

**Prerequisites**

| For | Requirement |
|---|---|
| Core operator | Kubernetes ≥ 1.28 |
| `webhook.enabled`, `migration.mtls.enabled`, `ingress.tlsAuto` | cert-manager installed cluster-side |
| `monitoring.enabled` | Prometheus Operator CRDs (e.g. kube-prometheus-stack); dashboards need a Grafana with the dashboard sidecar |
| `gpuDiscovery.enabled` / `dra.enabled` | nodes labeled `kubeswift.io/gpu-node=true`; DRA also needs CDI enabled in the runtime + the `vfio-pci` module |
| `launcherSAGate.enabled` (**on by default**) | Kubernetes ≥ 1.30 for `ValidatingAdmissionPolicy`. On older clusters it is silently skipped — see the note below |

**Image tags** — the operator images default to `tag: latest`, which the chart
rewrites to the chart's own `v<appVersion>` for a release (or `sha-<commit>` for a
dev build). Only override for locally-built images. The `kubeswift-ui` image is
released from a separate repo and is **not** chart-derived: `ui.image.tag` ships
pinned, and a chart upgrade does not move it — raise it when you want a newer
console. `v0.12.3` is the floor (the UI Deployment runs read-only-root).
See [`docs/install/helm-oci.md`](../../docs/install/helm-oci.md).

## Common configurations

```bash
# Minimal operator only (default)
helm install kubeswift … 

# Management hub: gateway + web console + self-register this cluster.
# The gateway defaults to authMode=oidc, which needs your IdP (docs/ui/auth.md).
helm install kubeswift … --set federation.role=hub \
  --set gateway.oidc.issuerURL=https://keycloak.example.com/realms/kubeswift \
  --set gateway.oidc.clientID=kubeswift-gateway \
  --set ui.oidc.issuer=https://keycloak.example.com/realms/kubeswift \
  --set ui.oidc.clientId=kubeswift-gateway

# Federated member (edge): mints a join credential; NOTES prints the hub manifest
helm install kubeswift … --set federation.role=edge \
  --set 'federation.edge.operatorGroups={kubeswift-operators}'

# Observability (kube-prometheus-stack)
helm upgrade kubeswift … --set monitoring.enabled=true \
  --set monitoring.serviceMonitor.additionalLabels.release=kube-prometheus-stack \
  --set monitoring.prometheusRule.additionalLabels.release=kube-prometheus-stack \
  --set 'controllerManager.metrics.readers[0].name=kube-prometheus-stack-prometheus' \
  --set 'controllerManager.metrics.readers[0].namespace=monitoring'
```

`helm upgrade` reuses previously-set values only when you pass none; pass
`--reset-values` to drop old overrides.

The chart rejects values keys it does not read (`values.schema.json`). A typo,
or a stale key that `helm get values` carries into every upgrade, fails with the
key named instead of being silently ignored. Delete the key.

## Values

### Core

| Parameter | Description | Default |
|---|---|---|
| `namespace` | Namespace for KubeSwift resources | `kubeswift-system` |
| `createNamespace` | Create the namespace (else use `--create-namespace`) | `false` |
| `controllerManager.image.registry` | Controller image registry | `ghcr.io/kubeswift-io/kubeswift` |
| `controllerManager.image.tag` | Controller image tag (`latest` → `v<appVersion>`) | `latest` |
| `controllerManager.replicas` | Controller replicas | `1` |
| `controllerManager.resources` | Requests/limits | `100m`/`128Mi` … `500m`/`512Mi` |
| `controllerManager.metrics.secure` | Serve `/metrics` over HTTPS to authorized scrapers only (bind `kubeswift-metrics-reader`); `false` serves plain HTTP to anyone | `true` |
| `controllerManager.metrics.readers` | ServiceAccounts (`{name, namespace}`) bound to `kubeswift-metrics-reader`, i.e. allowed to scrape | `[]` |
| `swiftletd.daemonset.enabled` | Standalone swiftletd DaemonSet — leave off; swiftletd runs as the launcher container inside guest pods | `false` |
| `swiftletd.image.registry` | Launcher image registry | `ghcr.io/kubeswift-io/kubeswift` |
| `swiftletd.image.tag` | Launcher image tag (as above) | `latest` |
| `swiftletd.resources` | Requests/limits | `100m`/`128Mi` … `2`/`2Gi` |
| `swiftletd.imagePullSecrets` | Pull Secrets for the launcher image on a private registry. Launcher pods run as their own ServiceAccount, so they do not inherit Secrets patched onto `default` | `[]` |
| `sandboxMaterialize.image.registry` / `.tag` | SwiftSandbox rootfs init container, injected into sandbox pods by the controller | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `sandboxMaterialize.artifactCache.maxBytes` | Node artifact cache limit (quantity); least recently used entries no sandbox holds are evicted, a new artifact is refused while still over. Enable once every launcher is v0.17+ | `0` (none) |
| `sandboxMaterialize.artifactCache.maxPercent` | Same, as a percentage of the cache filesystem; the smaller limit applies | `0` (none) |
| `sandboxMaterialize.artifactCache.minAge` | An entry used more recently is never evicted | `10m` |
| `sandboxMaterialize.registryCABundle` | PEM CA certificates every SwiftSandbox registry connection trusts on top of the system roots (images, models, artifacts, placements, output exports, cosign); for registries behind a private CA | `""` (system roots) |
| `sandboxMaterialize.restrictedEgressDeny` | IPv4 addresses and CIDRs a `restricted` sandbox can never reach, on top of the private ranges, metadata, node addresses and API server endpoints it always blocks. Dropped before `network.egress.allow`; reaches running sandboxes within about two minutes | `[]` |
| `sandboxMaterialize.egressProxyImages` | Images a `proxied` sandbox may run as its egress proxy (`spec.network.egress.proxy.image`), Go `path.Match` patterns (`*` does not cross `/`). Empty allows none | `[]` |
| `sandboxMaterialize.egressProxyPresets` | Named egress proxies (`spec.network.egress.proxy.preset`): `image`, `args`, optional `translatorImage`/`translatorArgs` (runs once, writes the proxy's config into `/etc/kubeswift/egress-proxy`), `listeners.transparent`/`dns`. The intent reader must label `io.kubeswift.egress-intent.versions` with `v1` | `{}` |
| `sandboxMaterialize.spiffe.enabled` | SPIFFE identity for proxied sandboxes (`spec.identity.spiffe`): sets `KUBESWIFT_SANDBOX_SPIFFE` and creates two SPIRE `ClusterSPIFFEID`s for launcher pods. Needs `trustDomain` | `false` |
| `sandboxMaterialize.spiffe.workloadAPI` | How the egress proxy reaches the Workload API: `csiDriver` (`csi.spiffe.io`), else `hostPath`, plus `socketName` | CSI driver, `spire-agent.sock` |
| `sandboxMaterialize.spiffe.clusterSPIFFEIDs` | `create` the ClusterSPIFFEIDs, with the SPIRE controller manager's `className` | `true`, `spire-server-spire` |
| `sandboxMaterialize.launcherCPUPerVCPU` | CPU each sandbox launcher pod requests per guest vCPU (its memory request is always guest memory plus 64Mi). The default fits four vCPUs per requested core (no CPU limit is set); `1` reserves a core per vCPU, `0` requests no CPU | `250m` |
| `sandboxMaterialize.console` | Give sandbox launcher pods an unprivileged `console` container, read with `kubectl logs <pod> -c console` (`get pods/log`, no exec) | `true` |
| `sandboxMaterialize.artifactCache.evictLegacy` | Also evict entries written before v0.17 (counted, otherwise never evicted). Set once no pre-v0.17 launcher runs | `false` |
| `sandboxMaterialize.podMode.enabled` | Pod mode: a Pod with `runtimeClassName: kubeswift-microvm` in a namespace labelled `kubeswift.io/pod-mode=enabled` runs its container in a microVM, behind an unprivileged stand-in Pod. Needs `webhook.enabled` and ValidatingAdmissionPolicy; runs the controller-manager with at least 2 replicas and a PodDisruptionBudget | `false` |
| `sandboxMaterialize.podMode.image.registry` / `.tag` | Pod mode stand-in image (`pod-shim`): forwards the workload's ports, and `kubectl exec` / `logs` on the stand-in to the microVM | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `sandboxMaterialize.podMode.namespace` | Namespace for every pod-mode SwiftSandbox and launcher (created, Pod Security `privileged`); needs a SwiftKernel named `sandbox` | `kubeswift-sandboxes` |

### Snapshot backend images

These only set an image reference; no workload is deployed. The controller passes
each to the per-snapshot upload/download Job.

| Parameter | Description | Default |
|---|---|---|
| `snapshotS3.image.registry` / `.tag` | Tier C (S3 / object-storage) snapshot Job image | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `snapshotORAS.image.registry` / `.tag` | OCI-registry (ORAS) snapshot Job image | `ghcr.io/kubeswift-io/kubeswift` / `latest` |

### Live migration

| Parameter | Description | Default |
|---|---|---|
| `migrationStunnel.image.registry` / `.tag` | mTLS sidecar image (injected when `migration.mtls.enabled`) | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `migration.mtls.enabled` | Provision a per-namespace cert-manager PKI and run the controller with `--migration-mtls-enabled` (per-node leaf certs). Requires cert-manager | `false` |
| `migration.drain.launcher` | What a node drain's live migrations do with a guest's launcher (swiftletd and Cloud Hypervisor). `UpgradeIfCompatible`: it moves to the current one, or keeps its own when Cloud Hypervisor cannot carry it across. `Keep`: the guest stays on the one it runs | `UpgradeIfCompatible` |

### GPU

The native backend (`gpuDiscovery`, uses `SwiftGPUProfile`/`SwiftGPUNode`) and the
DRA backend (`dra`, uses `SwiftGuest.spec.gpuResourceClaim`) are independent — a
DRA-only cluster runs `dra.enabled=true` with `gpuDiscovery.enabled=false`.

| Parameter | Description | Default |
|---|---|---|
| `gpuDiscovery.enabled` | Native GPU discovery DaemonSet | `false` |
| `gpuDiscovery.image.registry` / `.tag` | Discovery image | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `gpuDiscovery.interval` | Rediscovery interval | `60s` |
| `gpuDiscovery.resources` | Requests/limits | `10m`/`64Mi` … `100m`/`128Mi` |
| `dra.enabled` | Reference DRA GPU driver DaemonSet (`gpu.kubeswift.io`) | `false` |
| `dra.image.registry` / `.tag` | Driver image | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `dra.deviceClass.create` | Create the cluster-scoped DeviceClass (`false` if managed out-of-band) | `true` |
| `dra.deviceClass.name` | DeviceClass a ResourceClaim references | `kubeswift-vfio-gpu` |
| `dra.resources` | Requests/limits | `10m`/`64Mi` … `100m`/`128Mi` |

### Federation (multi-cluster)

`role` presets the component toggles; an explicit `gateway.enabled`/`ui.enabled`
still adds that component in any role. See [`docs/ui/gateway.md`](../../docs/ui/gateway.md).

| Parameter | Description | Default |
|---|---|---|
| `federation.role` | `standalone` (single cluster, nothing federation-related) · `hub` (management plane: presets gateway + UI + self-registers this cluster) · `edge` (a federated member) | `standalone` |
| `federation.selfRegister.enabled` | (role=hub) Register this cluster as a local member via the gateway's in-cluster SA — no credential Secret | `true` |
| `federation.selfRegister.displayName` | UI label for the self entry | `""` (release name) |
| `federation.selfRegister.prometheusEndpoint` | Explicit telemetry endpoint for the self entry (else auto-discovered) | `""` |
| `federation.edge.applyMemberRBAC` | (role=edge) Apply the member-RBAC (impersonator + VM-reader + Prometheus-discovery + the console bridge grant and its `kubeswift-gateway-exec-gate` policy) at install | `true` |
| `federation.edge.operatorGroups` | IdP groups (the impersonated subjects) bound to the VM-reader role on this edge | `[]` |
| `federation.edge.displayName` | UI label the hub shows for this edge | `""` (release name) |

### Gateway (UI backend)

| Parameter | Description | Default |
|---|---|---|
| `gateway.enabled` | Deploy the UI backend gateway (auto-on for `role=hub`) | `false` |
| `gateway.image.registry` / `.tag` | Gateway image | `ghcr.io/kubeswift-io/kubeswift` / `latest` |
| `gateway.replicas` | Gateway replicas | `1` |
| `gateway.port` | Container port | `8080` |
| `gateway.authMode` | End-user auth: `oidc` (verify IdP token, impersonate) · `token` (bearer via TokenReview) · `insecure` (no authentication at all — **dev/lab only**) | `oidc` |
| `gateway.allowInsecureIngress` | Accept `authMode=insecure` on a reachable gateway (a gateway or UI ingress, or a LoadBalancer/NodePort Service for either). Without it the chart refuses that combination, which publishes an unauthenticated control plane | `false` |
| `gateway.oidc.issuerURL` | (authMode=oidc, required) IdP issuer, reachable from browser **and** gateway | `""` |
| `gateway.oidc.clientID` | (authMode=oidc, required) Client ID / audience the ID token must carry | `""` |
| `gateway.oidc.usernameClaim` | Claim used as the impersonated username | `email` |
| `gateway.oidc.groupsClaim` | Claim used as the impersonated groups | `groups` |
| `gateway.oidc.usernamePrefix` / `.groupsPrefix` | Mirror the apiserver `--oidc-*-prefix` flags | `""` |
| `gateway.oidc.caSecret` | Secret (in `namespace`) holding a private IdP CA for the JWKS fetch | `""` |
| `gateway.oidc.caKey` | Key within `caSecret` | `ca.crt` |
| `gateway.corsAllowOrigin` | Allowed browser origin (`*` ok for token auth; N/A in `ui.gateway.mode=proxy`) | `*` |
| `gateway.prometheusDiscovery.namespaces` | Member namespaces scanned for an in-cluster Prometheus when `Cluster.spec.prometheusEndpoint` is empty (`[]` disables) | `[monitoring, kube-prometheus-stack, observability, prometheus]` |
| `gateway.service.type` / `.port` | Gateway Service | `ClusterIP` / `8080` |
| `gateway.ingress.enabled` | Create an Ingress for the gateway | `false` |
| `gateway.ingress.className` | `ingressClassName` | `""` |
| `gateway.ingress.host` | Ingress host | `kubeswift-gateway.example.com` |
| `gateway.ingress.tlsAuto.*` | cert-manager TLS shortcut — see [Ingress TLS](#ingress-tls) | disabled |
| `gateway.ingress.annotations` | Extra ingress annotations | `{}` |
| `gateway.ingress.tls` | Raw `tls[]` escape hatch (honored only when `tlsAuto.enabled=false`) | `[]` |
| `gateway.resources` | Requests/limits | `50m`/`64Mi` … `500m`/`256Mi` |

### UI (web console)

The `kubeswift-ui` app talks to the gateway, so enable `gateway.enabled` too (or
point `ui.gateway.url` at an externally reachable gateway).

| Parameter | Description | Default |
|---|---|---|
| `ui.enabled` | Deploy the web console (auto-on for `role=hub`) | `false` |
| `ui.image.repository` | UI image repo (a top-level package, not chart-derived) | `ghcr.io/kubeswift-io/kubeswift-ui` |
| `ui.image.tag` | Published UI tag (not chart-derived; `v0.12.3` is the floor for read-only-root) | `v0.15.0` |
| `ui.image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `ui.imagePullSecrets` | Pull Secret(s) if the UI package is private | `[]` |
| `ui.replicas` | UI replicas | `1` |
| `ui.gateway.mode` | How the browser reaches the gateway: `proxy` (UI's nginx reverse-proxies to the in-cluster gateway — one origin, no CORS) · `url` (browser calls the gateway directly) | `proxy` |
| `ui.gateway.service` / `.port` | (proxy mode) In-cluster gateway Service name + port | `kubeswift-gateway` / `8080` |
| `ui.gateway.url` | (url mode) Absolute, browser-reachable gateway URL | `""` |
| `ui.oidc.issuer` | Browser login issuer — must match `gateway.oidc.issuerURL` | `""` |
| `ui.oidc.clientId` | Public OIDC client the browser logs in with. Login is on only when this and `ui.oidc.issuer` are both set | `""` |
| `ui.service.type` / `.port` | UI Service | `ClusterIP` / `80` |
| `ui.ingress.enabled` | Create an Ingress for the UI | `false` |
| `ui.ingress.className` | `ingressClassName` | `""` |
| `ui.ingress.host` | Ingress host | `kubeswift-ui.example.com` |
| `ui.ingress.tlsAuto.*` | cert-manager TLS shortcut — see [Ingress TLS](#ingress-tls) | disabled |
| `ui.ingress.annotations` | Extra ingress annotations | `{}` |
| `ui.ingress.tls` | Raw `tls[]` escape hatch | `[]` |
| `ui.resources` | Requests/limits | `10m`/`32Mi` … `200m`/`128Mi` |

### Admission webhook

| Parameter | Description | Default |
|---|---|---|
| `webhook.enabled` | Enable admission webhooks (runs the controller with `--webhook-enabled=true`). Requires cert-manager | `false` |
| `webhook.evictionNamespaceSelector` | Label selector for the namespaces whose pod evictions go through the eviction webhook. Empty means all. A drain does not migrate guests in a namespace it leaves out; their PodDisruptionBudget blocks it instead | `{}` |
| `subresources.enabled` | Serve `subresources.kubeswift.io` (a guest's console, port-forward and debug report, and commands in a sandbox) from controller-manager, so `swiftctl console`, `ssh`, `port-forward`, `debug`, `sandbox exec` and `sandbox attach` need no pod exec. Takes effect only with `webhook.enabled`, whose certificate it uses | `true` |
| `swiftGuest.allowedHostPathPrefixes` | Host-path prefixes a SwiftGuest may mount (virtio-fs `hostPath` shares, vhost-user socket directories). Empty denies every host path. Enforced by the controller, and at admission too when `webhook.enabled` | `[]` |
| `swiftGuest.volumeHotplug.enabled` | Hot-plugged volumes (`SwiftVolumeAttachment`). New launcher pods mount kubelet's CSI `volumeDevices` directory read-only; guests started before it was on cannot hot-plug until they restart | `false` |
| `swiftGuest.volumeHotplug.kubeletRootDir` | kubelet's `--root-dir` on the nodes that run guests | `/var/lib/kubelet` |
| `swiftGuest.sharedBaseDisk.poolSize` | Size of the thin pool a node creates for shared-base root disks (`SwiftGuestClass.sharedBaseDisk: true`). Preallocated, and only on nodes labelled `kubeswift.io/basedisk-node=true`; sizes a pool at creation only | `40Gi` |
| `launcherSAGate.enabled` | Refuse any Pod, legacy token Secret or TokenRequest for a launcher ServiceAccount unless the KubeSwift controller (or, for a TokenRequest, the kubelet) makes it. **Closes a privilege escalation — see below before disabling** | `true` |
| `launcherSAGate.labelLauncherNamespaces` | Label every namespace that runs a launcher `kubeswift.io/launcher-isolation=enforced`, which puts it under the launcher exec gate (exec, attach and port-forward into any of its pods reserved for KubeSwift). A namespace already labelled, with any value, is left alone (`disabled` opts out). Refuses `swiftctl debug --shell` there; the other swiftctl commands keep working through `subresources.kubeswift.io` (`sandbox exec`/`attach` and `debug` with swiftctl v0.36 or later) | `false` |
| `launcherSAGate.guestServiceAccountName` | Guest launcher SA the gate protects. Must match what the controller stamps | `kubeswift-launcher` |
| `launcherSAGate.sandboxServiceAccountName` | Sandbox launcher SA the gate protects, and the prefix of every sandbox launcher pod's own SA (`<name>-<pod>`), which the gate protects too | `kubeswift-sandbox-launcher` |
| `sandboxPolicy.enabled` | Sandbox policy pack: ValidatingAdmissionPolicies for SwiftSandboxes and SwiftSandboxPools in namespaces labelled `kubeswift.io/sandbox-policy=enforced` ([docs](../../docs/sandbox/policy.md)). Kubernetes 1.30+ | `false` |
| `sandboxPolicy.allowedNetworkModes` | Network modes allowed there | `[brokered, proxied]` |
| `sandboxPolicy.forbidGuestSecrets` | Refuse `env[].valueFrom.secretKeyRef` and `secretFiles` | `true` |
| `sandboxPolicy.requireNestedDisabled` | Refuse `nestedVirtualization: Enabled` | `true` |
| `sandboxPolicy.allowedProxyImages` | Egress proxy images allowed besides the presets | `[]` |
| `sandboxPolicy.validationActions` | `[Deny]`, or `[Warn, Audit]` to try the rules | `[Deny]` |

**Why `launcherSAGate` is on by default.** Launcher pods run privileged and are a
node-level trust boundary. swiftletd needs `pods: patch` to report status, so the
launcher ServiceAccounts carry it — and Kubernetes has **no RBAC gate on which
ServiceAccount a pod may name**. Without this policy, anyone who can create a Pod
in a namespace where a guest or sandbox runs can name that ServiceAccount, take
its token, patch the privileged launcher's image, and reach node root. Scoping
the RBAC with `resourceNames` does not close it (RBAC is additive and the
ServiceAccount is shared).

Turn it off only if a policy engine of your own enforces the same rule, or you
already operate those namespaces as a trust boundary. Where it is off — including
on clusters below Kubernetes 1.30, where it does not render — **treat anyone who
can create a Pod in a KubeSwift workload namespace as a node administrator**. See
`docs/security-audit.md`.

### Per-launcher-pod RBAC

| Parameter | Description | Default |
|---|---|---|
| `scopedLauncherRBAC.enabled` | Retire the shared namespace-wide launcher RoleBinding, leaving each launcher pod with a Role scoped to **only its own pod**. Defence in depth — read below | `false` |

The controller **always** creates the per-pod Role + RoleBinding, for guests,
migration targets, sandboxes and warm pool slots alike. That alone narrows
nothing: RBAC is a union, so while the shared binding also exists a launcher
keeps namespace-wide access. Enabling this deletes that shared binding.

It is **not** what closes the escalation above — the `launcherSAGate` policy is.
RBAC is additive on a shared ServiceAccount, so scoping cannot stop an attacker
who obtains the token by naming the SA. What it buys is that a token leaked some
*other* way (a stolen projected token, a compromised node) is worth one pod
rather than the whole namespace.

Off by default because turning it on deletes a live grant. A pool converges
grants for the slots it already has, so enabling it on a running pool does not
cut off live slots. Cost is two objects per launcher pod, garbage-collected with
it. If the shared binding cannot be removed the controller logs at ERROR and
keeps going — it never blocks a workload from booting.

### Observability

| Parameter | Description | Default |
|---|---|---|
| `monitoring.enabled` | Ship the monitoring resources. Requires the Prometheus Operator CRDs | `false` |
| `monitoring.serviceMonitor.enabled` | ServiceMonitor scraping the controller `/metrics` | `true` |
| `monitoring.serviceMonitor.interval` | Scrape interval | `30s` |
| `monitoring.serviceMonitor.additionalLabels` | Labels for Prometheus instances that select by label (e.g. `release: kube-prometheus-stack`) | `{}` |
| `monitoring.dashboards.enabled` | Grafana dashboards as sidecar-discovered ConfigMaps | `true` |
| `monitoring.dashboards.label` | Sidecar discovery label | `grafana_dashboard` |
| `monitoring.dashboards.namespace` | ConfigMap namespace (empty = KubeSwift namespace) | `""` |
| `monitoring.dashboards.annotations` | Extra annotations, e.g. `grafana_folder: KubeSwift` | `{}` |
| `monitoring.prometheusRule.enabled` | Starter warning-biased alert pack | `true` |
| `monitoring.prometheusRule.additionalLabels` | Labels for Prometheus instances that select rules by label | `{}` |

## Ingress TLS

Both `ui.ingress` and `gateway.ingress` accept a `tlsAuto` block. Set
`tlsAuto.enabled=true` plus **one** issuer and the chart writes the `tls[]` entry
and the cert-manager annotation for you:

| Parameter | Description | Default |
|---|---|---|
| `<ingress>.tlsAuto.enabled` | Emit `tls[]` + the cert-manager annotation | `false` |
| `<ingress>.tlsAuto.clusterIssuer` | cert-manager `ClusterIssuer` name (→ `cert-manager.io/cluster-issuer`) | `""` |
| `<ingress>.tlsAuto.issuer` | Namespaced `Issuer` name (→ `cert-manager.io/issuer`; mutually exclusive with `clusterIssuer`) | `""` |
| `<ingress>.tlsAuto.secretName` | Cert Secret name | `""` (`<host>-tls`) |

Leave `tlsAuto.enabled=false` and hand-write `<ingress>.annotations` +
`<ingress>.tls` for full control.

## See also

- [`docs/install/helm-oci.md`](../../docs/install/helm-oci.md) — install reference and image-tag rules
- [`docs/ui/gateway.md`](../../docs/ui/gateway.md) — gateway, federation roles, auth modes
- [`docs/observability/README.md`](../../docs/observability/README.md) — dashboards and alerts
- [`docs/gpu/dra-allocation.md`](../../docs/gpu/dra-allocation.md) — DRA GPU allocation
