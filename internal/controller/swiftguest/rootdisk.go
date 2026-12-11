package swiftguest

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/names"
	"github.com/kubeswift-io/kubeswift/internal/resolved"
	"github.com/kubeswift-io/kubeswift/internal/rootdisk"
)

var swiftGuestGVK = schema.GroupVersionKind{
	Group:   "swift.kubeswift.io",
	Version: "v1alpha1",
	Kind:    "SwiftGuest",
}

const (
	RootDiskPVCPrefix       = rootdisk.Prefix
	CloneJobPrefix          = "swiftguest-rootclone-"
	ConditionRootDiskCloned = "RootDiskCloned"

	// RestoreSeededLabel marks a per-guest root-disk PVC that was
	// pre-populated by SwiftRestore from a VolumeSnapshot. When set to
	// "true", the SwiftGuest controller skips both the Copy Job and the
	// snapshot-strategy expand-and-wait — the PVC is treated as
	// authoritative once Bound.
	RestoreSeededLabel = "swift.kubeswift.io/restore-seeded"
)

// RootDiskCloneName returns the generation-0 root-disk PVC name of a guest:
// the PVC a new guest gets. An existing guest's current root disk may be a
// later generation after an in-place restore; resolve it with rootdisk.Claim.
func RootDiskCloneName(guestName string) string {
	return rootdisk.DefaultName(guestName)
}

// guestRootPVCName returns the current root-disk PVC name of another guest in
// namespace, such as a snapshot's source: a later generation after an in-place
// restore (#711), or the generation-0 name when the guest is gone.
func (r *SwiftGuestReconciler) guestRootPVCName(ctx context.Context, namespace, guestName string) (string, error) {
	var g swiftv1alpha1.SwiftGuest
	if err := r.Get(ctx, client.ObjectKey{Name: guestName, Namespace: namespace}, &g); err != nil {
		if errors.IsNotFound(err) {
			return RootDiskCloneName(guestName), nil
		}
		return "", err
	}
	name, _, err := rootdisk.Claim(ctx, r.Client, &g)
	return name, err
}

// gcRetiredRootDisks deletes the guest's retired root disks that no
// VolumeSnapshot was taken from any more. An in-place restore retires the disk
// it replaced instead of deleting it while snapshots of it exist: some CSI
// drivers keep a snapshot inside its source volume.
func (r *SwiftGuestReconciler) gcRetiredRootDisks(ctx context.Context, guest *swiftv1alpha1.SwiftGuest) error {
	var list corev1.PersistentVolumeClaimList
	if err := r.List(ctx, &list, client.InNamespace(guest.Namespace),
		client.MatchingLabels{rootdisk.LabelGuest: guest.Name, rootdisk.LabelRole: rootdisk.RoleRetired}); err != nil {
		return err
	}
	for i := range list.Items {
		pvc := &list.Items[i]
		if pvc.DeletionTimestamp != nil || !metav1.IsControlledBy(pvc, guest) {
			continue
		}
		snaps, err := rootdisk.SnapshotsOf(ctx, r.Client, guest.Namespace, pvc.Name)
		if err != nil {
			return err
		}
		if len(snaps) > 0 {
			continue
		}
		if err := r.Delete(ctx, pvc); err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("delete retired root disk %s: %w", pvc.Name, err)
		}
		log.FromContext(ctx).Info("deleted retired root disk: no VolumeSnapshot names it any more", "pvc", pvc.Name)
	}
	return nil
}

// CloneJobName returns the deterministic clone Job name for a guest.
func CloneJobName(guestName string) string {
	return names.JobName(CloneJobPrefix+guestName, "")
}

