package swiftmigration

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/migrationcert"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/migrationsidecar"
)

// checkPodVolumes fails on what the API server would refuse: duplicate names,
// and mounts of a volume the pod does not have.
func checkPodVolumes(t *testing.T, pod *corev1.Pod) map[string]corev1.Volume {
	t.Helper()
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Spec.Volumes {
		if _, dup := vols[v.Name]; dup {
			t.Errorf("duplicate volume %q", v.Name)
		}
		vols[v.Name] = v
	}
	names := map[string]bool{}
	for _, c := range pod.Spec.Containers {
		if names[c.Name] {
			t.Errorf("duplicate container %q", c.Name)
		}
		names[c.Name] = true
		if c.Name == LauncherContainerName {
			continue // the template launcher does not list its volumes
		}
		for _, m := range c.VolumeMounts {
			if _, ok := vols[m.Name]; !ok {
				t.Errorf("container %q mounts missing volume %q", c.Name, m.Name)
			}
		}
	}
	return vols
}

func secretMountedBy(t *testing.T, c *corev1.Container, vols map[string]corev1.Volume) string {
	t.Helper()
	for _, m := range c.VolumeMounts {
		if m.MountPath == migrationsidecar.TLSDir {
			if s := vols[m.Name].Secret; s != nil {
				return s.SecretName
			}
		}
	}
	return ""
}

// A guest can live-migrate under mTLS again from the pod its last migration
// built, any number of times, without a restart in between.
func TestNewDstPod_MTLS_DestinationCanBeTheNextSource(t *testing.T) {
	scheme := testScheme(t)
	guest := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "default", UID: "guest-uid"}}
	src := templateSrcPod("guest", "default")
	nodes := []string{"worker-1", "worker-2"}

	for hop, uid := range []string{"aaaaaaaa1", "bbbbbbbb2", "cccccccc3"} {
		from, to := nodes[hop%2], nodes[(hop+1)%2]
		mig := newMigrationWithUID("m", "default", uid)
		mig.Spec.Target.NodeName = to
		dst, err := newDstPod(mig, guest, src, scheme, dstSidecarConfig{mtlsEnabled: true, srcNodeName: from, dstNodeName: to}, "", nil)
		if err != nil {
			t.Fatalf("hop %d: %v", hop, err)
		}
		vols := checkPodVolumes(t, dst)
		if len(dst.Spec.Containers) != len(templateSrcPod("guest", "default").Spec.Containers)+2 {
			t.Fatalf("hop %d: want the launcher and two sidecars, got %d containers", hop, len(dst.Spec.Containers))
		}

		if !sourcePodMTLSReady(dst) {
			t.Fatalf("hop %d: the destination pod cannot be the next migration's source", hop)
		}
		if sourceSidecarStale(dst) {
			t.Errorf("hop %d: a new destination pod reported stale", hop)
		}
		cl := sourceClientSidecar(dst)
		if cl.Name != migrationsidecar.ClientContainerName {
			t.Errorf("hop %d: client container is %q", hop, cl.Name)
		}
		if got, want := secretMountedBy(t, cl, vols), swiftguest.PerGuestMigrationIdentitySecretName("guest"); got != want {
			t.Errorf("hop %d: client identity Secret %q, want %q", hop, got, want)
		}
		if vols[migrationsidecar.InputVolumeName].DownwardAPI == nil {
			t.Errorf("hop %d: the client has no input volume", hop)
		}
		for i := range dst.Spec.Containers {
			c := &dst.Spec.Containers[i]
			if c.Name != migrationsidecar.ContainerName {
				continue
			}
			if containerEnv(c, migrationsidecar.EnvRole) != migrationsidecar.RoleServer || containerEnv(c, migrationsidecar.EnvCheckHost) != from {
				t.Errorf("hop %d: server env %+v, want role server pinned to %q", hop, c.Env, from)
			}
			if got, want := secretMountedBy(t, c, vols), migrationcert.MigrationNodeSecretName(to); got != want {
				t.Errorf("hop %d: server identity Secret %q, want %q", hop, got, want)
			}
		}
		// The client takes the local port the receiving hypervisor needs as
		// soon as it has inputs, so it must not inherit the last migration's.
		for _, k := range []string{migrationsidecar.AnnotationDstPodIP, migrationsidecar.AnnotationPeerSAN} {
			if v, ok := dst.Annotations[k]; ok {
				t.Errorf("hop %d: destination inherited %s=%q", hop, k, v)
			}
		}

		src = dst.DeepCopy()
		src.Annotations[migrationsidecar.AnnotationDstPodIP] = "10.244.9.9"
		src.Annotations[migrationsidecar.AnnotationPeerSAN] = from
	}
}

