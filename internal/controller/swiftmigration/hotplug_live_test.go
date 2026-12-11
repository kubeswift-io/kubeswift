package swiftmigration

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/hotplug"
)

func TestDestinationHotplugSet(t *testing.T) {
	ctx := context.Background()
	guest := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "ns"}}
	srcSet, _ := hotplug.EncodeVolumes([]hotplug.Volume{{Name: "data", Serial: "ks1", PVName: "pv-1", AttachmentPodUID: "src-uid"}})
	src := func(features string, settled bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "ns", Annotations: map[string]string{
			AnnotationLauncherFeatures: features,
			hotplug.AnnotationVolumes:  srcSet,
			hotplug.AnnotationStatus:   `[{"name":"data","state":"Attached"}]`,
		}}}
		if settled {
			p.Annotations[hotplug.AnnotationObserved] = hotplug.SetHash(srcSet)
		}
		return p
	}
	sva := &swiftv1alpha1.SwiftVolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "ns"},
		Spec:       swiftv1alpha1.SwiftVolumeAttachmentSpec{GuestRef: corev1.LocalObjectReference{Name: "guest"}},
		Status: swiftv1alpha1.SwiftVolumeAttachmentStatus{AttachmentPods: []swiftv1alpha1.VolumeAttachmentPod{
			{Name: "data-att-a", UID: "src-uid", NodeName: "node-a"},
			{Name: "data-att-b", UID: "dst-uid", NodeName: "node-b"},
		}},
	}
	attPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "data-att-b", Namespace: "ns", UID: "dst-uid", Labels: map[string]string{swiftv1alpha1.LabelVolumeAttachment: "data"}},
		Spec:       corev1.PodSpec{NodeName: "node-b"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	r := func(objs ...client.Object) *SwiftMigrationReconciler {
		return &SwiftMigrationReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()}
	}

	t.Run("no hot-plugged volumes", func(t *testing.T) {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "ns"}}
		set, wait, refusal, err := r().destinationHotplugSet(ctx, guest, p, "node-b")
		if set != "" || wait != "" || refusal != "" || err != nil {
			t.Fatalf("want nothing, got %q %q %q %v", set, wait, refusal, err)
		}
	})
	t.Run("old launcher", func(t *testing.T) {
		_, _, refusal, err := r(sva, attPod).destinationHotplugSet(ctx, guest, src("hotplug-volumes", true), "node-b")
		if err != nil || !strings.Contains(refusal, hotplug.MigrationLauncherFeature) {
			t.Fatalf("want a refusal naming the feature, got %q %v", refusal, err)
		}
	})
	t.Run("unsettled", func(t *testing.T) {
		_, wait, _, err := r(sva, attPod).destinationHotplugSet(ctx, guest, src("hotplug-volumes hotplug-migration", false), "node-b")
		if err != nil || wait == "" {
			t.Fatalf("want a wait, got %q %v", wait, err)
		}
	})
	t.Run("no destination attachment pod yet", func(t *testing.T) {
		_, wait, _, err := r(sva).destinationHotplugSet(ctx, guest, src("hotplug-volumes hotplug-migration", true), "node-b")
		if err != nil || !strings.Contains(wait, "not running") {
			t.Fatalf("want a wait, got %q %v", wait, err)
		}
	})
	t.Run("ready", func(t *testing.T) {
		set, wait, refusal, err := r(sva, attPod).destinationHotplugSet(ctx, guest, src("hotplug-volumes hotplug-migration", true), "node-b")
		if err != nil || wait != "" || refusal != "" {
			t.Fatalf("got %q %q %v", wait, refusal, err)
		}
		vols, _ := hotplug.DecodeVolumes(set)
		if len(vols) != 1 || vols[0].AttachmentPodUID != "dst-uid" || vols[0].PVName != "pv-1" || vols[0].Serial != "ks1" {
			t.Fatalf("set %s", set)
		}
	})
}