// RootDiskCloneResult is the outcome of a successful EnsureRootDiskClone
// call. PVCName is always set; the other fields drive whether the launcher
// pod needs the clone-grow-init init container, and what arguments it
// should receive.
type RootDiskCloneResult struct {
	// PVCName is the bound clone PVC the launcher pod will mount.
	PVCName string
	// NeedsGrowInit is true when the snapshot path was used AND the
	// requested rootDisk.size is larger than the source snapshot's size.
	// In that case the launcher pod must run the clone-grow-init init
	// container before swiftletd starts. Always false for the legacy
	// Copy Job path.
	NeedsGrowInit bool
	// SourceSizeBytes is the size of the source snapshot (set only on the
	// snapshot path). The clone-grow-init container does NOT consume this;
	// it is informational, used by tests and debug.
	SourceSizeBytes int64
	// TargetSizeBytes is the SwiftGuestClass rootDisk.size. The
	// clone-grow-init container uses this as the target for qemu-img
	// resize. Always set on the snapshot path.
	TargetSizeBytes int64
}

// EnsureRootDiskClone ensures a per-guest root disk PVC exists, is bound
// at the SwiftGuestClass-driven size, and contains the source image data.
//
// Two paths:
//
//   - Copy Job path (legacy, default): used when the SwiftImage's
//     status.cloneSeed is nil (i.e. spec.cloneStrategy is "copy"). Behavior
//     is byte-identical to the pre-Phase-1 implementation.
//   - Snapshot path: used when status.cloneSeed.Kind = VolumeSnapshot. The
//     clone PVC is created at the snapshot's source size with
//     dataSource: VolumeSnapshot, then expanded via kubectl-patch to the
//     target size. The expand-and-wait gate (capacity == target before
//     returning success) is critical — if the launcher pod's
//     clone-grow-init runs qemu-img resize against an as-yet-unexpanded
//     PVC, the file grows beyond the underlying block device. See bug 45/46
//     history and Phase 0 spike §5.
//
// Returns nil result + error if not yet ready (errors are progress
// indicators in the existing pattern; the SwiftGuest controller treats
// them as "requeue and try again").
func (r *SwiftGuestReconciler) EnsureRootDiskClone(
	ctx context.Context,
	guest *swiftv1alpha1.SwiftGuest,
	rg *resolved.ResolvedGuest,
) (*RootDiskCloneResult, error) {
	// A shared-base guest's disk is built on its node by ensureSharedBaseDisk,
	// and Reconcile routes it there instead of here. Reaching this is a
	// routing bug, and it must not fall through: cloning the image into a
	// private PVC would give the guest none of what its class asked for, while
	// it still pays the storage-layer restrictions the class brings.
	if rg != nil && rg.SharedBaseDisk {
		return nil, fmt.Errorf("internal: shared-base guest %s/%s reached EnsureRootDiskClone; "+
			"its disk is built by the materialise Job, never cloned", guest.Namespace, guest.Name)
	}

	// A root disk an in-place restore swapped in (#711) is the guest's disk
	// from then on. Nothing below may run for it: each path works on the
	// generation-0 PVC, and the copy path would clone the image over it.
	if name, gen, err := rootdisk.Claim(ctx, r.Client, guest); err != nil {
		return nil, err
	} else if gen > 0 {
		var pvc corev1.PersistentVolumeClaim
		if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: guest.Namespace}, &pvc); err != nil {
			return nil, fmt.Errorf("get root disk PVC %s: %w", name, err)
		}
		if pvc.Status.Phase != corev1.ClaimBound {
			return nil, fmt.Errorf("root disk PVC %s not yet Bound (phase=%s)", name, pvc.Status.Phase)
		}
		return &RootDiskCloneResult{PVCName: name}, nil
	}

	// Full-state cloneFromSnapshot (P4): the root disk is materialized from the
	// snapshot's oci disk artifact (the source's frozen runtime disk), not cloned
	// from a base image. Handle it before the image-clone paths below (which
	// require a prepared image PVC a full-state clone need not have).
	if handled, res, err := r.maybeRootDiskFromOCI(ctx, guest, rg); handled {
		return res, err
	}

	// Memory-only cloneFromSnapshot (Tier B local / Tier C s3 without includeDisk):
	// the disk is NOT in the snapshot, so the clone must be a copy of the SOURCE
	// guest's actual root disk (grown partition+fs + real data matching the
	// resumed RAM), NOT the pristine SwiftImage. Copying the image gives the clone
	// a small (original-image) partition while the resumed guest's in-RAM ext4 is
	// the source's grown fs — fs > partition — which reboots straight into the
	// initramfs ("EXT4-fs: bad geometry").
	if handled, res, err := r.maybeRootDiskFromSourceClone(ctx, guest, rg); handled {
		return res, err
	}

	cloneName := RootDiskCloneName(guest.Name)
	sourcePVC := rg.PreparedImage.PVCName
	targetSize := rg.RootDisk.Size

	if sourcePVC == "" {
		return nil, fmt.Errorf("SwiftImage has no prepared PVC")
	}
	if targetSize.IsZero() {
		targetSize = resource.MustParse("40Gi")
	}

	// A root disk SwiftRestore seeded from a VolumeSnapshot is the guest's disk
	// as it is, whichever clone strategy the image has: neither path may
	// replace it (snapshot) or copy the image over it (copy).
	if res, handled, err := r.restoreSeededRootDisk(ctx, guest, cloneName); handled {
		return res, err
	}

	// Branch: snapshot path requires status.cloneSeed.Kind = VolumeSnapshot,
	// AND that the clone keeps the source volume's volumeMode.
	//
	// A CSI VolumeSnapshot clones the SOURCE VOLUME. The SwiftImage import PVC
	// is Filesystem-mode and holds the disk as a FILE inside it (image.raw), so
	// restoring that snapshot into a Block root disk yields a block device whose
	// content is a filesystem, not a disk. clone-grow-init's `sgdisk -e` then
	// finds no GPT and writes a fresh empty one, and the guest boots nothing.
	//
	// Nothing errors along the way: drivers that honour allow-volume-mode-change
	// (Ceph RBD) bind the PVC happily, so the guest reaches Running with
	// StorageReady=True and simply never boots. Fall back to the copy path,
	// which reads image.raw and writes the disk itself and is mode-agnostic.
	if seed := rg.PreparedImage.CloneSeed; seed != nil && seed.Kind == "VolumeSnapshot" && seed.Name != "" {
		mismatch, err := r.cloneSeedModeMismatch(ctx, guest.Namespace, sourcePVC, rg)
		if err != nil {
			return nil, err
		}
		if mismatch == "" {
			return r.ensureRootDiskCloneFromSnapshot(ctx, guest, rg, sourcePVC, cloneName, targetSize, seed)
		}
		log.FromContext(ctx).Info("clone strategy downgraded from snapshot to copy",
			"guest", guest.Name, "reason", mismatch,
			"hint", "a CSI snapshot clone cannot change volumeMode; set cloneStrategy: copy on the SwiftImage to silence this")
	}

	// Legacy Copy Job path. Behavior preserved byte-for-byte EXCEPT for the
	// new resolved-storage-spec inputs (accessMode, volumeMode,
	// storageClassName) flowing into PVC creation. Defaults preserve the
	// pre-PR-32 behaviour: RWO + Filesystem + class-of-source-image.
	return r.ensureRootDiskCloneFromCopy(ctx, guest, rg, sourcePVC, cloneName, targetSize)
}

