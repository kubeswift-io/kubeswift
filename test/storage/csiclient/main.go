// Command csiclient makes one CSI call against a kubeswift-csi endpoint and
// prints the result. test/storage/tenant-csi.sh uses it on the host for the
// controller plugin and inside a guest for the node plugin, in the order a
// tenant's external-provisioner, external-attacher and kubelet would.
//
//	csiclient -endpoint unix:///tmp/c.sock create -name v1 -size 1073741824
//	csiclient -endpoint ... publish -volume ID -node guest-a          # prints the serial
//	csiclient -endpoint ... stage -volume ID -serial S -staging /mnt/s
//
// Publish and unpublish retry Unavailable and Aborted, as the attacher does.
// -expect CODE inverts the check: the call must fail with that gRPC code.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type params map[string]string

func (p params) String() string { return fmt.Sprint(map[string]string(p)) }
func (p params) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok {
		return fmt.Errorf("want key=value, got %q", s)
	}
	p[k] = v
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "csiclient:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	global := flag.NewFlagSet("csiclient", flag.ContinueOnError)
	endpoint := global.String("endpoint", "unix:///csi/csi.sock", "CSI endpoint")
	timeout := global.Duration("timeout", 3*time.Minute, "overall deadline, retries included")
	if err := global.Parse(args); err != nil {
		return err
	}
	if global.NArg() == 0 {
		return fmt.Errorf("no command")
	}
	cmd, rest := global.Arg(0), global.Args()[1:]

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	name := fs.String("name", "", "create: volume name")
	size := fs.Int64("size", 1<<30, "create: bytes")
	volume := fs.String("volume", "", "volume id")
	node := fs.String("node", "", "node id")
	serial := fs.String("serial", "", "publish context serial")
	staging := fs.String("staging", "", "staging target path")
	target := fs.String("target", "", "publish target path")
	fstype := fs.String("fs", "ext4", "filesystem type (mount access)")
	block := fs.Bool("block", false, "block access instead of mount")
	readonly := fs.Bool("readonly", false, "publish read-only")
	expect := fs.String("expect", "", "the call must fail with this gRPC code (e.g. FailedPrecondition)")
	p := params{}
	fs.Var(p, "param", "create: key=value StorageClass parameter (repeatable)")
	if err := fs.Parse(rest); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	conn, err := grpc.NewClient(*endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctrl, nodec := csi.NewControllerClient(conn), csi.NewNodeClient(conn)

	capability := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: *fstype}},
	}
	if *block {
		capability.AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
	}
	publishContext := map[string]string{"serial": *serial}

	var out string
	call := func() error {
		switch cmd {
		case "create":
			r, err := ctrl.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name: *name, CapacityRange: &csi.CapacityRange{RequiredBytes: *size},
				VolumeCapabilities: []*csi.VolumeCapability{capability}, Parameters: p,
			})
			if err == nil {
				out = r.GetVolume().GetVolumeId()
			}
			return err
		case "delete":
			_, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: *volume})
			return err
		case "publish":
			r, err := ctrl.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
				VolumeId: *volume, NodeId: *node, VolumeCapability: capability, Readonly: *readonly,
			})
			if err == nil {
				out = r.GetPublishContext()["serial"]
			}
			return err
		case "unpublish":
			_, err := ctrl.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: *volume, NodeId: *node})
			return err
		case "info":
			r, err := nodec.NodeGetInfo(ctx, &csi.NodeGetInfoRequest{})
			if err == nil {
				out = fmt.Sprintf("%s %d", r.GetNodeId(), r.GetMaxVolumesPerNode())
			}
			return err
		case "stage":
			_, err := nodec.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				VolumeId: *volume, StagingTargetPath: *staging, VolumeCapability: capability, PublishContext: publishContext,
			})
			return err
		case "unstage":
			_, err := nodec.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: *volume, StagingTargetPath: *staging})
			return err
		case "nodepublish":
			_, err := nodec.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
				VolumeId: *volume, StagingTargetPath: *staging, TargetPath: *target,
				VolumeCapability: capability, PublishContext: publishContext, Readonly: *readonly,
			})
			return err
		case "nodeunpublish":
			_, err := nodec.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: *volume, TargetPath: *target})
			return err
		}
		return fmt.Errorf("unknown command %q", cmd)
	}

	for {
		err = call()
		code := status.Code(err)
		retry := (code == codes.Unavailable || code == codes.Aborted) && *expect != code.String()
		if !retry || ctx.Err() != nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	switch {
	case *expect != "" && err == nil:
		return fmt.Errorf("%s succeeded, want %s", cmd, *expect)
	case *expect != "" && status.Code(err).String() != *expect:
		return fmt.Errorf("%s: got %v, want %s", cmd, err, *expect)
	case *expect != "":
		fmt.Println(status.Code(err).String())
		return nil
	case err != nil:
		return fmt.Errorf("%s: %w", cmd, err)
	}
	if out != "" {
		fmt.Println(out)
	}
	return nil
}
