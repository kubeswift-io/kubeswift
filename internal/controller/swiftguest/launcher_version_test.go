package swiftguest

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/resolved"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
	"github.com/kubeswift-io/kubeswift/internal/snapshot/clonecommon"
)

func TestMapPodToStatus_LauncherUpToDate(t *testing.T) {
	t.Setenv(LauncherImageEnv, "reg/swiftletd:v2")
	for _, c := range []struct {
		name, image, ch string
		phase           corev1.PodPhase
		status          metav1.ConditionStatus // "" = no condition
		reason          string
	}{
		{"current", "reg/swiftletd:v2", clonecommon.CloudHypervisorVersion, corev1.PodRunning, metav1.ConditionTrue, swiftv1alpha1.LauncherReasonCurrent},
		{"outdated", "reg/swiftletd:v1", clonecommon.CloudHypervisorVersion, corev1.PodRunning, metav1.ConditionFalse, swiftv1alpha1.LauncherReasonOutdated},
		{"too old to report a version", "reg/swiftletd:v0", "", corev1.PodRunning, metav1.ConditionFalse, swiftv1alpha1.LauncherReasonRestartRequired},
		{"newer Cloud Hypervisor (rollback)", "reg/swiftletd:v3", "v99.0", corev1.PodRunning, metav1.ConditionFalse, swiftv1alpha1.LauncherReasonRestartRequired},
		{"not running yet", "reg/swiftletd:v1", "", corev1.PodPending, "", ""},
		{"finished", "reg/swiftletd:v1", clonecommon.CloudHypervisorVersion, corev1.PodSucceeded, "", ""},
		{"failed", "reg/swiftletd:v1", clonecommon.CloudHypervisorVersion, corev1.PodFailed, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "g", Annotations: map[string]string{}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "sidecar", Image: "x"}, {Name: LauncherContainerName, Image: c.image}}},
				Status:     corev1.PodStatus{Phase: c.phase},
			}
			if c.ch != "" {
				pod.Annotations[PodAnnotationGuestHypervisorVersion] = c.ch
			}
			// The previous launcher was outdated: its condition must not stand.
			status := &swiftv1alpha1.SwiftGuestStatus{Conditions: []metav1.Condition{{
				Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionFalse, Reason: "Stale"}}}
			MapPodToStatus(&swiftv1alpha1.SwiftGuest{}, pod, status)
			got := apimeta.FindStatusCondition(status.Conditions, swiftv1alpha1.ConditionLauncherUpToDate)
			if c.status == "" {
				if got != nil {
					t.Fatalf("want no condition, got %+v", got)
				}
				return
			}
			if got == nil || got.Status != c.status || got.Reason != c.reason {
				t.Fatalf("got %+v, want %s/%s", got, c.status, c.reason)
			}
		})
	}
}

func TestClearRunState_DropsLauncherUpToDate(t *testing.T) {
	status := &swiftv1alpha1.SwiftGuestStatus{Conditions: []metav1.Condition{{
		Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionFalse}}}
	ClearRunState(status, "r", "m")
	if len(status.Conditions) != 0 {
		t.Fatalf("conditions = %+v", status.Conditions)
	}
}

