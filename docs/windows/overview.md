# Running Windows guests

KubeSwift runs **Windows** VMs as first-class SwiftGuests on **Cloud Hypervisor**
(the same default runtime as Linux), gated by a single field: `osType: windows`.
This page is the operator entry point; the deep dives are linked inline.

> **Status: v1 cluster-validated (2026-06-13).** The full in-cluster chain runs
> end-to-end on the dev cluster: a virtio-ready Windows Server image imports
> (qcow2→raw, osType-gated), clones its root disk, and boots on **Cloud
> Hypervisor v53.0** (`--kernel CLOUDHV.fd`, `--cpus boot=N,kvm_hyperv=on`);
> NetKVM brings up the NIC and the guest gets a DHCP IP; and **cloudbase-init
> reads the NoCloud `cidata` seed and runs the first-boot user-data** (RDP
> enabled), reaching `Running` with an IP — the last previously-untested piece
> (in-cluster cloudbase-init provisioning) is now closed.
>
> **Cloud Hypervisor v54.0 (KubeSwift v0.21.0), validated 2026-10-26.** Windows
> Server 2025 boots with the root disk on the path KubeSwift emits
> (`image_type=raw,direct=on`, which v54 no longer lets misalign): a 256 MiB
> write and an unbuffered copy (`robocopy /J`) read back identical, the System
> log shows no storage errors, and the data survives an in-guest reboot and a
> stop and start (`runPolicy`). Cloud Hypervisor v55.0 (KubeSwift v0.30.0)
> keeps the same disk path; Windows on v55 is being re-validated before GA.

## How it works — `osType: windows`

`osType` (on **SwiftGuest** and **SwiftImage**, default `linux`) is the single
decision point — it mirrors how `gpuProfileRef.tier` selects CH-vs-QEMU. With
`osType: windows`:

| Layer | What changes |
|---|---|
| **Hypervisor** | Cloud Hypervisor disk-boot path (CLOUDHV.fd + virtio), **plus `--cpus kvm_hyperv=on`** — the one runtime setting Windows needs (without it the kernel hangs early). Added automatically. |
| **Image import** | Skips the Linux-only GRUB/serial patch; keeps `qcow2→raw` + size. The import Job runs **unprivileged**. |
| **Provisioning** | **cloudbase-init** reads the *same* NoCloud `seed.iso` (label `cidata`) cloud-init uses on Linux — the seed pipeline is OS-agnostic, no new mechanism. |
| **Console** | Headless (serial/EMS). Manage over **RDP/WinRM**; `swiftctl console` shows SAC, best-effort. |

Webhook rules: `osType: windows` requires disk boot (`imageRef`) — `kernelRef` and
`gpuProfileRef` are rejected in v1 — and the guest's `osType` must match the
referenced image's.

## End-to-end lifecycle

```
1. Prepare a virtio-ready image  ──►  2. Host it (HTTP)  ──►  3. SwiftImage (osType: windows)
        (off-cluster, runbook)                                         │
                                                                       ▼
6. Manage over RDP  ◄──  5. SwiftGuest boots on CH+kvm_hyperv  ◄──  4. SwiftSeedProfile (cloudbase-init)
```

1. **Prepare a virtio-ready image** — a stock Windows ISO will **not** boot on
   virtio. Build one with the [image-prep runbook](image-prep.md) + the
   [`tools/windows-image-prep/`](../../tools/windows-image-prep/) tooling: it
   injects viostor/NetKVM, applies the headless BCD prep, and (Part B) installs
   cloudbase-init for the NoCloud datasource.
2. **Host** the resulting `qcow2` on an HTTP server the cluster can reach.
3. **`SwiftImage`** with `osType: windows`, `source.http.url` → your image.
4. **`SwiftSeedProfile`** (`datasource: NoCloud`) with cloudbase-init user-data
   (hostname, RDP, scripts).
5. **`SwiftGuest`** with `osType: windows`, `imageRef`, `seedProfileRef`.
6. **Manage over RDP** — discover the guest IP in `status.network.primaryIP`.
   On a nat guest (`status.network.primaryIPScope: Pod`) that address is
   private to the launcher pod: declare 3389 in `spec.network.ports` and connect
   to `status.network.podIP`, or a Service in front of it.

Ready-to-edit manifests: [`config/samples/windows/`](../../config/samples/windows/).

```sh
kubectl apply -f config/samples/windows/   # after editing the image URL + password
kubectl get swiftguest win-guest -o wide    # phase, Guest IP, Pod IP, IP Scope
```

## Requirements

- **Cloud Hypervisor v52.0+** (KubeSwift ships it). v51.1 bugchecks Windows'
  `viostor` driver (`0xD1`); v52.0 fixes it.
- An **operator-prepared, virtio-ready** image (viostor/NetKVM + headless BCD prep
  + cloudbase-init). The runbook automates this.
- Sizing: Windows Server needs ≥ 2 GiB RAM (the default SwiftGuestClass is 4 GiB).

## Provisioning notes

- **Hostname from `local-hostname` applies on the first reboot.** The shipped
  cloudbase-init config sets `allow_reboot = false` (KubeSwift owns guest
  reboots), so `SetHostNamePlugin` *stages* the computer name from the seed's
  `meta-data: local-hostname` but it only takes effect after the guest's next
  reboot — until then Windows keeps its generated `WIN-…` name. The user-data
  (RDP enable, scripts) and user/password plugins apply on first boot without a
  reboot. If you need the name applied immediately, reboot the guest once, or
  set `allow_reboot = true` in the image's `cloudbase-init.conf` so cloudbase-init
  reboots itself on first boot.

## Limitations (v1 non-goals)

- **GPU passthrough to Windows** — rejected (`osType: windows` + `gpuProfileRef`).
- **Live migration** of Windows guests — not a v1 target.
- **Snapshots** of Windows guests — should work mechanically, but not a v1
  validation target.
- **Kernel boot** — Windows is disk-boot only.

## See also

- [Windows image prep runbook](image-prep.md)
- [Windows samples](../../config/samples/windows/)
