// Package swiftmigration reconciles SwiftMigration resources for Phase 1
// of live migration: offline migration via direct PVC reuse.
//
// State machine:
//
//	Pending → Validating → Preparing → StopAndCopy → Resuming → Completed
//	                            │
//	                            └── (or Failed | Cancelled at any point)
//
// Approach A (in-place SwiftGuest patch): the source SwiftGuest's CR
// identity is unchanged across the migration (same UID throughout).
// Only spec.runPolicy and spec.nodeName are patched. The PVC ownerRef
// stays valid so the SwiftGuest controller's EnsureRootDiskClone path
// runs unchanged. Per the Phase 1 spike findings.
//
// Risk 3 mitigation: re-entrant reconciles must not corrupt phase
// transitions. The controller writes a "kubeswift.io/migration-in-
// progress: <name>" annotation on the SwiftGuest at first Preparing
// entry and treats it as the source-of-truth idempotency marker on
// subsequent re-entries. Same shape as the swiftrestore PR-#18 fix.
//
// Phase implementations land in subsequent commits:
//
//   - commit 6: Validating (capacity check, defense-in-depth re-run of
//     webhook rules, structured Compatible condition)
//   - commit 7: Preparing (annotation marker, runPolicy=Stopped patch,
//     Delete(pod), dual-poll for pod-gone + PVC-detached)
//   - commit 8: StopAndCopy (single client.MergeFrom patch of
//     runPolicy=Running + nodeName=target, atomicity-critical per
//     architect Q1)
//   - commit 9: Resuming + Completed (poll for GuestRunning condition,
//     compute observedDowntime, clear annotation, set Ready=True)
//   - commit 10: Failure handling + cancellation (drive-forward post-
//     cutover per architect Risk 2)
//
// This commit ships the skeleton: Reconcile dispatch, persist helper,
// terminal-state shortcut, and SetupWithManager. Each phase handler
// is a stub that returns "not implemented" until its commit lands.
package swiftmigration

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/metrics"
)

// Standard reasons used for Conditions and Events. Centralised so
// operator-facing tooling and tests can pin specific values.
const (
	ReasonValidating         = "Validating"
	ReasonPreparing          = "Preparing"
	ReasonStopAndCopy        = "StopAndCopy"
	ReasonResuming           = "Resuming"
	ReasonCompleted          = "Completed"
	ReasonValidationFailed   = "ValidationFailed"
	ReasonMigrationFailed    = "MigrationFailed"
	ReasonCancelled          = "Cancelled"
	ReasonNotImplemented     = "NotImplemented"
	ReasonGuestNotFound      = "GuestNotFound"
	ReasonTargetNodeNotFound = "TargetNodeNotFound"
	ReasonIPWillChange       = "IPWillChange"

	// ReasonAwaitingTerminatingPods is the Compatible condition's reason
	// (status Unknown) while Validating waits for pods being deleted on the
	// target node to release the resources the destination needs.
	ReasonAwaitingTerminatingPods = "AwaitingTerminatingPods"

	// ReasonAwaitingVolumeDetach is the Compatible condition's reason
	// (status Unknown) while live Validating waits for the guest's volumes
	// to detach from a node other than the source's.
	ReasonAwaitingVolumeDetach = "AwaitingVolumeDetach"
)

