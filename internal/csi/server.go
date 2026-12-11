package csi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Serve serves the identity server and the given controller or node server
// on a unix endpoint (unix:///path or a bare path) until ctx is done.
func Serve(ctx context.Context, endpoint string, id *IdentityServer, ctrl csi.ControllerServer, node csi.NodeServer) error {
	path := endpoint
	if u, err := url.Parse(endpoint); err == nil && u.Scheme == "unix" {
		path = u.Path
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", path, err)
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", path, err)
	}
	log := logf.FromContext(ctx)
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		resp, err := h(ctx, req)
		if err != nil {
			log.Info("csi call failed", "method", info.FullMethod, "code", status.Code(err).String(), "error", status.Convert(err).Message())
		} else {
			log.V(1).Info("csi call", "method", info.FullMethod)
		}
		return resp, err
	}))
	csi.RegisterIdentityServer(srv, id)
	if ctrl != nil {
		csi.RegisterControllerServer(srv, ctrl)
	}
	if node != nil {
		csi.RegisterNodeServer(srv, node)
	}
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	log.Info("serving", "driver", DriverName, "endpoint", path, "controller", ctrl != nil, "node", node != nil)
	return srv.Serve(lis)
}
