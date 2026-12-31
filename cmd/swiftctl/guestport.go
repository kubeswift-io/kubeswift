package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/cli"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
	"github.com/kubeswift-io/kubeswift/internal/subresources"
)

// The subresources API (subresources.kubeswift.io) opens a guest's console and
// ports, its debug report, and commands in a sandbox through the API server,
// authorized on the SwiftGuest or SwiftSandbox; no pod exec into the
// privileged launcher. Where the cluster does not serve it, swiftctl falls back
// to pod exec.

var portForwardAddress string

var portForwardCmd = &cobra.Command{
	Use:          "port-forward [guest-name] [LOCAL_PORT:]REMOTE_PORT",
	Short:        "Forward a local port to a port of the guest VM",
	SilenceUsage: true,
	Long: `Listen on a local port and forward each connection to a port of the guest,
through the API server. Needs get swiftguests/portforward in
subresources.kubeswift.io; on a cluster that does not serve it, falls back to
pod exec into the launcher (create pods/exec).`,
	Example: `  swiftctl port-forward my-guest 8080:80
  swiftctl port-forward my-guest 2222:22 --address 127.0.0.1`,
	Args: cobra.ExactArgs(2),
	RunE: runPortForward,
}

var proxyCmd = &cobra.Command{
	Use:          "proxy [guest-name] [port]",
	Short:        "Connect stdin/stdout to a port of the guest VM (for ssh ProxyCommand)",
	SilenceUsage: true,
	Long: `Connect stdin and stdout to a TCP port of the guest, through the API server.
Needs get swiftguests/portforward in subresources.kubeswift.io; on a cluster
that does not serve it, falls back to pod exec into the launcher (create
pods/exec). Made for OpenSSH, and what "swiftctl ssh" runs:

  ssh -o ProxyCommand='swiftctl -n NS proxy GUEST 22' -o HostKeyAlias=GUEST.NS.swiftguest USER@GUEST`,
	Args: cobra.ExactArgs(2),
	RunE: runProxy,
}

func init() {
	portForwardCmd.Flags().StringVar(&portForwardAddress, "address", "127.0.0.1", "Local address to listen on")
	addPodExecFlag(portForwardCmd)
	addPodExecFlag(proxyCmd)
	rootCmd.AddCommand(portForwardCmd)
	rootCmd.AddCommand(proxyCmd)
}

func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return p, nil
}

// subresourcesConfig returns the REST config when the cluster serves the
// subresource, or nil when it does not.
func subresourcesConfig(resource string) (*rest.Config, error) {
	cfg, err := kubeConfig.ToRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	ok, err := subresources.Serves(cfg, resource)
	if err != nil {
		return nil, fmt.Errorf("discover %s: %w", subresources.Group, err)
	}
	if !ok {
		return nil, nil
	}
	return cfg, nil
}

// apiOrPodExec opens resource with viaAPI, and with podExec where the cluster
// does not serve it or the user cannot use it: sandbox exec and debug used pod
// exec only before v0.36, so a user who holds pods/exec and not the
// subresource, or whose controller-manager is down, keeps them. An answer
// about the guest or sandbox itself is final.
func apiOrPodExec(config func(string) (*rest.Config, error), resource string, viaAPI func(*rest.Config) error, podExec func() error) error {
	cfg, apiErr := config(resource)
	if apiErr == nil && cfg != nil {
		if apiErr = viaAPI(cfg); apiErr == nil || !subresources.Unusable(apiErr) {
			return apiErr
		}
	}
	err := podExec()
	if err != nil && apiErr != nil {
		return fmt.Errorf("%w; pod exec into the launcher failed too: %v", apiErr, err)
	}
	return err
}

// viaPodExec is --pod-exec: carry the connection over pod exec even when the
// subresources API is served.
var viaPodExec bool

func addPodExecFlag(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&viaPodExec, "pod-exec", false,
		"Connect by pod exec into the launcher even when the cluster serves subresources.kubeswift.io")
}

// portStream connects in and out to one TCP port of the guest until either
// side ends.
type portStream func(ctx context.Context, in io.Reader, out io.Writer) error

