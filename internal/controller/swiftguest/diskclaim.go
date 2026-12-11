package swiftguest

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

// A guest's disk PVCs (root and data) are guest data. Two rules protect them
// (#1033, #1034):
//
//   - A PVC is written by a seeding Job (copy, OCI download) only while it
//     carries the record that KubeSwift created it empty and has not seeded it
//     yet. Once the Job for exactly that PVC succeeds, the record says so, and
//     no Job ever writes it again. A finished Job is not the record: Jobs can
//     be deleted by anyone, and a missing Job used to mean "seed again", over a
//     running VM's disk.
//   - A PVC the guest does not control is never deleted or used. A recreated
//     guest has a new UID, so its predecessor's preserved disk is not its own;
//     using it, or replacing it, is the operator's decision.
const (
	// AnnotationDiskSeed records a disk PVC's seeding state:
	// DiskSeedPending from the moment KubeSwift creates the PVC until its
	// seeding Job succeeds, then DiskSeedDone. A PVC without it, or with
	// another value, is never written by a seeding Job.
	AnnotationDiskSeed = "swift.kubeswift.io/disk-seed"
	DiskSeedPending    = "pending"
	DiskSeedDone       = "done"

	// AnnotationSeedTargetUID on a seeding Job is the UID of the PVC it was
	// created to write. Its success marks that PVC, and no other, seeded: a
	// PVC deleted and recreated under the same name is a different disk.
	AnnotationSeedTargetUID = "swift.kubeswift.io/seed-target-pvc-uid"

	// AnnotationAdoptDisk on a PVC that no controller owns names the guest
	// (in the PVC's namespace) that may take it over as its disk, as it is.
	// The operator's explicit decision to start a guest from a preserved disk.
	AnnotationAdoptDisk = "swift.kubeswift.io/adopt-by-guest"

	reasonRootDiskConflict     = "RootDiskConflict"
	reasonRootDiskStateUnknown = "RootDiskStateUnknown"
)

// diskConflict is a disk PVC the guest may not touch. Retrying does not
// resolve it; the operator does.
func diskConflict(format string, args ...any) error {
	return &rootDiskFailure{msg: fmt.Sprintf(format, args...), reason: reasonRootDiskConflict}
}

// claimDisk decides whether guest may use the existing disk PVC pvc. It
// returns nil when the guest controls it (adopting it first when the operator
// asked for that), a progress error while a previous guest's PVC waits for
// garbage collection, and a diskConflict otherwise. It never deletes the PVC.
func (r *SwiftGuestReconciler) claimDisk(ctx context.Context, guest *swiftv1alpha1.SwiftGuest, pvc *corev1.PersistentVolumeClaim) error {
	if metav1.IsControlledBy(pvc, guest) {
		if pvc.DeletionTimestamp != nil {
			return fmt.Errorf("disk PVC %s is being deleted", pvc.Name)
		}
		return nil
	}
	owner := metav1.GetControllerOf(pvc)
	if owner != nil && owner.Kind == swiftGuestGVK.Kind && owner.Name == guest.Name &&
		owner.APIVersion == swiftGuestGVK.GroupVersion().String() {
		// The disk of an earlier guest of this name. Its owner is gone, so the
		// garbage collector deletes it (a guest deleted with the orphan policy
		// has its PVCs' ownerReferences removed instead, and lands below).
		return fmt.Errorf("disk PVC %s belongs to a previous guest named %s (uid %s); waiting for it to be garbage-collected",
			pvc.Name, guest.Name, owner.UID)
	}
	if pvc.DeletionTimestamp != nil {
		return fmt.Errorf("disk PVC %s is being deleted", pvc.Name)
	}
	if owner == nil && pvc.Annotations[AnnotationAdoptDisk] == guest.Name {
		return r.adoptDisk(ctx, guest, pvc)
	}
	who := "no controller"
	if owner != nil {
		who = fmt.Sprintf("controller %s %s (uid %s)", owner.Kind, owner.Name, owner.UID)
	}
	return diskConflict("disk PVC %s already exists and guest %s does not own it (%s); KubeSwift leaves it untouched. "+
		"To start this guest from it, remove its ownerReferences and annotate it %s=%s; "+
		"to give the guest a new disk, delete the PVC",
		pvc.Name, guest.Name, who, AnnotationAdoptDisk, guest.Name)
}

