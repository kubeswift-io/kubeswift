# swiftctl

swiftctl is the KubeSwift operator CLI for SwiftGuest lifecycle management and operability. It provides console access, lifecycle control, SSH, log tailing, rich status display, and debugging.

## Installation

**From source:**

```bash
go install github.com/kubeswift-io/kubeswift/cmd/swiftctl@latest
```

**From build:**

```bash
make build-go
# Binary: ./swiftctl (in repo root)
```

**From release:** Download the `swiftctl` binary from the GitHub Release page for your platform.

## Global flags

All commands accept these flags:

| Flag | Default | Description |
|------|---------|-------------|
| `-n`, `--namespace` | the kubeconfig context's, else `default` | Kubernetes namespace |
| `--kubeconfig` | `KUBECONFIG` or `~/.kube/config` | Path to kubeconfig |
| `--context` | (current context) | Kubernetes context to use |
| `-v`, `--version` | — | Print version and exit |

## Commands

### console

Attach to the VM serial console for interactive keyboard access.

```
swiftctl console [guest-name]
```

**How it works:** Opens the guest's serial console through the API server
(`subresources.kubeswift.io`, see [Console, SSH and exec transport](#console-ssh-and-exec-transport))
and puts the local terminal in raw mode so keystrokes reach the guest
immediately. On a cluster that does not serve that API, it execs into the
launcher pod instead.

**Detach:** Press **Ctrl+O** to detach. In raw mode, Ctrl+C is sent to the guest, not swiftctl.

**Requirements:**
- Guest must be `phase=Running`
- Must run from an interactive terminal (not piped)
- `get swiftguests/console` in `subresources.kubeswift.io` (or `create pods/exec` on the fallback path)

**Examples:**

```bash
swiftctl console sample
swiftctl -n myns console my-guest
```

**Troubleshooting:**
- Blank console: wait 30–60s for Ubuntu to fully boot, then retry
- No prompt: ensure `SwiftSeedProfile` starts a getty on the serial port (`serial-getty@ttyS0.service` on Ubuntu)
- Socket not found: check `swiftctl debug sample` for serial socket status

---

### ssh

SSH into the guest VM with your local `ssh`.

```
swiftctl ssh [guest-name] [-- command...]
```

**How it works:** Runs your local `ssh` with `swiftctl proxy <guest> <port>` as
its `ProxyCommand`, so the connection goes through the API server (see
[Console, SSH and exec transport](#console-ssh-and-exec-transport)). Keys, agent, FIDO keys
and `ssh_config` stay on your machine. `ssh` checks the guest's host key against
your `known_hosts`, where it is recorded as `<guest>.<namespace>.swiftguest`
(`[<guest>.<namespace>.swiftguest]:<port>` for a port other than 22).

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `-u`, `--user` | `kubeswift` | SSH username |
| `-i`, `--identity` | | SSH private key; without it, `ssh` picks from your agent and `~/.ssh` |
| `-p`, `--port` | `22` | SSH port inside the guest |
| `--ssh-opt` | | Extra argument for `ssh`, repeatable (`--ssh-opt=-A`) |
| `--pod-exec` | `false` | Connect by pod exec even when the cluster serves the API |

A guest recreated under the same name has a new host key, and `ssh` refuses it.
Remove the old one with `ssh-keygen -R <guest>.<namespace>.swiftguest`. In a
script, accept a first key with `--ssh-opt=-oStrictHostKeyChecking=accept-new`.

**When it fails:** the last line says which part did not work: the guest was not
found, you may not open a port forward to it, the guest refused the port, or the
tunnel broke (with the reason). `ssh` prints `Connection closed by UNKNOWN port
65535` above it for all of these. Without such a last line the tunnel was fine,
and `ssh`'s own message (authentication, host key) is the cause.

**Requirements:**
- An OpenSSH client (`ssh`) on your machine
- Guest must be `phase=Running`
- `status.network.primaryIP` must be populated
- SSH public key must be injected via SwiftSeedProfile `ssh_authorized_keys`
- `get swiftguests/portforward` in `subresources.kubeswift.io` (or `create pods/exec` on the fallback path)

**Examples:**

```bash
swiftctl ssh sample
swiftctl ssh sample -u ubuntu -i ~/.ssh/mykey
swiftctl -n myns ssh my-guest -u fedora
swiftctl ssh sample -p 2222
swiftctl ssh sample -- uptime
```

---

### port-forward

Forward a local port to a port of the guest, through the API server.

```
swiftctl port-forward [guest-name] [LOCAL_PORT:]REMOTE_PORT [--address 127.0.0.1]
```

Needs `get swiftguests/portforward` in `subresources.kubeswift.io`, or
`create pods/exec` on a cluster without that API (or with `--pod-exec`).

```bash
swiftctl port-forward my-guest 8080:80
```

### proxy

Connect stdin and stdout to a TCP port of the guest; made for `ssh -o ProxyCommand`.

```bash
ssh -o ProxyCommand='swiftctl -n myns proxy my-guest 22' \
    -o HostKeyAlias=my-guest.myns.swiftguest kubeswift@my-guest
```

---

### start

Set `spec.runPolicy=Running`, so the controller starts the guest.

```
swiftctl start [guest-name]
```

**What it does:**
1. Patches `spec.runPolicy=Running` on the SwiftGuest.
2. Deletes the guest's launcher pod if it has exited: the guest was shut down
   from inside (pod `Succeeded`) or its launcher failed (pod `Failed`). The
   controller creates a launcher only when there is none, so without this a
   guest already set to `Running` would stay down.

A running launcher is left alone; to recreate it, use `swiftctl restart`. So is
a source launcher that handed its VM to a live migration.

**Examples:**

```bash
swiftctl start sample
swiftctl -n myns start my-guest
```

---

### stop

Set `spec.runPolicy=Stopped` and gracefully terminate the VM.

```
swiftctl stop [guest-name]
```

**What it does:**
1. Patches `spec.runPolicy=Stopped`
2. Deletes the launcher pod (selected by the `swift.kubeswift.io/guest`
   label, so it also finds a live-migrated `<guest>-mig-<uid>` pod). swiftletd
   turns the pod's SIGTERM into an ACPI power-off within the pod's
   termination grace period.

The controller sees `runPolicy=Stopped` and will not recreate the pod.
Setting `runPolicy=Stopped` any other way (`kubectl`, GitOps) stops a running
guest too: the controller deletes its launcher pod the same way, once no
migration, restore or snapshot capture of the guest is in flight (a
`StopDeferred` event on the guest names the one it waits for). `swiftctl stop`
does not wait.

**Examples:**

```bash
swiftctl stop sample
swiftctl -n myns stop my-guest
```

---

### restart

Delete the launcher pod. The controller recreates it, which restarts the VM.

```
swiftctl restart [guest-name]
```

**Requirements:** `spec.runPolicy` must not be `Stopped`. Use `swiftctl start` first if the guest is stopped.

**Examples:**

```bash
swiftctl restart sample
swiftctl -n myns restart my-guest
```

---

### describe

Print a rich human-readable summary of SwiftGuest status.

```
swiftctl describe [guest-name]
```

**Output includes:** phase, node, run policy, image/kernel/class/seed refs, runtime (hypervisor, PID), console (serial socket path), network (primaryIP and its scope, the launcher pod IP, interfaces), conditions, pod reference.

**Examples:**

```bash
swiftctl describe sample
swiftctl -n myns describe my-guest
```

**Sample output:**

```
Name:        sample
Namespace:   default
Phase:       Running
Node:        worker-1
RunPolicy:   Running

Spec:
  Image:       ubuntu-noble
  RootPVC:     (none)
  Kernel:      (none)
  GuestClass:  default
  SeedProfile: ssh

Runtime:
  Hypervisor:  cloud-hypervisor
  PID:         12345

Console:
  SerialSocket: /var/lib/kubeswift/run/default-sample/serial.sock

Network:
  PrimaryIP:   192.168.99.11
  IPScope:     Pod (private to the launcher pod; declared ports are reachable on PodIP)
  PodIP:       10.244.1.23
  Interfaces:
    - eth0: 192.168.99.11

Conditions:
  Resolved: True — ...
  PodScheduled: True — ...
  GuestRunning: True — ...

Pod:
  Name:      swiftguest-default-sample-xxxxx
  Namespace: default
```

---

### logs

Tail or stream the launcher pod logs (swiftletd output).

```
swiftctl logs [guest-name]
```

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `-f`, `--follow` | `false` | Stream logs continuously |
| `--tail` | `50` | Number of lines to show from the end |

**Examples:**

```bash
swiftctl logs sample
swiftctl logs sample -f
swiftctl logs sample --tail 200
swiftctl -n myns logs my-guest --follow
```

---

### debug

Run diagnostics on the launcher pod.

```
swiftctl debug [guest-name]
```

Goes through the API server (see [Console, SSH and exec transport](#console-ssh-and-exec-transport)),
and falls back to pod exec into the launcher where that API cannot be used. Needs
`get swiftguests/debug` in `subresources.kubeswift.io` (or `create pods/exec` on the
fallback path).

**Without `--shell`:** Prints:
- Runtime directory contents (`ls -la /var/lib/kubeswift/run/<guestId>/`)
- Serial socket status (exists or not found)
- Cloud Hypervisor or QEMU process command line (from `/proc/<pid>/cmdline`)
- Runtime intent JSON (`/var/lib/kubeswift/intent/runtime-intent.json`)

**With `--shell`:** Drops into an interactive shell in the **launcher container**. This is the Debian-based container running swiftletd and the hypervisor — not the VM itself. Use `swiftctl console` to connect to the VM. The launcher is privileged, so this shell is root on the node: it always needs `create pods/exec`, and is refused in a namespace labelled `kubeswift.io/launcher-isolation=enforced`.

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `--shell` | `false` | Drop into interactive shell in launcher container |

**Examples:**

```bash
swiftctl debug sample
swiftctl debug sample --shell
swiftctl -n myns debug my-guest
```

**From a debug shell**, you can manually test the serial console:

```bash
socat -,raw,echo=0 UNIX-CONNECT:/var/lib/kubeswift/run/default-sample/serial.sock
```

Press Ctrl+C or type `exit` to leave the debug shell.

### volume import

Create a PVC and write a disk image from an `https` URL to it, ready for
`spec.rootPVCRef`. Raw or qcow2, plain or compressed with gzip or xz. See
[Boot from an existing PVC](storage/existing-pvc.md#import-a-disk-image).

```bash
swiftctl volume import ubuntu-disk --size 10Gi --storage-class fast \
  --from-url https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
```

---

## Console, SSH and exec transport

With the chart's `webhook.enabled` and `subresources.enabled` (the default once
the webhook is on), controller-manager serves the aggregated API
`subresources.kubeswift.io/v1alpha1`:

| Subresource | RBAC (group `subresources.kubeswift.io`) | Used by |
|---|---|---|
| `swiftguests/console` | `get swiftguests/console` | `swiftctl console` |
| `swiftguests/portforward` (`?port=N`) | `get swiftguests/portforward` | `swiftctl ssh`, `port-forward`, `proxy` |
| `swiftguests/debug` | `get swiftguests/debug` | `swiftctl debug` (not `--shell`) |
| `swiftsandboxes/exec` | `get swiftsandboxes/exec` | `swiftctl sandbox exec`, `sandbox attach` |

The API server authorizes the request and proxies it; controller-manager then
connects to the guest's serial socket, or to `<primaryIP>:<port>` from the
launcher, which sits on the guest's bridge, to a sandbox's guest agent, or
prints the debug report. Users need no `pods/exec` into the
launcher, which runs privileged (exec there is root on the node).
`kubeswift-vm-editor` grants all four. The guest needs no open port,
Service or load balancer.

On a cluster without the API, all of these exec into the launcher pod instead
(`create pods/exec`). The exec only carries the bytes: `swiftctl ssh` runs your
local `ssh` either way, and no key reaches the launcher. `debug`, `sandbox exec`
and `sandbox attach` also fall back when the API refuses the user or its server
is down, so a user who holds only `create pods/exec` can still run them.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | Success |
| 1 | Error: guest not found, pod not found, phase mismatch, patch failed, etc. |

Errors are printed to stderr.
