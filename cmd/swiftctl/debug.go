package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubeswift-io/kubeswift/internal/cli"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
	"github.com/kubeswift-io/kubeswift/internal/subresources"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

var (
	debugShell bool
)

var debugCmd = &cobra.Command{
	Use:          "debug [guest-name]",
	Short:        "Troubleshoot guest VM (runtime dir, CH process, serial socket)",
	SilenceUsage: true,
	Long: `Run diagnostics on the launcher pod to troubleshoot VM issues.
Shows runtime directory contents, hypervisor process and args, serial socket status and
the runtime intent. Goes through the API server (subresources.kubeswift.io, get
swiftguests/debug); falls back to pod exec into the launcher (create pods/exec) where
that API cannot be used.

Use --shell to drop into an interactive shell in the launcher container. The launcher is
privileged, so that shell is root on the node: it always needs create pods/exec, and is
refused in a namespace labelled kubeswift.io/launcher-isolation=enforced.`,
	Example: `  swiftctl debug sample
  swiftctl debug sample --shell
  swiftctl -n myns debug my-guest`,
	Args: cobra.ExactArgs(1),
	RunE: runDebug,
}

func init() {
	debugCmd.Flags().BoolVar(&debugShell, "shell", false, "Drop into interactive shell in launcher container")
}

func runDebug(cmd *cobra.Command, args []string) error {
	guestName := args[0]
	ns := getNamespace()

	config, err := kubeConfig.ToRESTConfig()
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}

	c, err := client.New(config, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}

	resolver := &cli.GuestResolver{Client: c}
	ctx := context.Background()

	guest, err := resolver.ResolveGuest(ctx, ns, guestName)
	if err != nil {
		return err
	}

	pod, err := resolver.ResolvePod(ctx, guest)
	if err != nil {
		return err
	}

	guestID := cli.GuestID(ns, guestName)
	runtimeDir := "/var/lib/kubeswift/run/" + guestID
	serialSocket := runtimeDir + "/serial.sock"

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("create clientset: %w", err)
	}

	if debugShell {
		req := clientset.CoreV1().RESTClient().Post().
			Resource("pods").
			Namespace(pod.Namespace).
			Name(pod.Name).
			SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: cli.LauncherContainer,
				Command:   []string{"sh"},
				Stdin:     true,
				Stdout:    true,
				Stderr:    true,
				TTY:       true,
			}, clientgoscheme.ParameterCodec)

		exec, err := remotecommand.NewSPDYExecutor(config, "POST", req.URL())
		if err != nil {
			return fmt.Errorf("failed to exec: %w", err)
		}

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			cancel()
		}()

		fmt.Fprintf(os.Stderr, "=== Shell in launcher pod %s/%s (guest %s) ===\n", pod.Namespace, pod.Name, guestName)
		fmt.Fprintf(os.Stderr, "You are in the LAUNCHER container (host), not the VM. To connect to the VM, run: swiftctl console %s\n", guestName)
		fmt.Fprintf(os.Stderr, "Runtime dir: %s\n", runtimeDir)
		fmt.Fprintf(os.Stderr, "Serial socket: %s\n", serialSocket)
		fmt.Fprintf(os.Stderr, "To test VM serial manually: socat -,raw,echo=0 UNIX-CONNECT:%s\n", serialSocket)
		fmt.Fprintf(os.Stderr, "Use 'exit' to leave.\n\n")

		streamErr := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			Tty:    true,
		})
		if streamErr != nil && ctx.Err() == nil {
			return fmt.Errorf("shell failed: %w", streamErr)
		}
		return nil
	}

	// Run diagnostics
	fmt.Println("=== swiftctl debug:", guestName, "===")
	fmt.Println("Pod:", pod.Namespace+"/"+pod.Name)
	fmt.Println("Guest phase:", guest.Status.Phase)
	fmt.Println("Runtime dir:", runtimeDir)
	fmt.Println("Serial socket:", serialSocket)
	fmt.Println()

	err = apiOrPodExec(subresourcesConfig, "swiftguests/debug",
		func(cfg *rest.Config) error {
			conn, err := subresources.Dial(ctx, cfg, ns, guestName, "swiftguests/debug", nil)
			if err != nil {
				return err
			}
			defer conn.Close()
			return subresources.Pipe(conn, strings.NewReader(""), os.Stdout)
		},
		func() error {
			req := clientset.CoreV1().RESTClient().Post().
				Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("exec").
				VersionedParams(&corev1.PodExecOptions{
					Container: cli.LauncherContainer,
					Command:   subresources.DebugCommand(ns, guestName),
					Stdout:    true,
					Stderr:    true,
				}, clientgoscheme.ParameterCodec)
			exec, err := remotecommand.NewSPDYExecutor(config, "POST", req.URL())
			if err != nil {
				return err
			}
			return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: os.Stdout, Stderr: os.Stderr})
		})
	if err != nil {
		return fmt.Errorf("debug: %w", err)
	}
	fmt.Println()

	fmt.Println("=== End debug ===")
	fmt.Println("Tip: Use 'swiftctl debug", guestName, "--shell' to get an interactive shell.")

	return nil
}
