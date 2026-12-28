package swiftguest

import (
	"fmt"
	"path/filepath"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/resolved"
	"github.com/kubeswift-io/kubeswift/internal/runtimeintent"
	"github.com/kubeswift-io/kubeswift/internal/sharedbase"
)

// IntentConfigMapSuffix is the suffix for the runtime intent ConfigMap name.
const IntentConfigMapSuffix = "-runtime-intent"

// LauncherMemoryOverheadMiB is the extra memory added to the container limit
// beyond the guest memory. Accounts for the hypervisor process (CH or QEMU),
// swiftletd, dnsmasq, and kernel cgroup overhead. Without this, the container
// is OOMKilled because the guest RAM is allocated inside the container's cgroup.
const LauncherMemoryOverheadMiB = 512

// BuildPod creates a pod spec for the SwiftGuest.
//
// rootDiskClone is non-nil for disk-boot guests after EnsureRootDiskClone
// has succeeded. When rootDiskClone.NeedsGrowInit is true (snapshot clone
// strategy), an extra clone-grow-init init container is added before
// network-init to run qemu-img resize + sgdisk -e on the per-guest clone.
// nil is the legacy/copy path and is treated as "no grow-init needed".
func BuildPod(guest *swiftv1alpha1.SwiftGuest, rg *resolved.ResolvedGuest, seedConfigMapName, intentConfigMapName string, rootDiskClone *RootDiskCloneResult) *corev1.Pod {
	var pod *corev1.Pod
	if rg.HasKernel() {
		pod = buildKernelBootPod(guest, rg, intentConfigMapName)
	} else {
		pod = buildDiskBootPod(guest, rg, seedConfigMapName, intentConfigMapName, rootDiskClone)
	}
	applyTopologyConstraints(pod, guest)
	applyNodeName(pod, guest)
	applySchedulerName(pod, guest)
	applyDataDiskRefs(pod, guest)
	applyFilesystems(pod, guest)
	applyVhostUserSocketVolumes(pod, guest)
	applyExposedPorts(pod, guest)
	applyPrimaryUDN(pod, guest, rg)
	if rg.PrimaryL2OnlyInterface != "" {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[PodAnnotationPrimaryL2Only] = rg.PrimaryL2OnlyInterface
	}
	return pod
}

// applyPrimaryUDN marks a Model A launcher pod (guest on the namespace primary OVN-K
// UDN) and gives it a readiness probe so the controller can derive status without
// swiftletd's apiserver access. swiftletd cannot reach the apiserver from a primary-UDN
// pod (the UDN is bridged to the guest; eth0 is infrastructure-locked), so:
//   - the marker tells the controller to derive primaryIP from the OVN annotation; and
//   - the readiness probe (CH API socket present == CH up) drives GuestRunning via pod
//     readiness. A service-port readiness probe (applyExposedPorts) is a stronger signal
//     and takes precedence — the CH-socket probe is added only when none exists.
//
// No-op for every non-Model-A guest. Runs after applyExposedPorts so it sees that
// probe.
func applyPrimaryUDN(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest, rg *resolved.ResolvedGuest) {
	udnIface := rg.GetPrimaryUDNInterface()
	if udnIface == "" {
		return
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[PodAnnotationPrimaryUDNIface] = udnIface

	chSock := fmt.Sprintf("%s/%s-%s/ch.sock", RunDirPath, guest.Namespace, guest.Name)
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name != "launcher" {
			continue
		}
		if c.ReadinessProbe != nil {
			return // service-port probe already set (stronger signal)
		}
		c.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"sh", "-c", "test -S " + chSock}},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       5,
			FailureThreshold:    3,
		}
		return
	}
}

