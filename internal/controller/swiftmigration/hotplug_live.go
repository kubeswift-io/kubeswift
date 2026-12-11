package swiftmigration

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/hotplug"
)

// destinationHotplugSet is the desired set a live-migration destination on
// node is created with, encoded for its kubeswift.io/hotplug-volumes
// annotation: the source launcher's set, each volume held by the guest's
// attachment pod on node (the SwiftVolumeAttachment controller creates one for
// the migration). The destination launcher makes every volume's device node
// before it receives the VM, whose migrated config opens them by path; after
// the cutover it is the set the attachment controller expects on the launcher.
//
// set is "" for a guest without hot-plugged volumes. wait is non-empty while
// an attachment pod on node is not running yet. refusal is non-empty when the
// source launcher cannot hand its volumes over (it predates the feature).
func (r *SwiftMigrationReconciler) destinationHotplugSet(
	ctx context.Context, guest *swiftv1alpha1.SwiftGuest, srcPod *corev1.Pod, node string,
) (set, wait, refusal string, err error) {
	raw := srcPod.Annotations[hotplug.AnnotationVolumes]
	source, derr := hotplug.DecodeVolumes(raw)
	if derr != nil {
		return "", "", fmt.Sprintf("source launcher %s has an unreadable %s annotation: %v", srcPod.Name, hotplug.AnnotationVolumes, derr), nil
	}
	if len(source) == 0 {
		return "", "", "", nil
	}
	if !launcherHasFeature(srcPod, hotplug.MigrationLauncherFeature) {
		return "", "", fmt.Sprintf("SwiftGuest %q has hot-plugged volumes and its launcher %s predates live migration with them "+
			"(no %s launcher feature); restart the guest, or use mode: offline", guest.Name, srcPod.Name, hotplug.MigrationLauncherFeature), nil
	}
	if !hotplug.Settled(srcPod.Annotations) {
		return "", "the source launcher has not reported its hot-plugged volumes for the current set", "", nil
	}
	svas, err := hotplug.GuestAttachments(ctx, r.Client, guest.Namespace, guest.Name)
	if err != nil {
		return "", "", "", err
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(guest.Namespace),
		client.HasLabels{swiftv1alpha1.LabelVolumeAttachment}); err != nil {
		return "", "", "", fmt.Errorf("list attachment pods: %w", err)
	}
	byUID := make(map[types.UID]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		byUID[pods.Items[i].UID] = &pods.Items[i]
	}
	dst, wait := hotplug.DestinationSet(source, svas, byUID, node)
	if wait != "" {
		return "", wait, "", nil
	}
	set, err = hotplug.EncodeVolumes(dst)
	return set, "", "", err
}