// adoptDisk makes guest the controller of an ownerless PVC the operator
// marked for it, and records it as seeded: adopting a disk means using it as
// it is, so no seeding Job may write it.
func (r *SwiftGuestReconciler) adoptDisk(ctx context.Context, guest *swiftv1alpha1.SwiftGuest, pvc *corev1.PersistentVolumeClaim) error {
	patch := client.MergeFromWithOptions(pvc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	pvc.OwnerReferences = append(pvc.OwnerReferences, *metav1.NewControllerRef(guest, swiftGuestGVK))
	if pvc.Annotations == nil {
		pvc.Annotations = map[string]string{}
	}
	delete(pvc.Annotations, AnnotationAdoptDisk)
	pvc.Annotations[AnnotationDiskSeed] = DiskSeedDone
	if err := r.Patch(ctx, pvc, patch); err != nil {
		return fmt.Errorf("adopt disk PVC %s: %w", pvc.Name, err)
	}
	log.FromContext(ctx).Info("adopted a preserved disk PVC as the operator asked", "pvc", pvc.Name, "guest", guest.Name)
	return nil
}

// seedJob is one seeding Job for a disk PVC: its name, and how to create it
// for a PVC of a given UID (the builder stamps AnnotationSeedTargetUID).
type seedJob struct {
	name   string
	what   string // "clone Job", "download Job", for messages
	create func(pvcUID string) error
	// failed builds the error for a Job that failed for good.
	failed func(job *batchv1.Job) error
}

// ensureDiskSeeded runs a guest-controlled disk PVC's seeding Job only when the
// PVC's record says it is still unseeded, and returns nil once it is seeded.
// Errors are progress, except a failed Job and a PVC whose state cannot be
// known (rootDiskFailure).
func (r *SwiftGuestReconciler) ensureDiskSeeded(
	ctx context.Context, guest *swiftv1alpha1.SwiftGuest, pvc *corev1.PersistentVolumeClaim, sj seedJob,
) error {
	state, recorded := pvc.Annotations[AnnotationDiskSeed]
	if recorded && state == DiskSeedDone {
		return nil
	}
	if recorded && state != DiskSeedPending {
		return &rootDiskFailure{reason: reasonRootDiskStateUnknown, msg: fmt.Sprintf(
			"disk PVC %s has %s=%q, which KubeSwift does not know; it leaves the disk untouched. "+
				"Set it to %q if the PVC holds the disk, or delete the PVC to provision a new one",
			pvc.Name, AnnotationDiskSeed, state, DiskSeedDone)}
	}

	var job batchv1.Job
	jobErr := r.Get(ctx, client.ObjectKey{Name: sj.name, Namespace: guest.Namespace}, &job)
	if jobErr != nil && !errors.IsNotFound(jobErr) {
		return jobErr
	}
	jobExists := jobErr == nil
	if jobExists && !metav1.IsControlledBy(&job, guest) {
		// A Job of the same name another object (or an earlier guest) owns.
		// Its outcome says nothing about this PVC.
		return fmt.Errorf("%s %s is not this guest's; waiting for it to go", sj.what, sj.name)
	}

	if jobExists && !seedJobTargets(&job, pvc, recorded) {
		if !recorded {
			// An unrecorded PVC (one that predates the record) and a Job made for
			// another PVC: nothing says this disk was seeded.
			return r.diskStateUnknown(ctx, guest, pvc, sj)
		}
		// A Job left from an earlier PVC of this name. Remove it; the empty PVC
		// gets its own.
		if job.DeletionTimestamp == nil {
			if err := r.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !errors.IsNotFound(err) {
				return fmt.Errorf("delete stale %s %s: %w", sj.what, sj.name, err)
			}
		}
		return fmt.Errorf("stale %s %s was for an earlier PVC %s; waiting for it to be deleted", sj.what, sj.name, pvc.Name)
	}

	if jobExists {
		switch {
		case isJobComplete(&job):
			return r.markDiskSeeded(ctx, pvc)
		case isJobFailed(&job):
			return sj.failed(&job)
		default:
			return fmt.Errorf("%s %s in progress", sj.what, sj.name)
		}
	}

	// No Job.
	if !recorded {
		return r.diskStateUnknown(ctx, guest, pvc, sj)
	}
	if err := sj.create(string(pvc.UID)); err != nil {
		return err
	}
	return fmt.Errorf("%s %s created, waiting for completion", sj.what, sj.name)
}

// seedJobTargets reports whether job was created to seed pvc. A Job records the
// UID of its PVC. One from before that record existed is accepted for a PVC
// that also predates the record, when the PVC is not newer than the Job (the
// Job is created after its PVC; a PVC recreated later is a different disk).
func seedJobTargets(job *batchv1.Job, pvc *corev1.PersistentVolumeClaim, pvcRecorded bool) bool {
	if uid, ok := job.Annotations[AnnotationSeedTargetUID]; ok {
		return uid == string(pvc.UID)
	}
	return !pvcRecorded && !job.CreationTimestamp.Before(&pvc.CreationTimestamp)
}

// diskStateUnknown handles a guest-controlled PVC with no seeding record and no
// Job that proves it was seeded: one created before the record existed whose
// Job is gone. A running launcher that mounts it proves it (the launcher is
// only created once the disk is seeded), so it is recorded seeded. Otherwise
// KubeSwift cannot tell, says so, and leaves the disk alone.
func (r *SwiftGuestReconciler) diskStateUnknown(
	ctx context.Context, guest *swiftv1alpha1.SwiftGuest, pvc *corev1.PersistentVolumeClaim, sj seedJob,
) error {
	mounted, err := r.launcherMountsClaim(ctx, guest, pvc.Name)
	if err != nil {
		return err
	}
	if mounted {
		return r.markDiskSeeded(ctx, pvc)
	}
	return &rootDiskFailure{reason: reasonRootDiskStateUnknown, msg: fmt.Sprintf(
		"disk PVC %s has no record that it was seeded and its %s %s is gone, so KubeSwift cannot tell "+
			"whether it holds data; it leaves the disk untouched. If the PVC holds the guest's disk, "+
			"annotate it %s=%s; to provision a new disk, delete the PVC",
		pvc.Name, sj.what, sj.name, AnnotationDiskSeed, DiskSeedDone)}
}

// launcherMountsClaim reports whether the guest's own launcher pod mounts the
// PVC claimName.
func (r *SwiftGuestReconciler) launcherMountsClaim(ctx context.Context, guest *swiftv1alpha1.SwiftGuest, claimName string) (bool, error) {
	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: canonicalPodName(guest)}, &pod); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if !metav1.IsControlledBy(&pod, guest) {
		return false, nil
	}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claimName {
			return true, nil
		}
	}
	return false, nil
}

// markDiskSeeded records pvc as seeded. Optimistic locking: a PVC changed
// since it was read (or replaced) is re-read on the next pass.
func (r *SwiftGuestReconciler) markDiskSeeded(ctx context.Context, pvc *corev1.PersistentVolumeClaim) error {
	patch := client.MergeFromWithOptions(pvc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if pvc.Annotations == nil {
		pvc.Annotations = map[string]string{}
	}
	pvc.Annotations[AnnotationDiskSeed] = DiskSeedDone
	if err := r.Patch(ctx, pvc, patch); err != nil {
		return fmt.Errorf("record disk PVC %s as seeded: %w", pvc.Name, err)
	}
	return nil
}

// seedPendingAnnotations is the annotation set of a disk PVC KubeSwift creates
// empty, for a seeding Job to fill.
func seedPendingAnnotations() map[string]string {
	return map[string]string{AnnotationDiskSeed: DiskSeedPending}
}
