package csi

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
)

// TestSanity runs the CSI conformance suite (csi-sanity) against the
// controller and node plugins in one process: the infrastructure namespace is
// a fake client with a stand-in attachment controller, mounts are faked, and
// an attached disk shows up as a /dev/disk/by-id style link.
func TestSanity(t *testing.T) {
	f := newFakeInfra(t, guestObj("worker-1"))
	dir, err := os.MkdirTemp("", "ks-csi")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	endpoint := filepath.Join(dir, "csi.sock")

	ctrl := f.controller()
	node := &NodeServer{NodeID: "worker-1", Mounter: newFakeMounter(), DevDir: f.devDir, Wait: 1, Poll: 1}
	sctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = Serve(sctx, endpoint, &IdentityServer{Version: "test", Controller: true}, ctrl, node) }()

	cfg := sanity.NewTestConfig()
	cfg.Address = endpoint
	cfg.TargetPath = filepath.Join(dir, "target")
	cfg.StagingPath = filepath.Join(dir, "staging")
	cfg.TestVolumeSize = 1 << 30
	cfg.IdempotentCount = 2
	cfg.TestNodeVolumeAttachLimit = true
	sanity.Test(t, cfg)
}