// applyExposedPorts declares launcher containerPorts for each spec.network.ports
// entry and sets a readiness probe on the first TCP port. The kubelet probes the
// pod IP:port, which the in-pod DNAT (network-init.sh) forwards to the VM, so the
// launcher pod is Ready — and thus the per-guest Service endpoint is Ready — only
// once the in-guest service is actually listening. nat binding only; no-op
// otherwise.
func applyExposedPorts(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	if guest.Spec.Network == nil || len(guest.Spec.Network.Ports) == 0 {
		return
	}
	if guest.Spec.Network.Binding == "bridge" {
		return
	}
	if len(pod.Spec.Containers) == 0 {
		return
	}
	c := &pod.Spec.Containers[0]
	var firstTCP *swiftv1alpha1.GuestPort
	for i := range guest.Spec.Network.Ports {
		p := &guest.Spec.Network.Ports[i]
		proto := p.Protocol
		if proto == "" {
			proto = corev1.ProtocolTCP
		}
		c.Ports = append(c.Ports, corev1.ContainerPort{
			Name:          p.Name,
			ContainerPort: p.Port,
			Protocol:      proto,
		})
		if firstTCP == nil && proto == corev1.ProtocolTCP {
			firstTCP = p
		}
	}
	// Honest endpoint readiness: probe the first TCP port. It succeeds only once
	// the in-guest service is up (the DNAT forwards to the VM). Readiness-only —
	// a failing probe never restarts the launcher (no liveness change).
	if firstTCP != nil && c.ReadinessProbe == nil {
		c.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(firstTCP.Port)},
			},
			InitialDelaySeconds: 15,
			PeriodSeconds:       10,
			TimeoutSeconds:      3,
			FailureThreshold:    3,
		}
	}
}

// applyVhostUserSocketVolumes mounts the node directory holding each
// operator-provided vhost-user backend socket into the launcher at the SAME
// path, so Cloud Hypervisor (running in the launcher container) can connect to
// the listener. This covers BOTH vhost-user-net interfaces (type: vhost-user)
// and vhost-user devices (spec.vhostUserDevices — blk and generic). KubeSwift
// does not run the backend — the directory is a hostPath the operator's
// datapath (DPDK/OVS/SPDK) populates, the same posture as SR-IOV expecting
// pre-provisioned VFs.
//
// Directories are deduped across BOTH sources in a single pass: a vhost-user
// NIC socket and a vhost-user-blk socket under the same directory must mount
// that directory exactly once (two mounts at the same path would be rejected
// at pod admission).
func applyVhostUserSocketVolumes(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	if len(pod.Spec.Containers) == 0 {
		return
	}
	sockets := make([]string, 0, len(guest.Spec.Interfaces)+len(guest.Spec.VhostUserDevices))
	for _, iface := range guest.Spec.Interfaces {
		if iface.Type == swiftv1alpha1.InterfaceTypeVhostUser && iface.Socket != "" {
			sockets = append(sockets, iface.Socket)
		}
	}
	for _, d := range guest.Spec.VhostUserDevices {
		if d.Socket != "" {
			sockets = append(sockets, d.Socket)
		}
	}

	hostPathType := corev1.HostPathDirectoryOrCreate
	seen := map[string]struct{}{}
	for _, sock := range sockets {
		dir := filepath.Dir(sock)
		if _, ok := seen[dir]; ok {
			continue
		}
		volName := fmt.Sprintf("vhost-sock-%d", len(seen))
		seen[dir] = struct{}{}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: volName,
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: dir, Type: &hostPathType},
			},
		})
		pod.Spec.Containers[0].VolumeMounts = append(
			pod.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{Name: volName, MountPath: dir},
		)
	}
}

// applyFilesystems adds the source volume + mount for each virtiofs share in
// spec.filesystems. The source (node-local hostPath or a PVC) is mounted into
// the launcher container at runtimeintent.VirtiofsBasePath/<name>, which
// swiftletd hands virtiofsd as --shared-dir. ReadOnly on the share becomes a
// read-only mount — that is the enforcement (virtiofsd cannot widen a
// read-only mount). The virtiofsd socket is NOT a volume; swiftletd binds it
// in the runtime dir (an existing emptyDir already mounted in the container).
func applyFilesystems(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	if len(pod.Spec.Containers) == 0 {
		return
	}
	hostPathType := corev1.HostPathDirectoryOrCreate
	for i, fs := range guest.Spec.Filesystems {
		volName := fmt.Sprintf("virtiofs-%d", i)
		mountPath := runtimeintent.VirtiofsBasePath + "/" + fs.Name

		var src corev1.VolumeSource
		switch {
		case fs.Source.HostPath != nil:
			src = corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: *fs.Source.HostPath,
					Type: &hostPathType,
				},
			}
		case fs.Source.PVCRef != nil:
			src = corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: fs.Source.PVCRef.Name,
					ReadOnly:  fs.ReadOnly,
				},
			}
		default:
			// Webhook rejects this; skip defensively rather than panic.
			continue
		}

		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name:         volName,
			VolumeSource: src,
		})
		pod.Spec.Containers[0].VolumeMounts = append(
			pod.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{Name: volName, MountPath: mountPath, ReadOnly: fs.ReadOnly},
		)
	}
}

