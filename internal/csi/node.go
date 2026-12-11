package csi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
)

const (
	// DefaultDevDir is where udev links a virtio disk by its serial.
	DefaultDevDir = "/dev/disk/by-id"
	defaultFSType = "ext4"
	// stageWait bounds the wait for udev to link a disk just attached.
	stageWait = 60 * time.Second
)

// serialRE is the shape of a SwiftVolumeAttachment serial (and keeps a
// publish context from naming a path).
var serialRE = regexp.MustCompile(`^[A-Za-z0-9]{1,20}$`)

// Mounter is what the node plugin mounts with: a mount.SafeFormatAndMount.
type Mounter interface {
	mount.Interface
	FormatAndMount(source, target, fstype string, options []string) error
}

// NodeServer is the node plugin. It runs in the tenant, on every node, with
// no infrastructure credential.
type NodeServer struct {
	csi.UnimplementedNodeServer

	NodeID  string
	Mounter Mounter
	// DevDir overrides DefaultDevDir (tests).
	DevDir string
	// Wait and Poll override stageWait and pollEvery (tests).
	Wait, Poll time.Duration
}

func (n *NodeServer) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.NodeID, MaxVolumesPerNode: MaxVolumesPerNode}, nil
}

func (n *NodeServer) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{Capabilities: []*csi.NodeServiceCapability{{
		Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME}},
	}}}, nil
}

// device waits for the disk with the publish context's serial and returns
// its device path.
func (n *NodeServer) device(ctx context.Context, publish map[string]string) (string, error) {
	serial := publish[PublishContextSerial]
	if !serialRE.MatchString(serial) {
		return "", status.Errorf(codes.InvalidArgument, "publish context %q %q is not a disk serial", PublishContextSerial, serial)
	}
	dir := n.DevDir
	if dir == "" {
		dir = DefaultDevDir
	}
	link := filepath.Join(dir, "virtio-"+serial)
	wait, poll := stageWait, pollEvery
	if n.Wait > 0 {
		wait = n.Wait
	}
	if n.Poll > 0 {
		poll = n.Poll
	}
	deadline := time.Now().Add(wait)
	for {
		dev, err := filepath.EvalSymlinks(link)
		if err == nil {
			return dev, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", status.Errorf(codes.Internal, "resolve %s: %v", link, err)
		}
		if time.Now().After(deadline) {
			return "", status.Errorf(codes.Unavailable, "no disk with serial %s on this node (%s)", serial, link)
		}
		select {
		case <-ctx.Done():
			return "", status.FromContextError(ctx.Err()).Err()
		case <-time.After(poll):
		}
	}
}

func readOnly(c *csi.VolumeCapability) bool {
	return c.GetAccessMode().GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
}

func (n *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetStagingTargetPath() == "" || req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume id, staging target path and volume capability are required")
	}
	if err := checkCapabilities([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	dev, err := n.device(ctx, req.GetPublishContext())
	if err != nil {
		return nil, err
	}
	m := req.GetVolumeCapability().GetMount()
	if m == nil {
		return &csi.NodeStageVolumeResponse{}, nil // block: published straight from the device
	}
	target := req.GetStagingTargetPath()
	if err := os.MkdirAll(target, 0o750); err != nil {
		return nil, status.Errorf(codes.Internal, "create %s: %v", target, err)
	}
	notMnt, err := n.Mounter.IsLikelyNotMountPoint(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check %s: %v", target, err)
	}
	if !notMnt {
		return &csi.NodeStageVolumeResponse{}, nil
	}
	fs := m.GetFsType()
	if fs == "" {
		fs = defaultFSType
	}
	opts := append([]string{}, m.GetMountFlags()...)
	if readOnly(req.GetVolumeCapability()) {
		opts = append(opts, "ro")
	}
	// Formats a blank disk only: a disk with a filesystem is mounted as is.
	if err := n.Mounter.FormatAndMount(dev, target, fs, opts); err != nil {
		return nil, status.Errorf(codes.Internal, "format and mount %s (%s) at %s: %v", dev, fs, target, err)
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (n *NodeServer) NodeUnstageVolume(_ context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging target path are required")
	}
	if err := mount.CleanupMountPoint(req.GetStagingTargetPath(), n.Mounter, true); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount %s: %v", req.GetStagingTargetPath(), err)
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (n *NodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	target := req.GetTargetPath()
	if req.GetVolumeId() == "" || target == "" || req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume id, target path and volume capability are required")
	}
	if err := checkCapabilities([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	opts := []string{"bind"}
	if req.GetReadonly() || readOnly(req.GetVolumeCapability()) {
		opts = append(opts, "ro")
	}
	var source string
	if req.GetVolumeCapability().GetBlock() != nil {
		dev, err := n.device(ctx, req.GetPublishContext())
		if err != nil {
			return nil, err
		}
		source = dev
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return nil, status.Errorf(codes.Internal, "create %s: %v", filepath.Dir(target), err)
		}
		f, err := os.OpenFile(target, os.O_CREATE, 0o640)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "create %s: %v", target, err)
		}
		_ = f.Close()
	} else {
		if req.GetStagingTargetPath() == "" {
			return nil, status.Error(codes.FailedPrecondition, "staging target path is required for a mount volume")
		}
		source = req.GetStagingTargetPath()
		if err := os.MkdirAll(target, 0o750); err != nil {
			return nil, status.Errorf(codes.Internal, "create %s: %v", target, err)
		}
	}
	notMnt, err := n.Mounter.IsLikelyNotMountPoint(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check %s: %v", target, err)
	}
	if !notMnt {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	if err := n.Mounter.Mount(source, target, "", opts); err != nil {
		return nil, status.Errorf(codes.Internal, "bind %s at %s: %v", source, target, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (n *NodeServer) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and target path are required")
	}
	if err := mount.CleanupMountPoint(req.GetTargetPath(), n.Mounter, true); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount %s: %v", req.GetTargetPath(), err)
	}
	// A block target is a file, which CleanupMountPoint leaves.
	if err := os.Remove(req.GetTargetPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "remove %s: %v", req.GetTargetPath(), err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}
