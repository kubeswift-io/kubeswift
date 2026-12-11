// Command kubeswift-csi is the KubeSwift tenant CSI driver, csi.kubeswift.io
// (internal/csi). One binary, two modes:
//
//	--mode=controller  in the infrastructure cluster, in the namespace of the
//	                   tenant cluster's SwiftGuests, beside the CSI provisioner
//	                   and attacher sidecars (which talk to the tenant API)
//	--mode=node        in the tenant cluster, as a DaemonSet
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	mount "k8s.io/mount-utils"
	utilexec "k8s.io/utils/exec"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/kubeswift-io/kubeswift/internal/csi"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
	"github.com/kubeswift-io/kubeswift/internal/version"
)

func main() {
	var (
		mode      = flag.String("mode", "", "controller or node")
		endpoint  = flag.String("endpoint", "unix:///csi/csi.sock", "CSI endpoint (unix socket)")
		nodeID    = flag.String("node-id", os.Getenv("NODE_NAME"), "node mode: this node's name (downward API)")
		namespace = flag.String("namespace", os.Getenv("POD_NAMESPACE"), "controller mode: namespace of the tenant cluster's SwiftGuests")
		cluster   = flag.String("cluster", "", "controller mode: the tenant cluster's name (prefix and label of the PVCs the driver creates)")
		tenantKC  = flag.String("tenant-kubeconfig", "", "controller mode: the tenant cluster's kubeconfig, used to read a node's providerID "+
			"(kubeswift://<namespace>/<guest>). Without it, a node's name is taken as its SwiftGuest's name")
	)
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("kubeswift-csi")

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ctx = ctrl.LoggerInto(ctx, log)

	if err := run(ctx, *mode, *endpoint, *nodeID, *namespace, *cluster, *tenantKC); err != nil {
		log.Error(err, "exiting")
		os.Exit(1)
	}
}

func run(ctx context.Context, mode, endpoint, nodeID, namespace, cluster, tenantKC string) error {
	id := &csi.IdentityServer{Version: version.Version}
	switch mode {
	case "controller":
		if namespace == "" || cluster == "" {
			return fmt.Errorf("--namespace (or POD_NAMESPACE) and --cluster are required in controller mode")
		}
		cfg, err := ctrl.GetConfig()
		if err != nil {
			return fmt.Errorf("infrastructure cluster config: %w", err)
		}
		// Uncached: every call reads current state, and the driver needs no
		// list/watch beyond its own namespace.
		c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		if err != nil {
			return err
		}
		var guests csi.GuestResolver = csi.NodeNameResolver{}
		if tenantKC != "" {
			tcfg, err := clientcmd.BuildConfigFromFlags("", tenantKC)
			if err != nil {
				return fmt.Errorf("tenant kubeconfig: %w", err)
			}
			tc, err := kubernetes.NewForConfig(tcfg)
			if err != nil {
				return err
			}
			guests = &csi.TenantResolver{Tenant: tc, Namespace: namespace}
		}
		id.Controller = true
		return csi.Serve(ctx, endpoint, id, &csi.ControllerServer{
			Client: client.NewNamespacedClient(c, namespace), Namespace: namespace, Cluster: cluster, Guests: guests,
		}, nil)
	case "node":
		if nodeID == "" {
			return fmt.Errorf("--node-id (or NODE_NAME) is required in node mode")
		}
		return csi.Serve(ctx, endpoint, id, nil, &csi.NodeServer{
			NodeID:  nodeID,
			Mounter: &mount.SafeFormatAndMount{Interface: mount.New(""), Exec: utilexec.New()},
		})
	default:
		return fmt.Errorf("--mode must be controller or node, got %q", mode)
	}
}
