package swiftguest

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imagev1alpha1 "github.com/kubeswift-io/kubeswift/api/image/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/resolved"
	"github.com/kubeswift-io/kubeswift/internal/rootdisk"
)

// StorageReady reasons of a guest with spec.rootPVCRef (#1047).
const (
	// reasonRootDiskInUse: something else uses the PVC. Two VMs writing one
	// disk destroy it, and ReadWriteOnce does not keep two pods on one node
	// apart.
	reasonRootDiskInUse = "RootDiskInUse"
	// reasonRootDiskNotFound: the PVC is gone or being deleted.
	reasonRootDiskNotFound = "RootDiskNotFound"
	// reasonRootDiskUnsupported: swiftletd refused what the PVC holds.
	reasonRootDiskUnsupported = "RootDiskUnsupported"
)

// rootDiskInUseRetry is how often a guest waiting for its PVC looks again: the
// holder going away does not wake this controller.
const rootDiskInUseRetry = 5 * time.Second

// pvcHold says why a launcher may not be created yet. nil: it may.
type pvcHold struct {
	reason string
	msg    string
}

// rootPVCHold decides, just before guest's launcher is created, whether its
// PVCs are free: the one it boots from (spec.rootPVCRef), and any data disk or
// filesystem PVC another guest boots from. guest is read uncached, and so is
// everything here.
//
// Between guests that want the same PVC the older one wins, so two created at
// once cannot both start. A stopped guest does not count unless a migration,
// restore or image publish holds it, and starts it or reads its disk later. A
// pod that mounts the PVC always counts, whoever owns it.
func (r *SwiftGuestReconciler) rootPVCHold(ctx context.Context, guest *swiftv1alpha1.SwiftGuest) (*pvcHold, error) {
	root := guest.RootPVC()
	refs := resolved.ReferencedPVCs(guest)
	if root == "" && len(refs) == 0 {
		return nil, nil
	}
	reader := r.liveReader()

	var guests swiftv1alpha1.SwiftGuestList
	if err := reader.List(ctx, &guests, client.InNamespace(guest.Namespace)); err != nil {
		return nil, fmt.Errorf("list SwiftGuests: %w", err)
	}
	var claims []string
	if root != "" {
		claims = append(claims, root)
	}
	// A data disk or filesystem PVC is only this rule's business when another
	// guest boots from it.
	for i := range guests.Items {
		if c := guests.Items[i].RootPVC(); c != "" && guests.Items[i].UID != guest.UID && refs[c] != "" {
			claims = append(claims, c)
		}
	}
	if len(claims) == 0 {
		return nil, nil
	}

	if root != "" {
		if hold, err := rootPVCUsable(ctx, reader, guest, root); hold != nil || err != nil {
			return hold, err
		}
	}
	for _, claim := range claims {
		pod, err := rootdisk.PodUsing(ctx, reader, guest.Namespace, claim)
		if err != nil {
			return nil, err
		}
		if pod != "" {
			return inUse(claim, "pod "+pod+" mounts it"), nil
		}
		for i := range guests.Items {
			other := &guests.Items[i]
			if other.UID == guest.UID || other.DeletionTimestamp != nil {
				continue
			}
			field := resolved.ReferencedPVCs(other)[claim]
			if other.RootPVC() == claim {
				field = "root disk"
			}
			if field == "" {
				continue
			}
			held, err := r.heldByOperation(ctx, other)
			if err != nil {
				return nil, err
			}
			if held != "" {
				return inUse(claim, fmt.Sprintf("it is the %s of SwiftGuest %s, which %s holds", field, other.Name, held)), nil
			}
			if other.Spec.RunPolicy != swiftv1alpha1.RunPolicyStopped && older(other, guest) {
				return inUse(claim, fmt.Sprintf("it is the %s of SwiftGuest %s, which is older; stop or delete that guest first",
					field, other.Name)), nil
			}
		}
	}

	if root != "" {
		var svas swiftv1alpha1.SwiftVolumeAttachmentList
		if err := reader.List(ctx, &svas, client.InNamespace(guest.Namespace)); err != nil {
			return nil, fmt.Errorf("list SwiftVolumeAttachments: %w", err)
		}
		for i := range svas.Items {
			// A later attachment is refused (hotplug.RootDiskRefusal).
			if sva := &svas.Items[i]; sva.Spec.PVCRef.Name == root && older(sva, guest) {
				return inUse(root, "SwiftVolumeAttachment "+sva.Name+" attaches it to SwiftGuest "+sva.Spec.GuestRef.Name), nil
			}
		}
	}
	return nil, nil
}

