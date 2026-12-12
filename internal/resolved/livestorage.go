package resolved

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/hotplug"
)

// LiveMigrationStorageError returns nil when the guest's resolved storage allows
// live migration, and an error naming why not otherwise.
//
// Kernel-boot guests (kernelRef set) have no root-disk PVC — the root
// filesystem is the initramfs, carried in the migrated memory — so there is no
// shared storage to coordinate and they pass. Disk-boot guests need
// ReadWriteMany + Block (the shared-storage rule; Longhorn's Migratable RWX):
// Filesystem RWX is not live-migration-capable, and RWO cannot attach on the
// destination while the source still holds it (Multi-Attach).
//
// Shared by the SwiftMigration admission webhook and the controller so the two
// cannot drift; class may be nil (MergeStorage then uses the defaults).
func LiveMigrationStorageError(guest *swiftv1alpha1.SwiftGuest, class *swiftv1alpha1.SwiftGuestClass) error {
	if guest.Spec.KernelRef != nil {
		return nil
	}
	// A guest's own PVC is checked on its real modes, with the other volumes
	// (LiveMigrationVolumesError); the class says nothing about it.
	if guest.RootPVC() != "" {
		return nil
	}
	storage := MergeStorage(guest, class)
	if storage.IsLiveMigrationCapable() {
		return nil
	}
	return fmt.Errorf(
		"SwiftGuest %q resolved storage is accessMode=%s volumeMode=%s; live migration requires accessMode=ReadWriteMany AND volumeMode=Block (Filesystem RWX is not live-migration-capable). "+
			"Set spec.storage on the SwiftGuest or its SwiftGuestClass to ReadWriteMany+Block, or use spec.mode=offline.",
		guest.Name, storage.AccessMode, storage.VolumeMode,
	)
}

// LiveMigrationVolumesError applies the live-migration rule to every volume
// the launcher pod mounts besides a root disk KubeSwift made: the root disk of
// a guest with rootPVCRef, data disks and virtio-fs filesystems backed by a PVC. During a live migration the source and the
// destination launcher hold each volume at once, on two nodes, so a
// ReadWriteOnce volume cannot attach on the destination (Multi-Attach) and the
// migration could only fail later, after its Preparing budget.
//
//   - A disk the VM writes to (every data disk) needs ReadWriteMany AND Block,
//     the root disk's rule. Blank and image-backed data disks are guest-owned
//     ReadWriteOnce PVCs today, so they do not qualify.
//   - A PVC mounted into the launcher as a directory (dataDiskRefs pvcRef
//     without attachAsDisk, filesystems pvcRef) needs ReadWriteMany.
//   - A hot-plugged volume (SwiftVolumeAttachment) needs ReadWriteMany+Block
//     and must be Attached, not being plugged in or detached.
//
// gate is non-nil, naming the first volume that does not qualify, when the
// guest cannot be live-migrated; err is a failed read the caller may retry. A
// PVC that does not exist is a gate (it cannot be shown to qualify). Shared by
// the SwiftMigration admission webhook and the controller so the two cannot
// drift.
func LiveMigrationVolumesError(ctx context.Context, c client.Reader, guest *swiftv1alpha1.SwiftGuest) (gate error, err error) {
	if gate, err := LiveMigrationSpecVolumesError(ctx, c, guest); gate != nil || err != nil {
		return gate, err
	}
	return LiveMigrationHotplugError(ctx, c, guest)
}

