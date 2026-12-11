package hotplug

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

// Live migration with hot-plugged volumes (docs/storage/volume-hotplug.md).
//
// The source VM's hot-plugged disks travel in Cloud Hypervisor's migrated
// config, by path. The destination launcher therefore needs, before it
// receives the VM, a device node at the same path for each one, made from the
// device kubelet published there for an attachment pod on the destination
// node. The SwiftVolumeAttachment controller keeps that second attachment pod
// for the length of the migration; the migration controller waits for them and
// hands the destination its set (DestinationSet). After the cutover the same
// set is the destination launcher's desired set, so the attachment controller
// finds it unchanged.

// TargetPod returns the attachment's pod recorded on node, or nil.
func TargetPod(sva *swiftv1alpha1.SwiftVolumeAttachment, node string) *swiftv1alpha1.VolumeAttachmentPod {
	for i := range sva.Status.AttachmentPods {
		if sva.Status.AttachmentPods[i].NodeName == node {
			return &sva.Status.AttachmentPods[i]
		}
	}
	return nil
}

// DestinationSet is the desired set for a live-migration destination on node:
// the source launcher's set (what its VM holds), each entry pointing at the
// attachment pod on node instead. pods are the namespace's attachment pods by
// UID. It returns a non-empty wait reason while an entry has no running
// attachment pod on node yet.
func DestinationSet(source []Volume, svas []swiftv1alpha1.SwiftVolumeAttachment, pods map[types.UID]*corev1.Pod, node string) ([]Volume, string) {
	byName := map[string]*swiftv1alpha1.SwiftVolumeAttachment{}
	for i := range svas {
		byName[svas[i].Name] = &svas[i]
	}
	out := make([]Volume, 0, len(source))
	for _, v := range source {
		sva, ok := byName[v.Name]
		if !ok {
			return nil, fmt.Sprintf("SwiftVolumeAttachment %s is in the source launcher's set but no longer exists", v.Name)
		}
		ap := TargetPod(sva, node)
		if ap == nil {
			return nil, fmt.Sprintf("SwiftVolumeAttachment %s has no attachment pod on node %s yet", v.Name, node)
		}
		p, ok := pods[ap.UID]
		if !ok || p.Status.Phase != corev1.PodRunning || !p.DeletionTimestamp.IsZero() || p.Spec.NodeName != node {
			return nil, fmt.Sprintf("attachment pod %s of SwiftVolumeAttachment %s is not running on node %s yet", ap.Name, v.Name, node)
		}
		d := v
		d.AttachmentPodUID = ap.UID
		out = append(out, d)
	}
	return out, ""
}
