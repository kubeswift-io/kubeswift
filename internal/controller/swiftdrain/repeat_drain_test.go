package swiftdrain

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
)

// TestReconcile_FinishedMigrationOfEarlierDrain: the migration name is fixed per
// guest and node, so a second drain of a node finds the first one's finished
// migration. It must be replaced when the guest has come back, and left alone
// when it only just finished.
func TestReconcile_FinishedMigrationOfEarlierDrain(t *testing.T) {
	const draining = "worker-2"
	migCreated := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	tests := []struct {
		name       string
		migPhase   migrationv1alpha1.SwiftMigrationPhase
		guestPhase swiftv1alpha1.SwiftGuestPhase
		podNode    string        // "" = no pod
		podAge     time.Duration // relative to the migration's creation
		notOwned   bool
		replaced   bool
		marker     bool
	}{
		{name: "guest came back", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, podNode: draining, podAge: 10 * time.Minute, replaced: true, marker: true},
		{name: "cache behind the cutover: source pod", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, podNode: draining, podAge: -time.Hour, marker: true},
		{name: "source pod from the same second", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, podNode: draining, marker: true},
		{name: "cache behind the cutover: new pod on the target", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, podNode: "worker-1", podAge: time.Minute, marker: true},
		{name: "no pod", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, marker: true},
		{name: "pod of something else", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, podNode: draining, podAge: time.Minute, notOwned: true, marker: true},
		{name: "came back, then powered off", migPhase: migrationv1alpha1.SwiftMigrationPhaseCompleted, guestPhase: swiftv1alpha1.SwiftGuestPhaseStopped, podNode: draining, podAge: time.Minute},
		{name: "failed migration is never retried by itself", migPhase: migrationv1alpha1.SwiftMigrationPhaseFailed, podNode: draining, podAge: time.Minute, marker: true},
		{name: "running migration", migPhase: migrationv1alpha1.SwiftMigrationPhaseStopAndCopy, podNode: draining, podAge: time.Minute, marker: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := guest("g", drain(draining), statusNode(draining))
			g.Status.Phase = tt.guestPhase
			old := drainMig(drainMigrationName("g", draining), tt.migPhase)
			old.UID = "old"
			old.CreationTimestamp = metav1.NewTime(migCreated)
			r, c := newR(g, old, node(draining, cordoned), node("worker-1"), smallClass())
			if tt.podNode != "" {
				isController := true
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: ns, CreationTimestamp: metav1.NewTime(migCreated.Add(tt.podAge))},
					Spec:       corev1.PodSpec{NodeName: tt.podNode},
				}
				if !tt.notOwned {
					pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "swift.kubeswift.io/v1alpha1", Kind: "SwiftGuest", Name: "g", UID: g.UID, Controller: &isController}}
				}
				if err := c.Create(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
			}

			reconcileGuest(t, r, "g")
			reconcileGuest(t, r, "g")

			migs := listMigs(t, c)
			if len(migs) != 1 {
				t.Fatalf("got %d migrations, want 1", len(migs))
			}
			if got := migs[0].UID != types.UID("old"); got != tt.replaced {
				t.Errorf("migration replaced = %v, want %v", got, tt.replaced)
			}
			if tt.replaced && (migs[0].Name != old.Name || migs[0].Spec.Target.NodeName != "worker-1") {
				t.Errorf("new migration = %s to %q, want %s to worker-1", migs[0].Name, migs[0].Spec.Target.NodeName, old.Name)
			}
			if _, got := getGuest(t, c, "g").Annotations[swiftv1alpha1.AnnotationDrainRequested]; got != tt.marker {
				t.Errorf("drain marker present = %v, want %v", got, tt.marker)
			}
		})
	}
}
