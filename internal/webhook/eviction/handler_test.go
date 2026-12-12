package eviction

import (
	"context"
	"net/http"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
)

func guestPod(name, ns, guest, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    map[string]string{guestLabelKey: guest},
		},
		Spec: corev1.PodSpec{NodeName: node},
	}
}

func exitedPod(p *corev1.Pod, phase corev1.PodPhase) *corev1.Pod {
	p.Status.Phase = phase
	return p
}

func plainPod(name, ns, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{NodeName: node},
	}
}

func swiftGuest(name, ns string, mig *swiftv1alpha1.MigrationSpec) *swiftv1alpha1.SwiftGuest {
	return &swiftv1alpha1.SwiftGuest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       swiftv1alpha1.SwiftGuestSpec{Migration: mig},
	}
}

func boolPtr(b bool) *bool { return &b }

func evictReq(ns, name string, dryRun bool) admission.Request {
	r := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Name:      name,
			Namespace: ns,
		},
	}
	if dryRun {
		r.DryRun = boolPtr(true)
	}
	return r
}

func markerOf(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	var g swiftv1alpha1.SwiftGuest
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &g); err != nil {
		t.Fatalf("get guest %q: %v", name, err)
	}
	return g.Annotations[swiftv1alpha1.AnnotationDrainRequested]
}

func TestHandle(t *testing.T) {
	const ns = "default"
	vfioGuestSpec := func(name, policy string) *swiftv1alpha1.SwiftGuest {
		g := swiftGuest(name, ns, &swiftv1alpha1.MigrationSpec{DrainPolicy: policy})
		g.Spec.GPUProfileRef = &corev1.LocalObjectReference{Name: "gpu"}
		return g
	}
	sriovGuest := func(name, policy string) *swiftv1alpha1.SwiftGuest {
		g := swiftGuest(name, ns, &swiftv1alpha1.MigrationSpec{DrainPolicy: policy})
		g.Spec.Interfaces = []swiftv1alpha1.GuestInterface{{Name: "data", Type: swiftv1alpha1.InterfaceTypeSRIOV}}
		return g
	}

	tests := []struct {
		name        string
		objects     []client.Object
		req         admission.Request
		wantAllowed bool
		wantMarked  string // expected drain-requested marker value ("" = absent)
	}{
		{
			name:        "pod not found allows",
			objects:     nil,
			req:         evictReq(ns, "ghost", false),
			wantAllowed: true,
		},
		{
			name:        "non-guest pod allows",
			objects:     []client.Object{plainPod("app", ns, "worker-2")},
			req:         evictReq(ns, "app", false),
			wantAllowed: true,
		},
		{
			name:        "guest pod without SwiftGuest CR allows (orphan)",
			objects:     []client.Object{guestPod("g-pod", ns, "g", "worker-2")},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: true,
		},
		{
			name: "migratable default policy denies and marks",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				swiftGuest("g", ns, nil), // nil migration → defaults (enabled, Migrate)
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "worker-2",
		},
		{
			// A powered-off guest's launcher has exited: nothing to migrate,
			// and denying it blocked the drain.
			name: "exited launcher (Succeeded) allows without marking",
			objects: []client.Object{
				exitedPod(guestPod("g-pod", ns, "g", "worker-2"), corev1.PodSucceeded),
				swiftGuest("g", ns, nil),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: true,
			wantMarked:  "",
		},
		{
			name: "exited launcher (Failed) allows without marking",
			objects: []client.Object{
				exitedPod(guestPod("g-pod", ns, "g", "worker-2"), corev1.PodFailed),
				swiftGuest("g", ns, nil),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: true,
			wantMarked:  "",
		},
		{
			name: "dry-run denies but does not mark",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				swiftGuest("g", ns, nil),
			},
			req:         evictReq(ns, "g-pod", true),
			wantAllowed: false,
			wantMarked:  "",
		},
		{
			name: "migration disabled denies without marking",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				swiftGuest("g", ns, &swiftv1alpha1.MigrationSpec{Enabled: boolPtr(false)}),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "",
		},
		{
			name: "drainPolicy Block denies without marking",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				swiftGuest("g", ns, &swiftv1alpha1.MigrationSpec{DrainPolicy: swiftv1alpha1.DrainPolicyBlock}),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "",
		},
		{
			name: "VFIO guest with LiveMigrate denies without marking",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				vfioGuestSpec("g", swiftv1alpha1.DrainPolicyLiveMigrate),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "",
		},
		{
			name: "GPU guest with Migrate marks (offline release-and-reallocate)",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				vfioGuestSpec("g", swiftv1alpha1.DrainPolicyMigrate),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "worker-2",
		},
		{
			name: "SR-IOV guest with Migrate denies without marking (NIC reattach unsupported)",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				sriovGuest("g", swiftv1alpha1.DrainPolicyMigrate),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "",
		},
		{
			name: "LiveMigrate on non-VFIO guest denies and marks",
			objects: []client.Object{
				guestPod("g-pod", ns, "g", "worker-2"),
				swiftGuest("g", ns, &swiftv1alpha1.MigrationSpec{DrainPolicy: swiftv1alpha1.DrainPolicyLiveMigrate}),
			},
			req:         evictReq(ns, "g-pod", false),
			wantAllowed: false,
			wantMarked:  "worker-2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := scheme.Scheme
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.objects...).Build()
			h := &Handler{Client: c}

			resp := h.Handle(context.Background(), tc.req)

			if resp.Allowed != tc.wantAllowed {
				t.Fatalf("Allowed = %v, want %v (msg=%q)", resp.Allowed, tc.wantAllowed, respMsg(resp))
			}
			if !tc.wantAllowed {
				if resp.Result == nil || resp.Result.Code != http.StatusTooManyRequests {
					t.Errorf("deny must use 429 TooManyRequests so drain retries; got %+v", resp.Result)
				}
			}
			// Marker assertion only when a SwiftGuest exists.
			if hasGuest(tc.objects) {
				if got := markerOf(t, c, ns, "g"); got != tc.wantMarked {
					t.Errorf("drain-requested marker = %q, want %q", got, tc.wantMarked)
				}
			}
		})
	}
}

