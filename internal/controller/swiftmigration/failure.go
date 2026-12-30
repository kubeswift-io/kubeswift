package swiftmigration

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/migrationcert"
)

// cleanupCopiedNodeIdentities deletes the per-node migration-identity Secrets
// this migration copied into the guest namespace
// (migrationcert.EnsureMigrationIdentitySecret), once no other active migration
// there still needs them. Those copies carry a node-wide private key and are
// created without an ownerReference — deliberately, because they are shared
// across migrations in the namespace — so nothing garbage-collects them and
// they otherwise sit in the tenant namespace indefinitely. Bounding their life
// to the migrations that use them keeps a node key from lingering for any tenant
// with Secret read to pick up.
//
// Safe to delete at the terminal transition even though the destination pod
// (now the guest's launcher) still references the Secret as a volume: the volume
// is optional (dstStunnelVolumes), so the kubelet's next refresh empties it and
// takes the key out of the pod too, and any later migration re-creates the copy
// (create-if-absent) before its pod is built.
// Best-effort and idempotent: an already-absent Secret is success. Only Secrets
// carrying the migration-mtls managed-by labels are touched.
func (r *SwiftMigrationReconciler) cleanupCopiedNodeIdentities(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
) error {
	if !r.MigrationMTLSEnabled {
		return nil
	}
	candidates := map[string]struct{}{}
	for _, n := range []string{mig.Status.SourceNode, mig.Status.DestinationNode} {
		if n != "" {
			candidates[n] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	// Nodes still needed by another migration in this namespace that is not
	// terminal (its pods may still mount the copy, or it may re-create it). A
	// terminal migration's launcher no longer needs it, so it does not pin the
	// copy.
	var migs migrationv1alpha1.SwiftMigrationList
	if err := r.List(ctx, &migs, client.InNamespace(mig.Namespace)); err != nil {
		return err
	}
	inUse := map[string]struct{}{}
	for i := range migs.Items {
		m := &migs.Items[i]
		if m.Name == mig.Name || isTerminalPhase(m.Status.Phase) {
			continue
		}
		for _, n := range []string{m.Status.SourceNode, m.Status.DestinationNode} {
			if n != "" {
				inUse[n] = struct{}{}
			}
		}
	}

	for node := range candidates {
		if _, keep := inUse[node]; keep {
			continue
		}
		name := migrationcert.MigrationNodeSecretName(node)
		var sec corev1.Secret
		if err := r.Get(ctx, client.ObjectKey{Namespace: mig.Namespace, Name: name}, &sec); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		// Only a Secret this controller created as a migration-mtls copy.
		if sec.Labels["app.kubernetes.io/component"] != "migration-mtls" ||
			sec.Labels["app.kubernetes.io/managed-by"] != "kubeswift-controller-manager" {
			continue
		}
		if err := r.Delete(ctx, &sec); err != nil && !apierrors.IsNotFound(err) {
			// A controller without delete on Secrets (the chart did not grant
			// it before v0.21.0) would hold the migration's finalizer for
			// good, and the migration with it. Say what is left instead.
			if apierrors.IsForbidden(err) {
				msg := fmt.Sprintf("could not delete the node identity copy Secret %s/%s (%v); it holds a node's migration private key, so delete it by hand",
					sec.Namespace, sec.Name, err)
				log.FromContext(ctx).Info(msg)
				if r.Recorder != nil {
					r.Recorder.Event(mig, corev1.EventTypeWarning, "IdentityCleanupFailed", msg)
				}
				continue
			}
			return err
		}
	}
	return nil
}

// FinalizerName is added to SwiftMigration resources at first reconcile
// and removed after cleanup completes. Required so a `kubectl delete
// swiftmigration` mid-flight gives the controller a chance to clear
// the in-progress annotation on the source SwiftGuest and (when
// pre-cutover) restore runPolicy=Running so the source guest resumes.
const FinalizerName = "migration.kubeswift.io/cleanup"

// ensureFinalizer adds FinalizerName to the SwiftMigration if absent.
// Called from the main Reconcile path on non-terminal phases; idempotent.
func (r *SwiftMigrationReconciler) ensureFinalizer(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
) error {
	if hasFinalizer(mig) {
		return nil
	}
	patch := client.MergeFrom(mig.DeepCopy())
	mig.Finalizers = append(mig.Finalizers, FinalizerName)
	return r.Patch(ctx, mig, patch)
}

// removeFinalizer removes FinalizerName from the SwiftMigration. Called
// after cleanup completes (cancellation path) or on terminal-phase
// transition (Completed/Failed). Idempotent. A deleted SwiftMigration that is
// already gone (another reconcile, reading it from the cache, removed the
// finalizer first) has nothing left to remove.
func (r *SwiftMigrationReconciler) removeFinalizer(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
) error {
	idx := -1
	for i, f := range mig.Finalizers {
		if f == FinalizerName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	patch := client.MergeFrom(mig.DeepCopy())
	mig.Finalizers = append(mig.Finalizers[:idx], mig.Finalizers[idx+1:]...)
	return client.IgnoreNotFound(r.Patch(ctx, mig, patch))
}

// handleCancellation processes deletion of an in-flight SwiftMigration.
// Implements the architect's Risk 2 split: pre-cutover failures
// restore the source guest; post-cutover drives forward (the cutover
// is committed once Delete(pod) ran in Preparing).
//
// Pre-cutover (Validating, Preparing-before-Delete): annotation may
// or may not be set; runPolicy may or may not be Stopped. Restore
// runPolicy=Running and clear the annotation if it matches our name.
// Source guest resumes naturally via the SwiftGuest controller's
// reconcile.
//
// Post-cutover (StopAndCopy onwards): the source pod has been deleted
// and the SwiftGuest has spec.nodeName=target. We do NOT roll back
// the spec.nodeName patch — the guest is in flight to the destination
// and the runPolicy=Running patch (commit 8) means the SwiftGuest
// controller will create the destination pod. Cancellation in this
// phase only clears the annotation; the migration "completes" as
// far as the SwiftGuest is concerned (just on the destination).
//
// The cleanup runs once. The finalizer is removed after, allowing
// the SwiftMigration deletion to proceed.
func (r *SwiftMigrationReconciler) handleCancellation(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
) (ctrl.Result, error) {
	// Idempotent: if our finalizer is already gone, nothing to do.
	if !hasFinalizer(mig) {
		return ctrl.Result{}, nil
	}

	// Decide pre-commit vs committed by the commit point, mode-aware — NOT by
	// phase. Deleting a live migration while it is in StopAndCopy but the
	// source has not yet reported complete is a PRE-commit abort: the source is
	// still the running copy, so the destination pod must be torn down. The old
	// phase check treated all of StopAndCopy as committed, which left the
	// destination receiving into an orphan pod nothing would cut over to — and
	// with runPolicy=Always the SwiftGuest controller then boots a second copy
	// from the same disk (split-brain). Past the commit point the destination
	// holds the only running copy and is preserved.
	committed, err := r.deletionCommitted(ctx, mig)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("cancellation: determine commit point: %w", err)
	}

	// A live migration deleted before its commit point: settle the source's
	// send before the destination goes (#893). The finalizer holds the
	// SwiftMigration until then; the resolution is bounded
	// (sourceCancelTimeout, then cancelAckTimeout). If the transfer wins,
	// the next pass drives the cutover forward (finishCutoverBeforeDeletion).
	var resolution abortResolution
	if !committed && mig.Status.Mode == migrationv1alpha1.SwiftMigrationModeLive && !isTerminalPhase(mig.Status.Phase) {
		resolution, err = r.resolveSourceOwnership(ctx, mig, abortDeletion)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("cancellation: %w", err)
		}
		switch resolution.outcome {
		case abortPending:
			_ = r.persistPhaseDetail(ctx, mig, "SwiftMigration deleted; "+resolution.detail)
			return resolution.requeue, nil
		case abortCommitted:
			return ctrl.Result{Requeue: true}, nil
		}
		if err := r.deleteAbandonedDestination(ctx, mig, resolution); err != nil {
			return ctrl.Result{}, fmt.Errorf("cleanup destination pod on cancellation: %w", err)
		}
		if err := r.clearLauncherCancel(ctx, mig); err != nil {
			return ctrl.Result{}, fmt.Errorf("clear cancel action on the source launcher: %w", err)
		}
	}

	if err := r.cleanupSourceGuest(ctx, mig, !committed); err != nil {
		return ctrl.Result{}, fmt.Errorf("cleanup source guest on cancellation: %w", err)
	}

	// Pre-commit live abort: delete the destination pod the controller created
	// in Preparing-live so it cannot complete the receive into an orphan.
	// Mirrors onTerminalPhase's W17 handling. Committed deletions leave the
	// destination in place — it is the canonical guest now.
	if !committed && mig.Status.Mode == migrationv1alpha1.SwiftMigrationModeLive && resolution.path == "" {
		if err := r.cleanupDstPod(ctx, mig, &mig.Status); err != nil {
			return ctrl.Result{}, fmt.Errorf("cleanup destination pod on cancellation: %w", err)
		}
	}

	// Reclaim the copied per-node identity Secrets (a mid-flight deletion never
	// reaches the terminal-phase branch that normally does this).
	if err := r.cleanupCopiedNodeIdentities(ctx, mig); err != nil {
		return ctrl.Result{}, fmt.Errorf("cleanup copied node identities on cancellation: %w", err)
	}
	if err := r.clearSourceIdentity(ctx, mig); err != nil {
		return ctrl.Result{}, err
	}

	if r.Recorder != nil {
		reason := ReasonCancelled
		msg := "migration cancelled; source guest cleanup complete"
		if committed {
			msg = "migration cancelled after the commit point; destination guest continues running"
		}
		r.Recorder.Event(mig, corev1.EventTypeNormal, reason, msg)
	}

	if err := r.removeFinalizer(ctx, mig); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	if resolution.path != "" {
		recordAbort(abortDeletion, resolution)
	}
	return ctrl.Result{}, nil
}

// cleanupSourceGuest clears the in-progress annotation on the source
// SwiftGuest. When restoreRunPolicy=true (pre-cutover failure), also
// patches runPolicy=Running so the SwiftGuest controller resurrects
// the source pod on its previous node.
//
// Idempotent: if the annotation is absent or names a different
// migration, this is a no-op (we don't touch state we didn't write).
func (r *SwiftMigrationReconciler) cleanupSourceGuest(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
	restoreRunPolicy bool,
) error {
	var guest swiftv1alpha1.SwiftGuest
	if err := r.Get(ctx, client.ObjectKey{Name: mig.Spec.GuestRef.Name, Namespace: mig.Namespace}, &guest); err != nil {
		if apierrors.IsNotFound(err) {
			// Source guest gone — nothing to clean up.
			return nil
		}
		return err
	}

	// Only touch the SwiftGuest if our annotation is on it. The
	// conflict-detection guard in Preparing means a different
	// migration's marker should never appear here, but defense in
	// depth: if it does, leave it alone.
	if guest.Annotations[migrationv1alpha1.AnnotationMigrationInProgress] != mig.Name {
		return nil
	}

	patch := client.MergeFrom(guest.DeepCopy())
	delete(guest.Annotations, migrationv1alpha1.AnnotationMigrationInProgress)
	if restoreRunPolicy && guest.Spec.RunPolicy == swiftv1alpha1.RunPolicyStopped {
		guest.Spec.RunPolicy = swiftv1alpha1.RunPolicyRunning
	}
	if err := r.Patch(ctx, &guest, patch); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	// GPU release-and-reallocate: on a pre-cutover failure (restoreRunPolicy),
	// drop the target-node GPU reservation so a failed migration does not
	// strand it. The source resumes on its own node with its existing GPUs
	// (status.GPU is unchanged pre-cutover). Idempotent; no-op for non-GPU
	// guests. Post-cutover failures drive forward, so the reservation has
	// already become the live allocation — don't release it there.
	if restoreRunPolicy && guest.HasVFIODevices() {
		if err := r.releaseTargetReservation(ctx, mig, &guest); err != nil {
			return err
		}
	}
	return nil
}

// onTerminalPhase performs cleanup when the SwiftMigration transitions
// to Failed (the dispatchResult path) so the source guest doesn't get
// left annotated and stopped, AND so a pre-cutover-created dst pod
// (live mode) doesn't leak (W17).
//
// Mirrors handleCancellation's pre/post-cutover split. The Completed
// phase already clears the annotation in Resuming; this helper covers
// the Failed case across all phases.
//
// Pre/post-cutover detection is mode-aware:
//   - offline: SwiftGuest.spec.nodeName patched at cutover, so check
//     guest.Spec.NodeName == status.DestinationNode (existing
//     heuristic, unchanged).
//   - live (Phase 3a): cutover patches guest.STATUS.podRef.name and
//     writes the PodRefSwapped condition (W21). Use isPostCutover()
//     which reads the condition — same gate as honorCancel and
//     shouldCheckSourcePodUID for consistency.
//
// W17 (PR #46 Scenario 3): on pre-cutover Failed in LIVE mode, also
// delete the destination pod the controller created in Preparing-live.
// Without this, the dst pod leaks (resource consumption + UX confusion).
// Best-effort retry-in-place: a transient Delete failure surfaces as
// the function's error return, which triggers controller-runtime
// reconcile retry (controller.go:299 propagates the error).
//
// Idempotent: cleanupSourceGuest skips when the annotation isn't ours;
// dst pod Delete returns NotFound on second attempt (success).
func (r *SwiftMigrationReconciler) onTerminalPhase(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
	status *migrationv1alpha1.SwiftMigrationStatus,
) error {
	if status.Phase != migrationv1alpha1.SwiftMigrationPhaseFailed {
		return nil
	}

	postCutover := false
	if status.Mode == migrationv1alpha1.SwiftMigrationModeLive {
		// Live mode: PodRefSwapped condition is the authoritative
		// post-cutover signal (post-W21 it's always written at
		// cutoverStep1).
		postCutover = isPostCutover(mig)
	} else {
		// Offline mode: check guest.Spec.NodeName patch.
		var guest swiftv1alpha1.SwiftGuest
		if err := r.Get(ctx, client.ObjectKey{Name: mig.Spec.GuestRef.Name, Namespace: mig.Namespace}, &guest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if guest.Spec.NodeName == status.DestinationNode && status.DestinationNode != "" {
			postCutover = true
		}
	}

	if err := r.cleanupSourceGuest(ctx, mig, !postCutover); err != nil {
		return err
	}

	// W17: pre-cutover Failed in live mode → delete the dst pod that
	// Preparing-live created. Post-cutover Failed leaves the dst pod
	// in place because it IS the canonical guest at that point
	// (the migration crossed the cutover commit point).
	if !postCutover && status.Mode == migrationv1alpha1.SwiftMigrationModeLive {
		// The send too: a source launcher busy with an earlier send would
		// take it up later, against the deleted destination
		// (clearSourceSend).
		if err := r.clearSourceSend(ctx, mig); err != nil {
			return err
		}
		if err := r.cleanupDstPod(ctx, mig, status); err != nil {
			return err
		}
	}

	return nil
}

// cleanupDstPod deletes the destination pod created during Preparing-
// live. Best-effort: NotFound is success (idempotent re-fire); other
// errors surface and trigger reconcile retry.
//
// status.destinationPodRef.name is the load-bearing input — it's set
// in Preparing-live B2.2 when the controller successfully Creates the
// dst pod. If the field is empty (Validating-phase failure, or
// Preparing failed before Create), there's nothing to clean up.
func (r *SwiftMigrationReconciler) cleanupDstPod(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
	status *migrationv1alpha1.SwiftMigrationStatus,
) error {
	if status.DestinationPodRef == nil || status.DestinationPodRef.Name == "" {
		return nil
	}
	pod := &corev1.Pod{}
	pod.Name = status.DestinationPodRef.Name
	pod.Namespace = mig.Namespace
	if err := r.Delete(ctx, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete destination pod %q: %w", pod.Name, err)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(mig, corev1.EventTypeNormal, "DestinationPodCleanedUp",
			"deleted destination pod %q after pre-cutover Failed", pod.Name)
	}
	return nil
}