// rootPVCUsable checks the PVC object itself. One that KubeSwift made for
// another object (a guest's own root disk, a SwiftImage) is refused for as long
// as that object controls it: it is deleted with its owner, and an image's is
// the source of every guest created from it.
func rootPVCUsable(ctx context.Context, reader client.Reader, guest *swiftv1alpha1.SwiftGuest, name string) (*pvcHold, error) {
	var pvc corev1.PersistentVolumeClaim
	if err := reader.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: name}, &pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return &pvcHold{reasonRootDiskNotFound, "PVC " + name + " does not exist"}, nil
		}
		return nil, fmt.Errorf("get PVC %s: %w", name, err)
	}
	if pvc.DeletionTimestamp != nil {
		return &pvcHold{reasonRootDiskNotFound, "PVC " + name + " is being deleted"}, nil
	}
	if o := metav1.GetControllerOf(&pvc); o != nil {
		group, _, _ := strings.Cut(o.APIVersion, "/")
		if group == swiftv1alpha1.GroupName || group == imagev1alpha1.GroupName {
			return inUse(name, fmt.Sprintf("it belongs to %s %s and is deleted with it", o.Kind, o.Name)), nil
		}
	}
	return nil, nil
}

func inUse(claim, why string) *pvcHold {
	return &pvcHold{reasonRootDiskInUse, "waiting for PVC " + claim + ": " + why}
}

// older reports whether a was created before b; the name decides between two
// created in the same second.
func older(a, b client.Object) bool {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	return a.GetName() < b.GetName()
}

// heldByOperation names the migration, restore, snapshot or image publish that
// is working on guest, or "": each of them starts the guest, or reads its disk,
// after stopping it.
func (r *SwiftGuestReconciler) heldByOperation(ctx context.Context, guest *swiftv1alpha1.SwiftGuest) (string, error) {
	owner, err := r.stopBlocker(ctx, guest)
	if err != nil || owner.name != "" {
		return owner.name, err
	}
	if name, err := r.diskRestoreHold(ctx, guest); err != nil || name != "" {
		return "SwiftRestore " + name, err
	}
	if name, err := r.imagePublishHold(ctx, guest); err != nil || name != "" {
		return "SwiftImagePublish " + name, err
	}
	return "", nil
}

// liveReader reads uncached where an APIReader is set.
func (r *SwiftGuestReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// setRootDiskHold reports hold on StorageReady, over anything else there: the
// launcher waits for this. The transition time is kept while the reason is the
// same, because the pre-flight sets the condition True earlier in each pass.
func setRootDiskHold(status, stored *swiftv1alpha1.SwiftGuestStatus, hold *pvcHold) {
	SetStorageReadyCondition(status, false, hold.reason, hold.msg)
	if prev := findCondition(stored, ConditionStorageReady); prev != nil &&
		prev.Status == metav1.ConditionFalse && prev.Reason == hold.reason {
		findCondition(status, ConditionStorageReady).LastTransitionTime = prev.LastTransitionTime
	}
}

// rootDiskUnsupported returns why swiftletd refused the disk a failed launcher
// was given, or "". swiftletd writes it as the container's termination message.
func rootDiskUnsupported(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != "launcher" || cs.State.Terminated == nil {
			continue
		}
		if msg, ok := strings.CutPrefix(cs.State.Terminated.Message, reasonRootDiskUnsupported+": "); ok {
			return strings.TrimSpace(msg)
		}
	}
	return ""
}
