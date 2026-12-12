package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

var (
	sshUser     string
	sshIdentity string
	sshPort     int
	sshOpts     []string
)

var sshCmd = &cobra.Command{
	Use:          "ssh [guest-name] [-- command...]",
	Short:        "SSH into the guest VM",
	SilenceUsage: true,
	Long: `SSH into the guest VM with your local ssh.

Runs ssh with "swiftctl proxy" as its ProxyCommand. Your keys, agent and
ssh_config stay on this machine, and ssh verifies the guest's host key against
known_hosts, under the name GUEST.NS.swiftguest. The connection goes through
the API server, so the guest needs no Service (see "swiftctl proxy --help").
The guest must be Running with status.network.primaryIP set.

With no trailing command, opens an interactive shell. Pass a command after "--"
to run it and return its output and exit code, like "ssh host <command>".`,
	Example: `  swiftctl ssh sample
  swiftctl ssh -u ubuntu -i ~/.ssh/mykey sample
  swiftctl ssh -p 2222 --ssh-opt=-A sample
  swiftctl ssh sample -- 'uptime; cat /tmp/counter'`,
	Args: cobra.MinimumNArgs(1),
	RunE: runSSH,
}

func init() {
	sshCmd.Flags().StringVarP(&sshUser, "user", "u", "kubeswift", "SSH username")
	sshCmd.Flags().StringVarP(&sshIdentity, "identity", "i", "", "SSH private key to use (default: ssh's own choice, from your agent and ~/.ssh)")
	sshCmd.Flags().IntVarP(&sshPort, "port", "p", 22, "SSH port inside the guest")
	sshCmd.Flags().StringArrayVar(&sshOpts, "ssh-opt", nil, "Extra argument for ssh, repeatable (e.g. --ssh-opt=-A)")
	addPodExecFlag(sshCmd)
}

func expandPath(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home dir: %w", err)
	}
	return filepath.Join(home, p[1:]), nil
}

// sshInvocation is one run of the local ssh client.
type sshInvocation struct {
	self                string // this swiftctl, run by ssh as the ProxyCommand
	kubeconfig, context string
	podExec             bool
	namespace, guest    string
	port                int
	user, identity      string
	extra, remote       []string
}

// args builds the ssh arguments.
func (s sshInvocation) args() []string {
	proxy := []string{proxyQuote(s.self)}
	if s.kubeconfig != "" {
		proxy = append(proxy, "--kubeconfig", proxyQuote(s.kubeconfig))
	}
	if s.context != "" {
		proxy = append(proxy, "--context", proxyQuote(s.context))
	}
	proxy = append(proxy, "-n", proxyQuote(s.namespace), "proxy")
	if s.podExec {
		proxy = append(proxy, "--pod-exec")
	}
	port := strconv.Itoa(s.port)
	proxy = append(proxy, proxyQuote(s.guest), port)

	// ssh looks an alias up without the port, so a second sshd in the same
	// guest needs its own name; known_hosts writes it this way too.
	alias := s.guest + "." + s.namespace + ".swiftguest"
	if s.port != 22 {
		alias = "[" + alias + "]:" + port
	}
	args := []string{
		"-o", "ProxyCommand=" + strings.Join(proxy, " "),
		"-o", "HostKeyAlias=" + alias,
		"-p", port,
	}
	if s.identity != "" {
		args = append(args, "-i", s.identity)
	}
	args = append(args, s.extra...)
	args = append(args, s.user+"@"+s.guest)
	if len(s.remote) > 0 {
		args = append(args, "--")
		args = append(args, s.remote...)
	}
	return args
}

// proxyQuote quotes s for the shell that runs a ProxyCommand. ssh expands
// %-tokens in the command first, so a literal % is doubled.
func proxyQuote(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// proxyErrorFileEnv names the file "swiftctl proxy" writes its failure to when
// "swiftctl ssh" runs it. ssh follows a failed ProxyCommand with a line of its
// own ("Connection closed by UNKNOWN port 65535"), so the cause is printed
// after ssh has ended instead of above that line.
const proxyErrorFileEnv = "SWIFTCTL_PROXY_ERROR_FILE"

// sshFailed is ssh's exit status when the connection, not the remote command,
// failed.
const sshFailed = 255

func runSSH(_ *cobra.Command, args []string) error {
	if sshPort < 1 || sshPort > 65535 {
		return fmt.Errorf("invalid port %d", sshPort)
	}
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("swiftctl ssh runs the local OpenSSH client: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	identity, err := expandPath(sshIdentity)
	if err != nil {
		return err
	}
	c := exec.Command(ssh, sshInvocation{
		self:       self,
		kubeconfig: kubeConfig.Kubeconfig,
		context:    kubeConfig.Context,
		podExec:    viaPodExec,
		namespace:  getNamespace(),
		guest:      args[0],
		port:       sshPort,
		user:       sshUser,
		identity:   identity,
		extra:      sshOpts,
		remote:     args[1:],
	}.args()...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	code, err := runSSHClient(c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
	}
	os.Exit(code)
	return nil
}

// runSSHClient runs ssh and returns its exit status, and the tunnel's failure
// when that is what ended it.
func runSSHClient(c *exec.Cmd) (int, error) {
	f, err := os.CreateTemp("", "swiftctl-ssh-*")
	if err != nil {
		return 1, err
	}
	_ = f.Close()
	defer os.Remove(f.Name())
	c.Env = append(os.Environ(), proxyErrorFileEnv+"="+f.Name())

	err = c.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return 1, err
	}
	code := c.ProcessState.ExitCode()
	if code != sshFailed {
		return code, nil
	}
	if cause, rerr := os.ReadFile(f.Name()); rerr == nil && len(cause) > 0 {
		return code, errors.New(string(cause))
	}
	return code, nil
}
