package swiftguest

import "os"

// LauncherImageEnv is the env var to override the launcher image. When set, it overrides LauncherImageDefault.
const LauncherImageEnv = "KUBESWIFT_LAUNCHER_IMAGE"

// LauncherImageDefault is the default container image for the guest pod (swiftletd + Cloud Hypervisor).
const LauncherImageDefault = "ghcr.io/kubeswift-io/kubeswift/swiftletd:latest"

// LauncherImage returns the launcher image, from KUBESWIFT_LAUNCHER_IMAGE env or LauncherImageDefault.
func LauncherImage() string {
	if img := os.Getenv(LauncherImageEnv); img != "" {
		return img
	}
	return LauncherImageDefault
}

// LauncherStatusGateEnv is set to "true" by the chart when it installs the
// admission policy that limits a sandbox launcher's pods/status writes to the
// workload readiness condition (kubeswift-sandbox-launcher-status-gate).
const LauncherStatusGateEnv = "KUBESWIFT_LAUNCHER_STATUS_GATE"

// LauncherReportsReadiness is whether sandbox launchers report readiness on
// their pod's readiness gate themselves. It needs the admission policy: RBAC
// cannot narrow a pods/status patch to one condition. Without it launchers
// keep reporting by annotation and the controller writes the gate.
func LauncherReportsReadiness() bool {
	return os.Getenv(LauncherStatusGateEnv) == "true"
}

// PodAnnotationGuestIP is the annotation key for the guest's primary IP (set by swiftletd when discovered).
const PodAnnotationGuestIP = "kubeswift.io/guest-ip"

// PodAnnotationGuestInterfaces is the annotation key for guest network interfaces JSON (set by swiftletd lease poller).
const PodAnnotationGuestInterfaces = "kubeswift.io/guest-interfaces"

// PodAnnotationNetworkUnready is written by swiftletd when the lease poller
// gives up without ever seeing a DHCP lease (#527). Value is
// `{"reason":"DHCPTimeout","afterSeconds":N}`. Maps to NetworkReady=False.
const PodAnnotationNetworkUnready = "kubeswift.io/guest-network-unready"

// PodAnnotationGuestRuntimePID is the annotation key for the CH process PID (set by swiftletd on socket ready).
const PodAnnotationGuestRuntimePID = "kubeswift.io/guest-runtime-pid"

// PodAnnotationMigrationStatus is the migration action status swiftletd writes
// on a launcher pod. "complete" is written only by a successful live-migration
// send: the VM has left this pod for the migration's destination.
const PodAnnotationMigrationStatus = "kubeswift.io/migration-status"

// PodAnnotationGuestSerialSocket is the annotation key for the serial socket path (set by swiftletd on socket ready).
const PodAnnotationGuestSerialSocket = "kubeswift.io/guest-serial-socket"

// PodAnnotationGuestHypervisor is the annotation key for the hypervisor type (set by swiftletd on socket ready).
const PodAnnotationGuestHypervisor = "kubeswift.io/guest-hypervisor"

// PodAnnotationGuestHypervisorVersion is the running Cloud Hypervisor's version
// as vmm.ping reports it (e.g. "v54.0"), set by swiftletd on socket ready. A
// memory snapshot records it at capture (#871).
const PodAnnotationGuestHypervisorVersion = "kubeswift.io/guest-hypervisor-version"

// PodAnnotationEgress is the annotation key ("true"/"false") for VM->cluster-DNS
// ClusterIP reachability, set by the launcher entrypoint's egress probe (service
// exposure §4). Mapped to status.network.egress + the EgressReady condition.
const PodAnnotationEgress = "kubeswift.io/egress-cluster-reachable"

// PodAnnotationPrimaryUDNIface marks a launcher pod whose guest rides the namespace
// primary OVN-Kubernetes UDN (Model A); the value is the in-pod UDN interface name
// (ovn-udn1). The pod-builder stamps it. swiftletd cannot reach the apiserver from a
// primary-UDN pod (the UDN is bridged to the guest and eth0 is infrastructure-locked),
// so the controller derives status for these guests from the OVN annotation + launcher
// readiness instead of swiftletd's annotations.
const PodAnnotationPrimaryUDNIface = "kubeswift.io/primary-udn-interface"

