package swiftmigration

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/snapshot/clonecommon"
)

// upgradeSrcPod is a launcher pod on the old launcher with a network-init and
// a companion container, both kinds the swap must tell apart.
func upgradeSrcPod(chVersion string) *corev1.Pod {
	pod := templateSrcPod("guest", "default")
	pod.Spec.Containers[0].Image = oldLauncher
	pod.Spec.InitContainers = []corev1.Container{{Name: "network-init", Image: oldLauncher}}
	pod.Spec.Containers = append(pod.Spec.Containers,
		corev1.Container{Name: "console", Image: "ghcr.io/test/companion:v1"},
		// A container the controller does not build, on the launcher image.
		corev1.Container{Name: "operator-extra", Image: oldLauncher})
	if chVersion != "" {
		pod.Annotations[swiftguest.PodAnnotationGuestHypervisorVersion] = chVersion
	}
	return pod
}

func TestLauncherUpgradePlan(t *testing.T) {
	t.Setenv(swiftguest.LauncherImageEnv, newLauncher)
	for _, c := range []struct {
		name, ch string
		schema   string
		ok       bool
	}{
		{"same Cloud Hypervisor (swiftletd only)", clonecommon.CloudHypervisorVersion, "", true},
		{"unknown version", "", "", false},
		{"newer than the target", "v99.0", "", false},
		{"three releases back", "v1.0", "", false},
		{"schema annotated", clonecommon.CloudHypervisorVersion, "1", true},
		{"schema unparseable", clonecommon.CloudHypervisorVersion, "x", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := upgradeSrcPod(c.ch)
			if c.schema != "" {
				src.Annotations[swiftguest.PodAnnotationLauncherPodSchema] = c.schema
			}
			plan, refusal := launcherUpgradePlan(src)
			if (refusal == "") != c.ok {
				t.Fatalf("refusal %q, want allowed=%v", refusal, c.ok)
			}
			if c.ok && (plan.FromImage != oldLauncher || plan.ToImage != newLauncher ||
				plan.FromHypervisorVersion != c.ch || plan.ToHypervisorVersion != clonecommon.CloudHypervisorVersion) {
				t.Errorf("plan = %+v", plan)
			}
		})
	}
}

