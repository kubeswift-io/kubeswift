package swiftguest

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/snapshot/clonecommon"
)

func TestMapPodToStatus_LauncherUpToDate(t *testing.T) {
	t.Setenv(LauncherImageEnv, "reg/swiftletd:v2")
	for _, c := range []struct {
		name, image, ch string
		phase           corev1.PodPhase
		status          metav1.ConditionStatus // "" = no condition
		reason          string
	}{
		{"current", "reg/swiftletd:v2", clonecommon.CloudHypervisorVersion, corev1.PodRunning, metav1.ConditionTrue, swiftv1alpha1.LauncherReasonCurrent},
		{"outdated", "reg/swiftletd:v1", clonecommon.CloudHypervisorVersion, corev1.PodRunning, metav1.ConditionFalse, swiftv1alpha1.LauncherReasonOutdated},
		{"too old to report a version", "reg/swiftletd:v0", "", corev1.PodRunning, metav1.ConditionFalse, swiftv1alpha1.LauncherReasonRestartRequired},
		{"newer Cloud Hypervisor (rollback)", "reg/swiftletd:v3", "v99.0", corev1.PodRunning, metav1.ConditionFalse, swiftv1alpha1.LauncherReasonRestartRequired},
		{"not running yet", "reg/swiftletd:v1", "", corev1.PodPending, "", ""},
		{"finished", "reg/swiftletd:v1", clonecommon.CloudHypervisorVersion, corev1.PodSucceeded, "", ""},
		{"failed", "reg/swiftletd:v1", clonecommon.CloudHypervisorVersion, corev1.PodFailed, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "g", Annotations: map[string]string{}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "sidecar", Image: "x"}, {Name: LauncherContainerName, Image: c.image}}},
				Status:     corev1.PodStatus{Phase: c.phase},
			}
			if c.ch != "" {
				pod.Annotations[PodAnnotationGuestHypervisorVersion] = c.ch
			}
			// The previous launcher was outdated: its condition must not stand.
			status := &swiftv1alpha1.SwiftGuestStatus{Conditions: []metav1.Condition{{
				Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionFalse, Reason: "Stale"}}}
			MapPodToStatus(&swiftv1alpha1.SwiftGuest{}, pod, status)
			got := apimeta.FindStatusCondition(status.Conditions, swiftv1alpha1.ConditionLauncherUpToDate)
			if c.status == "" {
				if got != nil {
					t.Fatalf("want no condition, got %+v", got)
				}
				return
			}
			if got == nil || got.Status != c.status || got.Reason != c.reason {
				t.Fatalf("got %+v, want %s/%s", got, c.status, c.reason)
			}
		})
	}
}

func TestClearRunState_DropsLauncherUpToDate(t *testing.T) {
	status := &swiftv1alpha1.SwiftGuestStatus{Conditions: []metav1.Condition{{
		Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionFalse}}}
	ClearRunState(status, "r", "m")
	if len(status.Conditions) != 0 {
		t.Fatalf("conditions = %+v", status.Conditions)
	}
}
