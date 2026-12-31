package subresources

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/kubeswift-io/kubeswift/api/sandbox/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/cli"
)

const (
	// agentVsockPort is where the in-guest agent listens (DefaultPort in
	// cmd/kubeswift-guest-agent).
	agentVsockPort = 1024
	// maxExecRequest is the guest agent's own limit on a request line.
	maxExecRequest = 64 << 10
	// agentHandshakeTimeout covers the bridge's 10 s wait for the socket.
	agentHandshakeTimeout = 20 * time.Second
	// execRequestTimeout is how long a client may take to send its request.
	execRequestTimeout = 15 * time.Second
	// sandboxLabel ties a launcher pod to its SwiftSandbox
	// (swiftsandbox.SandboxLabelKey, whose package this one cannot import
	// without the whole controller).
	sandboxLabel = "sandbox.kubeswift.io/sandbox"
)

// ExecRequest is the first message a client sends on swiftsandboxes/exec. It
// is not in the URL, which the API server writes to its audit log: Env may
// hold secrets. Everything after it is guestagent frames, in both directions.
type ExecRequest struct {
	Argv  []string `json:"argv"`
	Env   []string `json:"env,omitempty"`
	Cwd   string   `json:"cwd,omitempty"`
	Stdin bool     `json:"stdin,omitempty"`
	TTY   bool     `json:"tty,omitempty"`
	Rows  uint16   `json:"rows,omitempty"`
	Cols  uint16   `json:"cols,omitempty"`
}

// AgentRequest is the request line for the guest agent. Built from the known
// fields only: the agent has other operations (identity, mounts, user) that
// the right to exec does not include.
func (r *ExecRequest) AgentRequest() ([]byte, error) {
	if len(r.Argv) == 0 || r.Argv[0] == "" {
		return nil, errors.New("no command")
	}
	b, err := json.Marshal(struct {
		V      int    `json:"v"`
		Op     string `json:"op"`
		Stream bool   `json:"stream"`
		ExecRequest
	}{1, "exec", true, *r})
	if err != nil {
		return nil, err
	}
	if len(b)+1 > maxExecRequest {
		return nil, fmt.Errorf("the command and its environment are %d bytes; the limit is %d", len(b), maxExecRequest)
	}
	return append(b, '\n'), nil
}

// AgentHandshake connects a stream over the launcher's vsock socket to the
// guest agent (Cloud Hypervisor's hybrid vsock CONNECT).
func AgentHandshake(r *bufio.Reader, w io.Writer) error {
	if _, err := fmt.Fprintf(w, "CONNECT %d\n", agentVsockPort); err != nil {
		return err
	}
	ok, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(ok, "OK ") {
		return fmt.Errorf("unexpected answer %q", strings.TrimSpace(ok))
	}
	return nil
}

// AgentBridge connects the exec's stdio to the guest agent's vsock socket. The
// run directory is keyed by the launcher pod: a warm checkout's is the slot's.
// Keep in step with kubeswift-controller-exec-gate.
func AgentBridge(namespace, pod string) string {
	return cli.SandboxAgentBridgeCommand("/var/lib/kubeswift/run/" + cli.GuestID(namespace, pod))
}

// sandboxPod returns the launcher that holds the sandbox's microVM: its own, or
// the warm slot it claimed (status.podRef), labelled for and controlled by it.
func (s *Server) sandboxPod(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox) (*corev1.Pod, error) {
	name := sb.Status.PodRef
	if name == "" {
		name = sb.Name
	}
	pod := &corev1.Pod{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: sb.Namespace, Name: name}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			phase := string(sb.Status.Phase)
			if phase == "" {
				phase = "not started"
			}
			return nil, fmt.Errorf("sandbox %s/%s has no launcher pod (phase: %s)", sb.Namespace, sb.Name, phase)
		}
		return nil, fmt.Errorf("launcher pod: %w", err)
	}
	if pod.Labels[sandboxLabel] != sb.Name || !metav1.IsControlledBy(pod, sb) {
		return nil, fmt.Errorf("pod %s/%s is not the launcher of sandbox %s", pod.Namespace, pod.Name, sb.Name)
	}
	if pod.Status.Phase != corev1.PodRunning {
		return nil, fmt.Errorf("launcher pod %s/%s is %s, not Running", pod.Namespace, pod.Name, pod.Status.Phase)
	}
	return pod, nil
}

// serveSandboxExec runs a command in a sandbox through its guest agent.
func (s *Server) serveSandboxExec(w http.ResponseWriter, r *http.Request, user, ns, name string) {
	sb := &sandboxv1alpha1.SwiftSandbox{}
	if err := s.Reader.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: name}, sb); err != nil {
		writeGetError(w, err)
		return
	}
	pod, err := s.sandboxPod(r.Context(), sb)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	defer outR.Close()
	go func() {
		var stderr BridgeStderr
		err := stderr.Explain(s.execInLauncher(ctx, pod, []string{"sh", "-c", AgentBridge(ns, pod.Name)}, inR, outW, &stderr))
		if err == nil {
			err = io.EOF
		}
		// A refused exec never reads stdin: fail whatever waits on it.
		inR.CloseWithError(err)
		outW.CloseWithError(err)
	}()

	// Before the upgrade, so a sandbox that cannot be reached is an HTTP
	// error the client can name.
	agent := bufio.NewReader(outR)
	timer := time.AfterFunc(agentHandshakeTimeout, cancel)
	err = AgentHandshake(agent, inW)
	if !timer.Stop() && err != nil {
		err = errors.New("timed out")
	}
	if err != nil {
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"sandbox %s/%s: its guest agent does not answer (is it still starting?): %v", ns, name, err))
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade wrote the error
	}
	defer conn.Close()
	conn.SetReadLimit(maxMessage)

	_ = conn.SetReadDeadline(time.Now().Add(execRequestTimeout))
	_, data, err := conn.ReadMessage()
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	var er ExecRequest
	if err := json.Unmarshal(data, &er); err != nil {
		closeStream(conn, fmt.Errorf("exec request: %w", err))
		return
	}
	line, err := er.AgentRequest()
	if err != nil {
		closeStream(conn, fmt.Errorf("exec request: %w", err))
		return
	}
	if _, err := inW.Write(line); err != nil {
		closeStream(conn, fmt.Errorf("send the request to the guest agent: %w", err))
		return
	}
	klog.InfoS("subresources: stream opened", "user", user, "sandbox", ns+"/"+name, "subresource", "exec",
		"pod", pod.Name, "command", er.Argv[0], "tty", er.TTY)

	go func() {
		// The client leaving ends the bridge. The guest agent lets a command
		// that is not writing run on, as it does over pod exec.
		defer cancel()
		defer inW.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if _, err := inW.Write(data); err != nil {
				return
			}
		}
	}()
	_, err = io.Copy(&wsWriter{conn: conn}, agent)
	closeStream(conn, err)
}
