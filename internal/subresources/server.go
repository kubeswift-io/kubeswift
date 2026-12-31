// Package subresources serves the aggregated API subresources.kubeswift.io:
// a SwiftGuest's serial console, a TCP stream to one of its ports and a
// diagnostic report on its launcher, and commands in a SwiftSandbox. The
// Kubernetes API server has already authorized the user for `get` on the
// subresource (swiftguests/console, swiftguests/portforward,
// swiftguests/debug, swiftsandboxes/exec) in this group.
//
// The launcher pod is privileged, so exec into it is root on its node. Users
// never exec: this server does, as the controller, and runs only the bridge
// commands below, which kubeswift-controller-exec-gate holds it to.
package subresources

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/actions"
	"github.com/kubeswift-io/kubeswift/internal/cli"
)

const (
	// Group and Version of the aggregated API.
	Group   = "subresources.kubeswift.io"
	Version = "v1alpha1"
	// Protocol is the websocket subprotocol both ends agree on: raw bytes in
	// binary messages, in both directions; an empty message from the client
	// is the end of its input.
	Protocol = "stream.subresources.kubeswift.io"

	authConfigMapNS   = "kube-system"
	authConfigMapName = "extension-apiserver-authentication"
)

// ConsoleBridge connects the exec's stdio to the guest's serial socket,
// waiting for it while the guest starts. It runs without a TTY: the client
// puts its own terminal in raw mode, and a plain stdin pipe is closed when
// the client goes away, so socat exits (with a TTY it would hold the serial
// socket after the client left). The socket is keyed by the guest,
// which is stable across a migration's pod rename. Keep in step with
// kubeswift-controller-exec-gate.
func ConsoleBridge(namespace, guest string) string {
	sock := fmt.Sprintf("/var/lib/kubeswift/run/%s-%s/serial.sock", namespace, guest)
	return fmt.Sprintf("for i in $(seq 1 15); do test -S %s && break; sleep 1; done; "+
		"test -S %s || { echo serial socket not found; exit 1; }; "+
		"exec socat - UNIX-CONNECT:%s", sock, sock, sock)
}

// PortBridge connects the exec's stdio to ip:port as seen from the launcher
// (the guest is on the launcher's bridge). Keep in step with
// kubeswift-controller-exec-gate.
func PortBridge(ip netip.Addr, port int) string {
	return fmt.Sprintf("exec socat - TCP4:%s:%d", ip, port)
}

// debugScript reports what a launcher holds for the guest whose run directory is
// named by $1. It only reads. argv[0] is matched by its base name, so the scan
// does not list itself. It holds no single quote, which would end the string in
// kubeswift-controller-exec-gate, where it is repeated.
const debugScript = `d=/var/lib/kubeswift/run/$1; ` +
	`echo "--- Runtime directory contents ---"; ls -la "$d" 2>&1; echo; ` +
	`echo "--- Serial socket ---"; if test -S "$d/serial.sock"; then echo "serial.sock: EXISTS"; else echo "serial.sock: NOT FOUND"; fi; echo; ` +
	`echo "--- Hypervisor command line (from /proc) ---"; n=0; for p in /proc/[0-9]*; do ` +
	`a=$(tr "\000" "\n" 2>/dev/null < "$p/cmdline" | head -n 1); ` +
	`case "$(basename -- "$a")" in cloud-hypervisor|qemu-system-*) n=1; echo "PID $(basename "$p"): $(tr "\000" " " 2>/dev/null < "$p/cmdline")";; esac; done; ` +
	`test $n = 1 || echo "No hypervisor process found (check the launcher logs for its arguments)"; echo; ` +
	`echo "--- Runtime intent ---"; cat /var/lib/kubeswift/intent/runtime-intent.json 2>&1; echo`

// DebugCommand prints the diagnostic report. Keep in step with
// kubeswift-controller-exec-gate.
func DebugCommand(namespace, guest string) []string {
	return []string{"sh", "-c", debugScript, "debug", cli.GuestID(namespace, guest)}
}

// Server is the aggregated API server. It runs on every controller-manager
// replica (no leader election): the API server balances over the Service.
type Server struct {
	Addr    string
	CertDir string
	// Config and Clientset carry the controller's own credential, used to
	// exec the bridges.
	Config    *rest.Config
	Clientset kubernetes.Interface
	// Reader reads SwiftGuests and pods uncached.
	Reader client.Reader

	proxy atomic.Pointer[frontProxy]
}

