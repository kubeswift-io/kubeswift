package swiftmigration

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
)

// pullEvent is a kubelet event about one of pod's containers, first seen at
// first and last at last.
func pullEvent(name string, pod *corev1.Pod, container, reason string, first, last time.Time) *corev1.Event {
	ev := podEvent(name, pod, corev1.EventTypeNormal, reason, reason+" image", last)
	ev.FirstTimestamp = metav1.NewTime(first)
	ev.InvolvedObject.FieldPath = "spec.containers{" + container + "}"
	return ev
}

func TestImagePullTime(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
	since := time.Now().Truncate(time.Second)
	at := func(s int) time.Time { return since.Add(time.Duration(s) * time.Second) }
	now := at(200)
	ev := func(c, reason string, first, last int) corev1.Event {
		return *pullEvent(c+reason, pod, c, reason, at(first), at(last))
	}
	cases := []struct {
		name    string
		events  []corev1.Event
		want    time.Duration
		pulling bool
	}{
		{"no events", nil, 0, false},
		{"image already on the node", []corev1.Event{ev("a", "Pulled", 5, 5)}, 0, false},
		{"finished", []corev1.Event{ev("a", "Pulling", 10, 10), ev("a", "Pulled", 100, 100)}, 90 * time.Second, false},
		{"running", []corev1.Event{ev("a", "Pulling", 10, 10)}, 190 * time.Second, true},
		{"retried, counted from the first attempt", []corev1.Event{ev("a", "Pulling", 10, 150)}, 190 * time.Second, true},
		{"overlapping pulls counted once", []corev1.Event{
			ev("a", "Pulling", 10, 10), ev("a", "Pulled", 100, 100),
			ev("b", "Pulling", 50, 50), ev("b", "Pulled", 120, 120),
			ev("c", "Pulling", 20, 20), ev("c", "Pulled", 30, 30),
		}, 110 * time.Second, false},
		{"separate pulls add up", []corev1.Event{
			ev("a", "Pulling", 10, 10), ev("a", "Pulled", 20, 20),
			ev("b", "Pulling", 50, 50), ev("b", "Pulled", 70, 70),
		}, 30 * time.Second, false},
		{"another container's Pulled does not end a pull", []corev1.Event{ev("a", "Pulling", 10, 10), ev("b", "Pulled", 20, 20)}, 190 * time.Second, true},
		{"node clock ahead", []corev1.Event{ev("a", "Pulling", 190, 190), ev("a", "Pulled", 230, 230)}, 10 * time.Second, false},
		{"node clock behind", []corev1.Event{ev("a", "Pulling", -30, -30), ev("a", "Pulled", 40, 40)}, 40 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, pulling := imagePullTime(tc.events, since, now)
			if got != tc.want || pulling != tc.pulling {
				t.Errorf("got %s, pulling=%v; want %s, pulling=%v", got, pulling, tc.want, tc.pulling)
			}
		})
	}
}

// The lab's first drain after an upgrade: the target node had to pull the new
// launcher image, which took longer than the 60 s budget.
func TestPreparingLive_ImagePull(t *testing.T) {
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	creating := corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{waiting("launcher", "ContainerCreating", "")}}
	backoff := corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{waiting("launcher", "ImagePullBackOff", "registry unreachable")}}
	cases := []struct {
		name       string
		started    time.Duration // Preparing started this long ago
		pullStart  time.Duration
		pullEnd    time.Duration // 0: still pulling
		timeout    time.Duration
		status     corev1.PodStatus
		noEvents   bool
		otherPod   bool // the events are about an earlier pod of the same name
		wantReason migrationv1alpha1.FailureReasonCode
		wantMsg    string // in the failure message, or the phaseDetail when waiting
	}{
		{name: "pulling past the budget waits", started: 3 * time.Minute, pullStart: 170 * time.Second, status: creating,
			wantMsg: phaseDetailLivePreparingPulling},
		{name: "a failing pull waits and shows the error", started: 3 * time.Minute, pullStart: 170 * time.Second, status: backoff,
			wantMsg: `container "launcher" waiting: ImagePullBackOff: registry unreachable`},
		{name: "just pulled, budget left to start", started: 3 * time.Minute, pullStart: 170 * time.Second, pullEnd: 10 * time.Second, status: creating,
			wantMsg: phaseDetailLivePreparingWaiting},
		{name: "pulled, then not Ready for the budget", started: 4 * time.Minute, pullStart: 230 * time.Second, pullEnd: 70 * time.Second, status: creating,
			wantReason: migrationv1alpha1.FailureReasonDstNeverReady, wantMsg: "never reached Ready within 1m0s budget (2m40s of image pulls not counted)"},
		{name: "pulling past its own limit", started: 11 * time.Minute, pullStart: 650 * time.Second, status: backoff,
			wantReason: migrationv1alpha1.FailureReasonDstNeverReady, wantMsg: `was still pulling images after 10m0s: container "launcher" waiting: ImagePullBackOff: registry unreachable`},
		{name: "spec.timeout ends the wait first", started: 3 * time.Minute, pullStart: 170 * time.Second, timeout: 2 * time.Minute, status: creating,
			wantReason: migrationv1alpha1.FailureReasonTimeout, wantMsg: "was still pulling images"},
		{name: "events not readable: the budget covers everything", started: 90 * time.Second, pullStart: 80 * time.Second, status: creating, noEvents: true,
			wantReason: migrationv1alpha1.FailureReasonDstNeverReady, wantMsg: "never reached Ready within 1m0s budget: "},
		{name: "another pod's pull does not count", started: 90 * time.Second, pullStart: 80 * time.Second, status: creating, otherPod: true,
			wantReason: migrationv1alpha1.FailureReasonDstNeverReady, wantMsg: "never reached Ready within 1m0s budget: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _, mig := budgetExceededDst(t, tc.status, func(dst, _ *corev1.Pod) []client.Object {
				about := dst.DeepCopy()
				if tc.otherPod {
					about.UID = "other-uid"
				}
				objs := []client.Object{pullEvent("pulling", about, "launcher", "Pulling", ago(tc.pullStart), ago(tc.pullStart))}
				if tc.pullEnd > 0 {
					objs = append(objs, pullEvent("pulled", about, "launcher", "Pulled", ago(tc.pullEnd), ago(tc.pullEnd)))
				}
				return objs
			})
			if tc.noEvents {
				r.APIReader = nil
			}
			started := metav1.NewTime(ago(tc.started))
			mig.Status.PreparingStartedAt, mig.Status.StartedAt = &started, &started
			if tc.timeout > 0 {
				mig.Spec.Timeout = &metav1.Duration{Duration: tc.timeout}
			}

			status := mig.Status.DeepCopy()
			res := r.handlePreparingLive(context.Background(), mig, status)
			if res.FailureReason != tc.wantReason {
				t.Fatalf("FailureReason: want %q, got %q (msg %q)", tc.wantReason, res.FailureReason, res.FailureMsg)
			}
			got := res.FailureMsg
			if tc.wantReason == "" {
				got = status.PhaseDetail
				if res.Requeue == 0 {
					t.Error("want a requeue while waiting")
				}
			}
			if !strings.Contains(got, tc.wantMsg) {
				t.Errorf("message: want %q in %q", tc.wantMsg, got)
			}
		})
	}
}
