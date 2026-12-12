package swiftguest

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/resolved"
	"github.com/kubeswift-io/kubeswift/internal/sharedbase"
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
// image, judging from the pod alone; checkLauncherUpgradePath adds what the
// guest itself allows. A pod that is not running has no launcher to describe, so the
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

// checkLauncherUpgradePath corrects an Outdated condition on a guest that
// cannot live-migrate at all: only a restart moves that one.
func checkLauncherUpgradePath(ctx context.Context, c client.Client, guest *swiftv1alpha1.SwiftGuest, status *swiftv1alpha1.SwiftGuestStatus) error {
	cond := apimeta.FindStatusCondition(status.Conditions, swiftv1alpha1.ConditionLauncherUpToDate)
	if cond == nil || cond.Reason != swiftv1alpha1.LauncherReasonOutdated {
		return nil
	}
	gate, err := liveMigrationRefusal(ctx, c, guest)
	if err != nil {
		return fmt.Errorf("check whether the guest can live-migrate to the current launcher: %w", err)
	}
	if gate != nil {
		next := *cond
		next.Reason = swiftv1alpha1.LauncherReasonRestartRequired
		// Keep the first part, which names both launchers.
		images, _, _ := strings.Cut(cond.Message, "; ")
		next.Message = fmt.Sprintf("%s; a restart moves the guest, a live migration cannot: %s", images, gate)
		setCondition(status, next)
	}
	return nil
}

// liveMigrationRefusal says why guest, as it is defined, cannot live-migrate
// to any node, by the rules SwiftMigration admission applies to mode: live.
// Hot-plugged volumes are left out: detaching one lifts its refusal, so a
// restart is not the only way. err is a failed read.
func liveMigrationRefusal(ctx context.Context, c client.Client, guest *swiftv1alpha1.SwiftGuest) (gate error, err error) {
	if m := guest.Spec.Migration; m != nil && m.Enabled != nil && !*m.Enabled {
		return errors.New("spec.migration.enabled is false"), nil
	}
	if guest.HasVFIODevices() {
		return errors.New("a guest with VFIO devices (GPU or SR-IOV) cannot live-migrate"), nil
	}
	if guest.HasNodeLocalVirtioBackends() {
		return errors.New("a guest with node-local virtio backends (spec.filesystems, spec.vhostUserDevices, or a vhost-user interface) cannot live-migrate"), nil
	}
	if udn, err := resolved.NamespaceHasPrimaryUDN(ctx, c, guest.Namespace); err != nil {
		return nil, err
	} else if udn {
		return errors.New("a guest on the namespace's primary OVN-Kubernetes network cannot live-migrate"), nil
	}
	if guest.Spec.KernelRef == nil {
		var class swiftv1alpha1.SwiftGuestClass
		err := c.Get(ctx, client.ObjectKey{Name: guest.Spec.GuestClassRef.Name}, &class)
		switch {
		case apierrors.IsNotFound(err):
			// Says nothing about the running guest; resolution reports it.
			return nil, nil
		case err != nil:
			return nil, err
		case class.Spec.SharedBaseDisk:
			return errors.New(sharedbase.MigrationRefusal(guest.Name, class.Name)), nil
		}
		if gate := resolved.LiveMigrationStorageError(guest, &class); gate != nil {
			return gate, nil
		}
	}
	return resolved.LiveMigrationSpecVolumesError(ctx, c, guest)
}
