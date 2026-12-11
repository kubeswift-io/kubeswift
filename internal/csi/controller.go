package csi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

// AnnotationNodeID records the CSI node id an attachment was published to,
// so unpublishing does not depend on the tenant node still existing.
const AnnotationNodeID = "csi.kubeswift.io/node-id"

const (
	defaultVolumeBytes = 1 << 30
	// publishWait bounds how long one Publish/Unpublish call waits for the
	// attachment before returning Unavailable; the attacher retries.
	publishWait = 10 * time.Second
	pollEvery   = 500 * time.Millisecond
)

// ControllerServer is the controller plugin. It runs in the infrastructure
// cluster with a client bounded to Namespace.
type ControllerServer struct {
	csi.UnimplementedControllerServer

	Client    client.Client
	Namespace string
	// Cluster is the tenant cluster's name: the prefix of the PVCs the driver
	// creates and the value of LabelCluster on them.
	Cluster string
	Guests  GuestResolver

	// Wait and Poll override publishWait and pollEvery (tests).
	Wait, Poll time.Duration
}

func (c *ControllerServer) wait() (time.Duration, time.Duration) {
	w, p := publishWait, pollEvery
	if c.Wait > 0 {
		w = c.Wait
	}
	if c.Poll > 0 {
		p = c.Poll
	}
	return w, p
}

func (c *ControllerServer) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	var caps []*csi.ControllerServiceCapability
	for _, t := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_READONLY,
	} {
		caps = append(caps, &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{Type: t}},
		})
	}
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

// checkCapabilities: Block or Mount, on one node at a time. A volume is
// attached to one guest: two tenant nodes never share it.
func checkCapabilities(caps []*csi.VolumeCapability) error {
	if len(caps) == 0 {
		return status.Error(codes.InvalidArgument, "volume capabilities are required")
	}
	for _, c := range caps {
		if c.GetBlock() == nil && c.GetMount() == nil {
			return status.Error(codes.InvalidArgument, "a volume capability must be block or mount")
		}
		switch c.GetAccessMode().GetMode() {
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		default:
			return status.Errorf(codes.InvalidArgument, "access mode %s is not supported: a volume is attached to one node at a time", c.GetAccessMode().GetMode())
		}
	}
	return nil
}