// restoreSeededRootDisk hands over a root PVC SwiftRestore pre-populated from
// a VolumeSnapshot (RestoreSeededLabel, controlled by the SwiftRestore or by
// this guest) once it is Bound. handled is false when there is no such PVC.
func (r *SwiftGuestReconciler) restoreSeededRootDisk(
	ctx context.Context, guest *swiftv1alpha1.SwiftGuest, cloneName string,
) (*RootDiskCloneResult, bool, error) {
	var pvc corev1.PersistentVolumeClaim
	if err := r.Get(ctx, client.ObjectKey{Name: cloneName, Namespace: guest.Namespace}, &pvc); err != nil {
		if errors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, true, err
	}
	if pvc.Labels[RestoreSeededLabel] != "true" || pvc.DeletionTimestamp != nil {
		return nil, false, nil
	}
	owner := metav1.GetControllerOf(&pvc)
	if owner == nil || !(owner.Kind == "SwiftRestore" || (owner.Kind == swiftGuestGVK.Kind && owner.UID == guest.UID)) {
		return nil, false, nil // not a restore's disk for this guest: claimDisk decides
	}
	if pvc.Status.Phase != corev1.ClaimBound {
		return nil, true, fmt.Errorf("restore-seeded PVC %s not yet Bound (phase=%s)", cloneName, pvc.Status.Phase)
	}
	jobName := CloneJobName(guest.Name)
	var staleJob batchv1.Job
	if err := r.Get(ctx, client.ObjectKey{Name: jobName, Namespace: guest.Namespace}, &staleJob); err == nil &&
		metav1.IsControlledBy(&staleJob, guest) && !isJobComplete(&staleJob) {
		// A Copy Job that has not finished would still write the disk.
		_ = r.Delete(ctx, &staleJob, client.PropagationPolicy(metav1.DeletePropagationForeground))
		return nil, true, fmt.Errorf("waiting for an unfinished clone Job %s to stop before using restore-seeded PVC %s", jobName, cloneName)
	}
	return &RootDiskCloneResult{PVCName: cloneName, NeedsGrowInit: false}, true, nil
}