func TestCheckLauncherUpgradePath(t *testing.T) {
	class := func(name string, mode corev1.PersistentVolumeAccessMode, vol corev1.PersistentVolumeMode, shared bool) *swiftv1alpha1.SwiftGuestClass {
		c := &swiftv1alpha1.SwiftGuestClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
		c.Spec.Storage = &swiftv1alpha1.StorageSpec{AccessMode: mode, VolumeMode: vol}
		c.Spec.SharedBaseDisk = shared
		return c
	}
	block := corev1.PersistentVolumeBlock
	pvc := func(name string, mode corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
			Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{mode}, VolumeMode: &block}}
	}
	base := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "udn", Labels: map[string]string{resolved.OVNPrimaryUDNNamespaceLabel: ""}}},
		class("rwx", corev1.ReadWriteMany, block, false), class("rwo", corev1.ReadWriteOnce, corev1.PersistentVolumeFilesystem, false),
		class("shared", corev1.ReadWriteMany, block, true),
		pvc("mine-rwx", corev1.ReadWriteMany), pvc("mine-rwo", corev1.ReadWriteOnce),
		&swiftv1alpha1.SwiftVolumeAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "plug"},
			Spec: swiftv1alpha1.SwiftVolumeAttachmentSpec{GuestRef: corev1.LocalObjectReference{Name: "hotplugged"},
				PVCRef: corev1.LocalObjectReference{Name: "mine-rwo"}}},
	}
	off := false
	for _, c := range []struct {
		name string
		edit func(*swiftv1alpha1.SwiftGuest)
		want string // part of the message; "" = stays Outdated
	}{
		{"can live-migrate", func(*swiftv1alpha1.SwiftGuest) {}, ""},
		{"ReadWriteOnce root disk", func(g *swiftv1alpha1.SwiftGuest) { g.Spec.GuestClassRef.Name = "rwo" }, "accessMode=ReadWriteOnce"},
		{"shared base disk", func(g *swiftv1alpha1.SwiftGuest) { g.Spec.GuestClassRef.Name = "shared" }, "sharedBaseDisk: true"},
		{"class is gone", func(g *swiftv1alpha1.SwiftGuest) { g.Spec.GuestClassRef.Name = "nope" }, ""},
		{"GPU", func(g *swiftv1alpha1.SwiftGuest) { g.Spec.GPUProfileRef = &corev1.LocalObjectReference{Name: "p"} }, "VFIO"},
		{"virtio-fs", func(g *swiftv1alpha1.SwiftGuest) { g.Spec.Filesystems = make([]swiftv1alpha1.Filesystem, 1) }, "node-local virtio"},
		{"migration disabled", func(g *swiftv1alpha1.SwiftGuest) { g.Spec.Migration = &swiftv1alpha1.MigrationSpec{Enabled: &off} }, "spec.migration.enabled"},
		{"primary UDN", func(g *swiftv1alpha1.SwiftGuest) { g.Namespace = "udn" }, "primary OVN-Kubernetes"},
		{"kernel boot needs no storage", func(g *swiftv1alpha1.SwiftGuest) {
			g.Spec.KernelRef, g.Spec.GuestClassRef.Name = &corev1.LocalObjectReference{Name: "k"}, "rwo"
		}, ""},
		{"own RWO PVC", func(g *swiftv1alpha1.SwiftGuest) {
			g.Spec.RootPVCRef = &corev1.LocalObjectReference{Name: "mine-rwo"}
		}, "not ReadWriteMany"},
		{"own RWX PVC", func(g *swiftv1alpha1.SwiftGuest) {
			g.Spec.RootPVCRef = &corev1.LocalObjectReference{Name: "mine-rwx"}
		}, ""},
		{"hot-plugged RWO volume can be detached", func(g *swiftv1alpha1.SwiftGuest) { g.Name = "hotplugged" }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "g"}}
			g.Spec.GuestClassRef.Name = "rwx"
			c.edit(g)
			status := outdatedStatus()
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(base...).Build()
			if err := checkLauncherUpgradePath(context.Background(), cl, g, status); err != nil {
				t.Fatal(err)
			}
			got := status.Conditions[0]
			if c.want == "" {
				if got.Reason != swiftv1alpha1.LauncherReasonOutdated {
					t.Fatalf("got %+v", got)
				}
				return
			}
			if got.Reason != swiftv1alpha1.LauncherReasonRestartRequired || got.Status != metav1.ConditionFalse ||
				!strings.Contains(got.Message, c.want) || !strings.HasPrefix(got.Message, "running a, the current one is b; ") {
				t.Fatalf("got %+v, want RestartRequired with %q", got, c.want)
			}
		})
	}

	// A current launcher asks nothing of the API; a failed read is an error,
	// not a verdict.
	failing := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("boom")
		}}).Build()
	g := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "g"}}
	current := &swiftv1alpha1.SwiftGuestStatus{Conditions: []metav1.Condition{{Type: swiftv1alpha1.ConditionLauncherUpToDate,
		Status: metav1.ConditionTrue, Reason: swiftv1alpha1.LauncherReasonCurrent}}}
	if err := checkLauncherUpgradePath(context.Background(), failing, g, current); err != nil {
		t.Errorf("current: %v", err)
	}
	status := outdatedStatus()
	if err := checkLauncherUpgradePath(context.Background(), failing, g, status); err == nil ||
		status.Conditions[0].Reason != swiftv1alpha1.LauncherReasonOutdated {
		t.Errorf("failed read: err=%v, %+v", err, status.Conditions[0])
	}
}

func outdatedStatus() *swiftv1alpha1.SwiftGuestStatus {
	return &swiftv1alpha1.SwiftGuestStatus{Conditions: []metav1.Condition{{
		Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: metav1.ConditionFalse,
		Reason: swiftv1alpha1.LauncherReasonOutdated, Message: "running a, the current one is b; a live migration moves it"}}}
}