// frontProxy is how the API server proves a proxied request came from it:
// a client certificate from its requestheader CA, with an allowed name.
type frontProxy struct {
	pool         *x509.CertPool
	allowedNames []string
	userHeaders  []string
}

// NeedLeaderElection: every replica serves.
func (s *Server) NeedLeaderElection() bool { return false }

// Start serves until ctx ends.
func (s *Server) Start(ctx context.Context) error {
	if err := s.loadFrontProxy(ctx); err != nil {
		return fmt.Errorf("subresources: front-proxy config: %w", err)
	}
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.loadFrontProxy(ctx); err != nil {
					klog.ErrorS(err, "subresources: refresh front-proxy config")
				}
			}
		}
	}()

	cw, err := certwatcher.New(filepath.Join(s.CertDir, "tls.crt"), filepath.Join(s.CertDir, "tls.key"))
	if err != nil {
		return fmt.Errorf("subresources: serving cert: %w", err)
	}
	go func() {
		if err := cw.Start(ctx); err != nil {
			klog.ErrorS(err, "subresources: cert watcher")
		}
	}()

	srv := &http.Server{
		Addr:              s.Addr,
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: cw.GetCertificate,
			// Discovery and the API server's availability check may come
			// without a client certificate; the streams require one.
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				cfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cw.GetCertificate,
					ClientAuth: tls.VerifyClientCertIfGiven}
				if fp := s.proxy.Load(); fp != nil {
					cfg.ClientCAs = fp.pool
				}
				return cfg, nil
			},
		},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServeTLS("", "") }()
	klog.InfoS("subresources: serving", "addr", s.Addr)
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *Server) loadFrontProxy(ctx context.Context) error {
	cm, err := s.Clientset.CoreV1().ConfigMaps(authConfigMapNS).Get(ctx, authConfigMapName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	ca := cm.Data["requestheader-client-ca-file"]
	if ca == "" {
		return fmt.Errorf("%s/%s has no requestheader-client-ca-file: the API server has no front proxy configured", authConfigMapNS, authConfigMapName)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(ca)) {
		return fmt.Errorf("requestheader-client-ca-file: no certificates")
	}
	fp := &frontProxy{pool: pool}
	if v := cm.Data["requestheader-allowed-names"]; v != "" {
		if err := json.Unmarshal([]byte(v), &fp.allowedNames); err != nil {
			return fmt.Errorf("requestheader-allowed-names: %w", err)
		}
	}
	if v := cm.Data["requestheader-username-headers"]; v != "" {
		if err := json.Unmarshal([]byte(v), &fp.userHeaders); err != nil {
			return fmt.Errorf("requestheader-username-headers: %w", err)
		}
	}
	if len(fp.userHeaders) == 0 {
		fp.userHeaders = []string{"X-Remote-User"}
	}
	s.proxy.Store(fp)
	return nil
}

// fromAPIServer returns the user the API server authenticated, or an error
// when the request did not come through the API server.
func (s *Server) fromAPIServer(r *http.Request) (string, error) {
	fp := s.proxy.Load()
	if fp == nil {
		return "", errors.New("front-proxy config not loaded")
	}
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		return "", errors.New("no verified front-proxy client certificate")
	}
	if len(fp.allowedNames) > 0 {
		cn := r.TLS.PeerCertificates[0].Subject.CommonName
		ok := false
		for _, n := range fp.allowedNames {
			if n == cn {
				ok = true
				break
			}
		}
		if !ok {
			return "", fmt.Errorf("client certificate %q is not an allowed front proxy", cn)
		}
	}
	for _, h := range fp.userHeaders {
		if u := r.Header.Get(h); u != "" {
			return u, nil
		}
	}
	return "", errors.New("no authenticated user in the proxied request")
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, &metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"},
			Groups: []metav1.APIGroup{apiGroup()}})
	})
	mux.HandleFunc("/apis/"+Group, func(w http.ResponseWriter, _ *http.Request) {
		g := apiGroup()
		g.TypeMeta = metav1.TypeMeta{Kind: "APIGroup", APIVersion: "v1"}
		writeJSON(w, &g)
	})
	mux.HandleFunc("/apis/"+Group+"/"+Version, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, &metav1.APIResourceList{
			TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
			GroupVersion: Group + "/" + Version,
			APIResources: []metav1.APIResource{
				{Name: "swiftguests/console", Namespaced: true, Kind: "SwiftGuest", Verbs: metav1.Verbs{"get"}},
				{Name: "swiftguests/portforward", Namespaced: true, Kind: "SwiftGuest", Verbs: metav1.Verbs{"get"}},
				{Name: "swiftguests/debug", Namespaced: true, Kind: "SwiftGuest", Verbs: metav1.Verbs{"get"}},
				{Name: "swiftsandboxes/exec", Namespaced: true, Kind: "SwiftSandbox", Verbs: metav1.Verbs{"get"}},
			},
		})
	})
	mux.HandleFunc("/apis/"+Group+"/"+Version+"/namespaces/", s.serveStream)
	return mux
}

