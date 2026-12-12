package subresources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	wstransport "k8s.io/client-go/transport/websocket"
)

// Available reports whether the cluster serves the subresources API (it is
// installed with the chart's webhook, which brings its certificate).
func Available(cfg *rest.Config) (bool, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return false, err
	}
	_, err = dc.ServerResourcesForGroupVersion(Group + "/" + Version)
	if err == nil {
		return true, nil
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

// Dial opens a guest's console ("console") or one of its TCP ports
// ("portforward", query port=N) through the API server, as the kubeconfig's
// user.
func Dial(ctx context.Context, cfg *rest.Config, namespace, guest, sub string, query url.Values) (*websocket.Conn, error) {
	u, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, fmt.Errorf("api server URL: %w", err)
	}
	u.Path = fmt.Sprintf("%s/apis/%s/%s/namespaces/%s/swiftguests/%s/%s",
		u.Path, Group, Version, url.PathEscape(namespace), url.PathEscape(guest), sub)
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
		return nil, fmt.Errorf("open %s of %s/%s: %w", sub, namespace, guest, err)
	}
	return conn, nil
}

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
				var ce *websocket.CloseError
				if errors.As(err, &ce) {
					if ce.Code == websocket.CloseNormalClosure {
						finish(nil)
					} else {
						finish(fmt.Errorf("remote: %s", ce.Text))
					}
					return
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
