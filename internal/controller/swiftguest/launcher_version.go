package swiftguest

import (
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/snapshot/clonecommon"
)

// LauncherUpgradeRefusal says why the guest on launcher pod cannot
// live-migrate from Cloud Hypervisor fromVersion to a launcher running
// toVersion, or "" when it can (#866): the Cloud Hypervisor pair (n-2, never
// backwards) and the pod's shape.
func LauncherUpgradeRefusal(pod *corev1.Pod, fromVersion, toVersion string) string {
	if r := clonecommon.LiveUpgradeRefusal(fromVersion, toVersion); r != "" {
		return r
	}
	schema := 0
	if v, ok := pod.Annotations[PodAnnotationLauncherPodSchema]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Sprintf("source pod %q has an unparseable %s %q", pod.Name, PodAnnotationLauncherPodSchema, v)
		}
		schema = n
	}
	if schema < MinUpgradableLauncherPodSchema {
		return fmt.Sprintf("source pod %q has launcher pod schema %d; the current launcher runs in schema %d or later; "+
			"restart the guest to move it to the current launcher", pod.Name, schema, MinUpgradableLauncherPodSchema)
	}
	return ""
}

// setLauncherUpToDate maps whether pod runs the controller's current launcher
// image. A pod that is not running has no launcher to describe, so the
// condition goes.
func setLauncherUpToDate(status *swiftv1alpha1.SwiftGuestStatus, pod *corev1.Pod) {
	image := ""
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == LauncherContainerName {
			image = pod.Spec.Containers[i].Image
		}
	}
	if pod.Status.Phase != corev1.PodRunning || image == "" {
		apimeta.RemoveStatusCondition(&status.Conditions, swiftv1alpha1.ConditionLauncherUpToDate)
		return
	}
	current := LauncherImage()
	if image == current {
		setCondition(status, metav1.Condition{
			Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionTrue,
			Reason: swiftv1alpha1.LauncherReasonCurrent, Message: "running the current launcher " + image,
		})
		return
	}
	cond := metav1.Condition{
		Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionFalse,
		Reason: swiftv1alpha1.LauncherReasonOutdated,
		Message: fmt.Sprintf("running launcher %s, the current one is %s; "+
			"a live migration with launcher: Upgrade moves the guest, a restart does too", image, current),
	}
	if r := LauncherUpgradeRefusal(pod, pod.Annotations[PodAnnotationGuestHypervisorVersion], clonecommon.CloudHypervisorVersion); r != "" {
		cond.Reason = swiftv1alpha1.LauncherReasonRestartRequired
		cond.Message = fmt.Sprintf("running launcher %s, the current one is %s; no live upgrade: %s", image, current, r)
	}
	setCondition(status, cond)
}