// applyTopologyConstraints copies topology spread constraints from the SwiftGuest
// spec to the launcher pod. Typically set by SwiftGuestPool controller.
func applyTopologyConstraints(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	if len(guest.Spec.TopologySpreadConstraints) > 0 {
		pod.Spec.TopologySpreadConstraints = guest.Spec.TopologySpreadConstraints
	}
}

// applyNodeName pins the launcher pod to a specific node when
// guest.Spec.NodeName is set. Direct binding via pod.Spec.NodeName
// (not via a kubernetes.io/hostname nodeSelector) is deliberate — it
// gives fast kubelet-time rejection on bad fits, which the
// SwiftMigration controller relies on for clean failure detection.
//
// pod.Spec.NodeName is set on Create only — it is immutable post-binding
// in Kubernetes. The SwiftMigration StopAndCopy phase (commit 8) relies
// on this contract: the controller delete-then-recreates the pod to
// move the guest, never patches an in-flight pod's nodeName.
//
// For kernel-boot pods, the existing kubeswift.io/kernel-node=true
// nodeSelector is preserved as defense-in-depth: the SwiftMigration
// validation webhook ensures the chosen NodeName is a kernel node, but
// leaving the selector in place catches any webhook bypass (the pod
// will fail to admit on a non-kernel node — which is the correct
// failure mode rather than silently running on a node that lacks the
// /var/lib/kubeswift/kernels/ hostPath).
//
// For GPU-backed pods, BuildGPUDiskBootPod's existing kubernetes.io/
// hostname=<status.GPU.NodeName> nodeSelector path is unchanged. The
// dispatcher (buildPod in gpu.go) enforces NodeName == GPU.NodeName
// when both are set; if they disagree the dispatcher returns an
// error and applyNodeName never runs.
func applyNodeName(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	node, _, err := pinnedNode(guest)
	if err != nil {
		// Pins disagree. The placement check holds the guest before a pod is
		// ever built, so this is defence in depth — and if it is ever reached,
		// the disk's node is the only safe answer. The alternative is a
		// launcher the scheduler places freely, which for a shared-base guest
		// fails on any node but the disk's.
		if guest.Status.SharedBaseDisk != nil && guest.Status.SharedBaseDisk.Node != "" {
			pod.Spec.NodeName = guest.Status.SharedBaseDisk.Node
		}
		return
	}
	if node != "" {
		pod.Spec.NodeName = node
	}
}

// applySchedulerName routes the launcher pod to a named kube-scheduler
// profile. The launcher's requests already describe the guest's real
// footprint (vCPU + RAM + overhead, requests == limits), so a profile using
// the NodeResourcesFit LeastAllocated strategy will bias replicas toward
// less-loaded nodes; this is how a guest opts into such a profile.
//
// NodeName wins: direct binding skips the scheduler entirely, so writing a
// schedulerName alongside it would be inert configuration that reads as if
// it did something. Leave the field empty in that case so the pod spec says
// what actually happened.
func applySchedulerName(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	// Pinned by anything — spec.nodeName or a shared-base disk — means the
	// scheduler is skipped, so a schedulerName would be inert.
	if node, _, err := pinnedNode(guest); err != nil || node != "" {
		return
	}
	if guest.Spec.SchedulerName != "" {
		pod.Spec.SchedulerName = guest.Spec.SchedulerName
	}
}

// applyDataDiskRefs adds PVC volumes and mounts for dataDiskRefs with pvcRef.
// ImageRef-backed dataDiskRefs are resolved by the resolver, not here.
// applyDataDiskRefs mounts plain pvcRef data disks (no attachAsDisk) as
// filesystem directories in the launcher pod — the SwiftGuestPool per-replica
// storage path, NOT a VM-visible disk. Entries that ARE VM disks (imageRef,
// blank, or pvcRef WITH attachAsDisk) are resolved into rg.DataDisks and
// attached by the dataDisk{Volumes,Mounts,Devices} helpers instead; skipping
// them here avoids attaching the same PVC twice.
func applyDataDiskRefs(pod *corev1.Pod, guest *swiftv1alpha1.SwiftGuest) {
	for i, ref := range guest.Spec.DataDiskRefs {
		if ref.PVCRef == nil || ref.AttachAsDisk {
			continue
		}
		volName := fmt.Sprintf("data-disk-pvc-%d", i)
		mountPath := fmt.Sprintf("/var/lib/kubeswift/disks/pvc-%s", ref.Name)

		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: volName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: ref.PVCRef.Name,
				},
			},
		})
		if len(pod.Spec.Containers) > 0 {
			pod.Spec.Containers[0].VolumeMounts = append(
				pod.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: volName, MountPath: mountPath},
			)
		}
	}
}

