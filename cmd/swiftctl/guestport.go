package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"

	"github.com/kubeswift-io/kubeswift/internal/subresources"
)

// The subresources API (subresources.kubeswift.io) opens a guest's console
// and ports through the API server, authorized on the SwiftGuest; no pod exec
// into the privileged launcher. console and ssh use it when the cluster
// serves it, and fall back to pod exec otherwise.

var portForwardAddress string

var portForwardCmd = &cobra.Command{
	Use:          "port-forward [guest-name] [LOCAL_PORT:]REMOTE_PORT",
	Short:        "Forward a local port to a port of the guest VM",
	SilenceUsage: true,
	Long: `Listen on a local port and forward each connection to a port of the guest,
through the API server (subresources.kubeswift.io; needs get swiftguests/portforward
in that group). No pod exec into the launcher.`,
	Example: `  swiftctl port-forward my-guest 8080:80
  swiftctl port-forward my-guest 2222:22 --address 127.0.0.1`,
	Args: cobra.ExactArgs(2),
	RunE: runPortForward,
}

var proxyCmd = &cobra.Command{
	Use:          "proxy [guest-name] [port]",
	Short:        "Connect stdin/stdout to a port of the guest VM (for ssh ProxyCommand)",
	SilenceUsage: true,
	Long: `Connect stdin and stdout to a TCP port of the guest, through the API server
(subresources.kubeswift.io). Made for OpenSSH:

  ssh -o ProxyCommand='swiftctl -n NS proxy GUEST 22' -o HostKeyAlias=GUEST.NS.swiftguest USER@GUEST`,
	Args: cobra.ExactArgs(2),
	RunE: runProxy,
}

func init() {
	portForwardCmd.Flags().StringVar(&portForwardAddress, "address", "127.0.0.1", "Local address to listen on")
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
// subresources API, or nil when it does not.
func subresourcesConfig() (*rest.Config, error) {
	cfg, err := kubeConfig.ToRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	ok, err := subresources.Available(cfg)
	if err != nil {
		return nil, fmt.Errorf("discover %s: %w", subresources.Group, err)
	}
	if !ok {
		return nil, nil
	}
	return cfg, nil
}

func requireSubresources() (*rest.Config, error) {
	cfg, err := subresourcesConfig()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, fmt.Errorf("this cluster does not serve %s/%s (chart values webhook.enabled and subresources.enabled)",
			subresources.Group, subresources.Version)
	}
	return cfg, nil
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
	cfg, err := requireSubresources()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	conn, err := subresources.Dial(ctx, cfg, getNamespace(), args[0], "portforward", url.Values{"port": {strconv.Itoa(port)}})
	if err != nil {
		return err
	}
	defer conn.Close()
	return pipeUntil(ctx, conn, os.Stdin, os.Stdout)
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
	cfg, err := requireSubresources()
	if err != nil {
		return err
	}
	ns := getNamespace()
	ln, err := net.Listen("tcp", net.JoinHostPort(portForwardAddress, local))
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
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
			conn, err := subresources.Dial(ctx, cfg, ns, guest, "portforward", url.Values{"port": {strconv.Itoa(remotePort)}})
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error:", err)
				return
			}
			defer conn.Close()
			if err := pipeUntil(ctx, conn, c, c); err != nil {
				fmt.Fprintln(os.Stderr, "Error:", err)
			}
		}(c)
	}
}

// sshViaProxy runs the local OpenSSH client with this swiftctl as its
// ProxyCommand: the key, agent, known_hosts and every ssh option stay on this
// machine. The host key is recorded under GUEST.NS.swiftguest.
func sshViaProxy(guest, user, identity string, identitySet bool, extra, remoteArgs []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	proxy := []string{shellQuote(self)}
	if kubeConfig.Kubeconfig != "" {
		proxy = append(proxy, "--kubeconfig", shellQuote(kubeConfig.Kubeconfig))
	}
	if kubeConfig.Context != "" {
		proxy = append(proxy, "--context", shellQuote(kubeConfig.Context))
	}
	ns := getNamespace()
	proxy = append(proxy, "-n", shellQuote(ns), "proxy", shellQuote(guest), "22")
	sshArgs := []string{
		"-o", "ProxyCommand=" + strings.Join(proxy, " "),
		"-o", "HostKeyAlias=" + guest + "." + ns + ".swiftguest",
	}
	if identitySet {
		sshArgs = append(sshArgs, "-i", identity)
	}
	sshArgs = append(sshArgs, extra...)
	sshArgs = append(sshArgs, user+"@"+guest)
	if len(remoteArgs) > 0 {
		sshArgs = append(sshArgs, "--")
		sshArgs = append(sshArgs, remoteArgs...)
	}
	c := exec.Command("ssh", sshArgs...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		os.Exit(ee.ExitCode())
	}
	return err
}

// shellQuote quotes s for the sh -c that runs a ProxyCommand.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
