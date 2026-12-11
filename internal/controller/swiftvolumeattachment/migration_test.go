package swiftvolumeattachment

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/hotplug"
)

// attachedEnv is a guest on node-a with one attached hot-plugged volume.
func attachedEnv(t *testing.T) *env {
	t.Helper()
	g := guest(true)
	g.Status.PodRef = &corev1.ObjectReference{Name: "vm"}
	e := newEnv(t, g, launcher("hotplug-volumes hotplug-migration"),
		claim("data", true, "pv-data"), csiPV("pv-data"), attachment("data", "data", time.Now()))
	e.reconcile()
	pods := e.attachmentPods("data")
	e.setPodPhase(&pods[0], corev1.PodRunning)
	e.reconcile()
	e.report(hotplug.Status{Name: "data", State: hotplug.StateAttached})
	e.reconcile()
	if got := e.sva("data"); got.Status.Phase != swiftv1alpha1.VolumeAttachmentAttached {
		t.Fatalf("setup: want Attached, got %s", got.Status.Phase)
	}
	return e
}

func (e *env) liveMigration(phase migrationv1alpha1.SwiftMigrationPhase) *migrationv1alpha1.SwiftMigration {
	e.t.Helper()
	mig := &migrationv1alpha1.SwiftMigration{
		ObjectMeta: metav1.ObjectMeta{Name: "mig", Namespace: ns},
		Spec: migrationv1alpha1.SwiftMigrationSpec{
			GuestRef: migrationv1alpha1.SwiftMigrationGuestRef{Name: "vm"},
			Target:   migrationv1alpha1.SwiftMigrationTarget{NodeName: "node-b"},
			Mode:     migrationv1alpha1.SwiftMigrationModeLive,
		},
		Status: migrationv1alpha1.SwiftMigrationStatus{Phase: phase, Mode: migrationv1alpha1.SwiftMigrationModeLive},
	}
	if err := e.c.Create(context.Background(), mig); err != nil {
		e.t.Fatal(err)
	}
	return mig
}

func (e *env) setMigrationPhase(mig *migrationv1alpha1.SwiftMigration, phase migrationv1alpha1.SwiftMigrationPhase) {
	e.t.Helper()
	mig.Status.Phase = phase
	if err := e.c.Update(context.Background(), mig); err != nil {
		e.t.Fatal(err)
	}
}

