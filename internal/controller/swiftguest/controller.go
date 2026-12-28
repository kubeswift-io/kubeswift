package swiftguest

import (
	"context"
	"errors"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	imagev1alpha1 "github.com/kubeswift-io/kubeswift/api/image/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/imageref"
	"github.com/kubeswift-io/kubeswift/internal/launcherns"
	"github.com/kubeswift-io/kubeswift/internal/metrics"
	"github.com/kubeswift-io/kubeswift/internal/namespaces"
	"github.com/kubeswift-io/kubeswift/internal/resolved"
	"github.com/kubeswift-io/kubeswift/internal/runtimeintent"
	"github.com/kubeswift-io/kubeswift/internal/seed"
	"github.com/kubeswift-io/kubeswift/internal/sharedbase"
)

// gpuHypervisorAnnotation overrides hypervisor selection for manual QEMU testing
// without GPU hardware. The annotation value is used as-is ("qemu" or "cloud-hypervisor").
// Only read by the controller; never written.
const gpuHypervisorAnnotation = "kubeswift.io/hypervisor-override"

// resolutionRetry is how soon a guest waiting on a reference that is not ready
// yet, such as a pulling SwiftKernel, tries again. Nothing watches SwiftKernel.
const resolutionRetry = 10 * time.Second

const (
	// SeedConfigMapSuffix names the rendered seed. It is a SECRET despite the
	// constant name (kept to avoid churn across the pod builders): user-data
	// carries SSH keys, passwords and join tokens.
	SeedConfigMapSuffix = "-seed"

	// defaultNetworkConfig is used when SwiftSeedProfile has no networkData.
	// Matches both predictable naming (en*: ens3, enp0s3, eno1) and legacy (eth*: eth0).
	// Ubuntu/Debian use en*; Rocky/RHEL may use eth0 when net.ifnames=0.
	// Top-level "network:" is required by cloud-init/netplan.
	defaultNetworkConfig = `network:
  version: 2
  ethernets:
    predictable:
      match:
        name: en*
      dhcp4: true
    legacy:
      match:
        name: eth*
      dhcp4: true
`
)

// SwiftGuestReconciler reconciles SwiftGuest resources.
type SwiftGuestReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// MigrationMTLSEnabled mirrors the controller-manager's
	// --migration-mtls-enabled flag (Phase 3c, Option B). When true, every
	// migration-eligible launcher pod is born with an idle source-side
	// stunnel client sidecar (plus its downward-API input volume and a
	// per-guest identity Secret), so that a future live migration has the
	// TLS client already in place inside the immutable, already-running
	// source pod. When false (default) the launcher pod is byte-for-byte
	// unchanged from Phase 3a/3b.
	MigrationMTLSEnabled bool
	// AllowedHostPathPrefixes mirrors the webhook's host-path allowlist. The
	// webhook is the primary gate but is disabled by default (it needs
	// cert-manager), so the controller enforces it too -- see hostpathguard.go.
	AllowedHostPathPrefixes []string

	// VolumeHotplug mirrors --volume-hotplug: every new launcher pod mounts
	// kubelet's CSI volumeDevices directory (under KubeletRootDir), where the
	// launcher reads the device of a hot-plugged volume.
	VolumeHotplug  bool
	KubeletRootDir string

	// SystemNamespace is the controller-manager's own namespace, where the
	// migration CA Issuer, the per-node identity Secrets, and the
	// kubeswift-migration-stunnel ConfigMap live. Used to copy the stunnel
	// ConfigMap into guest namespaces. Only consulted when
	// MigrationMTLSEnabled.
	SystemNamespace string

	// SnapshotS3Image is the snapshot-s3 downloader image used by a
	// cloneFromSnapshot guest cloning from a Tier C (s3) snapshot — the
	// per-guest download Job pulls the artifacts into the target node's cache
	// before the restore-receive launcher boots. Wired from
	// KUBESWIFT_SNAPSHOT_S3_IMAGE.
	SnapshotS3Image string
	// SnapshotORASImage is the snapshot-oras downloader image used by a
	// cloneFromSnapshot guest cloning from an oci snapshot. Wired from
	// KUBESWIFT_SNAPSHOT_ORAS_IMAGE.
	SnapshotORASImage string

	// Recorder reports on the guest what the controller does to it on its own,
	// such as stopping it for runPolicy Stopped. Optional.
	Recorder record.EventRecorder

	// APIReader reads the guest uncached before a launcher is created (see
	// launcherRefStale). Optional: without it that check is skipped.
	APIReader client.Reader

	// stopDeferred holds, per guest (namespace/name), the wait a runPolicy
	// Stopped was last reported to be in (see reconcileStop), so it is
	// reported once. An entry goes when the wait ends or the guest does.
	stopDeferred sync.Map
}

// Reconcile implements the reconcile loop.
func (r *SwiftGuestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return conflictRequeue(r.reconcile(ctx, req))
}