// cloneSeedModeMismatch reports why a CSI snapshot clone of sourcePVC cannot
// serve this guest's root disk, or "" when the snapshot path is safe.
//
// The only disqualifier is a volumeMode change: the snapshot carries the source
// volume's bytes, and a Filesystem volume holds the disk as a file rather than
// being the disk. Anything else (size, access mode, storage class) the snapshot
// path already handles.
//
// A missing source PVC is NOT treated as a mismatch — that is a separate
// failure the snapshot path reports with a better message.
func (r *SwiftGuestReconciler) cloneSeedModeMismatch(
	ctx context.Context,
	namespace, sourcePVC string,
	rg *resolved.ResolvedGuest,
) (string, error) {
	var src corev1.PersistentVolumeClaim
	if err := r.Get(ctx, client.ObjectKey{Name: sourcePVC, Namespace: namespace}, &src); err != nil {
		if errors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get source PVC %s: %w", sourcePVC, err)
	}
	srcMode := corev1.PersistentVolumeFilesystem
	if src.Spec.VolumeMode != nil {
		srcMode = *src.Spec.VolumeMode
	}
	dstMode := corev1.PersistentVolumeFilesystem
	if m := resolvedVolumeMode(rg); m != nil {
		dstMode = *m
	}
	if srcMode == dstMode {
		return "", nil
	}
	return fmt.Sprintf("image PVC %s is volumeMode=%s but the root disk is volumeMode=%s; "+
		"a CSI snapshot clone would reinterpret the source bytes and produce an unbootable disk",
		sourcePVC, srcMode, dstMode), nil
}

