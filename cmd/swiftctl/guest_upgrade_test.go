package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/scheme"
)

func rolloutGuest(name, node, reason string) *swiftv1alpha1.SwiftGuest {
	g := &swiftv1alpha1.SwiftGuest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec:       swiftv1alpha1.SwiftGuestSpec{GuestClassRef: corev1.LocalObjectReference{Name: "small"}},
		Status:     swiftv1alpha1.SwiftGuestStatus{Phase: swiftv1alpha1.SwiftGuestPhaseRunning, NodeName: node},
	}
	if reason != "" {
		st := metav1.ConditionFalse
		if reason == swiftv1alpha1.LauncherReasonCurrent {
			st = metav1.ConditionTrue
		}
		g.Status.Conditions = []metav1.Condition{{Type: swiftv1alpha1.ConditionLauncherUpToDate, Status: st, Reason: reason, Message: "why " + reason}}
	}
	return g
}

func rolloutNode(name string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	n.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("16Gi")}
	return n
}

// rollout runs o against a cluster whose migration controller is outcome,
// called with each created migration; it returns the output and the guests
// that got a migration, in order.
func rollout(t *testing.T, o launcherRollout, outcome func(*migrationv1alpha1.SwiftMigration) error, guests ...*swiftv1alpha1.SwiftGuest) (string, []string, error) {
	t.Helper()
	objs := []client.Object{rolloutNode("w1"), rolloutNode("w2"), &swiftv1alpha1.SwiftGuestClass{
		ObjectMeta: metav1.ObjectMeta{Name: "small"},
		Spec:       swiftv1alpha1.SwiftGuestClassSpec{CPU: resource.MustParse("1"), Memory: resource.MustParse("1Gi")}}}
	for _, g := range guests {
		objs = append(objs, g)
	}
	var moved []string
	var out bytes.Buffer
	o.c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			m := obj.(*migrationv1alpha1.SwiftMigration)
			if m.Spec.Launcher != migrationv1alpha1.SwiftMigrationLauncherUpgrade || m.Spec.Mode != migrationv1alpha1.SwiftMigrationModeLive {
				t.Errorf("spec = %+v", m.Spec)
			}
			if err := outcome(m); err != nil {
				return err
			}
			var co client.CreateOptions
			co.ApplyOptions(opts)
			if len(co.DryRun) > 0 {
				return c.Create(ctx, obj, opts...)
			}
			moved = append(moved, m.Spec.GuestRef.Name+">"+m.Spec.Target.NodeName)
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	o.out, o.namespace, o.poll = &out, "ns", time.Millisecond
	err := o.run(context.Background())
	return out.String(), moved, err
}

func completes(m *migrationv1alpha1.SwiftMigration) error {
	m.Status.Phase = migrationv1alpha1.SwiftMigrationPhaseCompleted
	return nil
}

func fails(guest string, reason migrationv1alpha1.FailureReasonCode) func(*migrationv1alpha1.SwiftMigration) error {
	return func(m *migrationv1alpha1.SwiftMigration) error {
		if m.Spec.GuestRef.Name != guest {
			return completes(m)
		}
		m.Status.Phase, m.Status.FailureReason, m.Status.FailureMessage = migrationv1alpha1.SwiftMigrationPhaseFailed, reason, "boom"
		return nil
	}
}

