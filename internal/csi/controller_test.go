package csi

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

var (
	ctx       = context.Background()
	mountRWO  = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER}}
	blockRWO  = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER}}
	multiNode = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}}
)

func wantCode(t *testing.T, err error, c codes.Code) {
	t.Helper()
	if status.Code(err) != c {
		t.Fatalf("want %s, got %v", c, err)
	}
}

func create(t *testing.T, cs *ControllerServer, name string, params map[string]string) string {
	t.Helper()
	resp, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: name, VolumeCapabilities: []*csi.VolumeCapability{mountRWO},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 2 << 30}, Parameters: params})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Volume.VolumeId
}

func TestCreateVolume(t *testing.T) {
	f := newFakeInfra(t)
	cs := f.controller()
	id := create(t, cs, "pvc-1234", map[string]string{ParamStorageClass: "fast", ParamAccessMode: "ReadWriteMany", "csi.storage.k8s.io/pvc/name": "x"})
	var pvc corev1.PersistentVolumeClaim
	if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: id}, &pvc); err != nil {
		t.Fatal(err)
	}
	if *pvc.Spec.VolumeMode != corev1.PersistentVolumeBlock || pvc.Spec.AccessModes[0] != corev1.ReadWriteMany ||
		*pvc.Spec.StorageClassName != "fast" || pvc.Spec.Resources.Requests.Storage().Value() != 2<<30 ||
		pvc.Labels[LabelCluster] != "c1" || pvc.Annotations[AnnotationVolumeName] != "pvc-1234" {
		t.Fatalf("PVC %+v", pvc)
	}
	// Idempotent.
	if again := create(t, cs, "pvc-1234", nil); again != id {
		t.Fatalf("retry gave %s, want %s", again, id)
	}
	// Bigger than what exists.
	_, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "pvc-1234", VolumeCapabilities: []*csi.VolumeCapability{mountRWO},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 4 << 30}})
	wantCode(t, err, codes.AlreadyExists)

	_, err = cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "v", VolumeCapabilities: []*csi.VolumeCapability{mountRWO}, Parameters: map[string]string{"infraStorgeClass": "typo"}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "v", VolumeCapabilities: []*csi.VolumeCapability{mountRWO}, Parameters: map[string]string{ParamAccessMode: "ReadOnlyMany"}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "v", VolumeCapabilities: []*csi.VolumeCapability{multiNode}})
	wantCode(t, err, codes.InvalidArgument)
}

// A volume id naming a claim the driver did not create (a guest's root disk)
// is never deleted or attached.
func TestForeignClaimIsNeverTouched(t *testing.T) {
	f := newFakeInfra(t, foreignPVC("swiftguest-root-node-1"), guestObj("node-1"))
	cs := f.controller()
	if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: "swiftguest-root-node-1"}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: "swiftguest-root-node-1"}, &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("the foreign claim must survive: %v", err)
	}
	_, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: "swiftguest-root-node-1", NodeId: "node-1", VolumeCapability: mountRWO})
	wantCode(t, err, codes.NotFound)
	var svas swiftv1alpha1.SwiftVolumeAttachmentList
	if err := f.c.List(ctx, &svas); err != nil || len(svas.Items) != 0 {
		t.Fatalf("no attachment may be created: %v %d", err, len(svas.Items))
	}
}

func TestPublishUnpublish(t *testing.T) {
	f := newFakeInfra(t, guestObj("node-1"), guestObj("node-2"))
	cs := f.controller()
	id := create(t, cs, "pvc-1", nil)

	resp, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "node-1", VolumeCapability: blockRWO, Readonly: true})
	if err != nil {
		t.Fatal(err)
	}
	name := attachmentName(id, "node-1")
	if resp.PublishContext[PublishContextSerial] != serialFor(name) {
		t.Fatalf("publish context %v", resp.PublishContext)
	}
	var sva swiftv1alpha1.SwiftVolumeAttachment
	if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: name}, &sva); err != nil {
		t.Fatal(err)
	}
	if sva.Spec.GuestRef.Name != "node-1" || sva.Spec.PVCRef.Name != id || !sva.Spec.ReadOnly ||
		sva.Annotations[AnnotationNodeID] != "node-1" || sva.Labels[LabelVolume] != id {
		t.Fatalf("attachment %+v", sva)
	}
	// Idempotent; a different readonly is a conflict; another node is refused.
	if _, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "node-1", VolumeCapability: blockRWO, Readonly: true}); err != nil {
		t.Fatal(err)
	}
	_, err = cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "node-1", VolumeCapability: blockRWO})
	wantCode(t, err, codes.AlreadyExists)
	_, err = cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "node-2", VolumeCapability: blockRWO})
	wantCode(t, err, codes.FailedPrecondition)

	// Still attached: the volume cannot be deleted.
	_, err = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.FailedPrecondition)

	// Unpublishing another node leaves it.
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: "node-2"}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: name}, &sva); err != nil {
		t.Fatalf("unpublishing node-2 removed node-1's attachment: %v", err)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: "node-1"}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: name}, &sva); !apierrors.IsNotFound(err) {
		t.Fatalf("want the attachment gone, got %v", err)
	}
	if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: id}, &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
		t.Fatalf("want the PVC gone, got %v", err)
	}
}

func TestPublishWaitsAndFails(t *testing.T) {
	f := newFakeInfra(t, guestObj("node-1"))
	cs := f.controller()
	id := create(t, cs, "pvc-1", nil)

	f.mode = attachNever
	_, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "node-1", VolumeCapability: mountRWO})
	wantCode(t, err, codes.Unavailable)

	_, err = cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "node-gone", VolumeCapability: mountRWO})
	wantCode(t, err, codes.NotFound)

	f2 := newFakeInfra(t, guestObj("node-1"))
	f2.mode = attachFail
	cs2 := f2.controller()
	id2 := create(t, cs2, "pvc-2", nil)
	_, err = cs2.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id2, NodeId: "node-1", VolumeCapability: mountRWO})
	wantCode(t, err, codes.FailedPrecondition)
}

// Unpublishing only removes the driver's own attachments.
func TestUnpublishLeavesForeignAttachments(t *testing.T) {
	foreign := &swiftv1alpha1.SwiftVolumeAttachment{}
	foreign.Name, foreign.Namespace = "manual", testNS
	foreign.Spec.PVCRef.Name = "vol"
	foreign.Spec.GuestRef.Name = "node-1"
	f := newFakeInfra(t, foreign)
	if _, err := f.controller().ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: "vol"}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(foreign), &swiftv1alpha1.SwiftVolumeAttachment{}); err != nil {
		t.Fatalf("a foreign attachment was deleted: %v", err)
	}
}

// An empty infraStorageClass (a template variable left blank) means the
// infrastructure default, never storageClassName "" (no class: the claim would
// wait for a pre-made PersistentVolume forever).
func TestCreateVolumeEmptyStorageClassIsDefault(t *testing.T) {
	f := newFakeInfra(t)
	cs := f.controller()
	for name, params := range map[string]map[string]string{
		"absent": nil,
		"empty":  {ParamStorageClass: ""},
	} {
		t.Run(name, func(t *testing.T) {
			id := create(t, cs, "pvc-"+name, params)
			var pvc corev1.PersistentVolumeClaim
			if err := f.c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: id}, &pvc); err != nil {
				t.Fatal(err)
			}
			if pvc.Spec.StorageClassName != nil {
				t.Fatalf("storageClassName = %q, want unset", *pvc.Spec.StorageClassName)
			}
		})
	}
}
