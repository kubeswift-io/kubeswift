package subresources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	wstransport "k8s.io/client-go/transport/websocket"
	"k8s.io/streaming/pkg/httpstream"
)

// Serves reports whether the cluster serves a subresource, such as
// "swiftguests/console". The API is installed with the chart's webhook, which
// brings its certificate, and an earlier KubeSwift serves fewer subresources.
func Serves(cfg *rest.Config, resource string) (bool, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return false, err
	}
	list, err := dc.ServerResourcesForGroupVersion(Group + "/" + Version)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, r := range list.APIResources {
		if r.Name == resource {
			return true, nil
		}
	}
	return false, nil
}

// Dial opens a subresource, such as "swiftguests/console" or
// "swiftguests/portforward" (query port=N), through the API server, as the
// kubeconfig's user.
func Dial(ctx context.Context, cfg *rest.Config, namespace, name, resource string, query url.Values) (*websocket.Conn, error) {
	u, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, fmt.Errorf("api server URL: %w", err)
	}
	kind, sub, _ := strings.Cut(resource, "/")
	u.Path = fmt.Sprintf("%s/apis/%s/%s/namespaces/%s/%s/%s/%s",
		u.Path, Group, Version, url.PathEscape(namespace), kind, url.PathEscape(name), sub)
	u.RawQuery = query.Encode()
	// https stays https: the websocket round tripper upgrades it.
	rt, holder, err := wstransport.RoundTripperFor(cfg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	conn, err := wstransport.Negotiate(rt, holder, req, Protocol)
	if err != nil {
		return nil, dialError(namespace, name, resource, err)
	}
	return conn, nil
}

// DialSandboxExec runs a command in a sandbox. The returned stream carries
// guestagent frames in both directions.
func DialSandboxExec(ctx context.Context, cfg *rest.Config, namespace, sandbox string, req *ExecRequest) (io.ReadWriteCloser, error) {
	if _, err := req.AgentRequest(); err != nil {
		return nil, err // refused here rather than after the connection
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	conn, err := Dial(ctx, cfg, namespace, sandbox, "swiftsandboxes/exec", nil)
	if err != nil {
		return nil, err
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, b); err != nil {
		conn.Close()
		return nil, fmt.Errorf("send the exec request: %w", err)
	}
	return &messageStream{conn: conn}, nil
}

// messageStream reads and writes a websocket's messages as one byte stream.
// One reader and one writer at a time.
type messageStream struct {
	conn *websocket.Conn
	rest []byte
}

func (m *messageStream) Read(p []byte) (int, error) {
	for len(m.rest) == 0 {
		_, data, err := m.conn.ReadMessage()
		if err != nil {
			return 0, streamEnd(err)
		}
		m.rest = data
	}
	n := copy(p, m.rest)
	m.rest = m.rest[n:]
	return n, nil
}

func (m *messageStream) Write(p []byte) (int, error) {
	if err := m.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (m *messageStream) Close() error { return m.conn.Close() }

// streamEnd is io.EOF when the server closed the stream normally, else its
// reason or the read error.
func streamEnd(err error) error {
	var ce *websocket.CloseError
	if !errors.As(err, &ce) {
		return err
	}
	if ce.Code == websocket.CloseNormalClosure {
		return io.EOF
	}
	return &RemoteError{Reason: ce.Text}
}

// Refused is a stream the server did not open. Code is its HTTP answer.
type Refused struct {
	Code int
	msg  string
	err  error
}

func (e *Refused) Error() string { return e.msg }
func (e *Refused) Unwrap() error { return e.err }

// Unusable reports whether err means the API itself cannot be used by this
// user or right now (not authorized, or its server is down), as opposed to an
// answer about the guest or sandbox. A caller with another way in may try it.
func Unusable(err error) bool {
	var e *Refused
	return errors.As(err, &e) && (e.Code == http.StatusForbidden || e.Code == http.StatusServiceUnavailable)
}

// dialError names what stopped a stream from opening. Only the API server's
// and this server's own answers are reworded; anything else keeps its text.
func dialError(namespace, name, resource string, err error) error {
	code, msg := upgradeAnswer(err)
	kind, sub, _ := strings.Cut(resource, "/")
	object := "SwiftGuest " + namespace + "/" + name
	if kind == "swiftsandboxes" {
		object = "SwiftSandbox " + namespace + "/" + name
	}
	refused := func(format string, args ...any) error {
		return &Refused{Code: code, msg: fmt.Sprintf(format, args...), err: err}
	}
	switch {
	case code == http.StatusNotFound && strings.Contains(msg, "not found"):
		return refused("%s not found", object)
	case code == http.StatusForbidden:
		what := map[string]string{
			"swiftguests/console":     "open the console of",
			"swiftguests/portforward": "open a port forward to",
			"swiftguests/debug":       "debug",
			"swiftsandboxes/exec":     "run commands in",
		}[resource]
		return refused("not authorized to %s %s (needs get on %s in %s): %s", what, object, resource, Group, msg)
	case code == http.StatusConflict && msg != "":
		// The guest is not in a state to connect to; msg names it.
		return refused("%s", msg)
	}
	if code == 0 && msg == noReason {
		return refused("open %s of %s: the server refused (is it running?)", sub, object)
	}
	return refused("open %s of %s: %v", sub, object, err)
}

// noReason stands for an answer that client-go made an empty Status of: text
// from a v0.32.0 controller, which did not send a Status.
const noReason = "no reason given"

// upgradeAnswer is the HTTP status and text a refused upgrade was answered
// with, or 0.
func upgradeAnswer(err error) (int, string) {
	var up *httpstream.UpgradeFailureError
	if !errors.As(err, &up) {
		return 0, ""
	}
	// The API server answers with a metav1.Status, this server with text,
	// which client-go appends as "... (404 Not Found): text". Neither error
	// type implements Unwrap.
	if st, ok := up.Cause.(apierrors.APIStatus); ok {
		if st.Status().Message == "" {
			return 0, noReason
		}
		return int(st.Status().Code), st.Status().Message
	}
	_, answer, ok := strings.Cut(up.Cause.Error(), websocket.ErrBadHandshake.Error()+" (")
	if !ok {
		return 0, ""
	}
	status, msg, _ := strings.Cut(answer, ")")
	code, _, _ := strings.Cut(status, " ")
	n, err := strconv.Atoi(code)
	if err != nil {
		return 0, ""
	}
	return n, strings.TrimPrefix(msg, ": ")
}

// RemoteError is why the server ended a stream.
type RemoteError struct{ Reason string }

func (e *RemoteError) Error() string { return e.Reason }

// Pipe copies in to the connection and the connection to out until the
// remote end closes (returned as nil, or as the server's reason) or in ends
// (the write side is closed and Pipe waits for the remote end).
func Pipe(conn *websocket.Conn, in io.Reader, out io.Writer) error {
	var once sync.Once
	done := make(chan error, 1)
	finish := func(err error) { once.Do(func() { done <- err }) }

	go func() {
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				if err = streamEnd(err); err == io.EOF {
					err = nil
				}
				finish(err)
				return
			}
			if mt == websocket.BinaryMessage || mt == websocket.TextMessage {
				if _, err := out.Write(data); err != nil {
					finish(err)
					return
				}
			}
		}
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if werr := conn.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					finish(werr)
					return
				}
			}
			if err != nil {
				// End of input: an empty message closes the bridge's
				// stdin; the remote side's output keeps coming.
				_ = conn.WriteMessage(websocket.BinaryMessage, nil)
				return
			}
		}
	}()
	return <-done
}