func TestLauncherRollout(t *testing.T) {
	outdated, current, restart := swiftv1alpha1.LauncherReasonOutdated, swiftv1alpha1.LauncherReasonCurrent, swiftv1alpha1.LauncherReasonRestartRequired
	stopped := rolloutGuest("stopped", "w1", "")
	stopped.Status.Phase = swiftv1alpha1.SwiftGuestPhaseStopped
	fleet := func() []*swiftv1alpha1.SwiftGuest {
		return []*swiftv1alpha1.SwiftGuest{rolloutGuest("a", "w1", outdated), rolloutGuest("b", "w2", outdated),
			rolloutGuest("cur", "w1", current), rolloutGuest("old", "w1", restart), stopped.DeepCopy()}
	}
	denied := func(m *migrationv1alpha1.SwiftMigration) error {
		if m.Spec.GuestRef.Name == "a" {
			return errors.New(`admission webhook "vswiftmigration.kb.io" denied the request: storage cannot live-migrate`)
		}
		return completes(m)
	}
	for _, c := range []struct {
		name    string
		o       launcherRollout
		outcome func(*migrationv1alpha1.SwiftMigration) error
		moved   string
		out     string
		err     string
	}{
		{"all outdated", launcherRollout{}, completes, "a>w2 b>w1", "2 upgraded, 1 skipped", ""},
		{"one node", launcherRollout{node: "w2"}, completes, "b>w1", "1 upgraded, 0 skipped", ""},
		{"dry run", launcherRollout{dryRun: true}, completes, "", "2 to upgrade, 1 skipped", ""},
		{"dry run asks admission", launcherRollout{dryRun: true}, denied, "", "1 to upgrade, 2 skipped", ""},
		{"stops at the first failure", launcherRollout{}, fails("a", migrationv1alpha1.FailureReasonTimeout), "a>w2", "2 guest(s) not attempted", "boom"},
		{"a refused guest does not stop the rest", launcherRollout{}, fails("a", migrationv1alpha1.FailureReasonEligibilityMismatch), "a>w2 b>w1", "ns/a: skipped: boom", ""},
		{"a denied guest does not stop the rest", launcherRollout{}, denied, "b>w1", "storage cannot live-migrate", ""},
		{"other create errors stop", launcherRollout{}, func(*migrationv1alpha1.SwiftMigration) error { return errors.New("forbidden") }, "", "", "forbidden"},
		{"named", launcherRollout{names: []string{"a"}}, completes, "a>w2", "1 upgraded", ""},
		{"named and current", launcherRollout{names: []string{"cur"}}, completes, "", "already on the current launcher", ""},
		{"named and denied", launcherRollout{names: []string{"a"}}, denied, "", "skipped", "was not upgraded"},
		{"named and too old", launcherRollout{names: []string{"old"}}, completes, "", "why RestartRequired", "was not upgraded"},
		{"named and missing", launcherRollout{names: []string{"nope"}}, completes, "", "", "not found"},
		{"target is its own node", launcherRollout{to: "w1"}, completes, "b>w1", "already runs on w1", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, moved, err := rollout(t, c.o, c.outcome, fleet()...)
			if got := strings.Join(moved, " "); got != c.moved {
				t.Errorf("moved %q, want %q\n%s", got, c.moved, out)
			}
			if !strings.Contains(out, c.out) {
				t.Errorf("output lacks %q:\n%s", c.out, out)
			}
			if (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Errorf("err = %v, want %q", err, c.err)
			}
		})
	}
}

// A controller that predates the condition says nothing about the launcher:
// report that instead of calling the fleet up to date.
func TestLauncherRollout_OldController(t *testing.T) {
	out, moved, _ := rollout(t, launcherRollout{}, completes, rolloutGuest("a", "w1", ""))
	if len(moved) != 0 || !strings.Contains(out, "upgrade KubeSwift first") {
		t.Errorf("moved %v\n%s", moved, out)
	}
}

func TestValidateLauncherSelection(t *testing.T) {
	for _, c := range []struct {
		names   []string
		node    string
		all, ns bool
		ok      bool
	}{
		{[]string{"a"}, "", false, false, true},
		{nil, "w1", false, true, true},
		{nil, "", true, true, true},
		{nil, "", false, false, false},
		{[]string{"a"}, "", true, false, false},
		{nil, "w1", true, false, false},
		{[]string{"a"}, "", false, true, false},
	} {
		if err := validateLauncherSelection(c.names, c.node, c.all, c.ns); (err == nil) != c.ok {
			t.Errorf("%+v: err = %v", c, err)
		}
	}
}