func apiGroup() metav1.APIGroup {
	gv := metav1.GroupVersionForDiscovery{GroupVersion: Group + "/" + Version, Version: Version}
	return metav1.APIGroup{Name: Group, Versions: []metav1.GroupVersionForDiscovery{gv}, PreferredVersion: gv}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// streams are the subresources this server opens.
var streams = map[string]bool{
	"swiftguests/console":     true,
	"swiftguests/portforward": true,
	"swiftguests/debug":       true,
	"swiftsandboxes/exec":     true,
}

// parseStreamPath splits .../namespaces/<ns>/<resource>/<name>/<sub>. resource
// is returned with its subresource: "swiftguests/console".
func parseStreamPath(path string) (ns, name, resource string, ok bool) {
	rest, found := strings.CutPrefix(path, "/apis/"+Group+"/"+Version+"/namespaces/")
	if !found {
		return "", "", "", false
	}
	p := strings.Split(rest, "/")
	if len(p) != 4 || p[0] == "" || p[2] == "" || !streams[p[1]+"/"+p[3]] {
		return "", "", "", false
	}
	return p[0], p[2], p[1] + "/" + p[3], true
}

// writeGetError answers a failed read of the object the stream is for.
func writeGetError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if apierrors.IsNotFound(err) {
		code = http.StatusNotFound
	}
	writeError(w, code, err.Error())
}

// writeError answers as the API server does, with a Status. Plain text will
// not do: client-go decodes any body that is valid YAML as a Status, and
// "launcher pod: not found" became an empty one.
func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure,
		Message:  msg,
		Code:     int32(code),
	})
}

func (s *Server) serveStream(w http.ResponseWriter, r *http.Request) {
	user, err := s.fromAPIServer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized: "+err.Error())
		return
	}
	ns, name, resource, ok := parseStreamPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "use GET with a websocket upgrade")
		return
	}
	if resource == "swiftsandboxes/exec" {
		s.serveSandboxExec(w, r, user, ns, name)
		return
	}
	ctx := r.Context()

	guest := &swiftv1alpha1.SwiftGuest{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, guest); err != nil {
		writeGetError(w, err)
		return
	}
	pod, err := s.launcherPod(ctx, guest)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	var command []string
	switch resource {
	case "swiftguests/console":
		command = []string{"sh", "-c", ConsoleBridge(ns, name)}
	case "swiftguests/debug":
		command = DebugCommand(ns, name)
	case "swiftguests/portforward":
		port, err := strconv.Atoi(r.URL.Query().Get("port"))
		if err != nil || port < 1 || port > 65535 {
			writeError(w, http.StatusBadRequest, "query parameter port must be 1-65535")
			return
		}
		ip, err := GuestIP(guest)
		if err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		command = []string{"sh", "-c", PortBridge(ip, port)}
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade wrote the error
	}
	defer conn.Close()
	conn.SetReadLimit(maxMessage)
	klog.InfoS("subresources: stream opened", "user", user, "guest", ns+"/"+name, "subresource", resource, "pod", pod.Name)

	err = s.bridge(ctx, conn, pod, command)
	if err != nil {
		klog.InfoS("subresources: stream ended", "guest", ns+"/"+name, "subresource", resource, "err", err.Error())
	}
	closeStream(conn, err)
}

// maxMessage bounds one websocket message from a client. swiftctl sends at most
// 32 KiB, and an exec request 64 KiB.
const maxMessage = 1 << 20

var upgrader = websocket.Upgrader{
	Subprotocols: []string{Protocol},
	// Only the API server reaches this server, with its client certificate;
	// there is no browser origin to check.
	CheckOrigin: func(*http.Request) bool { return true },
}

// closeStream ends the websocket, with err as the reason if there is one.
func closeStream(conn *websocket.Conn, err error) {
	msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
	if err != nil {
		reason := err.Error()
		if len(reason) > 120 {
			reason = strings.ToValidUTF8(reason[:120], "")
		}
		msg = websocket.FormatCloseMessage(websocket.CloseInternalServerErr, reason)
	}
	_ = conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
}