// ensureRootDiskCloneFromCopy is the legacy copy path. Behaviour is
// byte-identical to the pre-Phase-1 implementation EXCEPT that PVC
// creation now sources accessMode/volumeMode/storageClassName from the
// resolved storage spec (rg.Storage). Default-resolved values preserve
// the pre-PR-32 behaviour: RWO + Filesystem + class-of-source-image.
func (r *SwiftGuestReconciler) ensureRootDiskCloneFromCopy(
	ctx context.Context,
	guest *swiftv1alpha1.SwiftGuest,
	rg *resolved.ResolvedGuest,
	sourcePVC, cloneName string,
	targetSize resource.Quantity,
) (*RootDiskCloneResult, error) {
	jobName := CloneJobName(guest.Name)

	var existingPVC corev1.PersistentVolumeClaim
	pvcErr := r.Get(ctx, client.ObjectKey{Name: cloneName, Namespace: guest.Namespace}, &existingPVC)
	pvcExists := pvcErr == nil
	if pvcErr != nil && !errors.IsNotFound(pvcErr) {
		return nil, pvcErr
	}

	if pvcExists {
		// Never delete or reuse a PVC this guest does not control (#1034).
		if err := r.claimDisk(ctx, guest, &existingPVC); err != nil {
			return nil, err
		}
		// Seed it only while its record says it is unseeded (#1033).
		if err := r.ensureDiskSeeded(ctx, guest, &existingPVC, seedJob{
			name: jobName,
			what: "clone Job",
			create: func(pvcUID string) error {
				return r.createCloneJob(ctx, guest, rg, jobName, sourcePVC, cloneName, pvcUID, targetSize)
			},
			failed: func(job *batchv1.Job) error {
				return rootDiskFailed("clone Job %s failed: %s (delete the Job to retry)", jobName, jobFailureMessage(job))
			},
		}); err != nil {
			return nil, err
		}
		if existingPVC.Status.Phase != corev1.ClaimBound {
			return nil, fmt.Errorf("clone PVC %s not yet Bound (phase=%s)", cloneName, existingPVC.Status.Phase)
		}
		return &RootDiskCloneResult{PVCName: cloneName, NeedsGrowInit: false}, nil
	}

	var srcPVC corev1.PersistentVolumeClaim
	if err := r.Get(ctx, client.ObjectKey{Name: sourcePVC, Namespace: guest.Namespace}, &srcPVC); err != nil {
		return nil, fmt.Errorf("get source PVC %s: %w", sourcePVC, err)
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cloneName,
			Namespace: guest.Namespace,
			Labels: map[string]string{
				"swift.kubeswift.io/guest": guest.Name,
				"swift.kubeswift.io/role":  "root-disk",
			},
			Annotations: seedPendingAnnotations(),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      resolvedAccessModes(rg),
			VolumeMode:       resolvedVolumeMode(rg),
			StorageClassName: resolvedStorageClassName(rg, &srcPVC),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: targetSize,
				},
			},
		},
	}
	pvc.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(guest, swiftGuestGVK),
	}

	if err := r.Create(ctx, pvc); err != nil {
		if errors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("clone PVC %s being created", cloneName)
		}
		return nil, fmt.Errorf("create clone PVC: %w", err)
	}

	return nil, fmt.Errorf("clone PVC %s created, waiting for Bound", cloneName)
}