// A destination pod from an older version has only the server: still refused.
func TestSourcePodMTLSReady_ServerOnly(t *testing.T) {
	pod := templateSrcPod("guest", "default")
	pod.Spec.Containers = append(pod.Spec.Containers, dstStunnelSidecar("worker-1"))
	if sourcePodMTLSReady(pod) {
		t.Error("a pod with only the server sidecar cannot send")
	}
}

func TestClearSourceIdentity(t *testing.T) {
	identity := func(owner string) *corev1.Secret {
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: swiftguest.PerGuestMigrationIdentitySecretName("guest"), Namespace: "default",
				Labels: map[string]string{"app.kubernetes.io/component": "migration-mtls"},
			},
			Data: map[string][]byte{"tls.key": []byte("KEY")},
		}
		if owner != "" {
			s.Annotations = map[string]string{migrationsidecar.AnnotationIdentityMigration: owner}
		}
		return s
	}
	unlabelled := identity("mine")
	unlabelled.Labels = nil

	for name, tc := range map[string]struct {
		sec  *corev1.Secret
		off  bool
		want int
	}{
		"filled by this migration":         {sec: identity("mine")},
		"filled by an older controller":    {sec: identity("")},
		"filled since by a later one":      {sec: identity("other"), want: 1},
		"not a Secret KubeSwift created":   {sec: unlabelled, want: 1},
		"mTLS off":                         {sec: identity("mine"), off: true, want: 1},
		"already empty":                    {sec: func() *corev1.Secret { s := identity("mine"); s.Data = nil; return s }()},
		"no Secret (never migrated, gone)": {},
	} {
		t.Run(name, func(t *testing.T) {
			mig := terminalLiveMig("m", "default", "worker-2")
			mig.UID = "mine"
			mig.Spec.GuestRef.Name = "guest"
			objs := []client.Object{mig}
			if tc.sec != nil {
				objs = append(objs, tc.sec)
			}
			r := cleanupReconciler(t, objs...)
			r.MigrationMTLSEnabled = !tc.off
			if err := r.clearSourceIdentity(context.Background(), mig); err != nil {
				t.Fatal(err)
			}
			if tc.sec == nil {
				return
			}
			var got corev1.Secret
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(tc.sec), &got); err != nil {
				t.Fatalf("the Secret must stay, the launcher pod mounts it: %v", err)
			}
			if len(got.Data) != tc.want {
				t.Errorf("keys left: %d, want %d", len(got.Data), tc.want)
			}
		})
	}
}

// A second migration takes the Secret over, so the first one's late cleanup
// must not empty it, even when both start from the same node.
func TestSourceIdentity_LateCleanupLeavesTheNextMigrationAlone(t *testing.T) {
	ctx := context.Background()
	guest := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "default", UID: "guest-uid"}}
	node := copiedNodeIdentity("kubeswift-system", "worker-1")
	r := cleanupReconciler(t, guest, node)
	first, second := terminalLiveMig("m1", "default", "worker-2"), terminalLiveMig("m2", "default", "worker-2")
	first.UID, second.UID = "one", "two"
	first.Spec.GuestRef.Name, second.Spec.GuestRef.Name = "guest", "guest"

	keys := func() int {
		var s corev1.Secret
		if err := r.Get(ctx, client.ObjectKey{Namespace: "default", Name: swiftguest.PerGuestMigrationIdentitySecretName("guest")}, &s); err != nil {
			t.Fatal(err)
		}
		return len(s.Data)
	}
	if err := r.populateSourceIdentity(ctx, first, guest, "worker-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.populateSourceIdentity(ctx, second, guest, "worker-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.clearSourceIdentity(ctx, first); err != nil || keys() == 0 {
		t.Fatalf("the first migration emptied the second's identity (err=%v)", err)
	}
	if err := r.clearSourceIdentity(ctx, second); err != nil || keys() != 0 {
		t.Fatalf("the second migration left its key behind (err=%v)", err)
	}
}
