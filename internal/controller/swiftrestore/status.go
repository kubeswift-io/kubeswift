package swiftrestore

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	snapshotv1alpha1 "github.com/kubeswift-io/kubeswift/api/snapshot/v1alpha1"
)

// Condition reasons for SwiftRestore.
const (
	ReasonPending          = "Pending"
	ReasonDownloading      = "Downloading"
	ReasonRestoring        = "Restoring"
	ReasonResuming         = "Resuming"
	ReasonRestoreReady     = "RestoreReady"
	ReasonSnapshotNotReady = "SnapshotNotReady"
	ReasonSnapshotNotFound = "SnapshotNotFound"
	ReasonSourceGuestGone  = "SourceGuestGone"
	ReasonTargetConflict   = "TargetConflict"
	ReasonRestoreFailed    = "RestoreFailed"
	// ReasonHypervisorVersionIncompatible: the memory snapshot was captured
	// by a later Cloud Hypervisor than the one that would restore it (#871).
	ReasonHypervisorVersionIncompatible = "HypervisorVersionIncompatible"
	// ReasonOverwriteUnsupported: overwriteExisting asked to restore over an
	// existing guest in a mode that cannot replace its state.
	ReasonOverwriteUnsupported = "OverwriteUnsupported"
	// ReasonDiskDiverged: an in-place memory restore whose guest kept running
	// on its disk after the capture (see AnnotationAcceptDiskDivergence).
	ReasonDiskDiverged = "DiskDiverged"
	// ReasonKernelBootUnsupported: the snapshot's source boots from a kernel
	// (spec.kernelRef); the restore launcher serves disk-boot guests only.
	ReasonKernelBootUnsupported = "KernelBootUnsupported"
	// ReasonRootPVCUnsupported: a memory restore to a new name of a guest with
	// spec.rootPVCRef, which has no SwiftImage to build the new disk from.
	ReasonRootPVCUnsupported = "RootPVCUnsupported"
	// ReasonInPlaceUnsupported: an in-place csi-volume-snapshot restore of a
	// guest whose disk it cannot swap (kernel boot, shared-base disk), or with
	// resumeAfterRestore=false.
	ReasonInPlaceUnsupported = "InPlaceUnsupported"
	// ReasonGuestBusy: an in-place restore waits while a migration or another
	// restore holds the guest.
	ReasonGuestBusy = "GuestBusy"
)

func setPhase(status *snapshotv1alpha1.SwiftRestoreStatus, phase snapshotv1alpha1.SwiftRestorePhase) {
	status.Phase = phase
}

// setReadyCondition updates the Ready condition.
func setReadyCondition(status *snapshotv1alpha1.SwiftRestoreStatus, condStatus metav1.ConditionStatus, reason, message string) {
	now := metav1.Now()
	for i := range status.Conditions {
		if status.Conditions[i].Type == snapshotv1alpha1.SwiftRestoreConditionReady {
			if status.Conditions[i].Status != condStatus ||
				status.Conditions[i].Reason != reason ||
				status.Conditions[i].Message != message {
				status.Conditions[i].Status = condStatus
				status.Conditions[i].Reason = reason
				status.Conditions[i].Message = message
				status.Conditions[i].LastTransitionTime = now
			}
			return
		}
	}
	status.Conditions = append(status.Conditions, metav1.Condition{
		Type:               snapshotv1alpha1.SwiftRestoreConditionReady,
		Status:             condStatus,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})
}