// ensureRootDiskCloneFromSnapshot drives the snapshot strategy:
//
//  1. Create the clone PVC at the source snapshot's size with
//     dataSource: VolumeSnapshot{cloneSeed.Name}.
//  2. Wait for Bound.
//  3. If targetSize > sourceSize, kubectl-patch the PVC to expand. Wait
//     until status.capacity reflects the target (Longhorn ~50s for
//     10->40 GiB, see Phase 0 §5).
//  4. Return success with NeedsGrowInit=true so the launcher pod's
//     clone-grow-init runs qemu-img resize + sgdisk -e at boot.
//
// The expand-and-wait gate is critical for correctness — if it returns
// success with status.capacity still at sourceSize, the launcher's
// qemu-img resize would write past the underlying block device end.
func (r *SwiftGuestReconciler) ensureRootDiskCloneFromSnapshot(
	ctx context.Context,
	guest *swiftv1alpha1.SwiftGuest,
	rg *resolved.ResolvedGuest,
	sourcePVC, cloneName string,
	targetSize resource.Quantity,
	seed *resolved.PreparedCloneSeed,
) (*RootDiskCloneResult, error) {
	if seed.Namespace != guest.Namespace {
		// Defensive — the validation webhook also rejects this.
		// Phase 0 §6a: cross-namespace dataSourceRef silently fails.
		return nil, fmt.Errorf("clone seed must be in same namespace as SwiftGuest: seed=%s/%s guest=%s/%s",
			seed.Namespace, seed.Name, guest.Namespace, guest.Name)
	}
	if seed.SourceSizeBytes <= 0 {
		return nil, fmt.Errorf("clone seed has zero source size; SwiftImage status incomplete")
	}
	sourceSize := *resource.NewQuantity(seed.SourceSizeBytes, resource.BinarySI)
	targetBytes := targetSize.Value()
	needsExpand := targetSize.Cmp(sourceSize) > 0

	var existingPVC corev1.PersistentVolumeClaim
	pvcErr := r.Get(ctx, client.ObjectKey{Name: cloneName, Namespace: guest.Namespace}, &existingPVC)
	if pvcErr != nil && !errors.IsNotFound(pvcErr) {
		return nil, pvcErr
	}
	pvcExists := pvcErr == nil

	if !pvcExists {
		// Read source snapshot's source PVC for storage class.
		var srcPVC corev1.PersistentVolumeClaim
		if err := r.Get(ctx, client.ObjectKey{Name: sourcePVC, Namespace: guest.Namespace}, &srcPVC); err != nil {
			return nil, fmt.Errorf("get source PVC %s: %w", sourcePVC, err)
		}
		apiGroup := "snapshot.storage.k8s.io"
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cloneName,
				Namespace: guest.Namespace,
				Labels: map[string]string{
					"swift.kubeswift.io/guest":          guest.Name,
					"swift.kubeswift.io/role":           "root-disk",
					"swift.kubeswift.io/clone-strategy": "snapshot",
				},
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(guest, swiftGuestGVK),
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      resolvedAccessModes(rg),
				VolumeMode:       resolvedVolumeMode(rg),
				StorageClassName: resolvedStorageClassName(rg, &srcPVC),
				DataSource: &corev1.TypedLocalObjectReference{
					APIGroup: &apiGroup,
					Kind:     "VolumeSnapshot",
					Name:     seed.Name,
				},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						// MUST be source size — Longhorn refuses different-size
						// dataSource clones (Phase 0 §5). Expansion happens after
						// Bound via kubectl-patch.
						corev1.ResourceStorage: sourceSize,
					},
				},
			},
		}
		if err := r.Create(ctx, pvc); err != nil {
			if errors.IsAlreadyExists(err) {
				return nil, fmt.Errorf("clone PVC %s being created", cloneName)
			}
			return nil, fmt.Errorf("create snapshot clone PVC: %w", err)
		}
		return nil, fmt.Errorf("snapshot clone PVC %s created, waiting for Bound", cloneName)
	}

	// Never delete or reuse a PVC this guest does not control (#1034). The
	// snapshot clone's data comes from its dataSource at creation, so there is
	// no seeding Job to gate.
	if err := r.claimDisk(ctx, guest, &existingPVC); err != nil {
		return nil, err
	}

	if existingPVC.Status.Phase != corev1.ClaimBound {
		return nil, fmt.Errorf("snapshot clone PVC %s not yet Bound (phase=%s)", cloneName, existingPVC.Status.Phase)
	}

	if !needsExpand {
		// target == source: no expand step. clone-grow-init still useful
		// (sgdisk -e fixes the GPT backup header at the new file end), but
		// qemu-img resize is a noop. The init container handles both
		// uniformly — set NeedsGrowInit=true regardless when we are on
		// the snapshot path; the init script runs cheap operations.
		return &RootDiskCloneResult{
			PVCName:         cloneName,
			NeedsGrowInit:   true,
			SourceSizeBytes: seed.SourceSizeBytes,
			TargetSizeBytes: targetBytes,
		}, nil
	}

	// Expand-and-wait gate. Patch storage request to target if not already
	// requested, then wait for status.capacity to reflect the new size
	// before returning success. Without this gate, the launcher pod's
	// clone-grow-init runs qemu-img resize against an underlying block
	// device that has not yet expanded.
	currentRequest, ok := existingPVC.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok || currentRequest.Cmp(targetSize) < 0 {
		patch := client.MergeFrom(existingPVC.DeepCopy())
		if existingPVC.Spec.Resources.Requests == nil {
			existingPVC.Spec.Resources.Requests = corev1.ResourceList{}
		}
		existingPVC.Spec.Resources.Requests[corev1.ResourceStorage] = targetSize
		if err := r.Patch(ctx, &existingPVC, patch); err != nil {
			return nil, fmt.Errorf("patch clone PVC for expansion: %w", err)
		}
		return nil, fmt.Errorf("snapshot clone PVC %s patched to %s, waiting for capacity", cloneName, targetSize.String())
	}

	currentCapacity, ok := existingPVC.Status.Capacity[corev1.ResourceStorage]
	if !ok || currentCapacity.Cmp(targetSize) < 0 {
		// Still expanding (Longhorn ~50s for 10->40 GiB).
		return nil, fmt.Errorf("snapshot clone PVC %s expanding (capacity=%s, target=%s)", cloneName, currentCapacity.String(), targetSize.String())
	}

	// Capacity is at target — safe to schedule the launcher pod.
	return &RootDiskCloneResult{
		PVCName:         cloneName,
		NeedsGrowInit:   true,
		SourceSizeBytes: seed.SourceSizeBytes,
		TargetSizeBytes: targetBytes,
	}, nil
}