// dataDiskVolumeName is the pod volume/device name for a resolved VM data disk.
func dataDiskVolumeName(diskName string) string { return "data-disk-" + diskName }

// dataDiskVolumes returns one PVC-backed pod Volume per resolved VM data disk
// (image-backed, blank, or attached). Used at every boot path's pod builder.
func dataDiskVolumes(rg *resolved.ResolvedGuest) []corev1.Volume {
	var vols []corev1.Volume
	for _, d := range rg.DataDisks {
		vols = append(vols, corev1.Volume{
			Name: dataDiskVolumeName(d.Name),
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: d.PVCName},
			},
		})
	}
	return vols
}

// dataDiskMounts returns the volumeMounts for Filesystem-backed data disks (the
// disk's image.raw lives under the mount dir). Block disks attach via
// volumeDevices instead — see dataDiskDevices.
func dataDiskMounts(rg *resolved.ResolvedGuest) []corev1.VolumeMount {
	var mounts []corev1.VolumeMount
	for _, d := range rg.DataDisks {
		if !d.Block {
			mounts = append(mounts, corev1.VolumeMount{Name: dataDiskVolumeName(d.Name), MountPath: d.MountPath})
		}
	}
	return mounts
}

// dataDiskDevices returns the volumeDevices for Block-backed (raw) data disks,
// presented to the launcher as the disk's host device path.
func dataDiskDevices(rg *resolved.ResolvedGuest) []corev1.VolumeDevice {
	var devs []corev1.VolumeDevice
	for _, d := range rg.DataDisks {
		if d.Block {
			devs = append(devs, corev1.VolumeDevice{Name: dataDiskVolumeName(d.Name), DevicePath: d.HostPath})
		}
	}
	return devs
}

// podAnnotations returns the base annotations for a launcher pod,
// including the Multus networks annotation if secondary NICs are configured.
func podAnnotations(guest *swiftv1alpha1.SwiftGuest) map[string]string {
	ann := map[string]string{PodAnnotationLauncherPodSchema: strconv.Itoa(LauncherPodSchema)}
	if multus := BuildMultusAnnotation(guest); multus != "" {
		ann[MultusAnnotationKey] = multus
	}
	return ann
}

// podLabels builds the launcher pod's labels. Every pod carries the per-guest
// label; a pool replica additionally carries the pool label so the pool's
// load-balanced Service (service exposure §6) selects all replica pods. The
// pool label lives on the replica SwiftGuest (set by the pool controller); we
// propagate it onto the pod rather than have the pool reach into pods directly.
func podLabels(guest *swiftv1alpha1.SwiftGuest) map[string]string {
	labels := map[string]string{
		"swift.kubeswift.io/guest": guest.Name,
	}
	if pool, ok := guest.Labels[swiftv1alpha1.LabelPoolName]; ok && pool != "" {
		labels[swiftv1alpha1.LabelPoolName] = pool
	}
	return labels
}

// EnvGuestName names, in the launcher container, the SwiftGuest swiftletd
// reports its GuestRunning condition to. It is not always the pod's name: a
// live migration's destination pod, which becomes the guest's launcher, is
// <guest>-mig-<uid> (swiftmigration sets it there too).
const EnvGuestName = "KUBESWIFT_GUEST_NAME"

