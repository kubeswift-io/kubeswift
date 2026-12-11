package hotplug

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

func TestDestinationSet(t *testing.T) {
	source := []Volume{{Name: "data", Serial: "ks1", PVName: "pv-1", AttachmentPodUID: "src-uid", ReadOnly: true}}
	sva := swiftv1alpha1.SwiftVolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Status: swiftv1alpha1.SwiftVolumeAttachmentStatus{AttachmentPods: []swiftv1alpha1.VolumeAttachmentPod{
			{Name: "a", UID: "src-uid", NodeName: "node-a"},
			{Name: "b", UID: "dst-uid", NodeName: "node-b"},
		}},
	}
	pod := func(uid types.UID, node string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: uid}, Spec: corev1.PodSpec{NodeName: node}, Status: corev1.PodStatus{Phase: phase}}
	}
	running := map[types.UID]*corev1.Pod{"src-uid": pod("src-uid", "node-a", corev1.PodRunning), "dst-uid": pod("dst-uid", "node-b", corev1.PodRunning)}

	got, wait := DestinationSet(source, []swiftv1alpha1.SwiftVolumeAttachment{sva}, running, "node-b")
	if wait != "" || len(got) != 1 {
		t.Fatalf("want a set, got %v %q", got, wait)
	}
	want := source[0]
	want.AttachmentPodUID = "dst-uid"
	if got[0] != want {
		t.Fatalf("got %+v want %+v", got[0], want)
	}
	if source[0].AttachmentPodUID != "src-uid" {
		t.Fatalf("source set modified")
	}

	for name, tc := range map[string]struct {
		svas []swiftv1alpha1.SwiftVolumeAttachment
		pods map[types.UID]*corev1.Pod
		node string
		want string
	}{
		"attachment gone":     {nil, running, "node-b", "no longer exists"},
		"no pod on the node":  {[]swiftv1alpha1.SwiftVolumeAttachment{sva}, running, "node-c", "no attachment pod on node node-c"},
		"pod not running":     {[]swiftv1alpha1.SwiftVolumeAttachment{sva}, map[types.UID]*corev1.Pod{"dst-uid": pod("dst-uid", "node-b", corev1.PodPending)}, "node-b", "not running"},
		"pod gone":            {[]swiftv1alpha1.SwiftVolumeAttachment{sva}, map[types.UID]*corev1.Pod{}, "node-b", "not running"},
		"pod on another node": {[]swiftv1alpha1.SwiftVolumeAttachment{sva}, map[types.UID]*corev1.Pod{"dst-uid": pod("dst-uid", "node-c", corev1.PodRunning)}, "node-b", "not running"},
	} {
		t.Run(name, func(t *testing.T) {
			got, wait := DestinationSet(source, tc.svas, tc.pods, tc.node)
			if got != nil || !strings.Contains(wait, tc.want) {
				t.Fatalf("want wait %q, got %v %q", tc.want, got, wait)
			}
		})
	}
}