// CloneJobBlockDevicePath is the in-Job device path for a Block-mode
// destination PVC. Only meaningful inside the Copy Job's pod namespace —
// the launcher pod uses its own constant (DiskRootDevicePath in pod.go).
// The two are deliberately distinct: Copy Job device naming is internal
// to a one-shot Job and need not align with the launcher's branding.
const CloneJobBlockDevicePath = "/dev/dst-block"

// createCloneJob creates the per-guest root-disk Copy Job. Branches on
// the resolved storage volumeMode (PR #32 surface):
//
//   - Filesystem (default): byte-identical to pre-W9 behaviour. Mounts
//     the destination PVC as a filesystem path and runs
//     `cp + qemu-img resize + sgdisk -e + sync`.
//   - Block: mounts the destination PVC via VolumeDevices as a raw block
//     device and runs `qemu-img convert + sgdisk -e + sync`. No
//     `qemu-img resize` (no-op on block devices: size is fixed at PVC
//     provision time by the storage layer; including it as a no-op
//     invites future confusion). No `cp` (cp can't write to a raw
//     device; qemu-img convert handles the bulk transfer atomically and
//     supports sparse-aware writes).
//
// The source PVC mount is unchanged (read-only filesystem mount) for
// both branches — SwiftImage import PVCs stay on Filesystem per W9
// scoping question (a)'s default. SwiftImage.spec.storage for direct
// Block imports is deferred.
// launcherTargetNode returns the node the guest's launcher pod will run on, when
// it is deterministically known: an explicitly pinned guest (spec.nodeName —
// also set for GPU and migration guests), or a clone/restore whose root disk
// must live on the node where its snapshot resides (AnnotationRestoreNodeName,
// stamped before EnsureRootDiskClone runs). It returns "" for an unpinned guest,
// whose launcher node is not decided until the scheduler places the pod.
//
// Used to co-locate the rootclone Job with the launcher: the RWO root PVC is
// then populated on the launcher's node and never has to detach + reattach
// across nodes (a ~26s Multi-Attach delay, cluster-observed on node-pinned
// clones whose unpinned Job landed on a different node than the pinned launcher).
func launcherTargetNode(guest *swiftv1alpha1.SwiftGuest) string {
	if guest.Spec.NodeName != "" {
		return guest.Spec.NodeName
	}
	return guest.Annotations[AnnotationRestoreNodeName]
}

