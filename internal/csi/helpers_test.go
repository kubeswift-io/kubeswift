package csi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	mount "k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
)

const testNS = "tenant-a"

// attachMode is what the stand-in attachment controller does with a new
// SwiftVolumeAttachment.
type attachMode int

const (
	attachNow attachMode = iota
	attachNever
	attachFail
)

// fakeInfra is an infrastructure namespace with a stand-in attachment
// controller: a created SwiftVolumeAttachment gets a serial and, in attachNow
// mode, is Attached at once and its disk appears under devDir.
type fakeInfra struct {
	c      client.Client
	devDir string
	mode   attachMode
}

func serialFor(name string) string {
	s := sha256.Sum256([]byte(name))
	return "ks" + hex.EncodeToString(s[:])[:18]
}

func newFakeInfra(t *testing.T, objs ...client.Object) *fakeInfra {
	t.Helper()
	f := &fakeInfra{devDir: t.TempDir()}
	f.c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if sva, ok := o.(*swiftv1alpha1.SwiftVolumeAttachment); ok {
				sva.Status.Serial = serialFor(sva.Name)
				switch f.mode {
				case attachNow:
					sva.Status.Phase = swiftv1alpha1.VolumeAttachmentAttached
					disk := filepath.Join(f.devDir, "disk-"+sva.Status.Serial)
					if err := os.WriteFile(disk, nil, 0o600); err != nil {
						return err
					}
					if err := os.Symlink(disk, filepath.Join(f.devDir, "virtio-"+sva.Status.Serial)); err != nil && !os.IsExist(err) {
						return err
					}
				case attachFail:
					sva.Status.Phase = swiftv1alpha1.VolumeAttachmentFailed
					sva.Status.Conditions = []metav1.Condition{{Type: swiftv1alpha1.VolumeAttachmentConditionReady, Status: metav1.ConditionFalse,
						Reason: swiftv1alpha1.VolumeAttachmentReasonVolumeUnsupported, Message: "no"}}
				default:
					sva.Status.Phase = swiftv1alpha1.VolumeAttachmentAttaching
				}
			}
			return c.Create(ctx, o, opts...)
		}}).Build()
	return f
}

func guestObj(name string) *swiftv1alpha1.SwiftGuest {
	return &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS}}
}

func foreignPVC(name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS}}
}

func (f *fakeInfra) controller() *ControllerServer {
	return &ControllerServer{Client: f.c, Namespace: testNS, Cluster: "c1", Guests: NodeNameResolver{}, Wait: 1, Poll: 1}
}

// fakeMounter is a mount.FakeMounter whose FormatAndMount mounts and records
// the filesystem type.
type fakeMounter struct {
	*mount.FakeMounter
	formatted []string
}

func newFakeMounter() *fakeMounter {
	return &fakeMounter{FakeMounter: mount.NewFakeMounter(nil)}
}

func (m *fakeMounter) FormatAndMount(source, target, fstype string, options []string) error {
	m.formatted = append(m.formatted, source+":"+fstype)
	return m.Mount(source, target, fstype, options)
}