func (r *SwiftGuestReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var guest swiftv1alpha1.SwiftGuest
	if err := r.Get(ctx, req.NamespacedName, &guest); err != nil {
		if apierrors.IsNotFound(err) {
			r.stopDeferred.Delete(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A guest being deleted is only taken apart, never reconciled toward
	// running. First, ahead of the RBAC bootstrap below: that creates objects,
	// and a namespace being deleted refuses them.
	if !guest.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, &guest)
	}
	// A guest that records a shared-base disk must be able to release it.
	// ensureSharedBaseDisk adds the finalizer before building one; this covers a
	// guest that does not pass through there — one built before the finalizer
	// existed and stopped since.
	if guest.Status.SharedBaseDisk != nil {
		if err := r.ensureSharedBaseFinalizer(ctx, &guest); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Nothing below can be built in a namespace being deleted. The guest is
	// deleted next, and reconcileDeletion above takes it apart.
	if terminating, err := namespaces.Terminating(ctx, r.Client, guest.Namespace); err != nil {
		return ctrl.Result{}, err
	} else if terminating {
		logger.V(1).Info("namespace is being deleted; not building the guest", "namespace", guest.Namespace)
		return ctrl.Result{}, nil
	}

	// Only a pod this guest controls is its launcher (#819). Ahead of every
	// path that reads the launcher (stop, restart, status), so none of them
	// reports, stops or replaces a previous guest's pod by the same name.
	if reason, msg, err := r.foreignLauncher(ctx, &guest); err != nil {
		return ctrl.Result{}, err
	} else if reason != "" {
		return r.holdForForeignLauncher(ctx, &guest, reason, msg)
	}

	// Per-namespace RBAC bootstrap: idempotently ensure the
	// `swiftletd-reporter` RoleBinding exists in this SwiftGuest's
	// namespace, so the launcher pod's `default` ServiceAccount has
	// pods/get,patch + swiftguests/status:patch. Replaces the prior
	// operator-applied RoleBinding pattern (snapshot walkthrough
	// finding F2 + Phase 2 walkthrough finding W3). Runs early so we
	// don't waste work on subsequent steps if the RBAC bootstrap
	// fails — without the binding, the launcher pod would boot but
	// silently fail every annotation write.
	if err := EnsureSwiftletdRBAC(ctx, r.Client, guest.Namespace); err != nil {
		logger.Error(err, "failed to ensure swiftletd RBAC", "namespace", guest.Namespace)
		return ctrl.Result{}, err
	}

	// Per-pod scoped grant (#515). Additive on its own: RBAC is a union, so
	// while the namespace-wide binding above still exists this narrows nothing.
	// It is created first so the narrowing — dropping that shared binding — is a
	// separate, reversible step rather than a flag day.
	//
	// The launcher pod is named guest.Name (pod.go), so the scope is known here,
	// and this runs well before buildPod — the grant is always in place before
	// swiftletd's first status write.
	if err := EnsureScopedLauncherRBAC(ctx, r.Client, r.Scheme, &guest, guest.Name, GuestLauncher); err != nil {
		logger.Error(err, "failed to ensure scoped launcher RBAC", "guest", guest.Name)
		return ctrl.Result{}, err
	}
	// After a live migration the guest runs in the renamed destination pod
	// (<guest>-mig-<uid>). Its grant was created owned by the SwiftMigration,
	// so deleting the migration (a drain's sets a 1h TTL) garbage-collected
	// it and the running launcher lost API access for good -- no more status,
	// IP or action reporting. Take the grant over onto the guest.
	if pod := canonicalPodName(&guest); pod != guest.Name {
		if err := EnsureScopedLauncherRBAC(ctx, r.Client, r.Scheme, &guest, pod, GuestLauncher); err != nil {
			logger.Error(err, "failed to ensure scoped launcher RBAC for the migrated launcher", "guest", guest.Name, "pod", pod)
			return ctrl.Result{}, err
		}
	}

	// The narrowing. Strictly AFTER the scoped grant above, so the launcher never
	// has a window with neither. Off by default, and never fatal — see
	// NarrowToScopedRBAC for why it cannot return an error.
	NarrowToScopedRBAC(ctx, r.Client, guest.Namespace, GuestLauncher)

	// cloneFromSnapshot (Snapshot Phase 4): a guest that boots as a clone of a
	// SwiftSnapshot has no imageRef/kernelRef. Resolve the snapshot + the live
	// source guest, self-stamp the clone-mode restore annotations, and resolve
	// using the SOURCE guest's spec (the "effective" guest). Everything after
	// resolution (seed/intent/rootdisk/pod) runs unchanged off the now-stamped
	// restore annotations + the source-resolved rg.
	guestForResolve := &guest
	var rg *resolved.ResolvedGuest
	if guest.UsesCloneFromSnapshot() {
		effective, preResolved, failReason, requeue, perr := r.prepareCloneFromSnapshot(ctx, &guest)
		if perr != nil {
			return ctrl.Result{}, perr
		}
		if failReason != "" {
			status := guest.Status.DeepCopy()
			SetResolvedCondition(status, false, failReason)
			status.Phase = swiftv1alpha1.SwiftGuestPhaseFailed
			recordGuestMetrics(&guest, &guest.Status, status, nil)
			if err := r.patchStatus(ctx, &guest, status); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("cloneFromSnapshot preparation failed", "reason", failReason)
			return ctrl.Result{}, nil
		}
		if requeue {
			status := guest.Status.DeepCopy()
			status.Phase = swiftv1alpha1.SwiftGuestPhasePending
			SetResolvedCondition(status, false, "waiting for SwiftSnapshot "+guest.Spec.CloneFromSnapshot.SnapshotRef.Name+" to be Ready")
			if err := r.patchStatus(ctx, &guest, status); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if preResolved != nil {
			// Source-independent full-state clone: the source guest (and its
			// SwiftImage/seedProfile) are gone; rg was built from the snapshot's
			// captured surface (FromCapturedSpec). Skip the resolver — its
			// image-oriented path cannot run and is not needed (the disk comes
			// from the oci artifact via RootDisk.FromOCI).
			rg = preResolved
		} else {
			guestForResolve = effective
		}
	}

	if rg == nil {
		res := resolved.NewResolver(r.Client)
		var err error
		rg, err = res.Resolve(ctx, guestForResolve)
		if err != nil {
			var re *resolved.ResolutionError
			if errors.As(err, &re) {
				status := guest.Status.DeepCopy()
				SetResolvedCondition(status, false, re.Reason)
				if re.Waiting {
					// Not a failure: no pod is created until it resolves, and
					// it resolves by itself. A guest past Pending keeps its
					// phase: a running VM booted with its kernel or image
					// already, and Failed would have a SwiftGuestPool delete
					// it to replace it. Every kernel re-pulls once after an
					// upgrade from v0.14.1 (#658), so every kernel-boot guest
					// waits here for as long as that takes, and a guest
					// created with its SwiftImage waits for the import.
					//
					// A guest that Failed on resolution itself (Resolved was
					// already False: a missing image before v0.15.0, or an
					// image that failed and has since been recreated) never
					// had a pod, and goes back to Pending while it waits.
					if status.Phase == "" || (status.Phase == swiftv1alpha1.SwiftGuestPhaseFailed && failedResolving(&guest.Status)) {
						status.Phase = swiftv1alpha1.SwiftGuestPhasePending
					}
					if err := r.patchStatus(ctx, &guest, status); err != nil {
						return ctrl.Result{}, err
					}
					logger.Info("waiting to resolve", "reason", re.Reason, "resource", re.AffectedResource)
					return ctrl.Result{RequeueAfter: resolutionRetry}, nil
				}
				// Set Resolved=False, phase=Failed; do not create pod
				newlyFailed := guest.Status.Phase != swiftv1alpha1.SwiftGuestPhaseFailed || !failedResolving(&guest.Status)
				status.Phase = swiftv1alpha1.SwiftGuestPhaseFailed
				recordGuestMetrics(&guest, &guest.Status, status, nil)
				if err := r.patchStatus(ctx, &guest, status); err != nil {
					return ctrl.Result{}, err
				}
				if newlyFailed {
					r.event(&guest, corev1.EventTypeWarning, "ResolutionFailed", "%s", re.Reason)
				}
				logger.Info("resolution failed", "reason", re.Reason, "resource", re.AffectedResource)
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
	}

	// Set Resolved=True
	status := guest.Status.DeepCopy()
	SetResolvedCondition(status, true, "")

	// Echo the resolved storage spec to status for operator visibility.
	// Pure informational mirror; the SwiftMigration webhook recomputes
	// liveMigrationCapable from the resolved spec rather than reading
	// status (avoids write-back race during cluster restore).
	EchoResolvedStorage(status, rg.Storage.AccessMode, rg.Storage.VolumeMode, rg.Storage.StorageClassName)

	// Per-driver storage pre-flight: surface a StorageReady=False
	// condition when the resolved spec is RWX+Block but the chosen
	// StorageClass is a Longhorn class missing parameters.migratable.
	// Best-effort and informational — the check is a status condition,
	// NOT an admission gate, because StorageClasses are cluster-admin
	// resources and can be fixed without restarting the guest.
	//
	// Not for a shared-base guest: its root disk is not a PVC, so this says
	// nothing about it, and ensureSharedBaseDisk owns its StorageReady. Set
	// here, the PVC wording would stand on every pass that returns before that
	// — a stopped guest, one held for placement — describing a disk it lacks.
	if !(rg.SharedBaseDisk && !rg.HasKernel()) {
		if reason, msg, ok := r.checkStorageReady(ctx, rg); ok {
			detail := ""
			if claim := guest.RootPVC(); claim != "" {
				detail = "Root disk is PVC " + claim + " (spec.rootPVCRef)"
			}
			SetStorageReadyCondition(status, true, "", detail)
		} else {
			SetStorageReadyCondition(status, false, reason, msg)
		}
	}

	// Seed rendering: when ResolvedGuest has Seed, render and create ConfigMap
	seedConfigMapName := ""
	if rg.HasSeed() {
		userData, metaData, networkData, err := seed.Render(ctx, r.Client, guest.Namespace, rg.Seed)
		if err != nil {
			logger.Error(err, "seed render failed")
			return ctrl.Result{}, err
		}
		if networkData == "" {
			networkData = defaultNetworkConfig
		}
		seedConfigMapName = guest.Name + SeedConfigMapSuffix
		// Rendered as a SECRET: user-data routinely carries SSH keys, passwords
		// and join tokens, and a seed profile can source it from a Secret — which
		// this used to copy into a ConfigMap, in the clear.
		desiredSeed := seed.BuildSecret(seedConfigMapName, guest.Namespace, userData, metaData, networkData)
		if err := controllerutil.SetControllerReference(&guest, desiredSeed, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		var existingSeed corev1.Secret
		if err := r.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: seedConfigMapName}, &existingSeed); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			if err := r.Create(ctx, desiredSeed); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			// Compare against the rendered form: the apiserver returns Data
			// (decoded), never StringData, so DeepEqual on StringData would
			// differ on every reconcile and hot-loop.
			if !equality.Semantic.DeepEqual(existingSeed.Data, renderedSeedData(desiredSeed)) ||
				!equality.Semantic.DeepEqual(existingSeed.OwnerReferences, desiredSeed.OwnerReferences) {
				existingSeed.Data = renderedSeedData(desiredSeed)
				existingSeed.StringData = nil
				existingSeed.OwnerReferences = desiredSeed.OwnerReferences
				if err := r.Update(ctx, &existingSeed); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
		if err := r.retireLegacySeedConfigMap(ctx, &guest, seedConfigMapName); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Set hypervisor from GPU allocation status when gpuProfileRef is set.
	// The annotation override (kubeswift.io/hypervisor-override) takes precedence
	// for manual QEMU testing without real GPU hardware.
	if guest.Spec.GPUProfileRef != nil && guest.Status.GPU != nil {
		rg.Hypervisor = guest.Status.GPU.Hypervisor
	}
	// DRA backend: status.GPU is not populated until after scheduling, so the
	// hypervisor comes straight from the claim spec's tier (same mapping).
	if rc := guest.Spec.GPUResourceClaim; rc != nil {
		rg.Hypervisor = "cloud-hypervisor"
		if rc.Tier == "hgx-shared" || rc.Tier == "hgx-full" {
			rg.Hypervisor = "qemu"
		}
	}
	if override, ok := guest.Annotations[gpuHypervisorAnnotation]; ok && override != "" {
		rg.Hypervisor = override
	}

	// A shared-base root disk is a device the intent names by path, and that
	// path is fixed by the guest's UID. It has to be on rg BEFORE the intent is
	// built here: set only later, by the disk step, the intent went out naming
	// the image file, which does not exist in a shared-base launcher, and CH
	// could never have started. The launcher itself is still gated on the disk
	// actually existing, below.
	if rg.SharedBaseDisk && !rg.HasKernel() {
		rg.SharedBaseDevicePath = sharedbase.DevicePath(guest.UID)
	}

	// Create or update intent ConfigMap
	intentConfigMapName := guest.Name + IntentConfigMapSuffix
	intent := runtimeintent.Build(rg)

	// Attach GPU intent when GPUs have been allocated (Phase 3+).
	if guest.Spec.GPUProfileRef != nil && isGPUAllocated(&guest) {
		gpuIntent, err := r.buildGPUIntent(ctx, &guest)
		if err != nil {
			logger.Error(err, "failed to build GPU intent")
			return ctrl.Result{}, err
		}
		intent.GPU = gpuIntent
	}
	// DRA backend: the intent is written BEFORE allocation, so it carries no
	// devices — deviceSource: "env" tells swiftletd to synthesize them from
	// the CDI-injected GPU_PCI_ADDRESSES env (design doc §A2).
	if rc := guest.Spec.GPUResourceClaim; rc != nil {
		intent.GPU = buildDRAGPUIntent(rc)
	}
	// Tier B restore: when the SwiftGuest is marked as the target of
	// an active SwiftRestore, the intent points swiftletd at the
	// in-pod snapshot path (read-only mount for in-place, staged copy
	// for clone). swiftletd reads `restore.snapshotPath`, builds
	// `--restore source_url=file://<path>/`, and skips the normal
	// CH/QEMU spawn. See rust/swiftletd/src/launch.rs run_ch_restore.
	if params, ok := RestoreParamsFromAnnotations(guest.Annotations); ok {
		intent.Restore = &runtimeintent.RestoreIntent{
			SnapshotPath:      params.InPodSnapshotPath(),
			AutoResume:        params.AutoResume,
			MemoryRestoreMode: params.MemoryRestoreMode,
		}
	}
	intentJSON, err := runtimeintent.Serialize(intent)
	if err != nil {
		logger.Error(err, "failed to serialize runtime intent")
		return ctrl.Result{}, err
	}
	desiredIntentCM := &corev1.ConfigMap{
		ObjectMeta: ctrl.ObjectMeta{
			Name:      intentConfigMapName,
			Namespace: guest.Namespace,
		},
		Data: map[string]string{
			IntentFile: string(intentJSON),
		},
	}
	if err := controllerutil.SetControllerReference(&guest, desiredIntentCM, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	var existingIntentCM corev1.ConfigMap
	if err := r.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: intentConfigMapName}, &existingIntentCM); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, desiredIntentCM); err != nil {
			return ctrl.Result{}, err
		}
	} else if !metav1.IsControlledBy(&existingIntentCM, &guest) {
		// The launcher reads its configuration from this ConfigMap. One the guest
		// does not control was created by someone else: it is neither adopted
		// nor rewritten, and no launcher is started until it is removed.
		conflict := &IntentConflictError{Name: intentConfigMapName}
		SetResolvedCondition(status, false, conflict.Error())
		if status.Phase == "" {
			status.Phase = swiftv1alpha1.SwiftGuestPhasePending
		}
		if err := r.patchStatus(ctx, &guest, status); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("intent ConfigMap is not this guest's; not starting a launcher", "configMap", intentConfigMapName)
		return ctrl.Result{RequeueAfter: resolutionRetry}, nil
	} else {
		if !equality.Semantic.DeepEqual(existingIntentCM.Data, desiredIntentCM.Data) {
			existingIntentCM.Data = desiredIntentCM.Data
			if err := r.Update(ctx, &existingIntentCM); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// Guest is intentionally stopped. With no launcher, or one that has exited,
	// the guest is recorded Stopped and the pass ends without recreating it. A
	// launcher still up is shut down, unless another operation owns it; the pass
	// then goes on, reporting it, until it is gone. See reconcileStop.
	var stopRequeue time.Duration
	if rg.GetLifecycle() == "stop" {
		requeue, done, err := r.reconcileStop(ctx, &guest, status)
		if err != nil {
			return ctrl.Result{}, err
		}
		if done {
			return ctrl.Result{}, nil
		}
		stopRequeue = requeue
	}

	// This block fires on launcher-pod TERMINAL states (Failed/Succeeded), i.e.
	// when Cloud Hypervisor exits. A guest reboot is NOT terminal on CH v52 (it
	// resets the VM in place — the pod stays Running, validated 2026-06-09), so
	// reboots never reach here. CH exits only on guest shutdown/poweroff (pod
	// Succeeded) or a crash (pod Failed); those are what RestartOnFailure/Always
	// act on.
	if guest.Spec.RunPolicy == swiftv1alpha1.RunPolicyRestartOnFailure ||
		guest.Spec.RunPolicy == swiftv1alpha1.RunPolicyAlways {

		var existingPod corev1.Pod
		podErr := r.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: canonicalPodName(&guest)}, &existingPod)
		if podErr != nil && !apierrors.IsNotFound(podErr) {
			return ctrl.Result{}, podErr
		}
		podGone := apierrors.IsNotFound(podErr)

		// A launcher that handed its VM to a live migration did not stop the
		// guest: the VM runs in the destination pod. Restarting it would boot
		// a second copy from the same disk alongside the migrated one.
		if !podGone && !launcherHandedOff(&existingPod) {
			shouldRestart := false
			if existingPod.Status.Phase == corev1.PodFailed {
				shouldRestart = true
			}
			if guest.Spec.RunPolicy == swiftv1alpha1.RunPolicyAlways &&
				existingPod.Status.Phase == corev1.PodSucceeded {
				shouldRestart = true
			}

			if shouldRestart {
				// Compute backoff: 10s * 2^restartCount, capped at 300s
				backoff := time.Duration(10) * time.Second
				for i := 0; i < int(guest.Status.RestartCount); i++ {
					backoff *= 2
					if backoff > 300*time.Second {
						backoff = 300 * time.Second
						break
					}
				}

				// Check if enough time has passed since last restart
				if guest.Status.LastRestartTime != nil {
					elapsed := time.Since(guest.Status.LastRestartTime.Time)
					if elapsed < backoff {
						remaining := backoff - elapsed
						if err := r.patchStatus(ctx, &guest, status); err != nil {
							return ctrl.Result{}, err
						}
						return ctrl.Result{RequeueAfter: remaining}, nil
					}
				}

				// Delete the pod so controller recreates it on next reconcile
				if err := r.Delete(ctx, &existingPod); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, err
				}

				// Update restart tracking
				now := metav1.Now()
				status.RestartCount++
				status.LastRestartTime = &now
				status.Phase = swiftv1alpha1.SwiftGuestPhaseScheduling
				recordGuestMetrics(&guest, &guest.Status, status, &existingPod)
				if err := r.patchStatus(ctx, &guest, status); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, nil
			}
		}
	}

	// GPU gate (native backend): if gpuProfileRef is set, wait for
	// GPUAllocated=True before creating the launcher pod. The SwiftGPU controller
	// runs independently and sets this condition once devices are reserved on a
	// SwiftGPUNode.
	if guest.Spec.GPUProfileRef != nil && !isGPUAllocated(&guest) {
		logger.Info("waiting for GPU allocation", "guest", req.NamespacedName)
		status.Phase = swiftv1alpha1.SwiftGuestPhasePending
		if err := r.patchStatus(ctx, &guest, status); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// GPU (DRA backend): unlike the native gate above, a DRA guest does NOT
	// wait for GPUAllocated — allocation happens AT pod-schedule time (the pod
	// carries the ResourceClaim; the scheduler + DRA driver decide). The pod is
	// built immediately, claim-bearing and unpinned; the device identity
	// reaches gpu-init/swiftletd via the driver's CDI containerEdits, and the
	// SwiftGPU controller's Resolve stamps status.GPU after scheduling
	// (status-only, not load-bearing for the runtime). Design doc §A2/§A6.

	// The launcher pod, if one already exists. The allowlist and placement checks
	// below decide whether a launcher may be CREATED; neither fails a guest whose
	// launcher is already running.
	var live corev1.Pod
	liveErr := r.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: canonicalPodName(&guest)}, &live)
	if liveErr != nil && !apierrors.IsNotFound(liveErr) {
		return ctrl.Result{}, liveErr
	}
	launcherExists := liveErr == nil

	// Host-path allowlist, BEFORE the root-disk clone. buildPod checks it too,
	// but too late: a disk-boot guest has cloned its root disk by then, and a
	// buildPod error is only logged and retried, so a rejected guest showed no
	// reason at all (a fresh one had no phase and no conditions). With the
	// webhook off (the chart default), the controller is the only enforcement.
	// It comes before node placement: a guest that can never run should say so,
	// not wait for a node.
	//
	// A launcher pod that already exists predates the allowlist change. The
	// controller never edits a live launcher, so it is left running and keeps
	// being reported, with the violation on Resolved. It is not recreated.
	hostPathErr := checkHostPaths(&guest, r.AllowedHostPathPrefixes)
	if hostPathErr == nil {
		// The restore snapshot path is mounted into the restore launcher too,
		// and must belong to the guest's namespace.
		var lookupErr error
		if hostPathErr, lookupErr = r.restoreSnapshotOwnerViolation(ctx, &guest); lookupErr != nil {
			return ctrl.Result{}, lookupErr
		}
	}
	if hostPathErr != nil {
		SetResolvedCondition(status, false, hostPathErr.Error())
		if !launcherExists {
			status.Phase = swiftv1alpha1.SwiftGuestPhaseFailed
			recordGuestMetrics(&guest, &guest.Status, status, nil)
			if patchErr := r.patchStatus(ctx, &guest, status); patchErr != nil {
				return ctrl.Result{}, patchErr
			}
			logger.Info("rejected guest: host path outside the allowlist", "error", hostPathErr.Error())
			return ctrl.Result{}, nil
		}
		logger.Info("host path outside the allowlist; leaving the running launcher pod, which will not be recreated",
			"pod", live.Name, "error", hostPathErr.Error())
	}

	// Node placement, BEFORE anything that pins to that node (issue #444): the
	// root-disk clone Job below pins to spec.nodeName too, and on a node that
	// cannot take it, it would sit Pending forever with nothing saying why.
	//
	// Only for a guest with no launcher yet. A cordon or taint added under a
	// running launcher does not evict it, and failing the guest for one marked
	// every VM on a cordoned node Failed while it ran (a SwiftGuestPool then
	// deleted it to replace it). Creation is checked again below.
	if !launcherExists {
		if err := checkNodePlacementFor(ctx, r.Client, &guest, nil); err != nil {
			return r.holdForNodePlacement(ctx, &guest, status, err)
		}
	}

	// For disk boot, ensure per-guest root disk clone exists and is ready.
	// RootDisk.FromOCI (a source-independent full-state clone) has NO prepared
	// image — its disk is materialized from the snapshot's oci disk artifact
	// inside EnsureRootDiskClone (maybeRootDiskFromOCI), so it enters here too.
	var rootDiskClone *RootDiskCloneResult
	if rg.SharedBaseDisk && !rg.HasKernel() {
		// A shared-base root disk is built on the node by a materialise Job,
		// not cloned into a PVC, so it never enters EnsureRootDiskClone. Held in
		// Scheduling until it exists, with the reason on StorageReady — which
		// the clone path cannot do, since it drops its error on requeue.
		ready, err := r.ensureSharedBaseDisk(ctx, &guest, rg, status)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			status.Phase = swiftv1alpha1.SwiftGuestPhaseScheduling
			if patchErr := r.patchStatus(ctx, &guest, status); patchErr != nil {
				return ctrl.Result{}, patchErr
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	} else if claim := guest.RootPVC(); claim != "" {
		// The operator's PVC is the root disk as it is: nothing is cloned,
		// grown, labelled or owned (#1047). Whether it is free is checked just
		// before the launcher is created.
		rootDiskClone = &RootDiskCloneResult{PVCName: claim}
		rg.PreparedImage.PVCName = claim
	} else if (rg.PreparedImage.PVCName != "" || rg.RootDisk.FromOCI || rg.RootDisk.ExistingPVC != "") && !rg.HasKernel() {
		res, err := r.EnsureRootDiskClone(ctx, &guest, rg)
		if err != nil {
			// Clone not ready — requeue, saying why on StorageReady (it used to
			// be dropped, so a failed clone Job left the guest in Scheduling
			// with nothing naming the cause).
			status.Phase = swiftv1alpha1.SwiftGuestPhaseScheduling
			setRootDiskCloneCondition(status, &guest.Status, err)
			if patchErr := r.patchStatus(ctx, &guest, status); patchErr != nil {
				return ctrl.Result{}, patchErr
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		rootDiskClone = res
		// Override the PVC name to use the clone instead of the shared image PVC.
		rg.PreparedImage.PVCName = res.PVCName
		if err := r.gcRetiredRootDisks(ctx, &guest); err != nil {
			logger.Error(err, "cleaning up retired root disks")
		}
	}

	// Blank data disks: provision the guest-owned PVCs (and fill Filesystem
	// ones) and gate the pod on them, the same way the root disk gates. A
	// guest must never boot with a missing data disk (Principle #6) — hold it
	// in Scheduling, with DataDisksReady=False naming the blocker, until ready.
	// Works on every boot path (disk, kernel, GPU), so it runs unconditionally.
	ddErr := r.EnsureBlankDataDisks(ctx, &guest, rg)
	if ddErr == nil {
		ddErr = r.EnsureImageDataDisks(ctx, &guest, rg)
	}
	if err := ddErr; err != nil {
		status.Phase = swiftv1alpha1.SwiftGuestPhaseScheduling
		SetDataDisksReadyCondition(status, false, "DataDisksProvisioning", err.Error())
		if patchErr := r.patchStatus(ctx, &guest, status); patchErr != nil {
			return ctrl.Result{}, patchErr
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if rg.HasDataDisks() {
		SetDataDisksReadyCondition(status, true, "", "")
		status.DataDisks = r.dataDiskStatuses(ctx, &guest, rg)
	}

	// Phase 3c (Option B): when mTLS is enabled, the launcher pod for a
	// migration-eligible guest mounts the stunnel-config ConfigMap and a
	// per-guest identity Secret (see applyMigrationSourceSidecar). Ensure
	// both exist in the guest namespace BEFORE building/creating the pod —
	// a pod that references a missing ConfigMap/Secret never starts. These
	// are idempotent and never clobber a migration-populated identity.
	if r.MigrationMTLSEnabled && migrationEligible(&guest) {
		if err := EnsureMigrationStunnelConfig(ctx, r.Client, r.SystemNamespace, guest.Namespace); err != nil {
			logger.Error(err, "failed to ensure migration stunnel ConfigMap")
			return ctrl.Result{}, err
		}
		if err := EnsurePerGuestMigrationIdentitySecret(ctx, r.Client, r.Scheme, &guest); err != nil {
			logger.Error(err, "failed to ensure per-guest migration identity Secret")
			return ctrl.Result{}, err
		}
	}

	// Build and create/update pod. The desired pod is only ever used to create a
	// missing launcher, so it is not built past a host-path rejection: that gets
	// here only with a launcher already running (see the allowlist check above).
	var desiredPod *corev1.Pod
	if hostPathErr == nil {
		desiredPod, err = r.buildPod(ctx, &guest, rg, seedConfigMapName, intentConfigMapName, rootDiskClone)
		if err != nil {
			logger.Error(err, "failed to build pod spec")
			return ctrl.Result{}, err
		}
		// OVN primary-on-NAD: stamp the guest's MAC (+ pinned IP) so the OVN
		// logical-switch port identity is the guest, not the pod NIC — otherwise the
		// bridged guest MAC is unreachable on the segment. Dispatches to the backend
		// that owns the guest's primary network (kube-ovn today). No-op for every other
		// networking mode. Fails closed on a NAD Get error (boot-time correctness).
		if err := r.stampOVNIdentity(ctx, &guest, desiredPod); err != nil {
			logger.Error(err, "failed to stamp OVN primary-NAD identity")
			return ctrl.Result{}, err
		}
		if err := controllerutil.SetControllerReference(&guest, desiredPod, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
	}

	var existingPod corev1.Pod
	var podForMetrics *corev1.Pod
	var cloneIdentityRequeue, ipWaitRequeue, rootDiskRequeue time.Duration
	if err := r.Get(ctx, client.ObjectKey{Namespace: guest.Namespace, Name: canonicalPodName(&guest)}, &existingPod); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if desiredPod == nil {
			// The launcher was running at the host-path check and has gone since.
			// Retry: the next pass finds no pod and fails the guest with the
			// reason instead of recreating the launcher.
			return ctrl.Result{}, hostPathErr
		}
		// A stopping guest's launcher can finish terminating between the stop
		// check above and this lookup. Never start a new one for it: the next
		// pass takes the stop path and records the guest Stopped.
		if rg.GetLifecycle() == "stop" {
			return ctrl.Result{Requeue: true}, nil
		}
		// The cached guest may predate a live migration's cutover: cutover
		// moves status.podRef to the destination, then deletes the source.
		// A reconcile woken by that deletion but reading the guest from
		// before the move finds no launcher under the old name and would
		// boot a second one -- two VMs on one disk. Never create from a
		// guest whose launcher reference is no longer current.
		live, err := r.liveGuest(ctx, &guest)
		if err != nil {
			return ctrl.Result{}, err
		}
		if live == nil {
			return ctrl.Result{}, nil // deleted since it was cached
		}
		if launcherRefStale(&guest, live) {
			logger.Info("guest cache is behind its launcher reference; not creating a launcher", "cachedPodRef", canonicalPodName(&guest))
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		// An offline migration holding the guest starts it on the target
		// itself; nobody else's runPolicy Running starts it here first (#899).
		if mig, err := r.offlineMigrationHold(ctx, live); err != nil {
			return ctrl.Result{}, err
		} else if mig != "" {
			logger.Info("an offline migration holds the guest; not creating a launcher", "swiftMigration", mig)
			r.event(&guest, corev1.EventTypeNormal, "LauncherHeldByMigration",
				"not starting a launcher: SwiftMigration %s holds the guest and starts it on its target node", mig)
			return ctrl.Result{RequeueAfter: offlineMigrationHoldRetry}, nil
		}
		// An in-place disk restore swapping the root disk holds the guest
		// until the swap is done (#711).
		if rst, err := r.diskRestoreHold(ctx, live); err != nil {
			return ctrl.Result{}, err
		} else if rst != "" {
			logger.Info("an in-place disk restore holds the guest; not creating a launcher", "swiftRestore", rst)
			r.event(&guest, corev1.EventTypeNormal, "LauncherHeldByRestore",
				"not starting a launcher: SwiftRestore %s is swapping the guest's root disk", rst)
			return ctrl.Result{RequeueAfter: offlineMigrationHoldRetry}, nil
		}
		// A SwiftImagePublish reading the stopped guest's root disk holds it
		// until the disk has been read (#703).
		if pub, err := r.imagePublishHold(ctx, live); err != nil {
			return ctrl.Result{}, err
		} else if pub != "" {
			logger.Info("an image publish holds the guest; not creating a launcher", "swiftImagePublish", pub)
			r.event(&guest, corev1.EventTypeNormal, "LauncherHeldByImagePublish",
				"not starting a launcher: SwiftImagePublish %s is reading the guest's root disk", pub)
			return ctrl.Result{RequeueAfter: offlineMigrationHoldRetry}, nil
		}
		// The root disk this pod mounts was resolved from the cache. A swap
		// that the cache has not seen yet would boot the replaced disk, so
		// check it uncached at the moment of creation.
		if rootDiskClone != nil {
			if stale, err := r.rootDiskStale(ctx, live, rootDiskClone.PVCName); err != nil {
				return ctrl.Result{}, err
			} else if stale {
				logger.Info("guest cache is behind its root disk; not creating a launcher", "cachedRootDisk", rootDiskClone.PVCName)
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
		}
		// One VM per disk: wait while anything else uses a PVC the guest boots
		// from, or one another guest boots from (#1047).
		if hold, err := r.rootPVCHold(ctx, live); err != nil {
			return ctrl.Result{}, err
		} else if hold != nil {
			logger.Info("not creating a launcher: "+hold.msg, "reason", hold.reason)
			status.Phase = swiftv1alpha1.SwiftGuestPhaseScheduling
			setRootDiskHold(status, &guest.Status, hold)
			if err := r.patchStatus(ctx, &guest, status); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: rootDiskInUseRetry}, nil
		}
		// Self-heal a stale migration PodRef before creating the pod.
		// If status.PodRef points at a <guest>-mig-<uid> pod from a prior
		// live migration that no longer exists, clear it so the next
		// reconcile's canonicalPodName falls back to guest.Name (the name
		// we create below) and finds the pod — otherwise the lookup keeps
		// resolving to the deleted name and this Create loops on
		// AlreadyExists (TFU #18 secondary trap). See staleMigrationPodRef.
		if staleMigrationPodRef(&guest) {
			status.PodRef = nil
		}
		// Placement again, at the moment of creation: spec.nodeName skips the
		// scheduler's taint check, and the launcher is privileged. This also
		// covers a launcher that existed at the lookup above and is gone now,
		// such as one a drain has just evicted from a cordoned node.
		if err := checkNodePlacement(ctx, r.Client, &guest, desiredPod); err != nil {
			return r.holdForNodePlacement(ctx, &guest, status, err)
		}
		// Tolerate AlreadyExists. During the stale-PodRef self-heal above,
		// the lookup name (canonicalPodName) and the create name
		// (guest.Name) diverge, so a concurrent reconcile reading the
		// pre-clear guest can race us to create the guest.Name pod. The
		// pod existing is the desired outcome; the next reconcile (PodRef
		// now cleared) resolves it via canonicalPodName and maps status.
		// Without this, every offline-after-live migration logs a spurious
		// ERROR-level "already exists" line even though it succeeds.
		if err := launcherns.Ensure(ctx, r.Client, desiredPod.Namespace); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, desiredPod); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		// Pod just created; set initial status (Pending/Scheduling)
		status.Phase = swiftv1alpha1.SwiftGuestPhaseScheduling
		SetPodScheduledCondition(status, nil, false, "Scheduling")
	} else {
		// Pod exists; update status from pod
		podForMetrics = &existingPod
		MapPodToStatus(&guest, &existingPod, status)
		// AFTER MapPodToStatus, which is what populates status.Network: surface
		// whether the guest ever acquired an IP, so "Running with no IP forever"
		// stops being invisible on the CR (#527).
		MapNetworkReadyCondition(&guest, &existingPod, status)
		if err := checkLauncherUpgradePath(ctx, r.Client, &guest, status); err != nil {
			return ctrl.Result{}, err
		}
		// swiftletd refused what is on the guest's PVC.
		if why := rootDiskUnsupported(&existingPod); why != "" {
			setRootDiskHold(status, &guest.Status, &pvcHold{reasonRootDiskUnsupported, why})
		}
		// A launcher scheduled but still waiting for its root disk to attach
		// and mount says so on StorageReady (#909).
		var rdErr error
		if rootDiskRequeue, rdErr = r.reportRootDiskWait(ctx, &guest, &existingPod, status); rdErr != nil {
			return ctrl.Result{}, rdErr
		}
		// In-guest identity agent (PR 4): for an agent-enabled cloneFromSnapshot
		// clone, drive the one-shot identity-regen over vsock once it is Running.
		// MUST run BEFORE the IP-not-discovered requeue below: a fresh clone has
		// no IP precisely because the agent has not re-DHCP'd yet, so deferring
		// the stamp would deadlock the IP wait. No-op for non-clones / agent-absent.
		var idErr error
		cloneIdentityRequeue, idErr = r.ensureCloneIdentityRegen(ctx, &guest, &existingPod, status)
		if idErr != nil {
			return ctrl.Result{}, idErr
		}
		// cloneFromSnapshot (Snapshot Phase 4): CH loads the snapshot PAUSED,
		// but swiftletd now passes `resume=true` on `--restore` (CH v52) when the
		// restore intent's AutoResume is set, so the clone comes up RUNNING with
		// no controller-driven resume round-trip needed (replaces the former
		// resumeCloneIfNeeded; Bug #73 / CH v52 capabilities assessment).
		// kube-ovn primary: remember the address so the next launcher keeps it.
		if err := r.recordKubeOVNIP(ctx, &guest, status); err != nil {
			return ctrl.Result{}, err
		}
		// A running guest whose IP is not discovered yet: look again soon. The
		// pod watch delivers swiftletd's IP annotation anyway, so this is only a
		// backstop -- and the guest still gets its Service and PDB below. It
		// used to return here, so a guest that never reports an IP (static
		// address, SR-IOV, DHCP timeout) had no drain-protecting PDB at all and
		// was requeued every 5s forever.
		if status.Phase == swiftv1alpha1.SwiftGuestPhaseRunning &&
			(status.Network == nil || status.Network.PrimaryIP == "") && !ExternallyAddressed(status) {
			ipWaitRequeue = 30 * time.Second
		}
		// TODO: consider updating pod spec if resolved changed (e.g., resources)
	}

	// Service exposure (S1): mint/GC the per-guest Service and echo it in status
	// before the patch.
	svcName, err := r.ensureExposedService(ctx, &guest)
	if err != nil {
		return ctrl.Result{}, err
	}
	setExposedPortsStatus(&guest, status, svcName, isLauncherReady(podForMetrics))

	recordGuestMetrics(&guest, &guest.Status, status, podForMetrics)
	if err := r.patchStatus(ctx, &guest, status); err != nil {
		return ctrl.Result{}, err
	}

	// Phase 4 drain integration: ensure the per-guest PodDisruptionBudget
	// (maxUnavailable: 0). The hard floor that protects the VM from drain even
	// when the eviction webhook is down. Reached only past the pod-ensure
	// block above, so the launcher pod exists; owned by the guest (GC on
	// delete). See ensureMigrationPDB.
	if err := r.ensureMigrationPDB(ctx, &guest); err != nil {
		return ctrl.Result{}, err
	}

	// Requeue while an agent-enabled clone's identity regen is still in flight
	// (0 = no requeue once it reaches a terminal CloneIdentityRegenerated state),
	// while a running guest's IP is still undiscovered, or while a stopped
	// guest's launcher shuts down or waits to be shut down, or while a launcher
	// waits for its root disk.
	requeue := cloneIdentityRequeue
	for _, d := range []time.Duration{ipWaitRequeue, stopRequeue, rootDiskRequeue} {
		if d > 0 && (requeue == 0 || d < requeue) {
			requeue = d
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func recordGuestMetrics(guest *swiftv1alpha1.SwiftGuest, oldStatus, newStatus *swiftv1alpha1.SwiftGuestStatus, pod *corev1.Pod) {
	ns := guest.Namespace
	oldPhase := swiftv1alpha1.SwiftGuestPhase("")
	if oldStatus != nil {
		oldPhase = oldStatus.Phase
	}
	newPhase := swiftv1alpha1.SwiftGuestPhase("")
	if newStatus != nil {
		newPhase = newStatus.Phase
	}

	// Running-count gauges live in metrics.StateCollector (computed from
	// cluster state at scrape time). Never re-add an Inc/Dec transition
	// gauge here: it silently drifts to 0/negative across controller
	// restarts (already-Running guests produce no transition to re-count).
	if oldPhase == swiftv1alpha1.SwiftGuestPhaseRunning && newPhase != swiftv1alpha1.SwiftGuestPhaseRunning {
		metrics.UnmarkVMBootObserved(ns + "/" + guest.Name)
	}

	// VMBootSeconds: observe when GuestRunning becomes True (once per boot)
	if newPhase == swiftv1alpha1.SwiftGuestPhaseRunning && pod != nil {
		guestRunning := findCondition(newStatus, "GuestRunning")
		if guestRunning != nil && guestRunning.Status == metav1.ConditionTrue {
			key := guest.Namespace + "/" + guest.Name
			if metrics.MarkVMBootObserved(key) {
				elapsed := time.Since(pod.CreationTimestamp.Time).Seconds()
				metrics.VMBootSeconds.WithLabelValues(ns).Observe(elapsed)
			}
		}
	}

	// VMFailuresTotal: increment on transition to Failed. The label carries
	// the bounded condition .Reason token, NOT the free-text .Message —
	// messages embed pod/node names and error strings, i.e. unbounded
	// series cardinality (observability design doc §1.5). Prefer the first
	// non-True condition so a healthy condition's Reason can't shadow the
	// failing one.
	if newPhase == swiftv1alpha1.SwiftGuestPhaseFailed && oldPhase != swiftv1alpha1.SwiftGuestPhaseFailed {
		reason := "Unknown"
		if c := findCondition(newStatus, "PodScheduled"); c != nil && c.Status != metav1.ConditionTrue && c.Reason != "" {
			reason = c.Reason
		} else if c := findCondition(newStatus, "GuestRunning"); c != nil && c.Status != metav1.ConditionTrue && c.Reason != "" {
			reason = c.Reason
		} else if c := findCondition(newStatus, "Resolved"); c != nil && c.Status != metav1.ConditionTrue && c.Reason != "" {
			reason = c.Reason
		}
		metrics.VMFailuresTotal.WithLabelValues(ns, reason).Inc()
	}

	// CloneTotal (Phase 5): cloneFromSnapshot guests, by result. Rides the same
	// phase-transition detection above so it fires once per entry into the
	// state (Running on a successful clone-resume; Failed on a clone prep/boot
	// failure).
	if guest.UsesCloneFromSnapshot() {
		if newPhase == swiftv1alpha1.SwiftGuestPhaseRunning && oldPhase != swiftv1alpha1.SwiftGuestPhaseRunning {
			metrics.CloneTotal.WithLabelValues("running").Inc()
		}
		if newPhase == swiftv1alpha1.SwiftGuestPhaseFailed && oldPhase != swiftv1alpha1.SwiftGuestPhaseFailed {
			metrics.CloneTotal.WithLabelValues("failed").Inc()
		}
	}
}

func findCondition(status *swiftv1alpha1.SwiftGuestStatus, condType string) *metav1.Condition {
	if status == nil {
		return nil
	}
	for i := range status.Conditions {
		if status.Conditions[i].Type == condType {
			return &status.Conditions[i]
		}
	}
	return nil
}

func (r *SwiftGuestReconciler) patchStatus(ctx context.Context, guest *swiftv1alpha1.SwiftGuest, status *swiftv1alpha1.SwiftGuestStatus) error {
	// Compare values: guest.Status against the pointer never matched, so every
	// reconcile sent a patch -- and, with the optimistic lock below, one that a
	// stale cache turned into a conflict and a requeue.
	if equality.Semantic.DeepEqual(guest.Status, *status) {
		return nil
	}
	// Optimistic lock: status.conditions is an atomic list, so this patch
	// replaces all of it whenever any condition changed. From a stale read it
	// would put back a GuestRunning that swiftletd has since changed (and
	// swiftletd, which writes the list the same way, would drop ours). A
	// conflict is retried with a fresh read (conflictRequeue).
	patch := client.MergeFromWithOptions(guest.DeepCopy(), client.MergeFromWithOptimisticLock{})
	guest.Status = *status
	return r.Status().Patch(ctx, guest, patch)
}

// conflictRequeue turns an optimistic-lock conflict into a prompt, quiet
// retry: the guest changed under this reconcile (swiftletd reported, another
// controller wrote), and the next pass starts from the newer object.
func conflictRequeue(res ctrl.Result, err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return res, err
}

// failedResolving reports whether the guest's Resolved condition is False,
// i.e. its last resolution did not succeed.
func failedResolving(status *swiftv1alpha1.SwiftGuestStatus) bool {
	c := findCondition(status, ConditionResolved)
	return c != nil && c.Status == metav1.ConditionFalse
}

func (r *SwiftGuestReconciler) event(guest *swiftv1alpha1.SwiftGuest, eventType, reason, format string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(guest, eventType, reason, format, args...)
	}
}

// swiftImageToSwiftGuests enqueues SwiftGuests that reference a SwiftImage when the SwiftImage changes.
func (r *SwiftGuestReconciler) swiftImageToSwiftGuests(ctx context.Context, obj client.Object) []reconcile.Request {
	var img imagev1alpha1.SwiftImage
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), &img); err != nil {
		return nil
	}
	guests, err := imageref.ListGuestsReferencingImage(ctx, r.Client, &img)
	if err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(guests))
	for i := range guests {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&guests[i])})
	}
	return reqs
}

// SetupWithManager registers the reconciler with the manager.
func (r *SwiftGuestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&swiftv1alpha1.SwiftGuest{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&batchv1.Job{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&corev1.Service{}).
		Watches(&imagev1alpha1.SwiftImage{}, handler.EnqueueRequestsFromMapFunc(r.swiftImageToSwiftGuests)).
		Complete(r)
}
