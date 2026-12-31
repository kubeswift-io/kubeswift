package subresources

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

func TestDialErrors(t *testing.T) {
	const forbidden = `{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure",` +
		`"message":"swiftguests.subresources.kubeswift.io \"g\" is forbidden: User \"bob\" cannot get","reason":"Forbidden","code":403}`
	for _, tc := range []struct {
		name, sub, body string
		code            int
		want            string
		contains        bool
	}{
		{"missing guest", "swiftguests/portforward", `swiftguests.swift.kubeswift.io "g" not found`, 404,
			"SwiftGuest ns/g not found", false},
		{"forbidden port", "swiftguests/portforward", forbidden, 403,
			"not authorized to open a port forward to SwiftGuest ns/g (needs get on swiftguests/portforward in subresources.kubeswift.io): ", true},
		{"forbidden console", "swiftguests/console", forbidden, 403,
			"not authorized to open the console of SwiftGuest ns/g (needs get on swiftguests/console", true},
		{"not running", "swiftguests/portforward", "guest ns/g has no launcher pod (is it running?)", 409,
			"guest ns/g has no launcher pod (is it running?)", false},
		{"text from a v0.32.0 controller that parses as YAML", "swiftguests/portforward", "launcher pod: Pod \"g\" not found", 409,
			"open portforward of SwiftGuest ns/g: the server refused (is it running?)", false},
		{"server error keeps its text", "swiftguests/portforward", "no route", 503,
			"open portforward of SwiftGuest ns/g: unable to upgrade streaming request: websocket: bad handshake (503 Service Unavailable): no route", false},
		{"404 that is not about the guest", "swiftguests/portforward", "", 404, "bad handshake (404 Not Found)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			_, err := Dial(context.Background(), &rest.Config{Host: srv.URL}, "ns", "g", tc.sub, nil)
			if err == nil {
				t.Fatal("no error")
			}
			if got := err.Error(); got != tc.want && (!tc.contains || !strings.Contains(got, tc.want)) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// What the server writes must reach the client as it is.
func TestServerErrorReachesTheClient(t *testing.T) {
	const msg = "guest ns/g: its launcher pod is Pending, not Running"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, msg)
	}))
	defer srv.Close()
	if _, err := Dial(context.Background(), &rest.Config{Host: srv.URL}, "ns", "g", "swiftguests/console", nil); err == nil || err.Error() != msg {
		t.Errorf("got %v, want %q", err, msg)
	}
}

func TestBridgeStderrExplain(t *testing.T) {
	exit := errors.New("command terminated with exit code 1")
	for _, tc := range []struct{ stderr, want string }{
		{"2026/12/12 13:00:00 socat[7] E connect(5, AF=2 192.168.99.12:2222, 16): Connection refused\n", "Connection refused"},
		{"2026/12/12 13:00:00 socat[7] W something\n2026/12/12 13:00:01 socat[7] E connect(5, AF=2 10.0.0.1:22, 16): No route to host\n", "No route to host"},
		{"2026/12/12 13:00:00 socat[7] E read(5, 0x55, 8192): Connection reset by peer\n", "Connection reset by peer"},
		{"", exit.Error()},
		{"sh: socat: not found\n", exit.Error()},
	} {
		var b BridgeStderr
		_, _ = b.Write([]byte(tc.stderr))
		if got := b.Explain(exit); got.Error() != tc.want {
			t.Errorf("%q: got %q, want %q", tc.stderr, got, tc.want)
		}
		if b.Explain(nil) != nil {
			t.Error("a clean exit became an error")
		}
	}
	var b BridgeStderr
	if n, err := b.Write(bytes.Repeat([]byte("x"), 10000)); n != 10000 || err != nil || len(b.buf) != 4096 {
		t.Errorf("oversized write: n=%d err=%v kept=%d", n, err, len(b.buf))
	}
}