func buildKernelBootPod(guest *swiftv1alpha1.SwiftGuest, rg *resolved.ResolvedGuest, intentConfigMapName string) *corev1.Pod {
	volumes := []corev1.Volume{
		{
			Name: "run",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		{
			Name: "runtime-intent",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: intentConfigMapName},
				},
			},
		},
		{
			Name: "dev-kvm",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: "/dev/kvm",
					Type: ptr.To(corev1.HostPathType("CharDevice")),
				},
			},
		},
		{
			Name: "kernel-artifacts",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: rg.KernelBoot.LocalPath,
					Type: ptr.To(corev1.HostPathDirectory),
				},
			},
		},
	}

	volumes = append(volumes, dataDiskVolumes(rg)...)

	mounts := []corev1.VolumeMount{
		{Name: "run", MountPath: RunDirPath},
		{Name: "runtime-intent", MountPath: IntentPath},
		{Name: "dev-kvm", MountPath: "/dev/kvm"},
		{Name: "kernel-artifacts", MountPath: rg.KernelBoot.LocalPath},
	}
	mounts = append(mounts, dataDiskMounts(rg)...)

	// /var/lib/kubeswift/snapshots/ — writable hostPath so the launcher's
	// CH process can write Tier B snapshot directories when the
	// SwiftSnapshot controller triggers a capture action.
	AddSnapshotsHostPathMount(&volumes, &mounts)

	cpu := rg.Resources.CPU
	if cpu < 1 {
		cpu = 1
	}
	mem := rg.Resources.Memory
	if mem < 128 {
		mem = 128
	}

	// SR-IOV: add /dev/vfio volume+mount if any interface is type=sriov.
	addSRIOVVolumesIfNeeded(&volumes, &mounts, guest)

	var initContainers []corev1.Container
	if rg.HasNetwork() {
		initContainers = append(initContainers, networkInitContainer())
	}

	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewQuantity(int64(cpu), resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(int64(mem+LauncherMemoryOverheadMiB)*1024*1024, resource.BinarySI),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewQuantity(int64(cpu), resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(int64(mem+LauncherMemoryOverheadMiB)*1024*1024, resource.BinarySI),
		},
	}
	AddSRIOVResourceLimits(&resources, guest)

	// Hugepage-backed guest RAM moves the guest's memory from `memory` to
	// `hugepages-<size>` and hands the launcher a hugetlbfs mount.
	if hpVol, hpMount := applyHugepages(&resources, rg, mem); hpVol != nil {
		volumes = append(volumes, *hpVol)
		mounts = append(mounts, *hpMount)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        guest.Name,
			Namespace:   guest.Namespace,
			Annotations: podAnnotations(guest),
			Labels:      podLabels(guest),
		},
		Spec: corev1.PodSpec{
			// Without this the pod silently inherits `default`, and loses its
			// grant the moment the legacy subject retires (#443).
			ServiceAccountName: LauncherServiceAccountFor(GuestLauncher),
			ImagePullSecrets:   LauncherImagePullSecrets(),
			RestartPolicy:      corev1.RestartPolicyNever,
			InitContainers:     initContainers,
			NodeSelector: map[string]string{
				"kubeswift.io/kernel-node": "true",
			},
			Containers: []corev1.Container{
				{
					Name:            "launcher",
					Image:           LauncherImage(),
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: launcherSecurityContext(false),
					Env: []corev1.EnvVar{
						{
							Name: "POD_NAME",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
							},
						},
						{
							Name: "POD_NAMESPACE",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
							},
						},
						{Name: EnvGuestName, Value: guest.Name},
					},
					Resources:    resources,
					VolumeMounts: mounts,
				},
			},
			Volumes: volumes,
		},
	}
	return pod
}