// destinationLauncher is the migration's destination launcher pod on node-b.
func (e *env) destinationLauncher() *corev1.Pod {
	e.t.Helper()
	// A receiving launcher reports its features only once it has the VM.
	p := launcher("")
	delete(p.Annotations, launcherFeaturesAnnotation)
	p.Name, p.UID, p.Spec.NodeName = "vm-mig-1", "dst-uid", "node-b"
	if err := e.c.Create(context.Background(), p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func podsByNode(pods []corev1.Pod) map[string]corev1.Pod {
	out := map[string]corev1.Pod{}
	for _, p := range pods {
		out[p.Spec.NodeName] = p
	}
	return out
}

func (e *env) runningOn(node string) corev1.Pod {
	e.t.Helper()
	p, ok := podsByNode(e.attachmentPods("data"))[node]
	if !ok {
		e.t.Fatalf("no attachment pod on %s", node)
	}
	e.setPodPhase(&p, corev1.PodRunning)
	return p
}

// A live migration keeps the volume on both nodes; after the cutover the
// source node's pod goes only once the source launcher is gone, and the set on
// the (destination) launcher is the one the migration handed it.
func TestLiveMigrationCommit(t *testing.T) {
	e := attachedEnv(t)
	srcAtt := e.runningOn("node-a")
	mig := e.liveMigration(migrationv1alpha1.SwiftMigrationPhasePreparing)

	e.reconcile()
	byNode := podsByNode(e.attachmentPods("data"))
	if len(byNode) != 2 || len(e.sva("data").Status.AttachmentPods) != 2 {
		t.Fatalf("want an attachment pod on node-a and node-b, got %v (recorded %v)", byNode, e.sva("data").Status.AttachmentPods)
	}
	dstAtt := e.runningOn("node-b")
	if set := e.set(); len(set) != 1 || set[0].AttachmentPodUID != srcAtt.UID {
		t.Fatalf("the source launcher's set must not change: %+v", set)
	}

	// The migration controller creates the destination with its set.
	dst := e.destinationLauncher()
	dstSet, _ := hotplug.EncodeVolumes([]hotplug.Volume{{Name: "data", Serial: e.sva("data").Status.Serial, PVName: "pv-data", AttachmentPodUID: dstAtt.UID}})
	dst.Annotations[hotplug.AnnotationVolumes] = dstSet
	if err := e.c.Update(context.Background(), dst); err != nil {
		t.Fatal(err)
	}
	e.setMigrationPhase(mig, migrationv1alpha1.SwiftMigrationPhaseStopAndCopy)
	e.reconcile()
	if len(e.attachmentPods("data")) != 2 {
		t.Fatalf("want both pods while transferring")
	}

	// Cutover: podRef moves to the destination; the source launcher is
	// still being deleted.
	var g swiftv1alpha1.SwiftGuest
	if err := e.c.Get(context.Background(), keyOf("vm"), &g); err != nil {
		t.Fatal(err)
	}
	g.Status.PodRef = &corev1.ObjectReference{Name: dst.Name}
	if err := e.c.Update(context.Background(), &g); err != nil {
		t.Fatal(err)
	}
	e.setMigrationPhase(mig, migrationv1alpha1.SwiftMigrationPhaseResuming)
	e.reconcile()
	if len(e.attachmentPods("data")) != 2 {
		t.Fatalf("the source node's pod must stay while the source launcher exists")
	}
	if got := e.sva("data"); got.Status.Phase == swiftv1alpha1.VolumeAttachmentPending {
		t.Fatalf("an unreported destination is not an old launcher: got %s/%s", got.Status.Phase, reason(got))
	}
	if p, ok := podsByNode(e.attachmentPods("data"))["node-b"]; !ok || p.UID != dstAtt.UID {
		t.Fatalf("the destination's attachment pod must be kept at cutover")
	}
	if got := e.dstAnnotation(dst.Name); got != dstSet {
		t.Fatalf("the destination's set changed at cutover:\n got %s\nwant %s", got, dstSet)
	}

	if err := e.c.Delete(context.Background(), e.launcher()); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	byNode = podsByNode(e.attachmentPods("data"))
	if _, ok := byNode["node-a"]; ok || len(byNode) != 1 {
		t.Fatalf("want only node-b's pod once the source launcher is gone, got %v", byNode)
	}
	e.reconcile() // the record goes once the pod is gone
	if rec := e.sva("data").Status.AttachmentPods; len(rec) != 1 || rec[0].UID != dstAtt.UID {
		t.Fatalf("recorded %+v", rec)
	}
}

// An aborted migration leaves the source's pod alone and removes the
// destination node's pod only once the destination launcher is gone.
func TestLiveMigrationAbort(t *testing.T) {
	e := attachedEnv(t)
	srcAtt := e.runningOn("node-a")
	mig := e.liveMigration(migrationv1alpha1.SwiftMigrationPhasePreparing)
	e.reconcile()
	e.runningOn("node-b")
	dst := e.destinationLauncher()

	e.setMigrationPhase(mig, migrationv1alpha1.SwiftMigrationPhaseFailed)
	e.reconcile()
	if len(e.attachmentPods("data")) != 2 {
		t.Fatalf("the destination node's pod must stay while the destination launcher exists")
	}
	if err := e.c.Delete(context.Background(), dst); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	byNode := podsByNode(e.attachmentPods("data"))
	if p, ok := byNode["node-a"]; !ok || len(byNode) != 1 || p.UID != srcAtt.UID {
		t.Fatalf("want only the source's pod, got %v", byNode)
	}
	if set := e.set(); len(set) != 1 || set[0].AttachmentPodUID != srcAtt.UID {
		t.Fatalf("set %+v", set)
	}
}

// Deleting an attachment during a live migration does not unplug the disk
// from a VM being transferred.
func TestDetachWaitsForLiveMigration(t *testing.T) {
	e := attachedEnv(t)
	e.runningOn("node-a")
	mig := e.liveMigration(migrationv1alpha1.SwiftMigrationPhaseStopAndCopy)
	e.reconcile()
	e.runningOn("node-b")
	if err := e.c.Delete(context.Background(), e.sva("data")); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	got := e.sva("data")
	if got.Status.Phase != swiftv1alpha1.VolumeAttachmentDetaching || reason(got) != swiftv1alpha1.VolumeAttachmentReasonMigrationInProgress {
		t.Fatalf("want Detaching/MigrationInProgress, got %s/%s", got.Status.Phase, reason(got))
	}
	if len(e.set()) != 1 || len(e.attachmentPods("data")) != 2 {
		t.Fatalf("want the volume kept in the set and on both nodes")
	}

	// Migration ends (failed, no destination launcher): detach proceeds.
	e.setMigrationPhase(mig, migrationv1alpha1.SwiftMigrationPhaseFailed)
	e.reconcile()
	if len(e.set()) != 0 {
		t.Fatalf("want the volume out of the set once the migration ended")
	}
}

// A new attachment waits while a live migration runs.
func TestNewAttachmentWaitsForLiveMigration(t *testing.T) {
	e := attachedEnv(t)
	e.liveMigration(migrationv1alpha1.SwiftMigrationPhasePreparing)
	if err := e.c.Create(context.Background(), claim("more", true, "pv-more")); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Create(context.Background(), csiPV("pv-more")); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Create(context.Background(), attachment("more", "more", time.Now().Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if got := e.sva("more"); got.Status.Phase != swiftv1alpha1.VolumeAttachmentPending || reason(got) != swiftv1alpha1.VolumeAttachmentReasonMigrationInProgress {
		t.Fatalf("want Pending/MigrationInProgress, got %s/%s", got.Status.Phase, reason(got))
	}
	if len(e.attachmentPods("more")) != 0 {
		t.Fatalf("no attachment pod for a waiting attachment")
	}
}

func (e *env) dstAnnotation(name string) string {
	e.t.Helper()
	var p corev1.Pod
	if err := e.c.Get(context.Background(), keyOf(name), &p); err != nil {
		e.t.Fatal(err)
	}
	return p.Annotations[hotplug.AnnotationVolumes]
}

func keyOf(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: name}
}
