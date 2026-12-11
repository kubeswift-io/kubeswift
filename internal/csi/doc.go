// Package csi is the KubeSwift tenant CSI driver, csi.kubeswift.io (#645).
//
// It lets a Kubernetes cluster running inside SwiftGuests (a CAPKS tenant
// cluster) use volumes whose storage lives in the infrastructure cluster. It
// runs split in two:
//
//   - The controller plugin runs in the infrastructure cluster, in the
//     namespace of the tenant's SwiftGuests, next to the CSI provisioner and
//     attacher sidecars, which watch the tenant API. It creates a Block PVC per
//     tenant volume and attaches it to the guest behind a tenant node with a
//     SwiftVolumeAttachment, handing the disk's serial to the node plugin.
//   - The node plugin runs in the tenant, as a DaemonSet. It holds no
//     infrastructure credential: it finds the disk by its serial under
//     /dev/disk/by-id, formats and mounts it for a Filesystem volume, or
//     bind-mounts the device for a Block one.
//
// A tenant cannot reach a guest's image, host paths, GPU or network through
// the driver: it can only create PVCs and SwiftVolumeAttachments in its own
// namespace.
package csi

import swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"

// DriverName is the CSI driver name.
const DriverName = "csi.kubeswift.io"

// MaxVolumesPerNode is the hot-plugged volume cap of a guest.
const MaxVolumesPerNode = swiftv1alpha1.MaxVolumeAttachmentsPerGuest

const (
	// PublishContextSerial carries the disk's virtio serial from
	// ControllerPublishVolume to the node plugin.
	PublishContextSerial = "serial"

	// ParamStorageClass is the infrastructure StorageClass of a tenant
	// StorageClass's volumes. Optional: the infrastructure default otherwise.
	ParamStorageClass = "infraStorageClass"
	// ParamAccessMode is the infrastructure PVC's access mode, ReadWriteOnce
	// (default) or ReadWriteMany. A tenant node holding a ReadWriteMany Block
	// volume can be live-migrated.
	ParamAccessMode = "infraAccessMode"

	// LabelCluster names the tenant cluster on the PVCs and attachments the
	// driver creates.
	LabelCluster = "csi.kubeswift.io/cluster"
	// AnnotationVolumeName records the CSI volume name a PVC was created for.
	AnnotationVolumeName = "csi.kubeswift.io/volume-name"
	// LabelVolume names the infrastructure PVC on an attachment.
	LabelVolume = "csi.kubeswift.io/volume"
)