func buildDiskBootPod(guest *swiftv1alpha1.SwiftGuest, rg *resolved.ResolvedGuest, seedConfigMapName, intentConfigMapName string, rootDiskClone *RootDiskCloneResult) *corev1.Pod {
	volumes := []corev1.Volume{
		{
			Name: "run",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		rootDiskVolume(rg, rg.PreparedImage.PVCName),
		{
			Name: "runtime-intent",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: intentConfigMapName},
				},
			},
		},
		{
			Name: "dev-kvm",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: "/dev/kvm",
					Type: ptr.To(corev1.HostPathType("CharDevice")),
				},
			},
		},
	}
	if rg.HasSeed() {
		AddSeedVolume(&volumes, seedConfigMapName)
	}
	volumes = append(volumes, dataDiskVolumes(rg)...)

	var mounts []corev1.VolumeMount
	var volumeDevices []corev1.VolumeDevice
	AddVolumeMounts(&mounts, &volumeDevices, rg, rg.HasSeed())
	mounts = append(mounts, dataDiskMounts(rg)...)
	volumeDevices = append(volumeDevices, dataDiskDevices(rg)...)

	// /var/lib/kubeswift/snapshots/ — writable hostPath so the launcher's
	// CH process can write Tier B snapshot directories when the
	// SwiftSnapshot controller triggers a capture action.
	AddSnapshotsHostPathMount(&volumes, &mounts)

	// SR-IOV: add /dev/vfio volume+mount if any interface is type=sriov.
	addSRIOVVolumesIfNeeded(&volumes, &mounts, guest)

	cpu := rg.Resources.CPU
	if cpu < 1 {
		cpu = 1
	}
	mem := rg.Resources.Memory
	if mem < 128 {
		mem = 128
	}

	var initContainers []corev1.Container
	if rootDiskClone != nil && rootDiskClone.NeedsGrowInit {
		initContainers = append(initContainers, cloneGrowInitContainer(rg, rootDiskClone.TargetSizeBytes))
	}
	if rg.HasNetwork() {
		initContainers = append(initContainers, networkInitContainer())
	}

	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewQuantity(int64(cpu), resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(int64(mem+LauncherMemoryOverheadMiB)*1024*1024, resource.BinarySI),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewQuantity(int64(cpu), resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(int64(mem+LauncherMemoryOverheadMiB)*1024*1024, resource.BinarySI),
		},
	}
	AddSRIOVResourceLimits(&resources, guest)

	// Hugepage-backed guest RAM moves the guest's memory from `memory` to
	// `hugepages-<size>` and hands the launcher a hugetlbfs mount.
	if hpVol, hpMount := applyHugepages(&resources, rg, mem); hpVol != nil {
		volumes = append(volumes, *hpVol)
		mounts = append(mounts, *hpMount)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        guest.Name,
			Namespace:   guest.Namespace,
			Annotations: podAnnotations(guest),
			Labels:      podLabels(guest),
		},
		Spec: corev1.PodSpec{
			// Without this the pod silently inherits `default`, and loses its
			// grant the moment the legacy subject retires (#443).
			ServiceAccountName: LauncherServiceAccountFor(GuestLauncher),
			ImagePullSecrets:   LauncherImagePullSecrets(),
			RestartPolicy:      corev1.RestartPolicyNever,
			InitContainers:     initContainers,
			Containers: []corev1.Container{
				{
					Name:            "launcher",
					Image:           LauncherImage(),
					ImagePullPolicy: corev1.PullIfNotPresent,
					SecurityContext: launcherSecurityContext(false),
					Env: []corev1.EnvVar{
						{
							Name: "POD_NAME",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
							},
						},
						{
							Name: "POD_NAMESPACE",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
							},
						},
						{Name: EnvGuestName, Value: guest.Name},
					},
					Resources:     resources,
					VolumeMounts:  mounts,
					VolumeDevices: volumeDevices,
				},
			},
			Volumes: volumes,
		},
	}
	return pod
}

// VolumeMountPaths returns the canonical mount paths for the guest pod.
// Used when building pod spec to ensure alignment with swiftletd.
// intentPath is the directory; runtime-intent.json is the file inside it.
func VolumeMountPaths() (imagePath, seedPath, intentDir string) {
	return DisksRootPath, SeedPath, IntentPath
}

// rootDiskMount returns the launcher-pod root-disk mount surface for
// the resolved storage spec (W9 — runtime path for volumeMode: Block).
// Filesystem mode returns a non-nil VolumeMount; Block mode returns a
// non-nil VolumeDevice. Exactly one is non-nil. Callers append to the
// appropriate list.
//
// The two are mutually exclusive on the same volume name by Kubernetes
// contract — kubelet rejects with "volume X has volumeMode Block, but
// is specified in volumeMounts" (the W9 surface point that triggered
// this whole follow-up). Centralising the branch here means the four
// call sites (launcher container in pod.go and gpu.go;
// cloneGrowInitContainer; restore-receive launcher in restore.go)
// share one source of truth.
//
// The same helper serves the launcher container, clone-grow-init, and
// restore-receive launcher because all three use the same volume name
// ("root-disk") and the same path constants — the architect (W9 Q1
// review) confirmed a single helper covers the four call sites without
// per-site differentiation.
func rootDiskMount(rg *resolved.ResolvedGuest) (*corev1.VolumeMount, *corev1.VolumeDevice) {
	if rg.SharedBaseDevicePath != "" {
		// The host's device-mapper directory, not a PVC: the guest's disk is a
		// thin device in it, and the intent names it by path. The directory,
		// rather than the device file, because after a node reboot the device
		// does not exist until the reactivate init container maps it — and
		// volumes are set up before any container runs.
		return &corev1.VolumeMount{Name: "root-disk", MountPath: sharedbase.DeviceDir}, nil
	}
	if rg.Storage.VolumeMode == "Block" {
		return nil, &corev1.VolumeDevice{Name: "root-disk", DevicePath: DiskRootDevicePath}
	}
	if rg.RootDisk.ExistingPVC != "" {
		// swiftletd links DisksRootPath/image.raw to the disk file it finds.
		return &corev1.VolumeMount{Name: "root-disk", MountPath: runtimeintent.ExistingRootPath}, nil
	}
	return &corev1.VolumeMount{Name: "root-disk", MountPath: DisksRootPath}, nil
}