func (c *ControllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := checkCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, err
	}
	if req.GetVolumeContentSource() != nil {
		return nil, status.Error(codes.InvalidArgument, "volume content sources (snapshots, clones) are not supported")
	}
	size := req.GetCapacityRange().GetRequiredBytes()
	limit := req.GetCapacityRange().GetLimitBytes()
	if size == 0 {
		size = defaultVolumeBytes
		if limit > 0 && limit < size {
			size = limit
		}
	}
	if limit > 0 && size > limit {
		return nil, status.Errorf(codes.OutOfRange, "required %d bytes exceeds the limit %d", size, limit)
	}
	accessMode := corev1.ReadWriteOnce
	var storageClass *string
	for k, v := range req.GetParameters() {
		switch {
		case k == ParamStorageClass:
			// Empty means the infrastructure default, as when the parameter is
			// absent: storageClassName "" would ask for no class at all and the
			// claim would wait for a pre-made PersistentVolume forever.
			if v != "" {
				storageClass = ptr.To(v)
			}
		case k == ParamAccessMode:
			switch corev1.PersistentVolumeAccessMode(v) {
			case corev1.ReadWriteOnce, corev1.ReadWriteMany:
				accessMode = corev1.PersistentVolumeAccessMode(v)
			default:
				return nil, status.Errorf(codes.InvalidArgument, "%s %q: want ReadWriteOnce or ReadWriteMany", ParamAccessMode, v)
			}
		case strings.HasPrefix(k, "csi.storage.k8s.io/"):
		default:
			return nil, status.Errorf(codes.InvalidArgument, "unknown parameter %q (known: %s, %s)", k, ParamStorageClass, ParamAccessMode)
		}
	}

	id := volumeID(c.Cluster, req.GetName())
	var pvc corev1.PersistentVolumeClaim
	err := c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: id}, &pvc)
	switch {
	case err == nil:
		if pvc.Annotations[AnnotationVolumeName] != req.GetName() || !c.owns(&pvc) {
			return nil, status.Errorf(codes.AlreadyExists, "PVC %s/%s exists and was not created for volume %q", c.Namespace, id, req.GetName())
		}
		have := pvc.Spec.Resources.Requests.Storage().Value()
		if have < size || (limit > 0 && have > limit) {
			return nil, status.Errorf(codes.AlreadyExists, "volume %q exists with %d bytes", req.GetName(), have)
		}
		return &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: id, CapacityBytes: have}}, nil
	case !apierrors.IsNotFound(err):
		return nil, status.Errorf(codes.Internal, "get PVC %s: %v", id, err)
	}
	block := corev1.PersistentVolumeBlock
	pvc = corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: id, Namespace: c.Namespace,
			Labels:      map[string]string{LabelCluster: c.Cluster, "app.kubernetes.io/managed-by": DriverName},
			Annotations: map[string]string{AnnotationVolumeName: req.GetName()},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{accessMode},
			VolumeMode:       &block,
			StorageClassName: storageClass,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: *resource.NewQuantity(size, resource.BinarySI),
			}},
		},
	}
	if err := c.Client.Create(ctx, &pvc); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, status.Errorf(codes.Aborted, "PVC %s is being created", id)
		}
		return nil, status.Errorf(codes.Internal, "create PVC %s: %v", id, err)
	}
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: id, CapacityBytes: size}}, nil
}

// owns: the PVC was created by this driver for this tenant cluster. Every call
// that takes a volume id checks it, so a tenant PV naming some other claim in
// the namespace (a guest's root disk) is never attached or deleted.
func (c *ControllerServer) owns(pvc *corev1.PersistentVolumeClaim) bool {
	return pvc.Labels[LabelCluster] == c.Cluster && pvc.Annotations[AnnotationVolumeName] != ""
}

// volume returns the driver's PVC behind a volume id: NotFound if there is
// none (or it is not the driver's).
func (c *ControllerServer) volume(ctx context.Context, id string) (*corev1.PersistentVolumeClaim, error) {
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is required")
	}
	var pvc corev1.PersistentVolumeClaim
	if err := c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: id}, &pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %q not found", id)
		}
		return nil, status.Errorf(codes.Internal, "get PVC %s: %v", id, err)
	}
	if !c.owns(&pvc) {
		return nil, status.Errorf(codes.NotFound, "volume %q not found (PVC %s was not created by %s for cluster %s)", id, id, DriverName, c.Cluster)
	}
	return &pvc, nil
}

func (c *ControllerServer) attachments(ctx context.Context, volume string) ([]swiftv1alpha1.SwiftVolumeAttachment, error) {
	var list swiftv1alpha1.SwiftVolumeAttachmentList
	if err := c.Client.List(ctx, &list, client.InNamespace(c.Namespace)); err != nil {
		return nil, status.Errorf(codes.Internal, "list SwiftVolumeAttachments: %v", err)
	}
	var out []swiftv1alpha1.SwiftVolumeAttachment
	for _, a := range list.Items {
		if a.Spec.PVCRef.Name == volume {
			out = append(out, a)
		}
	}
	return out, nil
}

