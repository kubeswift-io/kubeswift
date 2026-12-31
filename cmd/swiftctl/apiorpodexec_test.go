package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/kubeswift-io/kubeswift/internal/subresources"
)

// refusal is what dialing a server that answers code returns.
func refusal(t *testing.T, code int) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"no","code":` + strconv.Itoa(code) + `}`))
	}))
	defer srv.Close()
	_, err := subresources.Dial(context.Background(), &rest.Config{Host: srv.URL}, "ns", "sb", "swiftsandboxes/exec", nil)
	if err == nil {
		t.Fatal("no error")
	}
	return err
}

func TestAPIOrPodExec(t *testing.T) {
	served := func(string) (*rest.Config, error) { return &rest.Config{}, nil }
	notServed := func(string) (*rest.Config, error) { return nil, nil }
	discoveryDown := func(string) (*rest.Config, error) { return nil, errors.New("discovery down") }
	for _, tc := range []struct {
		name     string
		config   func(string) (*rest.Config, error)
		api, pod error
		usesPod  bool
		want     []string // substrings of the error; none for success
	}{
		{"served", served, nil, nil, false, nil},
		{"not served", notServed, nil, nil, true, nil},
		{"not served, exec refused", notServed, nil, errors.New("exec refused"), true, []string{"exec refused"}},
		{"not authorized, may exec", served, refusal(t, 403), nil, true, nil},
		{"not authorized for either", served, refusal(t, 403), errors.New("exec refused"), true, []string{"needs get on swiftsandboxes/exec", "exec refused"}},
		{"server down", served, refusal(t, 503), nil, true, nil},
		{"discovery down", discoveryDown, nil, nil, true, nil},
		{"sandbox not running", served, refusal(t, 409), nil, false, []string{"no"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usedPod := false
			err := apiOrPodExec(tc.config, "swiftsandboxes/exec",
				func(*rest.Config) error { return tc.api },
				func() error { usedPod = true; return tc.pod })
			if usedPod != tc.usesPod {
				t.Errorf("pod exec used: %v, want %v", usedPod, tc.usesPod)
			}
			if (err != nil) != (len(tc.want) > 0) {
				t.Fatalf("err = %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q not in %q", w, err)
				}
			}
		})
	}
}