// AddVolumeMounts adds the standard volume mounts (and, for Block-mode
// guests, the root-disk volume device) to a container.
//
// Caller must ensure volumes exist for image, seed (if present),
// intent, and dev-kvm. The W9 signature change adds the devices slice
// and rg parameter so the helper can place the root-disk surface on
// the correct list. Pre-W9 callers passed (mounts, hasSeed); W9
// callers pass (mounts, devices, rg, hasSeed).
func AddVolumeMounts(mounts *[]corev1.VolumeMount, devices *[]corev1.VolumeDevice, rg *resolved.ResolvedGuest, hasSeed bool) {
	_, seedPath, intentDir := VolumeMountPaths()
	*mounts = append(*mounts,
		corev1.VolumeMount{Name: "run", MountPath: RunDirPath},
	)
	if mount, device := rootDiskMount(rg); mount != nil {
		*mounts = append(*mounts, *mount)
	} else if device != nil && devices != nil {
		*devices = append(*devices, *device)
	}
	*mounts = append(*mounts,
		corev1.VolumeMount{Name: "runtime-intent", MountPath: intentDir},
		corev1.VolumeMount{Name: "dev-kvm", MountPath: "/dev/kvm"},
	)
	if hasSeed {
		*mounts = append(*mounts, corev1.VolumeMount{Name: "seed", MountPath: seedPath})
	}
}

// AddSeedVolume adds the rendered seed volume to the pod. Use when
// ResolvedGuest has Seed. The name is guestName + SeedConfigMapSuffix.
//
// This is a SECRET, not a ConfigMap. cloud-init user-data routinely carries SSH
// keys, passwords and join tokens, and a SwiftSeedProfile can source it from a
// Secret via valueFrom.secretKeyRef — which the controller then rendered into a
// ConfigMap, re-materializing the credential in the clear for anyone with `get
// configmaps` in the namespace. Same three keys, same mount path, so the guest
// side is unchanged.
func AddSeedVolume(volumes *[]corev1.Volume, seedName string) {
	*volumes = append(*volumes, corev1.Volume{
		Name: "seed",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: seedName},
		},
	})
}

// snapshotsHostPathVolumeName is the volume name for the writable
// SnapshotsHostPath mount on every launcher pod.
const snapshotsHostPathVolumeName = "kubeswift-snapshots"

// AddSnapshotsHostPathMount adds the writable hostPath volume + mount
// for /var/lib/kubeswift/snapshots/ to the launcher pod, so Cloud
// Hypervisor's vm.snapshot endpoint can write Tier B snapshot
// directories without pod recreation when SwiftSnapshot drives a
// capture action. DirectoryOrCreate handles first-snapshot bootstrap
// (the parent dir doesn't necessarily exist before the first capture).
//
// Idempotent: if the volume name already exists on volumes, neither
// the volume nor the mount is duplicated.
func AddSnapshotsHostPathMount(volumes *[]corev1.Volume, mounts *[]corev1.VolumeMount) {
	for _, v := range *volumes {
		if v.Name == snapshotsHostPathVolumeName {
			return
		}
	}
	*volumes = append(*volumes, corev1.Volume{
		Name: snapshotsHostPathVolumeName,
		VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{
				Path: SnapshotsHostPath,
				Type: ptr.To(corev1.HostPathDirectoryOrCreate),
			},
		},
	})
	*mounts = append(*mounts, corev1.VolumeMount{
		Name:      snapshotsHostPathVolumeName,
		MountPath: SnapshotsHostPath,
	})
}
