package csi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

func nodeWithDisk(t *testing.T, serial string) (*NodeServer, *fakeMounter, string) {
	t.Helper()
	dir := t.TempDir()
	disk := filepath.Join(dir, "vdc")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(disk, filepath.Join(dir, "virtio-"+serial)); err != nil {
		t.Fatal(err)
	}
	m := newFakeMounter()
	return &NodeServer{NodeID: "worker-1", Mounter: m, DevDir: dir, Wait: 1, Poll: 1}, m, disk
}

func TestNodeStageAndPublishMount(t *testing.T) {
	n, m, disk := nodeWithDisk(t, "ks0123")
	stage := filepath.Join(t.TempDir(), "stage")
	target := filepath.Join(t.TempDir(), "target")
	pc := map[string]string{PublishContextSerial: "ks0123"}

	for i := 0; i < 2; i++ { // the second call finds it staged
		if _, err := n.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: stage, VolumeCapability: mountRWO, PublishContext: pc}); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.formatted) != 1 || m.formatted[0] != disk+":ext4" {
		t.Fatalf("formatted %v", m.formatted)
	}
	if _, err := n.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{VolumeId: "v", StagingTargetPath: stage, TargetPath: target, VolumeCapability: mountRWO, PublishContext: pc, Readonly: true}); err != nil {
		t.Fatal(err)
	}
	mps, _ := m.List()
	var bound bool
	for _, mp := range mps {
		// FakeMounter records a bind mount by the device under its source.
		if mp.Path == target && mp.Device == disk && len(mp.Opts) > 0 && mp.Opts[0] == "bind" {
			bound = true
			if len(mp.Opts) < 2 || mp.Opts[1] != "ro" {
				t.Errorf("readonly publish not ro: %v", mp.Opts)
			}
		}
	}
	if !bound {
		t.Fatalf("target not bound to staging: %+v", mps)
	}
	if _, err := n.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: "v", TargetPath: target}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: "v", StagingTargetPath: stage}); err != nil {
		t.Fatal(err)
	}
	if mps, _ := m.List(); len(mps) != 0 {
		t.Fatalf("mounts left: %+v", mps)
	}
}

func TestNodePublishBlock(t *testing.T) {
	n, m, disk := nodeWithDisk(t, "ks0123")
	pc := map[string]string{PublishContextSerial: "ks0123"}
	target := filepath.Join(t.TempDir(), "dev", "vol")
	if _, err := n.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: t.TempDir(), VolumeCapability: blockRWO, PublishContext: pc}); err != nil {
		t.Fatal(err)
	}
	if len(m.formatted) != 0 {
		t.Fatalf("a block volume must not be formatted")
	}
	if _, err := n.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{VolumeId: "v", TargetPath: target, VolumeCapability: blockRWO, PublishContext: pc}); err != nil {
		t.Fatal(err)
	}
	mps, _ := m.List()
	if len(mps) != 1 || mps[0].Path != target || mps[0].Device != disk {
		t.Fatalf("mounts %+v", mps)
	}
	if _, err := n.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: "v", TargetPath: target}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("block target file left: %v", err)
	}
}

func TestNodeDeviceErrors(t *testing.T) {
	n, _, _ := nodeWithDisk(t, "ks0123")
	stage := t.TempDir()
	_, err := n.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: stage, VolumeCapability: mountRWO,
		PublishContext: map[string]string{PublishContextSerial: "ksmissing"}})
	wantCode(t, err, codes.Unavailable)
	for _, bad := range []string{"", "../../etc", "a/b", "toolongtoolongtoolong1"} {
		_, err := n.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: stage, VolumeCapability: mountRWO,
			PublishContext: map[string]string{PublishContextSerial: bad}})
		wantCode(t, err, codes.InvalidArgument)
	}
}
