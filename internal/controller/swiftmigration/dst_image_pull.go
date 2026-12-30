package swiftmigration

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Image pulls on the destination node.
//
// A live migration that moves a guest to the current launcher (the default for
// drains) may be the first pod to use that launcher image on the target node.
// The pull took 1m27s and 2m46s in the lab, so the migration failed
// DstNeverReady, and a drain then waited on the failed migration until someone
// deleted it. Time spent pulling images is therefore not counted against
// preparingLiveReadyBudget; it has its own limit.
//
// The pod's status does not tell a pull from a slow volume mount: both read
// ContainerCreating or PodInitializing. The kubelet's Pulling and Pulled
// events do, so they are what is measured. Without them (no events list
// permission) the budget applies to the whole wait, as it did before.

// preparingLivePullLimit bounds the time a destination pod may spend pulling
// images, failed attempts and their back-off included.
const preparingLivePullLimit = 10 * time.Minute

const (
	eventReasonPulling = "Pulling"
	eventReasonPulled  = "Pulled"
)

// phaseDetailLivePreparingPulling is the phaseDetail while the destination pod
// is past the readiness budget because of an image pull.
const phaseDetailLivePreparingPulling = "waiting for destination pod ready: pulling images on the destination node"

// imagePullTime returns how long, between since and now, at least one of the
// pod's containers was pulling its image, and whether one still is. events are
// the pod's own.
//
// A container pulls from its first Pulling event to its first Pulled event
// after that. A failed attempt repeats Pulling with no Pulled, so retries and
// back-off count as pulling.
func imagePullTime(events []corev1.Event, since, now time.Time) (pulled time.Duration, pulling bool) {
	started := map[string]time.Time{}
	for i := range events {
		ev := &events[i]
		if ev.Reason != eventReasonPulling {
			continue
		}
		c, at := ev.InvolvedObject.FieldPath, eventFirstSeen(ev)
		if cur, ok := started[c]; !ok || at.Before(cur) {
			started[c] = at
		}
	}
	finished := map[string]time.Time{}
	for i := range events {
		ev := &events[i]
		if ev.Reason != eventReasonPulled {
			continue
		}
		c, at := ev.InvolvedObject.FieldPath, eventFirstSeen(ev)
		start, ok := started[c]
		if !ok || at.Before(start) {
			continue
		}
		if cur, ok := finished[c]; !ok || at.Before(cur) {
			finished[c] = at
		}
	}

	type span struct{ from, to time.Time }
	spans := make([]span, 0, len(started))
	for c, from := range started {
		to, done := finished[c]
		if !done {
			pulling = true
			to = now
		}
		// The events carry the node's clock.
		if from.Before(since) {
			from = since
		}
		if to.After(now) {
			to = now
		}
		if to.After(from) {
			spans = append(spans, span{from, to})
		}
	}
	// Containers can pull at the same time: add up the union.
	sort.Slice(spans, func(i, j int) bool { return spans[i].from.Before(spans[j].from) })
	var end time.Time
	for _, s := range spans {
		if s.from.Before(end) {
			s.from = end
		}
		if s.to.After(s.from) {
			pulled += s.to.Sub(s.from)
			end = s.to
		}
	}
	return pulled, pulling
}

// eventFirstSeen is when an event first occurred.
func eventFirstSeen(ev *corev1.Event) time.Time {
	switch {
	case !ev.FirstTimestamp.IsZero():
		return ev.FirstTimestamp.Time
	case !ev.EventTime.IsZero():
		return ev.EventTime.Time
	}
	return eventLastSeen(ev)
}

// dstReadyWait is the verdict on a destination pod that is not Ready.
type dstReadyWait struct {
	// exceeded, when not empty, says which limit ran out.
	exceeded string
	// pulling: past the readiness budget, still within it once image pulls
	// are taken out.
	pulling bool
}

// checkDstReadyWait applies preparingLiveReadyBudget, image pulls excluded, and
// preparingLivePullLimit to a destination pod that is not Ready.
func (r *SwiftMigrationReconciler) checkDstReadyWait(ctx context.Context, pod *corev1.Pod, since time.Time) dstReadyWait {
	now := time.Now()
	waited := now.Sub(since)
	if waited <= preparingLiveReadyBudget {
		return dstReadyWait{}
	}
	overBudget := fmt.Sprintf("never reached Ready within %s budget", preparingLiveReadyBudget)
	pulled, pulling := imagePullTime(r.podEvents(ctx, pod), since, now)
	switch {
	case pulled == 0:
		return dstReadyWait{exceeded: overBudget}
	case pulling && pulled > preparingLivePullLimit:
		return dstReadyWait{exceeded: fmt.Sprintf("was still pulling images after %s", preparingLivePullLimit)}
	case waited-pulled > preparingLiveReadyBudget:
		return dstReadyWait{exceeded: fmt.Sprintf("%s (%s of image pulls not counted)", overBudget, pulled.Round(time.Second))}
	}
	return dstReadyWait{pulling: pulling}
}

// imagePullFailureDetail quotes the containers whose last pull attempt failed,
// so a pull that keeps failing shows while the migration still waits for it.
func imagePullFailureDetail(pod *corev1.Pod) string {
	var parts []string
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, cs := range list {
			w := cs.State.Waiting
			if w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff") {
				parts = append(parts, notReadyDetail(fmt.Sprintf("container %q waiting", cs.Name), w.Reason, w.Message))
			}
		}
	}
	return strings.Join(parts, "; ")
}