// PodAnnotationPrimaryL2Only marks a launcher pod whose guest's primary interface
// (the value) is on a bridge NAD with no IPAM. The launcher never learns the
// guest's address, so nothing may wait for one.
const PodAnnotationPrimaryL2Only = "kubeswift.io/primary-l2-only"

// ReasonExternallyAddressed is the NetworkReady reason of such a guest once it
// runs: its addresses come from the attached network or from the guest itself.
const ReasonExternallyAddressed = "ExternallyAddressed"

// OVNPodNetworksAnnotation is OVN-Kubernetes' status annotation carrying each attached
// network's IP/MAC/routes. For a Model A pod the guest's IP is the entry that is NOT
// the cluster default network ("default", role infrastructure-locked).
const OVNPodNetworksAnnotation = "k8s.ovn.org/pod-networks"

// Mount path constants. Must match internal/runtimeintent and rust/swiftletd.
const (
	DisksRootPath = "/var/lib/kubeswift/disks/root"
	DisksDataPath = "/var/lib/kubeswift/disks/data"
	SeedPath      = "/var/lib/kubeswift/seed"
	IntentPath    = "/var/lib/kubeswift/intent"
	IntentFile    = "runtime-intent.json"
	RunDirPath    = "/var/lib/kubeswift/run"

	// DiskRootDevicePath is the in-pod device path for a Block-mode
	// root disk (W9 — runtime path for spec.storage.volumeMode: Block).
	// Cloud Hypervisor's --disk path=<value> opens this path opaquely;
	// for Block-mode PVCs, the path resolves to a raw block device
	// surfaced via VolumeDevices, not a filesystem-mounted file.
	//
	// Distinct from DisksRootPath (the Filesystem mount): the two are
	// mutually exclusive on the same volume by Kubernetes contract
	// (VolumeMounts and VolumeDevices cannot share a volume name —
	// kubelet rejects with "volume X has volumeMode Block, but is
	// specified in volumeMounts", which was the W9 surface point).
	//
	// Brand prefix is deliberate: /dev/kubeswift-root is unambiguous
	// in pod logs, swiftletd diagnostics, and CH --disk arg dumps. We
	// avoid /dev/vda* / /dev/sd* (kernel-managed virtio/SCSI) and
	// /dev/disk/by-* (udev-reserved-feeling) per architect Q3 review.
	DiskRootDevicePath = "/dev/kubeswift-root"

	// SnapshotsHostPath is the on-node directory Cloud Hypervisor writes
	// Tier B snapshot directories into (config.json, state.json, memory-
	// ranges) when the SwiftSnapshot controller drives a vm.snapshot
	// action. It is mounted on every launcher pod (writable hostPath)
	// so the source-guest's CH process can write to it without pod
	// recreation. The validation webhook constrains operator-provided
	// hostPaths to live under this prefix.
	//
	// The path also doubles as the read-side mount for restore-receive
	// pods, but those mount the specific snapshot subdirectory (not
	// this parent) — see internal/controller/swiftguest/restore.go.
	SnapshotsHostPath = "/var/lib/kubeswift/snapshots"
)

// PodAnnotationLauncherPodSchema is the shape of a launcher pod, as the
// controller that built it numbers it. A live migration with launcher:
// Upgrade copies the source pod and swaps in the current launcher image
// (#866), so the current swiftletd must run in a pod an older controller
// shaped. Pods without the annotation (built before v0.32.0) are schema 0.
const PodAnnotationLauncherPodSchema = "kubeswift.io/launcher-pod-schema"

// LauncherPodSchema is the schema of the launcher pods this controller
// builds. Bump it when a launcher pod's shape changes in a way an older
// swiftletd, or a newer one run in an older pod, would not understand (an
// env var, mount, intent format or annotation it depends on), and raise
// MinUpgradableLauncherPodSchema to the oldest shape the current launcher
// still runs in.
const LauncherPodSchema = 1

// MinUpgradableLauncherPodSchema is the oldest launcher pod schema the
// current launcher image runs in. 0 admits every pod back to the oldest
// supported source (launchers that report their Cloud Hypervisor version,
// v0.23.0+).
const MinUpgradableLauncherPodSchema = 0