func (c *ControllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	pvc, err := c.volume(ctx, req.GetVolumeId())
	if status.Code(err) == codes.NotFound && req.GetVolumeId() != "" {
		return &csi.DeleteVolumeResponse{}, nil // gone, or never ours: nothing to delete
	}
	if err != nil {
		return nil, err
	}
	atts, err := c.attachments(ctx, pvc.Name)
	if err != nil {
		return nil, err
	}
	if len(atts) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "volume %q is still attached to SwiftGuest %s", pvc.Name, atts[0].Spec.GuestRef.Name)
	}
	if err := c.Client.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID}); err != nil && !apierrors.IsNotFound(err) {
		return nil, status.Errorf(codes.Internal, "delete PVC %s: %v", pvc.Name, err)
	}
	return &csi.DeleteVolumeResponse{}, nil
}

func (c *ControllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if _, err := c.volume(ctx, req.GetVolumeId()); err != nil {
		return nil, err
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities are required")
	}
	if err := checkCapabilities(req.GetVolumeCapabilities()); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: status.Convert(err).Message()}, nil
	}
	return &csi.ValidateVolumeCapabilitiesResponse{Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
		VolumeCapabilities: req.GetVolumeCapabilities(),
		Parameters:         req.GetParameters(),
	}}, nil
}

func (c *ControllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if req.GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "node id is required")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume capability is required")
	}
	if err := checkCapabilities([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	pvc, err := c.volume(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	guestName, err := c.Guests.Guest(ctx, req.GetNodeId())
	if err != nil {
		var unknown *errNodeUnknown
		if errors.As(err, &unknown) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	var guest swiftv1alpha1.SwiftGuest
	if err := c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: guestName}, &guest); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "node %q: SwiftGuest %s/%s not found", req.GetNodeId(), c.Namespace, guestName)
		}
		return nil, status.Errorf(codes.Internal, "get SwiftGuest %s: %v", guestName, err)
	}

	name := attachmentName(pvc.Name, guestName)
	atts, err := c.attachments(ctx, pvc.Name)
	if err != nil {
		return nil, err
	}
	var sva *swiftv1alpha1.SwiftVolumeAttachment
	for i := range atts {
		if atts[i].Name == name {
			sva = &atts[i]
			continue
		}
		return nil, status.Errorf(codes.FailedPrecondition, "volume %q is published to another node (SwiftGuest %s)", pvc.Name, atts[i].Spec.GuestRef.Name)
	}
	if sva == nil {
		if err := c.checkGuestCapacity(ctx, guestName); err != nil {
			return nil, err
		}
		sva = &swiftv1alpha1.SwiftVolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: c.Namespace,
				Labels:      map[string]string{LabelCluster: c.Cluster, LabelVolume: pvc.Name, "app.kubernetes.io/managed-by": DriverName},
				Annotations: map[string]string{AnnotationNodeID: req.GetNodeId()},
			},
			Spec: swiftv1alpha1.SwiftVolumeAttachmentSpec{
				GuestRef: corev1.LocalObjectReference{Name: guestName},
				PVCRef:   corev1.LocalObjectReference{Name: pvc.Name},
				ReadOnly: req.GetReadonly(),
			},
		}
		if err := c.Client.Create(ctx, sva); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, status.Errorf(codes.Internal, "create SwiftVolumeAttachment %s: %v", name, err)
		}
	} else if sva.Spec.ReadOnly != req.GetReadonly() {
		return nil, status.Errorf(codes.AlreadyExists, "volume %q is published to node %q with readonly=%t", pvc.Name, req.GetNodeId(), sva.Spec.ReadOnly)
	}

	wait, poll := c.wait()
	deadline := time.Now().Add(wait)
	for {
		var cur swiftv1alpha1.SwiftVolumeAttachment
		if err := c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: name}, &cur); err != nil && !apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.Internal, "get SwiftVolumeAttachment %s: %v", name, err)
		} else if err == nil {
			switch {
			case !cur.DeletionTimestamp.IsZero():
				return nil, status.Errorf(codes.Unavailable, "volume %q is still being detached from node %q", pvc.Name, req.GetNodeId())
			case cur.Status.Phase == swiftv1alpha1.VolumeAttachmentAttached && cur.Status.Serial != "":
				return &csi.ControllerPublishVolumeResponse{PublishContext: map[string]string{PublishContextSerial: cur.Status.Serial}}, nil
			case cur.Status.Phase == swiftv1alpha1.VolumeAttachmentFailed:
				return nil, status.Errorf(codes.FailedPrecondition, "attaching volume %q to SwiftGuest %s failed: %s", pvc.Name, guestName, readyMessage(&cur))
			}
			if time.Now().After(deadline) {
				return nil, status.Errorf(codes.Unavailable, "volume %q is %s on SwiftGuest %s: %s", pvc.Name, phaseOf(&cur), guestName, readyMessage(&cur))
			}
		}
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(poll):
		}
	}
}