// SwiftMigrationReconciler reconciles SwiftMigration resources.
type SwiftMigrationReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// APIReader is an uncached reader (mgr.GetAPIReader). A migration that
	// fails because its destination pod is not Ready lists that pod's Events
	// through it to say why. Events are read uncached: through the cached
	// client a single List would open an informer holding every Event in the
	// cluster. Nil leaves Events out and reports the pod's status alone.
	APIReader client.Reader

	// MigrationMTLSEnabled mirrors the controller-manager's
	// --migration-mtls-enabled flag (Phase 3c, Option B). When false
	// (default) the live-migration data channel is plaintext exactly as
	// in Phase 3a/3b — no sidecar, no precondition check, no URL repoint.
	// When true the destination-side mTLS wiring fires: newDstPod injects
	// the stunnel server sidecar, the dst CH listen_url is repointed to
	// localhost (behind the sidecar), and Validating-live requires both
	// node identity Secrets to be present.
	//
	// NOTE (Phase 3c PR 3 = destination side only): the SOURCE-side
	// sidecar + target_url repoint land in PR 3b (downward-API + poll
	// delivery of DST_POD_IP into the pre-existing, immutable launcher
	// pod). Between PR 3 and PR 3b, enabling this flag yields a
	// half-wired channel (dst expects TLS; src still sends plaintext) —
	// acceptable because the flag is off by default and end-to-end mTLS
	// is validated in PR 5.
	MigrationMTLSEnabled bool

	// SystemNamespace is the controller-manager's own namespace
	// (POD_NAMESPACE / leader-election namespace), where the migration CA
	// Issuer and the per-node identity Secrets live. Used by the
	// Validating-live precondition to copy a node's identity Secret into
	// the guest namespace (EnsureMigrationIdentitySecret). Only consulted
	// when MigrationMTLSEnabled.
	SystemNamespace string
}

// phaseResult is the return type of every per-phase handler. It
// replaces the earlier (advanced, requeue, errMsg, err) quadruple to
// give a named place for the Phase 3a `failureReason` enum. The
// failureMsg/failureReason pair maps to a Failed terminal phase via
// dispatchResult; advanced/requeue/err preserve Phase 1's semantics.
//
// Construction conventions (see helpers below):
//   - phaseAdvance()        — phase advanced, immediate requeue
//   - phaseRequeue(d)       — still in current phase, requeue after d
//   - phaseFailure(msg, r)  — user-actionable failure → Failed phase
//     with status.failureReason = r (live mode);
//     leave r empty for offline-mode failures.
//   - phaseTransient(err)   — transient/retry-worthy error
//
// Phase 1 offline-mode handlers leave FailureReason empty when calling
// phaseFailure — the Phase 1 status schema doesn't carry the enum, and
// the FailureMsg alone is sufficient for offline's simpler failure
// taxonomy. Phase 3a live-mode handlers always pair msg + reason.
type phaseResult struct {
	// Advanced indicates the phase transition completed; dispatchResult
	// requeues immediately so the next handler runs without poll
	// latency.
	Advanced bool
	// Requeue is the interval to requeue after when still in the
	// current phase (Advanced=false). Zero means no requeue (caller
	// will fall through to controller-runtime's default cadence).
	Requeue time.Duration
	// Err is a transient/retry-worthy error returned from the handler.
	// dispatchResult propagates it to controller-runtime so the resource
	// is requeued with backoff. Distinct from FailureMsg, which
	// represents a user-actionable migration failure.
	Err error
	// FailureMsg is set when the handler observed a user-actionable
	// failure (e.g., source guest missing, target node not Ready).
	// dispatchResult maps this to the Failed terminal phase with
	// status.failureMessage = FailureMsg.
	FailureMsg string
	// FailureReason is the §6 enum value paired with FailureMsg in
	// live mode (one of: Cancelled, PodTerminated, SourcePodReplaced,
	// Timeout, Other). Empty for offline-mode failures and for
	// non-failure paths. See api/migration/v1alpha1's
	// FailureReason* constants.
	FailureReason migrationv1alpha1.FailureReasonCode
	// Reported is set by a handler that has already recorded a Warning
	// event carrying FailureMsg, so dispatchResult does not record the
	// failure a second time.
	Reported bool
}

// phaseAdvance returns a phaseResult that signals "phase advanced;
// requeue immediately to start the next handler."
func phaseAdvance() *phaseResult {
	return &phaseResult{Advanced: true}
}

// phaseRequeue returns a phaseResult that signals "still in current
// phase; requeue after d." Most poll loops use this with a fixed
// per-phase cadence (validating: 0, preparing: 5s, etc).
func phaseRequeue(d time.Duration) *phaseResult {
	return &phaseResult{Requeue: d}
}

