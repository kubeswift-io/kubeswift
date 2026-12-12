package swiftmigration

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/snapshot/clonecommon"
)

// ReasonLauncherUpgraded is the Event a completed launcher: Upgrade migration
// records.
const ReasonLauncherUpgraded = "LauncherUpgraded"

// ReasonLauncherKept is the Event and the LauncherUpgrade condition's reason
// when launcher: UpgradeIfCompatible falls back to the source's launcher.
const ReasonLauncherKept = "LauncherKept"

// launcherImageContainers are the launcher pod's containers built from the
// launcher image (swiftguest.LauncherImage). A launcher: Upgrade migration
// swaps exactly these, and only while they still run the source launcher
// image: a companion container is never touched, whatever its name.
var launcherImageContainers = map[string]bool{
	"launcher":            true,
	"network-init":        true,
	"clone-grow-init":     true,
	"basedisk-reactivate": true,
	swiftguest.SnapshotStagerInitContainerName: true,
}

// launcherUpgradePlan decides whether the guest on srcPod can move to the
// controller's current launcher by live migration (#866), and records the
// move. A non-empty refusal says why it cannot.
func launcherUpgradePlan(srcPod *corev1.Pod) (*migrationv1alpha1.LauncherUpgradeStatus, string) {
	from := ""
	for _, c := range srcPod.Spec.Containers {
		if c.Name == "launcher" {
			from = c.Image
		}
	}
	if from == "" {
		return nil, fmt.Sprintf("source pod %q has no launcher container", srcPod.Name)
	}
	plan := &migrationv1alpha1.LauncherUpgradeStatus{
		FromImage:             from,
		ToImage:               swiftguest.LauncherImage(),
		FromHypervisorVersion: srcPod.Annotations[swiftguest.PodAnnotationGuestHypervisorVersion],
		ToHypervisorVersion:   clonecommon.CloudHypervisorVersion,
	}
	if refusal := launcherUpgradeRefusal(srcPod, plan); refusal != "" {
		return nil, refusal
	}
	return plan, ""
}

// launcherUpgradeRefusal checks a recorded plan against the source pod.
func launcherUpgradeRefusal(srcPod *corev1.Pod, plan *migrationv1alpha1.LauncherUpgradeStatus) string {
	return swiftguest.LauncherUpgradeRefusal(srcPod, plan.FromHypervisorVersion, plan.ToHypervisorVersion)
}

// planLauncher applies spec.launcher to a live migration of the guest on
// srcPod: it records the move, or for UpgradeIfCompatible the reason the
// guest stays on its launcher. Decided once: what an earlier pass recorded
// stands, so a controller upgrade mid-migration does not change it.
func (r *SwiftMigrationReconciler) planLauncher(mig *migrationv1alpha1.SwiftMigration, status *migrationv1alpha1.SwiftMigrationStatus, srcPod *corev1.Pod) *phaseResult {
	ifCompatible := mig.Spec.Launcher == migrationv1alpha1.SwiftMigrationLauncherUpgradeIfCompatible
	if !ifCompatible && mig.Spec.Launcher != migrationv1alpha1.SwiftMigrationLauncherUpgrade {
		return nil
	}
	if status.LauncherUpgrade != nil ||
		apimeta.FindStatusCondition(status.Conditions, migrationv1alpha1.SwiftMigrationConditionLauncherUpgrade) != nil {
		return nil
	}
	plan, refusal := launcherUpgradePlan(srcPod)
	switch {
	case refusal == "" && ifCompatible && plan.FromImage == plan.ToImage:
		// Already on the current launcher: nothing to upgrade or to report.
	case refusal == "":
		status.LauncherUpgrade = plan
	case !ifCompatible:
		return phaseFailure("launcher: Upgrade: "+refusal, migrationv1alpha1.FailureReasonLauncherUpgradeUnsupported)
	default:
		setCondition(status, migrationv1alpha1.SwiftMigrationConditionLauncherUpgrade, metav1.ConditionFalse,
			ReasonLauncherKept, "the guest keeps its launcher: "+refusal)
		if r.Recorder != nil {
			r.Recorder.Event(mig, corev1.EventTypeWarning, ReasonLauncherKept,
				fmt.Sprintf("SwiftGuest %q keeps its launcher: %s", mig.Spec.GuestRef.Name, refusal))
		}
	}
	return nil
}

// swapLauncherImages points the destination pod's launcher-image containers
// at plan.ToImage.
func swapLauncherImages(pod *corev1.Pod, plan *migrationv1alpha1.LauncherUpgradeStatus) {
	swap := func(cs []corev1.Container) {
		for i := range cs {
			if launcherImageContainers[cs[i].Name] && cs[i].Image == plan.FromImage {
				cs[i].Image = plan.ToImage
			}
		}
	}
	swap(pod.Spec.InitContainers)
	swap(pod.Spec.Containers)
}