// LiveMigrationSpecVolumesError is the part of LiveMigrationVolumesError for
// the volumes in the guest's spec, which it keeps for as long as it runs.
func LiveMigrationSpecVolumesError(ctx context.Context, c client.Reader, guest *swiftv1alpha1.SwiftGuest) (gate error, err error) {
	check := func(what, pvcName string, needBlock bool) (error, error) {
		return checkLivePVC(ctx, c, guest, what, pvcName, needBlock)
	}
	if name := guest.RootPVC(); name != "" {
		if gate, err := check("root disk", name, true); gate != nil || err != nil {
			return gate, err
		}
	}
	if guest.Spec.DataDiskRef != nil {
		if gate, err := check(`data disk "data"`, BlankDataDiskPVCName(guest.Name, "data"), true); gate != nil || err != nil {
			return gate, err
		}
	}
	for i := range guest.Spec.DataDiskRefs {
		d := &guest.Spec.DataDiskRefs[i]
		var gate, err error
		switch {
		case d.ImageRef != nil, d.Blank != nil:
			// The guest's own copy of an image-backed disk is named like a blank one.
			gate, err = check(fmt.Sprintf("data disk %q", d.Name), BlankDataDiskPVCName(guest.Name, d.Name), true)
		case d.PVCRef != nil:
			gate, err = check(fmt.Sprintf("data disk %q", d.Name), d.PVCRef.Name, d.AttachAsDisk)
		}
		if gate != nil || err != nil {
			return gate, err
		}
	}
	for i := range guest.Spec.Filesystems {
		f := &guest.Spec.Filesystems[i]
		if f.Source.PVCRef == nil {
			continue
		}
		if gate, err := check(fmt.Sprintf("filesystem %q", f.Name), f.Source.PVCRef.Name, false); gate != nil || err != nil {
			return gate, err
		}
	}
	return nil, nil
}

// LiveMigrationHotplugError is the part of LiveMigrationVolumesError for
// hot-plugged volumes, which the migration controller also applies itself
// (the webhook is optional). A hot-plugged volume is held by an attachment pod
// on each node, the destination's created for the migration, so its claim
// needs ReadWriteMany+Block like any other disk. It must be settled: one still
// being plugged in or unplugged would change the VM's disks mid-transfer.
func LiveMigrationHotplugError(ctx context.Context, c client.Reader, guest *swiftv1alpha1.SwiftGuest) (gate error, err error) {
	svas, err := hotplug.GuestAttachments(ctx, c, guest.Namespace, guest.Name)
	if err != nil {
		return nil, err
	}
	for i := range svas {
		sva := &svas[i]
		what := fmt.Sprintf("hot-plugged volume %q (SwiftVolumeAttachment)", sva.Name)
		switch {
		case !sva.DeletionTimestamp.IsZero():
			return liveRefusal(guest, "%s is being detached; wait until it is gone", what), nil
		case sva.Status.Phase != swiftv1alpha1.VolumeAttachmentAttached:
			return liveRefusal(guest, "%s is %s, not Attached; wait until it is attached, or delete it", what, phaseOrPending(sva.Status.Phase)), nil
		}
		if gate, err := checkLivePVC(ctx, c, guest, what, sva.Spec.PVCRef.Name, true); gate != nil || err != nil {
			return gate, err
		}
	}
	return nil, nil
}

func phaseOrPending(p swiftv1alpha1.VolumeAttachmentPhase) string {
	if p == "" {
		return string(swiftv1alpha1.VolumeAttachmentPending)
	}
	return string(p)
}

func liveRefusal(guest *swiftv1alpha1.SwiftGuest, format string, a ...any) error {
	return fmt.Errorf("SwiftGuest %q cannot be live-migrated: "+format+
		"; the source and destination hold every volume at once on two nodes. Use spec.mode=offline", append([]any{guest.Name}, a...)...)
}

// checkLivePVC applies the live-migration rule to one claim: ReadWriteMany,
// and Block when needBlock.
func checkLivePVC(ctx context.Context, c client.Reader, guest *swiftv1alpha1.SwiftGuest, what, pvcName string, needBlock bool) (gate error, err error) {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: guest.Namespace, Name: pvcName}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return liveRefusal(guest, "%s PVC %q does not exist", what, pvcName), nil
		}
		return nil, fmt.Errorf("get %s PVC %q: %w", what, pvcName, err)
	}
	modes := pvc.Status.AccessModes
	if len(modes) == 0 {
		modes = pvc.Spec.AccessModes
	}
	block := pvc.Spec.VolumeMode != nil && *pvc.Spec.VolumeMode == corev1.PersistentVolumeBlock
	switch {
	case !slices.Contains(modes, corev1.ReadWriteMany):
		return liveRefusal(guest, "%s PVC %q is %v, not ReadWriteMany", what, pvcName, modes), nil
	case needBlock && !block:
		return liveRefusal(guest, "%s PVC %q is volumeMode Filesystem; a disk needs ReadWriteMany+Block", what, pvcName), nil
	}
	return nil, nil
}
