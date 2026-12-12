package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeswift-io/kubeswift/internal/cli"
)

func TestGetNamespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: u, user: {}}]
contexts:
- {name: team, context: {cluster: c, user: u, namespace: team-a}}
- {name: other, context: {cluster: c, user: u, namespace: team-b}}
- {name: bare, context: {cluster: c, user: u}}
current-context: team
`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldNS, oldCfg := namespace, kubeConfig
	t.Cleanup(func() { namespace, kubeConfig = oldNS, oldCfg })

	for _, tc := range []struct{ name, flag, context, want string }{
		{"current context", "", "", "team-a"},
		{"-n wins", "explicit", "", "explicit"},
		{"--context", "", "other", "team-b"},
		{"-n wins over --context", "explicit", "other", "explicit"},
		{"context without a namespace", "", "bare", "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace = tc.flag
			// Once by KUBECONFIG and once by --kubeconfig.
			t.Setenv("KUBECONFIG", path)
			kubeConfig = cli.KubeConfig{Context: tc.context}
			if got := getNamespace(); got != tc.want {
				t.Errorf("KUBECONFIG: got %q, want %q", got, tc.want)
			}
			t.Setenv("KUBECONFIG", "")
			kubeConfig = cli.KubeConfig{Context: tc.context, Kubeconfig: path}
			if got := getNamespace(); got != tc.want {
				t.Errorf("--kubeconfig: got %q, want %q", got, tc.want)
			}
		})
	}
}