func (c *ControllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is required")
	}
	atts, err := c.attachments(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	var mine []swiftv1alpha1.SwiftVolumeAttachment
	for _, a := range atts {
		// Only attachments this driver made for this cluster.
		if a.Labels[LabelCluster] != c.Cluster || a.Labels[LabelVolume] != req.GetVolumeId() {
			continue
		}
		if req.GetNodeId() == "" || a.Annotations[AnnotationNodeID] == req.GetNodeId() {
			mine = append(mine, a)
		}
	}
	for i := range mine {
		if mine[i].DeletionTimestamp.IsZero() {
			if err := c.Client.Delete(ctx, &mine[i]); err != nil && !apierrors.IsNotFound(err) {
				return nil, status.Errorf(codes.Internal, "delete SwiftVolumeAttachment %s: %v", mine[i].Name, err)
			}
		}
	}
	wait, poll := c.wait()
	deadline := time.Now().Add(wait)
	for _, a := range mine {
		for {
			var cur swiftv1alpha1.SwiftVolumeAttachment
			err := c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: a.Name}, &cur)
			if apierrors.IsNotFound(err) {
				break
			}
			if err != nil {
				return nil, status.Errorf(codes.Internal, "get SwiftVolumeAttachment %s: %v", a.Name, err)
			}
			if time.Now().After(deadline) {
				return nil, status.Errorf(codes.Unavailable, "volume %q is still detaching from SwiftGuest %s: %s", req.GetVolumeId(), cur.Spec.GuestRef.Name, readyMessage(&cur))
			}
			select {
			case <-ctx.Done():
				return nil, status.FromContextError(ctx.Err()).Err()
			case <-time.After(poll):
			}
		}
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// checkGuestCapacity refuses a new attachment on a guest that already has
// MaxVolumesPerNode, the cap the admission webhook enforces, so the attacher
// gets ResourceExhausted rather than a refused create.
func (c *ControllerServer) checkGuestCapacity(ctx context.Context, guest string) error {
	var list swiftv1alpha1.SwiftVolumeAttachmentList
	if err := c.Client.List(ctx, &list, client.InNamespace(c.Namespace)); err != nil {
		return status.Errorf(codes.Internal, "list SwiftVolumeAttachments: %v", err)
	}
	n := 0
	for _, a := range list.Items {
		if a.Spec.GuestRef.Name == guest {
			n++
		}
	}
	if n >= MaxVolumesPerNode {
		return status.Errorf(codes.ResourceExhausted, "SwiftGuest %s already has %d hot-plugged volumes, the most it can hold", guest, n)
	}
	return nil
}

func phaseOf(sva *swiftv1alpha1.SwiftVolumeAttachment) string {
	if sva.Status.Phase == "" {
		return string(swiftv1alpha1.VolumeAttachmentPending)
	}
	return string(sva.Status.Phase)
}

func readyMessage(sva *swiftv1alpha1.SwiftVolumeAttachment) string {
	for _, cond := range sva.Status.Conditions {
		if cond.Type == swiftv1alpha1.VolumeAttachmentConditionReady {
			return fmt.Sprintf("%s: %s", cond.Reason, cond.Message)
		}
	}
	return "waiting for the attachment controller"
}