// TestHandle_MarkerIdempotent verifies a second eviction (marker already set
// to this node) is still denied and does not error.
func TestHandle_MarkerIdempotent(t *testing.T) {
	const ns = "default"
	s := scheme.Scheme
	g := swiftGuest("g", ns, nil)
	g.Annotations = map[string]string{swiftv1alpha1.AnnotationDrainRequested: "worker-2"}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(guestPod("g-pod", ns, "g", "worker-2"), g).Build()
	h := &Handler{Client: c}

	resp := h.Handle(context.Background(), evictReq(ns, "g-pod", false))
	if resp.Allowed {
		t.Fatalf("already-marked migratable guest must still be denied; got allowed")
	}
	if got := markerOf(t, c, ns, "g"); got != "worker-2" {
		t.Errorf("marker = %q, want worker-2 (unchanged)", got)
	}
}

// TestHandle_ReadErrors: a pod that cannot be read may have nothing to do with
// KubeSwift, so its eviction is allowed (#1071). A pod known to be a launcher
// stays denied when only its SwiftGuest cannot be read.
func TestHandle_ReadErrors(t *testing.T) {
	const ns = "default"
	for _, tc := range []struct {
		name        string
		fails       func(client.Object) bool
		wantAllowed bool
	}{
		{"pod read fails", func(o client.Object) bool { _, ok := o.(*corev1.Pod); return ok }, true},
		{"guest read fails", func(o client.Object) bool { _, ok := o.(*swiftv1alpha1.SwiftGuest); return ok }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
				WithObjects(guestPod("g-pod", ns, "g", "worker-2"), swiftGuest("g", ns, nil)).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tc.fails(obj) {
							return apierrors.NewTimeoutError("cache not synced", 0)
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				}).Build()

			resp := (&Handler{Client: c}).Handle(context.Background(), evictReq(ns, "g-pod", false))
			if resp.Allowed != tc.wantAllowed {
				t.Fatalf("Allowed = %v, want %v (msg=%q)", resp.Allowed, tc.wantAllowed, respMsg(resp))
			}
			if !tc.wantAllowed && resp.Result.Code != http.StatusTooManyRequests {
				t.Errorf("code = %d, want 429", resp.Result.Code)
			}
		})
	}
}

func hasGuest(objs []client.Object) bool {
	for _, o := range objs {
		if _, ok := o.(*swiftv1alpha1.SwiftGuest); ok {
			return true
		}
	}
	return false
}

func respMsg(r admission.Response) string {
	if r.Result == nil {
		return ""
	}
	return r.Result.Message
}