func TestNewDstPod_LauncherUpgradeSwapsOnlyControllerContainers(t *testing.T) {
	scheme := testScheme(t)
	guest := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "default", UID: "guest-uid"}}
	src := upgradeSrcPod(clonecommon.CloudHypervisorVersion)

	mig := newMigrationWithUID("mig-a", "default", "abcdef1234567890abcdef1234567890")
	mig.Spec.Target.NodeName = "worker-2"
	kept, err := newDstPod(mig, guest, src, scheme, dstSidecarConfig{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := podImagesDiff(kept, src); d != "" {
		t.Errorf("launcher Keep changed images: %s", d)
	}

	mig.Status.LauncherUpgrade = &migrationv1alpha1.LauncherUpgradeStatus{FromImage: oldLauncher, ToImage: newLauncher}
	dst, err := newDstPod(mig, guest, src, scheme, dstSidecarConfig{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"network-init":        newLauncher,
		LauncherContainerName: newLauncher,
		"console":             "ghcr.io/test/companion:v1",
		"operator-extra":      oldLauncher,
	}
	for _, c := range append(append([]corev1.Container{}, dst.Spec.InitContainers...), dst.Spec.Containers...) {
		if want[c.Name] != c.Image {
			t.Errorf("container %q image %q, want %q", c.Name, c.Image, want[c.Name])
		}
	}
	if src.Spec.Containers[0].Image != oldLauncher {
		t.Error("swap mutated the source pod")
	}
}

// The handover check rebuilds the expected destination from the RECORDED
// target: a controller upgraded mid-Preparing (new default image) must still
// accept the destination it created, and refuse one on any other image.
func TestLauncherUpgrade_HandoverUsesRecordedTarget(t *testing.T) {
	scheme := testScheme(t)
	guest := &swiftv1alpha1.SwiftGuest{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "default", UID: "guest-uid"}}
	src := upgradeSrcPod(clonecommon.CloudHypervisorVersion)
	mig := newMigrationWithUID("mig-a", "default", "abcdef1234567890abcdef1234567890")
	mig.Spec.Target.NodeName = "worker-2"
	mig.Status.LauncherUpgrade = &migrationv1alpha1.LauncherUpgradeStatus{FromImage: oldLauncher, ToImage: newLauncher}

	created, err := newDstPod(mig, guest, src, scheme, dstSidecarConfig{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(swiftguest.LauncherImageEnv, "ghcr.io/test/swiftletd:v3.0.0")
	expected, err := newDstPod(mig, guest, src, scheme, dstSidecarConfig{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := podImagesDiff(created, expected); d != "" {
		t.Errorf("destination refused after a controller upgrade: %s", d)
	}
	created.Spec.Containers[0].Image = "ghcr.io/evil/swiftletd:v2.0.0"
	if d := podImagesDiff(created, expected); !strings.Contains(d, LauncherContainerName) {
		t.Errorf("patched destination accepted (diff %q)", d)
	}
}

// End to end through Validating and Preparing: launcher Upgrade moves the
// destination to the controller's image; a source that cannot move fails the
// migration with LauncherUpgradeUnsupported and creates no destination.
func TestLiveMigration_LauncherUpgrade(t *testing.T) {
	t.Setenv(swiftguest.LauncherImageEnv, newLauncher)
	for _, c := range []struct {
		name, ch string
		ok       bool
	}{
		{"compatible", clonecommon.CloudHypervisorVersion, true},
		{"version unknown", "", false},
		{"downgrade", "v99.0", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			objs := explicitObjs("guest", oldLauncher)
			src := objs[len(objs)-1].(*corev1.Pod)
			if c.ch != "" {
				src.Annotations = map[string]string{swiftguest.PodAnnotationGuestHypervisorVersion: c.ch}
			}
			mig := liveMigration()
			mig.Spec.Launcher = migrationv1alpha1.SwiftMigrationLauncherUpgrade
			dst, res := migrateToPreparing(t, objs, mig, validateLive)
			if !c.ok {
				if res == nil || res.FailureReason != migrationv1alpha1.FailureReasonLauncherUpgradeUnsupported {
					t.Fatalf("want LauncherUpgradeUnsupported, got %+v", res)
				}
				return
			}
			if res != nil {
				t.Fatalf("upgrade refused: reason=%s msg=%q err=%v", res.FailureReason, res.FailureMsg, res.Err)
			}
			assertDstImages(t, dst, newLauncher)
			if up := mig.Status.LauncherUpgrade; up == nil || up.FromImage != oldLauncher || up.ToImage != newLauncher {
				t.Errorf("status.launcherUpgrade = %+v", up)
			}
		})
	}
}

// UpgradeIfCompatible moves the guest when Upgrade would, and otherwise
// migrates it on its own launcher and says so.
func TestLiveMigration_LauncherUpgradeIfCompatible(t *testing.T) {
	for _, c := range []struct {
		name, ch, current string
		wantImage         string
		upgraded, kept    bool
	}{
		{"compatible", clonecommon.CloudHypervisorVersion, newLauncher, newLauncher, true, false},
		{"version unknown", "", newLauncher, oldLauncher, false, true},
		{"downgrade", "v99.0", newLauncher, oldLauncher, false, true},
		{"already current", clonecommon.CloudHypervisorVersion, oldLauncher, oldLauncher, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(swiftguest.LauncherImageEnv, c.current)
			objs := explicitObjs("guest", oldLauncher)
			src := objs[len(objs)-1].(*corev1.Pod)
			if c.ch != "" {
				src.Annotations = map[string]string{swiftguest.PodAnnotationGuestHypervisorVersion: c.ch}
			}
			mig := liveMigration()
			mig.Spec.Launcher = migrationv1alpha1.SwiftMigrationLauncherUpgradeIfCompatible
			dst, res := migrateToPreparing(t, objs, mig, validateLive)
			if res != nil {
				t.Fatalf("migration stopped: reason=%s msg=%q err=%v", res.FailureReason, res.FailureMsg, res.Err)
			}
			assertDstImages(t, dst, c.wantImage)
			if got := mig.Status.LauncherUpgrade != nil; got != c.upgraded {
				t.Errorf("status.launcherUpgrade = %+v", mig.Status.LauncherUpgrade)
			}
			cond := apimeta.FindStatusCondition(mig.Status.Conditions, migrationv1alpha1.SwiftMigrationConditionLauncherUpgrade)
			if got := cond != nil && cond.Reason == ReasonLauncherKept; got != c.kept {
				t.Errorf("LauncherUpgrade condition = %+v, want kept=%v", cond, c.kept)
			}
		})
	}
}

// A choice made on an earlier pass stands when the controller's launcher has
// changed since.
func TestPlanLauncher_DecidedOnce(t *testing.T) {
	t.Setenv(swiftguest.LauncherImageEnv, newLauncher)
	mig := liveMigration()
	mig.Spec.Launcher = migrationv1alpha1.SwiftMigrationLauncherUpgradeIfCompatible
	r := &SwiftMigrationReconciler{}
	src := upgradeSrcPod("")
	if res := r.planLauncher(mig, &mig.Status, src); res != nil {
		t.Fatalf("%+v", res)
	}
	src.Annotations[swiftguest.PodAnnotationGuestHypervisorVersion] = clonecommon.CloudHypervisorVersion
	if res := r.planLauncher(mig, &mig.Status, src); res != nil || mig.Status.LauncherUpgrade != nil {
		t.Fatalf("a kept launcher was reconsidered: %+v", mig.Status.LauncherUpgrade)
	}
}
