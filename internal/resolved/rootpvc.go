package resolved

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	seedv1alpha1 "github.com/kubeswift-io/kubeswift/api/seed/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

// resolveRootPVC resolves a guest that boots from a PVC the operator owns
// (spec.rootPVCRef, #1047). The disk is used as it is: its size, volume mode,
// access mode and class are the PVC's, not the SwiftGuestClass's.
func (r *resolver) resolveRootPVC(ctx context.Context, guest *swiftv1alpha1.SwiftGuest, guestClass *swiftv1alpha1.SwiftGuestClass) (*ResolvedGuest, error) {
	name := guest.RootPVC()
	if name == "" {
		return nil, &ResolutionError{Reason: "rootPVCRef.name is required"}
	}
	if guestClass.Spec.SharedBaseDisk {
		return nil, &ResolutionError{
			Reason: fmt.Sprintf("rootPVCRef cannot be used with SwiftGuestClass %s: sharedBaseDisk builds the root disk from a SwiftImage",
				guestClass.Name),
			AffectedResource: guestClass.Name,
		}
	}
	if what := otherUseOfRootPVC(guest); what != "" {
		return nil, &ResolutionError{
			Reason:           fmt.Sprintf("PVC %s is the guest's root disk (rootPVCRef) and also its %s", name, what),
			AffectedResource: name,
		}
	}

	var pvc corev1.PersistentVolumeClaim
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: guest.Namespace, Name: name}, &pvc); err != nil {
		return nil, notFound("RootDiskNotFound: rootPVCRef PVC not found: ", name, err)
	}

	var seedProfile *seedv1alpha1.SwiftSeedProfile
	if guest.Spec.SeedProfileRef != nil {
		seedProfile = &seedv1alpha1.SwiftSeedProfile{}
		if err := r.client.Get(ctx, types.NamespacedName{Namespace: guest.Namespace, Name: guest.Spec.SeedProfileRef.Name}, seedProfile); err != nil {
			return nil, notFound("SwiftSeedProfile not found: ", guest.Spec.SeedProfileRef.Name, err)
		}
	}

	rg := Merge(guest, guestClass, nil, seedProfile)
	size := pvc.Status.Capacity[corev1.ResourceStorage]
	if size.IsZero() {
		size = pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	}
	rg.RootDisk = RootDisk{Size: size, Format: "raw", ExistingPVC: name}
	rg.Storage = pvcStorage(&pvc)
	// There is no image to say what the disk holds.
	if guest.Spec.OSType != "" {
		rg.OSType = string(guest.Spec.OSType)
	}
	return rg, nil
}

// pvcStorage is the storage spec pvc has. ReadWriteOncePod reads as
// ReadWriteOnce, the closest mode the spec knows.
func pvcStorage(pvc *corev1.PersistentVolumeClaim) Storage {
	s := Storage{
		AccessMode: string(corev1.ReadWriteOnce),
		VolumeMode: string(corev1.PersistentVolumeFilesystem),
	}
	modes := pvc.Status.AccessModes
	if len(modes) == 0 {
		modes = pvc.Spec.AccessModes
	}
	if slices.Contains(modes, corev1.ReadWriteMany) {
		s.AccessMode = string(corev1.ReadWriteMany)
	}
	if pvc.Spec.VolumeMode != nil {
		s.VolumeMode = string(*pvc.Spec.VolumeMode)
	}
	if pvc.Spec.StorageClassName != nil {
		s.StorageClassName = *pvc.Spec.StorageClassName
	}
	return s
}

// ReferencedPVCs returns the PVCs guest names in its data disks and
// filesystems, each with the spec field that names it.
func ReferencedPVCs(guest *swiftv1alpha1.SwiftGuest) map[string]string {
	out := map[string]string{}
	for i := range guest.Spec.DataDiskRefs {
		if d := &guest.Spec.DataDiskRefs[i]; d.PVCRef != nil && d.PVCRef.Name != "" {
			out[d.PVCRef.Name] = fmt.Sprintf("data disk %q", d.Name)
		}
	}
	for i := range guest.Spec.Filesystems {
		if f := &guest.Spec.Filesystems[i]; f.Source.PVCRef != nil && f.Source.PVCRef.Name != "" {
			out[f.Source.PVCRef.Name] = fmt.Sprintf("filesystem %q", f.Name)
		}
	}
	return out
}

// otherUseOfRootPVC names the other use guest makes of its rootPVCRef PVC, or "".
func otherUseOfRootPVC(guest *swiftv1alpha1.SwiftGuest) string {
	return ReferencedPVCs(guest)[guest.RootPVC()]
}