// guestPort returns how to reach a port of the guest: the subresources API
// when the cluster serves it, else pod exec.
func guestPort(ctx context.Context, ns, guest string, port int) (portStream, error) {
	if !viaPodExec {
		cfg, err := subresourcesConfig("swiftguests/portforward")
		if err != nil {
			return nil, err
		}
		if cfg != nil {
			return func(ctx context.Context, in io.Reader, out io.Writer) error {
				conn, err := subresources.Dial(ctx, cfg, ns, guest, "swiftguests/portforward", url.Values{"port": {strconv.Itoa(port)}})
				if err != nil {
					return err
				}
				defer conn.Close()
				return portError(ns, guest, port, pipeUntil(ctx, conn, in, out))
			}, nil
		}
	}

	cfg, err := kubeConfig.ToRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create clientset: %w", err)
	}
	resolver := &cli.GuestResolver{Client: c}
	// Resolved on each connection: a port-forward outlives a guest restart
	// or migration, which changes the launcher pod.
	return func(ctx context.Context, in io.Reader, out io.Writer) error {
		g, err := resolver.ResolveGuest(ctx, ns, guest)
		if err != nil {
			return err
		}
		if g.Status.Phase != swiftv1alpha1.SwiftGuestPhaseRunning {
			return fmt.Errorf("guest %s/%s is not Running (phase: %s)", ns, guest, g.Status.Phase)
		}
		ip, err := subresources.GuestIP(g)
		if err != nil {
			return err
		}
		pod, err := resolver.ResolvePod(ctx, g)
		if err != nil {
			return err
		}
		return portError(ns, guest, port, execPortBridge(ctx, cfg, clientset, pod, subresources.PortBridge(ip, port), in, out))
	}, nil
}

// portError says which port of which guest a connection failed on.
func portError(ns, guest string, port int, err error) error {
	if err == nil {
		return nil
	}
	if strings.EqualFold(err.Error(), "connection refused") {
		return fmt.Errorf("connection to TCP port %d on SwiftGuest %s/%s was refused (is the service running in the guest, on that port?)", port, ns, guest)
	}
	return fmt.Errorf("connection to TCP port %d on SwiftGuest %s/%s failed: %w", port, ns, guest, err)
}

// execPortBridge runs the port bridge in the launcher with in and out as its
// stdio. No TTY: the stream is binary, and the end of in must reach socat.
func execPortBridge(ctx context.Context, cfg *rest.Config, clientset kubernetes.Interface, pod *corev1.Pod, bridge string, in io.Reader, out io.Writer) error {
	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: cli.LauncherContainer,
			Command:   []string{"sh", "-c", bridge},
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
		}, clientgoscheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("create executor: %w", err)
	}
	var stderr subresources.BridgeStderr
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: in, Stdout: out, Stderr: &stderr})
	if ctx.Err() != nil {
		return nil
	}
	return stderr.Explain(err)
}

// pipeUntil pipes until either end finishes or ctx ends.
func pipeUntil(ctx context.Context, conn *websocket.Conn, in io.Reader, out io.Writer) error {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	err := subresources.Pipe(conn, in, out)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func runProxy(cmd *cobra.Command, args []string) error {
	port, err := parsePort(args[1])
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	stream, err := guestPort(ctx, getNamespace(), args[0], port)
	if err == nil {
		err = stream(ctx, os.Stdin, os.Stdout)
	}
	// "swiftctl ssh" reports the failure itself, after ssh's own output.
	if path := os.Getenv(proxyErrorFileEnv); err != nil && path != "" {
		if werr := os.WriteFile(path, []byte(err.Error()), 0o600); werr == nil {
			os.Exit(1)
		}
	}
	return err
}

func runPortForward(cmd *cobra.Command, args []string) error {
	guest := args[0]
	local, remote, found := strings.Cut(args[1], ":")
	if !found {
		local, remote = args[1], args[1]
	}
	remotePort, err := parsePort(remote)
	if err != nil {
		return err
	}
	if _, err := parsePort(local); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ns := getNamespace()
	stream, err := guestPort(ctx, ns, guest, remotePort)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(portForwardAddress, local))
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	fmt.Fprintf(os.Stderr, "Forwarding from %s -> %s/%s:%d\n", ln.Addr(), ns, guest, remotePort)
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func(c net.Conn) {
			defer c.Close()
			if err := stream(ctx, c, c); err != nil {
				fmt.Fprintln(os.Stderr, "Error:", err)
			}
		}(c)
	}
}
