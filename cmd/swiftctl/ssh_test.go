package main

import (
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeswift-io/kubeswift/internal/subresources"
)

func TestSSHInvocationArgs(t *testing.T) {
	got := sshInvocation{self: "/usr/bin/swiftctl", namespace: "ns1", guest: "g1", port: 22, user: "kubeswift"}.args()
	want := []string{
		"-o", "ProxyCommand='/usr/bin/swiftctl' -n 'ns1' proxy 'g1' 22",
		"-o", "HostKeyAlias=g1.ns1.swiftguest",
		"-p", "22",
		"kubeswift@g1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("default args\n got %q\nwant %q", got, want)
	}

	got = sshInvocation{
		self: "/opt/my tools/swiftctl", kubeconfig: "/k%h/it's", context: "dev", podExec: true,
		namespace: "ns1", guest: "g1", port: 2222, user: "ubuntu", identity: "/id",
		extra: []string{"-A"}, remote: []string{"uptime", "-p"},
	}.args()
	want = []string{
		"-o", `ProxyCommand='/opt/my tools/swiftctl' --kubeconfig '/k%%h/it'\''s' --context 'dev' -n 'ns1' proxy --pod-exec 'g1' 2222`,
		"-o", "HostKeyAlias=[g1.ns1.swiftguest]:2222",
		"-p", "2222",
		"-i", "/id", "-A", "ubuntu@g1", "--", "uptime", "-p",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("full args\n got %q\nwant %q", got, want)
	}
}

// The local ssh must never be told to skip host-key verification.
func TestSSHInvocationKeepsHostKeyChecking(t *testing.T) {
	s := strings.Join(sshInvocation{self: "x", namespace: "n", guest: "g", port: 22, user: "u"}.args(), " ")
	for _, bad := range []string{"StrictHostKeyChecking", "UserKnownHostsFile"} {
		if strings.Contains(s, bad) {
			t.Errorf("args set %s: %s", bad, s)
		}
	}
}

// OpenSSH itself must accept the arguments and resolve them as intended.
func TestSSHInvocationParsedByOpenSSH(t *testing.T) {
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	args := sshInvocation{self: "/bin/swiftctl", namespace: "n", guest: "g", port: 2222, user: "u"}.args()
	out, err := exec.Command(ssh, append([]string{"-G", "-F", "/dev/null"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G: %v\n%s", err, out)
	}
	for _, want := range []string{"port 2222\n", "user u\n", "hostkeyalias [g.n.swiftguest]:2222\n",
		"proxycommand '/bin/swiftctl' -n 'n' proxy 'g' 2222\n"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("ssh -G lacks %q:\n%s", want, out)
		}
	}
}

func TestExpandPath(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	for in, want := range map[string]string{"": "", "/a": "/a", "~": "/home/x", "~/.ssh/k": "/home/x/.ssh/k", "~other/k": "~other/k"} {
		got, err := expandPath(in)
		if err != nil || got != want {
			t.Errorf("expandPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// A stand-in ssh: the tunnel's failure is returned only when ssh itself
// failed to connect.
func TestRunSSHClient(t *testing.T) {
	const fail = `printf 'SwiftGuest ns/g not found' > "$SWIFTCTL_PROXY_ERROR_FILE"; `
	for _, tc := range []struct {
		name, script string
		code         int
		cause        string
	}{
		{"tunnel failed", fail + "exit 255", 255, "SwiftGuest ns/g not found"},
		{"ssh failed (authentication, host key)", "exit 255", 255, ""},
		{"remote command failed", fail + "exit 3", 3, ""},
		{"ok", "exit 0", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := runSSHClient(exec.Command("sh", "-c", tc.script))
			got := ""
			if err != nil {
				got = err.Error()
			}
			if code != tc.code || got != tc.cause {
				t.Errorf("got (%d, %q), want (%d, %q)", code, got, tc.code, tc.cause)
			}
		})
	}
}

func TestPortError(t *testing.T) {
	if portError("ns", "g", 22, nil) != nil {
		t.Error("nil became an error")
	}
	got := portError("ns", "g", 2222, &subresources.RemoteError{Reason: "Connection refused"}).Error()
	if !strings.HasPrefix(got, "connection to TCP port 2222 on SwiftGuest ns/g was refused") {
		t.Errorf("refused: %q", got)
	}
	got = portError("ns", "g", 2222, errors.New("No route to host")).Error()
	if got != "connection to TCP port 2222 on SwiftGuest ns/g failed: No route to host" {
		t.Errorf("other: %q", got)
	}
}
