package subresources

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/kubeswift-io/kubeswift/api/sandbox/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
)

// A client's request reaches the agent as an exec with the known fields only.
func TestAgentRequestIsOnlyAnExec(t *testing.T) {
	var er ExecRequest
	in := `{"argv":["id"],"env":["A=b"],"cwd":"/x","tty":true,"rows":4,"cols":5,` +
		`"op":"resume-sync","v":9,"stream":false,"user":"0","files":[{"path":"/etc/x"}],"mounts":[{"name":"m"}],"workload":true}`
	if err := json.Unmarshal([]byte(in), &er); err != nil {
		t.Fatal(err)
	}
	line, err := er.AgentRequest()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"op":"exec","stream":true,"argv":["id"],"env":["A=b"],"cwd":"/x","tty":true,"rows":4,"cols":5}` + "\n"
	if string(line) != want {
		t.Errorf("got  %swant %s", line, want)
	}
	// A newline in an argument must not start a second request line.
	line, _ = (&ExecRequest{Argv: []string{"sh", "-c", "a\nb"}}).AgentRequest()
	if bytes.Count(line, []byte("\n")) != 1 {
		t.Errorf("request spans lines: %q", line)
	}
	for _, bad := range []*ExecRequest{{}, {Argv: []string{""}}, {Argv: []string{strings.Repeat("x", maxExecRequest)}}} {
		if _, err := bad.AgentRequest(); err == nil {
			t.Errorf("accepted a request with %d arguments", len(bad.Argv))
		}
	}
}

func TestAgentHandshake(t *testing.T) {
	var sent bytes.Buffer
	r := bufio.NewReader(strings.NewReader("OK 1073741824\nframes"))
	if err := AgentHandshake(r, &sent); err != nil || sent.String() != "CONNECT 1024\n" {
		t.Fatalf("err %v, sent %q", err, sent.String())
	}
	if rest, _ := io.ReadAll(r); string(rest) != "frames" {
		t.Errorf("handshake consumed the stream: %q left", rest)
	}
	for _, answer := range []string{"", "ERR\n"} {
		if err := AgentHandshake(bufio.NewReader(strings.NewReader(answer)), io.Discard); err == nil {
			t.Errorf("accepted %q", answer)
		}
	}
}

func TestSandboxPod(t *testing.T) {
	sb := &sandboxv1alpha1.SwiftSandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "sb", UID: "u1"}}
	pod := func(name, label, owner string, phase corev1.PodPhase) *corev1.Pod {
		yes := true
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, Labels: map[string]string{sandboxLabel: label},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "sandbox.kubeswift.io/v1alpha1", Kind: "SwiftSandbox",
					Name: label, UID: "u1", Controller: &yes}}},
			Status: corev1.PodStatus{Phase: phase},
		}
	}
	other := pod("other", "other", "other", corev1.PodRunning)
	other.OwnerReferences[0].UID = "u2"
	relabelled := pod("relabelled", "sb", "sb", corev1.PodRunning)
	relabelled.OwnerReferences = nil
	s := &Server{Reader: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		pod("sb", "sb", "sb", corev1.PodRunning), pod("slot", "sb", "sb", corev1.PodRunning),
		pod("starting", "sb", "sb", corev1.PodPending), other, relabelled).Build()}
	for podRef, want := range map[string]string{
		"": "sb", "slot": "slot", "starting": "", "other": "", "relabelled": "", "gone": "",
	} {
		sb.Status.PodRef = podRef
		got, err := s.sandboxPod(context.Background(), sb)
		if want == "" {
			if err == nil {
				t.Errorf("podRef %q: got pod %s, want a refusal", podRef, got.Name)
			}
			continue
		}
		if err != nil || got.Name != want {
			t.Errorf("podRef %q: got %v, %v", podRef, got, err)
		}
	}
}

// The client sends the request first, then a byte stream both ways.
func TestDialSandboxExec(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "/apis/subresources.kubeswift.io/v1alpha1/namespaces/ns/swiftsandboxes/sb/exec"; r.URL.Path != want || r.URL.RawQuery != "" {
			t.Errorf("request to %s", r.URL)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, req, _ := conn.ReadMessage()
		_, in, _ := conn.ReadMessage()
		_, _ = (&wsWriter{conn: conn}).Write(append(append(req, '|'), in...))
		closeStream(conn, nil)
	}))
	defer srv.Close()
	stream, err := DialSandboxExec(context.Background(), &rest.Config{Host: srv.URL}, "ns", "sb", &ExecRequest{Argv: []string{"id"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Write([]byte("stdin")); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(stream); err != nil || string(got) != `{"argv":["id"]}|stdin` {
		t.Errorf("got %q, %v", got, err)
	}
}
