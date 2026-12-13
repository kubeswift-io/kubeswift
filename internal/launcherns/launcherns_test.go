package launcherns_test

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/launcherns"
)

func TestEnsure(t *testing.T) {
	cases := []struct {
		name    string
		enabled bool
		labels  map[string]string
		want    string // label value after Ensure; "" = absent
	}{
		{"unlabelled namespace is enforced", true, nil, launcherns.Enforced},
		{"other labels kept", true, map[string]string{"team": "a"}, launcherns.Enforced},
		{"disabled opt-out is left alone", true, map[string]string{launcherns.LabelKey: "disabled"}, "disabled"},
		{"enforced stays", true, map[string]string{launcherns.LabelKey: launcherns.Enforced}, launcherns.Enforced},
		{"off: nothing labelled", false, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			launcherns.SetEnabled(tc.enabled)
			t.Cleanup(func() { launcherns.SetEnabled(false) })
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", Labels: tc.labels}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()

			if err := launcherns.Ensure(context.Background(), c, "tenant"); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			var got corev1.Namespace
			if err := c.Get(context.Background(), types.NamespacedName{Name: "tenant"}, &got); err != nil {
				t.Fatal(err)
			}
			if v := got.Labels[launcherns.LabelKey]; v != tc.want {
				t.Fatalf("label = %q, want %q", v, tc.want)
			}
			for k, v := range tc.labels {
				if k != launcherns.LabelKey && got.Labels[k] != v {
					t.Fatalf("label %s = %q, want %q", k, got.Labels[k], v)
				}
			}
		})
	}
}

func TestEnsure_MissingNamespaceIsAnError(t *testing.T) {
	launcherns.SetEnabled(true)
	t.Cleanup(func() { launcherns.SetEnabled(false) })
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := launcherns.Ensure(context.Background(), c, "gone"); err == nil {
		t.Fatal("want an error: a launcher must not be created where the gate cannot be applied")
	}
}

func TestReconcile_LabelsNamespace(t *testing.T) {
	launcherns.SetEnabled(true)
	t.Cleanup(func() { launcherns.SetEnabled(false) })
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vms"}}).Build()
	r := &launcherns.Reconciler{Client: c}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "vms"}}); err != nil {
		t.Fatal(err)
	}
	var got corev1.Namespace
	_ = c.Get(context.Background(), types.NamespacedName{Name: "vms"}, &got)
	if got.Labels[launcherns.LabelKey] != launcherns.Enforced {
		t.Fatalf("labels = %v", got.Labels)
	}
}

// The launcher ServiceAccount names are duplicated (import cycle); they must
// match the ones the controllers stamp on launcher pods.
func TestIsLauncherPod(t *testing.T) {
	pod := func(sa string) *corev1.Pod { return &corev1.Pod{Spec: corev1.PodSpec{ServiceAccountName: sa}} }
	for sa, want := range map[string]bool{
		swiftguest.GuestLauncherServiceAccountName:             true,
		swiftguest.SandboxLauncherServiceAccountName:           true,
		swiftguest.SandboxLauncherServiceAccountName + "-pod1": true,
		"default":              false,
		"kubeswift-launcher-x": false,
		"":                     false,
	} {
		if got := launcherns.IsLauncherPod(pod(sa)); got != want {
			t.Errorf("IsLauncherPod(%q) = %v, want %v", sa, got, want)
		}
	}
}