// launcherPod returns the guest's running launcher pod: named by the guest's
// status, in its namespace, labelled for it and controlled by it.
func (s *Server) launcherPod(ctx context.Context, guest *swiftv1alpha1.SwiftGuest) (*corev1.Pod, error) {
	if guest.Status.PodRef == nil || guest.Status.PodRef.Name == "" {
		return nil, fmt.Errorf("guest %s/%s has no launcher pod (is it running?)", guest.Namespace, guest.Name)
	}
	pod := &corev1.Pod{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: guest.Status.PodRef.Name}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("guest %s/%s has no launcher pod (is it running?)", guest.Namespace, guest.Name)
		}
		return nil, fmt.Errorf("launcher pod: %w", err)
	}
	if pod.Labels[actions.GuestLabel] != guest.Name || !metav1.IsControlledBy(pod, guest) {
		return nil, fmt.Errorf("pod %s/%s is not the launcher of %s", pod.Namespace, pod.Name, guest.Name)
	}
	if pod.Status.Phase != corev1.PodRunning {
		return nil, fmt.Errorf("launcher pod %s/%s is %s, not Running", pod.Namespace, pod.Name, pod.Status.Phase)
	}
	return pod, nil
}

// GuestIP is the guest's primary IPv4 address as the launcher reaches it.
func GuestIP(guest *swiftv1alpha1.SwiftGuest) (netip.Addr, error) {
	if c := apimeta.FindStatusCondition(guest.Status.Conditions, swiftv1alpha1.ConditionNetworkReady); c != nil && c.Reason == "ExternallyAddressed" {
		return netip.Addr{}, fmt.Errorf("guest %s/%s is on an L2-only network and its address is unknown to KubeSwift; connect to it on that network", guest.Namespace, guest.Name)
	}
	if guest.Status.Network == nil || guest.Status.Network.PrimaryIP == "" {
		return netip.Addr{}, fmt.Errorf("guest %s/%s has no primary IP yet", guest.Namespace, guest.Name)
	}
	ip, err := netip.ParseAddr(guest.Status.Network.PrimaryIP)
	if err != nil || !ip.Is4() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
		return netip.Addr{}, fmt.Errorf("guest %s/%s primary IP %q is not a usable IPv4 address",
			guest.Namespace, guest.Name, guest.Status.Network.PrimaryIP)
	}
	return ip, nil
}

// bridge runs command in the launcher as the controller and pipes the
// websocket to its stdio until either side ends.
func (s *Server) bridge(ctx context.Context, conn *websocket.Conn, pod *corev1.Pod, command []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stdinR, stdinW := io.Pipe()
	go func() {
		// The client leaving ends the bridge; an empty message is its
		// end of input (closes the bridge's stdin, output keeps flowing).
		defer cancel()
		defer stdinW.Close()
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt != websocket.BinaryMessage && mt != websocket.TextMessage {
				continue
			}
			if len(data) == 0 {
				_ = stdinW.Close()
				continue
			}
			if _, err := stdinW.Write(data); err != nil {
				return
			}
		}
	}()

	var stderr BridgeStderr
	return stderr.Explain(s.execInLauncher(ctx, pod, command, stdinR, &wsWriter{conn: conn}, &stderr))
}

// execInLauncher runs command in the launcher container as the controller.
func (s *Server) execInLauncher(ctx context.Context, pod *corev1.Pod, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	req := s.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: actions.LauncherContainer,
			Command:   command,
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(s.Config, "POST", req.URL())
	if err != nil {
		return err
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
}

// BridgeStderr keeps the start of a bridge's stderr, where socat says why it
// could not connect.
type BridgeStderr struct {
	mu  sync.Mutex
	buf []byte
}

func (b *BridgeStderr) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := 4096 - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// Explain replaces err, the bridge's exit status, with the reason on its
// stderr: "Connection refused" for socat's
// "... socat[7] E connect(5, AF=2 192.168.99.12:2222, 16): Connection refused".
func (b *BridgeStderr) Explain(err error) error {
	if err == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, line := range strings.Split(string(b.buf), "\n") {
		if _, msg, ok := strings.Cut(line, "] E "); ok {
			if i := strings.LastIndex(msg, "): "); i >= 0 {
				msg = msg[i+len("): "):]
			}
			return errors.New(strings.TrimSpace(msg))
		}
	}
	return err
}

// wsWriter sends each Write as one binary message.
type wsWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *wsWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
