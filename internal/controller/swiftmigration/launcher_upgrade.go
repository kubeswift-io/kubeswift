package swiftmigration

import (
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/snapshot/clonecommon"
)

// ReasonLauncherUpgraded is the Event a completed launcher: Upgrade migration
// records.
const ReasonLauncherUpgraded = "LauncherUpgraded"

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

// launcherUpgradeRefusal checks a recorded plan against the source pod: the
// Cloud Hypervisor pair (n-2, never backwards) and the pod shape.
func launcherUpgradeRefusal(srcPod *corev1.Pod, plan *migrationv1alpha1.LauncherUpgradeStatus) string {
	if r := clonecommon.LiveUpgradeRefusal(plan.FromHypervisorVersion, plan.ToHypervisorVersion); r != "" {
		return r
	}
	schema := 0
	if v, ok := srcPod.Annotations[swiftguest.PodAnnotationLauncherPodSchema]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Sprintf("source pod %q has an unparseable %s %q", srcPod.Name, swiftguest.PodAnnotationLauncherPodSchema, v)
		}
		schema = n
	}
	if schema < swiftguest.MinUpgradableLauncherPodSchema {
		return fmt.Sprintf("source pod %q has launcher pod schema %d; the current launcher runs in schema %d or later; "+
			"restart the guest to move it to the current launcher", srcPod.Name, schema, swiftguest.MinUpgradableLauncherPodSchema)
	}
	return ""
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