// phaseFailure returns a phaseResult that maps to the Failed terminal
// phase. The msg is human-readable; reason is the §6 enum (use one of
// the FailureReason* constants in api/migration/v1alpha1; pass "" for
// offline-mode where the enum is not populated).
func phaseFailure(msg string, reason migrationv1alpha1.FailureReasonCode) *phaseResult {
	return &phaseResult{FailureMsg: msg, FailureReason: reason}
}

// phaseTransient returns a phaseResult carrying a transient error.
// dispatchResult propagates the error to controller-runtime which
// requeues with exponential backoff.
func phaseTransient(err error) *phaseResult {
	return &phaseResult{Err: err}
}

// Reconcile drives the SwiftMigration state machine. The shape mirrors
// the swiftsnapshot/swiftrestore controllers: load the resource,
// short-circuit on terminal phases, dispatch to per-phase handler,
// persist the status diff if anything changed.
func (r *SwiftMigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("swiftmigration", req.NamespacedName)

	var mig migrationv1alpha1.SwiftMigration
	if err := r.Get(ctx, req.NamespacedName, &mig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Cancellation: the resource is being deleted while in flight.
	// handleCancellation runs the rollback (pre-cutover) or just
	// clears the annotation (post-cutover), then drops the
	// finalizer to allow deletion to proceed.
	//
	// A live migration deleted past its commit point but before its
	// cutover finished is driven forward first. The destination holds the
	// only running copy, but the guest's podRef still names the source pod
	// until cutover swaps it: dropping the finalizer there left the VM
	// running in a pod nothing tracks, and the guest pointing at a launcher
	// that had exited.
	if mig.DeletionTimestamp != nil {
		forward, err := r.finishCutoverBeforeDeletion(ctx, &mig)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !forward {
			return r.handleCancellation(ctx, &mig)
		}
	}

	// Terminal phases: nothing more to do. Idempotency: re-reconcile
	// of a Completed/Failed/Cancelled SwiftMigration is a no-op. The
	// SwiftMigration controller watches Pod and SwiftGuest events
	// (SetupWithManager) and a single completed migration receives
	// many spurious enqueues over its lifetime — anything past this
	// point should be skipped on stale terminal-phase resources.
	//
	// Order: check phase first, then short-circuit immediately when
	// no work is left. The finalizer-cleanup branch only runs when
	// the finalizer is still present (e.g., after a controller crash
	// between the terminal-phase patch and the finalizer-removal
	// patch in dispatchResult/handleCancellation). Skipping the
	// removeFinalizer call when the finalizer is already gone avoids
	// an unnecessary API roundtrip on every spurious enqueue.
	if isTerminalPhase(mig.Status.Phase) {
		if err := r.clearDestinationReceive(ctx, &mig); err != nil {
			return ctrl.Result{}, fmt.Errorf("clear receive action on the guest's launcher: %w", err)
		}
		if err := r.clearLauncherCancel(ctx, &mig); err != nil {
			return ctrl.Result{}, fmt.Errorf("clear cancel action on the source launcher: %w", err)
		}
		if hasFinalizer(&mig) {
			// Reclaim the per-node identity copies before dropping the
			// finalizer, so a node-wide private key does not linger in the
			// tenant namespace after the migration ends (TTL deletion is
			// opt-in, so it cannot be relied on for this).
			if err := r.cleanupCopiedNodeIdentities(ctx, &mig); err != nil {
				return ctrl.Result{}, fmt.Errorf("cleanup copied node identities: %w", err)
			}
			if err := r.clearSourceIdentity(ctx, &mig); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.removeFinalizer(ctx, &mig); err != nil {
				return ctrl.Result{}, err
			}
			// The removeFinalizer patch re-enqueues; ttl-GC runs on the next
			// reconcile once the finalizer is gone (clean terminal state).
			return ctrl.Result{}, nil
		}
		return r.handleTerminalRetention(ctx, &mig)
	}

	// Add finalizer on first reconcile so cancellation mid-flight
	// gets a chance to clean up the SwiftGuest annotation. (A deleting
	// migration only gets here holding it: finishCutoverBeforeDeletion.)
	if err := r.ensureFinalizer(ctx, &mig); err != nil {
		return ctrl.Result{}, err
	}

	// Phase 3a §5.3 cancel handling. Fires BEFORE phase dispatch
	// so that a spec.cancelRequested flag gets honored before the
	// per-phase handler runs its checks. Two paths:
	//   - Pre-cutover live cancel: drives to Cancelled (handler
	//     writes cancel annotation on dst pod, waits for D1 ack
	//     within 30s budget, deletes dst pod, finalizes).
	//   - Post-cutover live cancel: sets CancelIgnored condition
	//     with reason=PastCutover; returns false-handled so phase
	//     dispatch continues to Completed normally.
	// Offline mode is silently ignored (out of Phase 3a scope).
	if handled, res, err := r.honorCancel(ctx, &mig); handled || err != nil {
		return res, err
	}

	// First reconcile: stamp StartedAt and transition Pending →
	// Validating. The controller advances phase exactly once per
	// transition; subsequent reconciles in the same phase poll for
	// completion.
	phase := mig.Status.Phase
	if phase == "" {
		phase = migrationv1alpha1.SwiftMigrationPhasePending
	}
	status := mig.Status.DeepCopy()
	if status.StartedAt == nil {
		now := metav1.Now()
		status.StartedAt = &now
	}

	// spec.timeout for offline migrations. Live mode enforces it in its own
	// handlers, where it must respect the commit point; offline had no check
	// at all, so one stuck in Preparing or Resuming kept the guest's
	// migration-in-progress marker for good and blocked every later
	// migration and drain of it. Failing is safe on either side of the
	// offline cutover (onTerminalPhase): before it the source is restarted
	// where it was; after it the guest stays on the target, already
	// runPolicy=Running, and only the marker is cleared. After it the
	// message also says why the destination pod is not Ready, when it is not.
	if phase != migrationv1alpha1.SwiftMigrationPhasePending && !isLiveMode(&mig, status) && timeoutExceeded(&mig, status) {
		return r.dispatchResult(ctx, &mig, status, r.offlineTimeoutFailure(ctx, &mig, phase))
	}

	switch phase {
	case migrationv1alpha1.SwiftMigrationPhasePending:
		// Transition to Validating on first reconcile.
		setPhase(status, migrationv1alpha1.SwiftMigrationPhaseValidating)
		setReadyCondition(status, metav1.ConditionFalse, ReasonValidating, "running validation")
		setPhaseDetail(status, "validating migration request")
		return ctrl.Result{Requeue: true}, r.persist(ctx, &mig, status)

	case migrationv1alpha1.SwiftMigrationPhaseValidating:
		return r.dispatchResult(ctx, &mig, status, r.handleValidating(ctx, &mig, status))

	case migrationv1alpha1.SwiftMigrationPhasePreparing:
		return r.dispatchResult(ctx, &mig, status, r.handlePreparing(ctx, &mig, status))

	case migrationv1alpha1.SwiftMigrationPhaseStopAndCopy:
		return r.dispatchResult(ctx, &mig, status, r.handleStopAndCopy(ctx, &mig, status))

	case migrationv1alpha1.SwiftMigrationPhaseResuming:
		return r.dispatchResult(ctx, &mig, status, r.handleResuming(ctx, &mig, status))

	default:
		// Unknown phase (e.g., a resource written by a Phase 3+
		// controller and observed by a Phase 1 controller). Treat as
		// opaque: log and requeue without action.
		logger.Info("unknown phase, requeuing without action", "phase", phase)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
}

// dispatchResult is the post-handler decision tree shared by all
// non-terminal phases. The phaseResult struct's fields are interpreted
// in priority order: Err (transient retry) → FailureMsg (terminal
// Failed with FailureReason) → Advanced (immediate requeue) → Requeue
// (still in current phase, requeue after).
//
// FailureMsg vs Err discipline (from the swiftrestore precedent):
// handlers report user-actionable failures via FailureMsg, paired with
// the §6 enum FailureReason for live mode; transient/retry-worthy
// problems use Err so controller-runtime applies exponential backoff.
func (r *SwiftMigrationReconciler) dispatchResult(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
	status *migrationv1alpha1.SwiftMigrationStatus,
	result *phaseResult,
) (ctrl.Result, error) {
	if result.Err != nil {
		return ctrl.Result{}, result.Err
	}
	if result.FailureMsg != "" {
		// A live migration failing before cutover deletes its destination
		// (onTerminalPhase): settle the source's send first (#893).
		held, res, resolution, err := r.resolveBeforeFailing(ctx, mig, status, result)
		if err != nil || held {
			return res, err
		}
		if resolution.outcome == abortUnresolved {
			// The fallback cleanup: the receiving Cloud Hypervisor did not
			// acknowledge, so it goes without a grace period.
			if err := r.deleteAbandonedDestination(ctx, mig, resolution); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.clearLauncherCancel(ctx, mig); err != nil {
			return ctrl.Result{}, fmt.Errorf("clear cancel action on the source launcher: %w", err)
		}
		setPhase(status, migrationv1alpha1.SwiftMigrationPhaseFailed)
		setReadyCondition(status, metav1.ConditionFalse, ReasonMigrationFailed, result.FailureMsg)
		status.FailureMessage = result.FailureMsg
		// Live-mode failure-reason taxonomy (§6); empty for offline-mode
		// failures, which keep the simpler Phase 1 behavior.
		if result.FailureReason != "" {
			status.FailureReason = result.FailureReason
		}
		now := metav1.Now()
		status.CompletedAt = &now
		// Cleanup must run BEFORE persist so a re-reconcile observing
		// the Failed phase doesn't immediately drop the finalizer
		// (terminal-phase shortcut) before cleanup completes.
		if cleanupErr := r.onTerminalPhase(ctx, mig, status); cleanupErr != nil {
			return ctrl.Result{}, fmt.Errorf("terminal-phase cleanup: %w", cleanupErr)
		}
		if err := r.persist(ctx, mig, status); err != nil {
			return ctrl.Result{}, err
		}
		r.recordFailed(mig, result)
		if resolution.outcome != abortNoSend || resolution.path != cancelPathNone {
			recordAbort(abortTriggerFor(result), resolution)
		}
		return ctrl.Result{}, nil
	}
	if result.Advanced {
		// Phase advanced; persist and requeue immediately to start the
		// next handler.
		return ctrl.Result{Requeue: true}, r.persist(ctx, mig, status)
	}
	// Still in current phase; persist any progress (phaseDetail,
	// observed conditions) and requeue after the handler-specified
	// interval.
	return ctrl.Result{RequeueAfter: result.Requeue}, r.persist(ctx, mig, status)
}

// recordFailed records a Warning event for a migration that has just gone
// Failed, so `kubectl get events` and event-based alerting see every failure,
// including those refused at validation, which used to record none (#694).
// It runs once, on the transition: dispatchResult serves non-terminal phases
// only. A handler that already recorded the failure sets Reported.
func (r *SwiftMigrationReconciler) recordFailed(mig *migrationv1alpha1.SwiftMigration, result *phaseResult) {
	if r.Recorder == nil || result.Reported {
		return
	}
	msg := result.FailureMsg
	if result.FailureReason != "" {
		msg = string(result.FailureReason) + ": " + msg
	}
	r.Recorder.Event(mig, corev1.EventTypeWarning, ReasonMigrationFailed, msg)
}

// handleCancellation is implemented in failure.go.

// --- Phase handlers ---
//
// handleValidating is in validating.go.
// handlePreparing is in preparing.go.
// handleStopAndCopy is in stopandcopy.go.
// handleResuming is in resuming.go.

// --- Helpers ---

// isTerminalPhase returns true for SwiftMigration phases where the
// outcome has been decided. Used by Reconcile's terminal-phase short-
// circuit and (textually duplicated) by the validating webhook to
// skip cluster-state validation on metadata-only patches against
// already-decided migrations. Both copies must remain in sync; the
// controller can't import the webhook (cycle) and the webhook only
// imports api types.
func isTerminalPhase(phase migrationv1alpha1.SwiftMigrationPhase) bool {
	switch phase {
	case migrationv1alpha1.SwiftMigrationPhaseCompleted,
		migrationv1alpha1.SwiftMigrationPhaseFailed,
		migrationv1alpha1.SwiftMigrationPhaseCancelled:
		return true
	}
	return false
}

// hasFinalizer returns true when FinalizerName is attached to the
// SwiftMigration. Used to skip the removeFinalizer roundtrip on the
// terminal-phase short-circuit when there's nothing to remove.
func hasFinalizer(mig *migrationv1alpha1.SwiftMigration) bool {
	for _, f := range mig.Finalizers {
		if f == FinalizerName {
			return true
		}
	}
	return false
}

// setPhase advances the SwiftMigration to phase p, leaving conditions
// alone (callers set Ready/Compatible separately).
func setPhase(status *migrationv1alpha1.SwiftMigrationStatus, p migrationv1alpha1.SwiftMigrationPhase) {
	status.Phase = p
}

// setPhaseDetail updates the short human-readable sub-state string
// shown in `kubectl get swiftmigration -o wide`. Idempotent: a no-op
// when the new value matches the current value.
func setPhaseDetail(status *migrationv1alpha1.SwiftMigrationStatus, detail string) {
	if status.PhaseDetail == detail {
		return
	}
	status.PhaseDetail = detail
}

// setReadyCondition sets (or replaces) the Ready condition.
func setReadyCondition(status *migrationv1alpha1.SwiftMigrationStatus, s metav1.ConditionStatus, reason, message string) {
	setCondition(status, migrationv1alpha1.SwiftMigrationConditionReady, s, reason, message)
}

// setCondition is a generic Conditions list updater. If a condition of
// the given type already exists, its status/reason/message are updated
// (and lastTransitionTime is bumped only when status changes); else
// a new entry is appended.
func setCondition(status *migrationv1alpha1.SwiftMigrationStatus, condType string, s metav1.ConditionStatus, reason, message string) {
	now := metav1.Now()
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if c.Type != condType {
			continue
		}
		// Update in place. Only bump LastTransitionTime when the
		// status flips — preserves the conventional Conditions
		// semantics observers rely on.
		if c.Status != s {
			c.LastTransitionTime = now
		}
		c.Status = s
		c.Reason = reason
		c.Message = message
		return
	}
	status.Conditions = append(status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             s,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})
}

// persist writes the status diff back to the API server. Returns nil
// when there's no change (saves an unnecessary API round-trip).
func (r *SwiftMigrationReconciler) persist(
	ctx context.Context,
	mig *migrationv1alpha1.SwiftMigration,
	status *migrationv1alpha1.SwiftMigrationStatus,
) error {
	if equality.Semantic.DeepEqual(&mig.Status, status) {
		return nil
	}
	// Detect the non-terminal -> terminal transition BEFORE overwriting
	// mig.Status, so the Phase 5 metric is recorded exactly once per migration
	// (the Reconcile terminal-phase short-circuit prevents re-entry, and we
	// only emit after the status patch actually lands).
	freshTerminal := isTerminalPhase(status.Phase) && !isTerminalPhase(mig.Status.Phase)
	if freshTerminal && status.TerminalAt == nil {
		// Anchor for spec.ttl-driven deletion (Phase 5 completion).
		now := metav1.Now()
		status.TerminalAt = &now
	}
	patch := client.MergeFrom(mig.DeepCopy())
	mig.Status = *status
	if err := r.Status().Patch(ctx, mig, patch); err != nil {
		if apierrors.IsNotFound(err) {
			// Resource deleted between Get and Patch — let the next
			// reconcile observe the deletion.
			return nil
		}
		return fmt.Errorf("patch SwiftMigration status: %w", err)
	}
	if freshTerminal {
		recordMigrationTerminal(status)
	}
	return nil
}

// recordMigrationTerminal emits the Phase 5 migration metrics on the
// non-terminal -> terminal transition: a per-mode/result counter, plus the
// observed-downtime histogram for completed migrations.
func recordMigrationTerminal(status *migrationv1alpha1.SwiftMigrationStatus) {
	mode := string(status.Mode)
	if mode == "" {
		mode = "unknown"
	}
	var result string
	switch status.Phase {
	case migrationv1alpha1.SwiftMigrationPhaseCompleted:
		result = "completed"
	case migrationv1alpha1.SwiftMigrationPhaseFailed:
		result = "failed"
	case migrationv1alpha1.SwiftMigrationPhaseCancelled:
		result = "cancelled"
	default:
		return
	}
	metrics.MigrationTotal.WithLabelValues(mode, result).Inc()
	if status.Phase == migrationv1alpha1.SwiftMigrationPhaseFailed {
		// Break failures down by the bounded failureReason enum. Offline
		// mode does not populate it -> "Unknown".
		reason := string(status.FailureReason)
		if reason == "" {
			reason = "Unknown"
		}
		metrics.MigrationFailuresTotal.WithLabelValues(mode, reason).Inc()
	}
	if status.Phase == migrationv1alpha1.SwiftMigrationPhaseCompleted && status.ObservedDowntime != nil {
		metrics.MigrationDowntimeSeconds.WithLabelValues(mode).Observe(status.ObservedDowntime.Duration.Seconds())
	}
	// Phase 5 completion: the state-transfer window (distinct from downtime).
	// Set for completed live migrations; offline has no transfer RPC.
	if status.Phase == migrationv1alpha1.SwiftMigrationPhaseCompleted && status.ObservedTransferDuration != nil {
		metrics.MigrationTransferSeconds.WithLabelValues(mode).Observe(status.ObservedTransferDuration.Duration.Seconds())
	}
}

// migrationRetentionMaxRequeue caps the wait until a terminal migration's ttl
// expires, so a long ttl still re-checks periodically (restart/clock tolerance).
const migrationRetentionMaxRequeue = time.Hour

// handleTerminalRetention deletes a terminal SwiftMigration once spec.ttl has
// elapsed since it reached a terminal phase (Phase 5 completion). A
// SwiftMigration carries no backend artifacts, so deletion just removes the CR
// — no purge, no reference-block. No-op when ttl is unset or the terminal
// anchor is missing. Operator `kubectl delete` is unaffected.
func (r *SwiftMigrationReconciler) handleTerminalRetention(ctx context.Context, mig *migrationv1alpha1.SwiftMigration) (ctrl.Result, error) {
	if mig.Spec.TTL == nil || mig.Status.TerminalAt == nil {
		return ctrl.Result{}, nil
	}
	expiry := mig.Status.TerminalAt.Add(mig.Spec.TTL.Duration)
	now := time.Now()
	if now.Before(expiry) {
		wait := expiry.Sub(now)
		if wait > migrationRetentionMaxRequeue {
			wait = migrationRetentionMaxRequeue
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if err := r.Delete(ctx, mig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the reconciler. The watch on Pod is
// scoped to launcher pods labeled "swift.kubeswift.io/guest=<name>"
// and maps Pod events back to the SwiftMigration referencing the
// guest. This drives the Preparing phase's pod-termination wait
// (commit 7) and the Resuming phase's GuestRunning poll (commit 9)
// without periodic resync latency.
func (r *SwiftMigrationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&migrationv1alpha1.SwiftMigration{}).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.podToMigrations),
		).
		Watches(
			&swiftv1alpha1.SwiftGuest{},
			handler.EnqueueRequestsFromMapFunc(r.guestToMigrations),
		).
		Complete(r)
}

// podToMigrations maps a Pod event to SwiftMigrations referencing the
// pod's SwiftGuest. Two cases per design §5.1:
//
//   - Launcher pod whose name == SwiftGuest name: Phase 1's src-pod
//     observation path. Returns the active SwiftMigration whose
//     guestRef.name matches the pod name.
//   - Pod carrying the kubeswift.io/migration label: dst pod (set at
//     creation in B2.2) AND src pod after the StopAndCopy entry label
//     patch (architect F-3). Returns the SwiftMigration whose name
//     matches the label value, regardless of pod name.
//
// The label-based path is what enables Phase 3a's informer-driven
// observation of dst pod migration-status transitions without
// SyncPeriod latency. Both paths short-circuit terminal-phase
// SwiftMigrations.
func (r *SwiftMigrationReconciler) podToMigrations(ctx context.Context, obj client.Object) []ctrlreconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	// Label-based path: covers dst pods (named <guest>-mig-<uid>,
	// not matched by name-based lookup) and src pods after the
	// StopAndCopy entry label patch. See LabelMigrationName.
	if migName := pod.Labels[LabelMigrationName]; migName != "" {
		var mig migrationv1alpha1.SwiftMigration
		if err := r.Get(ctx, client.ObjectKey{Name: migName, Namespace: pod.Namespace}, &mig); err == nil {
			switch mig.Status.Phase {
			case migrationv1alpha1.SwiftMigrationPhaseCompleted,
				migrationv1alpha1.SwiftMigrationPhaseFailed,
				migrationv1alpha1.SwiftMigrationPhaseCancelled:
				// Terminal — no enqueue.
			default:
				return []ctrlreconcile.Request{{
					NamespacedName: client.ObjectKey{Name: mig.Name, Namespace: mig.Namespace},
				}}
			}
		}
		// Get failure or terminal phase: fall through to name-based
		// lookup below in case the same event matches a different
		// SwiftMigration via guestRef.
	}
	return r.findActiveMigrationsForGuest(ctx, pod.Namespace, pod.Name)
}

// guestToMigrations maps a SwiftGuest event to SwiftMigrations
// referencing it. Used to react to status.network.primaryIP becoming
// populated (commit 9 Resuming poll) and GuestRunning condition flips.
func (r *SwiftMigrationReconciler) guestToMigrations(ctx context.Context, obj client.Object) []ctrlreconcile.Request {
	guest, ok := obj.(*swiftv1alpha1.SwiftGuest)
	if !ok {
		return nil
	}
	return r.findActiveMigrationsForGuest(ctx, guest.Namespace, guest.Name)
}

// findActiveMigrationsForGuest returns at most one Request: the
// non-terminal SwiftMigration in `namespace` referencing a guest
// named `guestName`. Helper shared by podToMigrations and
// guestToMigrations.
func (r *SwiftMigrationReconciler) findActiveMigrationsForGuest(ctx context.Context, namespace, guestName string) []ctrlreconcile.Request {
	var migs migrationv1alpha1.SwiftMigrationList
	if err := r.List(ctx, &migs, client.InNamespace(namespace)); err != nil {
		return nil
	}
	var out []ctrlreconcile.Request
	for i := range migs.Items {
		m := &migs.Items[i]
		if m.Spec.GuestRef.Name != guestName {
			continue
		}
		switch m.Status.Phase {
		case migrationv1alpha1.SwiftMigrationPhaseCompleted,
			migrationv1alpha1.SwiftMigrationPhaseFailed,
			migrationv1alpha1.SwiftMigrationPhaseCancelled:
			continue
		}
		out = append(out, ctrlreconcile.Request{
			NamespacedName: client.ObjectKey{Name: m.Name, Namespace: m.Namespace},
		})
	}
	return out
}