func (r *SwiftGuestReconciler) createCloneJob(
	ctx context.Context,
	guest *swiftv1alpha1.SwiftGuest,
	rg *resolved.ResolvedGuest,
	jobName, sourcePVC, clonePVC, clonePVCUID string,
	targetSize resource.Quantity,
) error {
	targetBytes := targetSize.Value()
	isBlock := rg.Storage.VolumeMode == "Block"

	var script string
	var volumeMounts []corev1.VolumeMount
	var volumeDevices []corev1.VolumeDevice

	if isBlock {
		// Block destination. qemu-img convert writes the raw image to
		// the block device atomically. sgdisk -e operates byte-level
		// through the block device's standard read/write interface,
		// which works natively on block devices (W9 scoping question
		// (c) — verified on cluster). No qemu-img resize: block devices
		// are pre-sized at the PVC's requested capacity by the storage
		// layer, so resize would be a no-op and including it would
		// invite future confusion about whether the resize step was
		// load-bearing.
		script = fmt.Sprintf(`set -e
echo "Cloning root disk from %s to %s (%d bytes, Block mode -> %s)"
qemu-img convert -f raw -O raw /src/image.raw %s
%s
sync
echo "Clone complete (Block mode)"`,
			sourcePVC, clonePVC, targetBytes, CloneJobBlockDevicePath,
			CloneJobBlockDevicePath, growPartitionTable(CloneJobBlockDevicePath))
		volumeMounts = []corev1.VolumeMount{
			{Name: "src", MountPath: "/src", ReadOnly: true},
		}
		volumeDevices = []corev1.VolumeDevice{
			{Name: "dst", DevicePath: CloneJobBlockDevicePath},
		}
	} else {
		// Filesystem destination — the pre-W9 disk steps, in order.
		// Reviewers: this branch is the regression contract; any change
		// to those steps for Filesystem-mode guests is a regression and
		// the smoke test will catch it.
		script = fmt.Sprintf(`set -e
echo "Cloning root disk from %s to %s (%d bytes)"
cp /src/image.raw /dst/image.raw
qemu-img resize -f raw /dst/image.raw %d
%s
sync
echo "Clone complete: $(stat -c %%s /dst/image.raw) bytes"`,
			sourcePVC, clonePVC, targetBytes, targetBytes, growPartitionTable("/dst/image.raw"))
		volumeMounts = []corev1.VolumeMount{
			{Name: "src", MountPath: "/src", ReadOnly: true},
			{Name: "dst", MountPath: "/dst"},
		}
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: guest.Namespace,
			Labels: map[string]string{
				"swift.kubeswift.io/guest": guest.Name,
				"swift.kubeswift.io/role":  "root-disk-clone",
			},
			Annotations: map[string]string{AnnotationSeedTargetUID: clonePVCUID},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(guest, swiftGuestGVK),
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To(int32(3)),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr.To(false),
					// The launcher image ships qemu-img and sgdisk, so the clone
					// installs nothing. A separate pod, so it needs the pull secrets too.
					ImagePullSecrets: LauncherImagePullSecrets(),
					Containers: []corev1.Container{{
						Name:            "clone",
						Image:           CloneJobImage(),
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"/bin/sh", "-c", script},
						VolumeMounts:    volumeMounts,
						VolumeDevices:   volumeDevices,
					}},
					Volumes: []corev1.Volume{
						{
							Name: "src",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: sourcePVC,
									ReadOnly:  true,
								},
							},
						},
						{
							Name: "dst",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: clonePVC,
								},
							},
						},
					},
				},
			},
		},
	}

	// Co-locate the clone Job with the launcher when its node is known, so the
	// RWO root PVC is populated on the launcher's node and doesn't bounce across
	// nodes (matches the launcher's kubernetes.io/hostname nodeSelector).
	if node := launcherTargetNode(guest); node != "" {
		job.Spec.Template.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": node}
	}

	if err := r.Create(ctx, job); err != nil {
		if errors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create clone Job: %w", err)
	}
	return nil
}

func isJobComplete(job *batchv1.Job) bool {
	if job.Status.Succeeded > 0 {
		return true
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// rootDiskFailure is a root-disk error that retrying will not fix: a Job that
// has failed for good, or a source that is gone. Every other EnsureRootDiskClone
// error is progress ("waiting for Bound", "Job in progress").
//
// reason, when set, is the StorageReady reason to report instead of
// RootDiskCloneFailed (an ownership conflict, an unknown disk state).
type rootDiskFailure struct {
	msg    string
	reason string
}

func (e *rootDiskFailure) Error() string { return e.msg }

func rootDiskFailed(format string, args ...any) error {
	return &rootDiskFailure{msg: fmt.Sprintf(format, args...)}
}

// jobFailureMessage is the message of job's Failed condition, if any.
func jobFailureMessage(job *batchv1.Job) string {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return c.Message
		}
	}
	return ""
}

func isJobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// CloneJobImage is the image the root-disk clone and data-disk fill Jobs run.
//
// The launcher image, which carries qemu-img and sgdisk. These Jobs used to run
// a stock ubuntu and apt-get install those on every clone, putting a network
// round-trip and an apt mirror in the path of every guest creation -- and
// failing outright where nodes cannot reach one. Reusing the launcher also
// costs no extra pull: any node that runs guests already has it.
func CloneJobImage() string { return LauncherImage() }
