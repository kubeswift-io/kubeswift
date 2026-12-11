package csi

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kfake "k8s.io/client-go/kubernetes/fake"
)

func TestGuestFromProviderID(t *testing.T) {
	for _, tc := range []struct {
		id, want, err string
		unknown       bool
	}{
		{id: "kubeswift://tenant-a/node-1", want: "node-1"},
		{id: "", unknown: true},
		{id: "kubeswift://other/node-1", err: `namespace "other"`},
		{id: "aws:///eu/i-1", err: "not kubeswift://"},
		{id: "kubeswift://tenant-a/", err: "not kubeswift://"},
		{id: "kubeswift://tenant-a/a/b", err: "not kubeswift://"},
	} {
		got, err := GuestFromProviderID(tc.id, testNS, "n")
		var unknown *errNodeUnknown
		switch {
		case tc.unknown && !errors.As(err, &unknown):
			t.Errorf("%q: want unknown, got %v", tc.id, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%q: want error %q, got %v", tc.id, tc.err, err)
		case tc.want != "" && (got != tc.want || err != nil):
			t.Errorf("%q: got %q %v", tc.id, got, err)
		}
	}
}

func TestTenantResolver(t *testing.T) {
	tenant := kfake.NewClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Spec:       corev1.NodeSpec{ProviderID: "kubeswift://tenant-a/c1-md-0-abcde"},
	})
	r := &TenantResolver{Tenant: tenant, Namespace: testNS}
	if g, err := r.Guest(ctx, "worker-1"); err != nil || g != "c1-md-0-abcde" {
		t.Fatalf("got %q %v", g, err)
	}
	var unknown *errNodeUnknown
	if _, err := r.Guest(ctx, "worker-2"); !errors.As(err, &unknown) {
		t.Fatalf("want unknown for a missing node, got %v", err)
	}
}

func TestNames(t *testing.T) {
	long := strings.Repeat("x", 80)
	for _, n := range []string{volumeID("c1", "pvc-1"), volumeID(long, long), attachmentName(volumeID("c1", "pvc-1"), long)} {
		if len(n) > maxName || dnsLabel(n) != n {
			t.Errorf("%q: %d chars or not a DNS label", n, len(n))
		}
	}
	if volumeID("c1", "pvc-1") != volumeID("c1", "pvc-1") || volumeID("c1", "pvc-1") == volumeID("c2", "pvc-1") {
		t.Errorf("volume ids must be stable and per cluster")
	}
	if attachmentName("v", "a") == attachmentName("v", "b") {
		t.Errorf("attachment names must differ per guest")
	}
}
