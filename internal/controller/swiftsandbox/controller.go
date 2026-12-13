package swiftsandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"

	sandboxv1alpha1 "github.com/kubeswift-io/kubeswift/api/sandbox/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/launcherns"
	"github.com/kubeswift-io/kubeswift/internal/metrics"
	"github.com/kubeswift-io/kubeswift/internal/namespaces"
	"github.com/kubeswift-io/kubeswift/internal/runtimeintent"
	"github.com/kubeswift-io/kubeswift/internal/sandbox/materialize"
	sandboxwebhook "github.com/kubeswift-io/kubeswift/internal/webhook/swiftsandbox"
)

const (
	// retentionMaxRequeue caps the wait before re-checking a terminal sandbox for
	// ttl expiry (mirrors swiftmigration).
	retentionMaxRequeue = time.Hour
	// pollInterval re-checks a live sandbox (also drives the spec.timeout gate).
	pollInterval = 5 * time.Second
)

// SwiftSandboxReconciler runs OCI-rootfs microVM sandboxes.
type SwiftSandboxReconciler struct {
	client.Client
	// APIReader is an uncached reader (mgr.GetAPIReader) used to Get the
	// imagePullSecret without opening a cluster-wide secrets informer.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder

	// resolver runs registry requests off the worker (resolver.go); the
	// shared one when nil. resolved enqueues a sandbox whose request finished.
	resolver *registryResolver
	resolved chan event.GenericEvent
	// registryFailures counts a sandbox's consecutive transient registry
	// failures, for its retry backoff. In memory: a retry rhythm.
	registryFailures sync.Map
	// policies evaluates SwiftArtifactVerificationPolicies (artifact_policy.go).
	policies artifactPolicies

	// SystemNamespace is where export credentials live and export Jobs run
	// (export.go). Empty refuses spec.outputs.
	SystemNamespace string
	// MaxConcurrentExports caps running export Jobs; DefaultMaxConcurrentExports when 0.
	MaxConcurrentExports int
}

func isTerminal(p sandboxv1alpha1.SwiftSandboxPhase) bool {
	return p == sandboxv1alpha1.SwiftSandboxCompleted || p == sandboxv1alpha1.SwiftSandboxFailed
}

func (r *SwiftSandboxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	defer requeueOnConflict(ctx, &res, &err)
	var sb sandboxv1alpha1.SwiftSandbox
	if err := r.Get(ctx, req.NamespacedName, &sb); err != nil {
		if apierrors.IsNotFound(err) {
			r.registryFailures.Delete(req.NamespacedName) // a new one by this name starts afresh
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if sb.DeletionTimestamp != nil || isTerminal(sb.Status.Phase) {
		r.registryFailures.Delete(req.NamespacedName)
	}
	if sb.DeletionTimestamp != nil {
		// The launcher pod + intent ConfigMap are owned by the SwiftSandbox and GC
		// with it; the digest-keyed rootfs cache is a shared node artifact, not
		// per-sandbox owned. A NATIVE-GPU sandbox additionally carries a finalizer
		// so its SwiftGPUNode reservation is released here (the allocation is a
		// status field on a separate cluster-scoped object, not ownerRef-GC'd).
		return r.handleDeletion(ctx, &sb)
	}
	if isTerminal(sb.Status.Phase) {
		if res, err := r.releaseGPUWhenDone(ctx, &sb); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		if done, err := r.finishOutputs(ctx, &sb); err != nil || !done {
			return ctrl.Result{RequeueAfter: exportPollInterval}, err
		}
		return r.handleRetention(ctx, &sb)
	}
	// The workload exited 0 and its outputs are packaged: push them.
	if exportingOutputs(&sb) {
		return r.reconcileExport(ctx, &sb)
	}
	// Nothing below can be built in a namespace being deleted. The sandbox is
	// deleted next, and handleDeletion above takes it apart.
	if terminating, err := namespaces.Terminating(ctx, r.Client, sb.Namespace); err != nil || terminating {
		return ctrl.Result{}, err
	}
	// Before any launcher exists: deleting the sandbox then stops it through
	// handleDeletion (drain, then the microVM), not through garbage collection.
	if err := r.ensureTerminationFinalizer(ctx, &sb); err != nil {
		return ctrl.Result{}, err
	}
	// spec.outputs: destinations resolved and recorded before anything is
	// created (and before a GPU is reserved), or the sandbox fails.
	if len(sb.Spec.Outputs) > 0 && len(sb.Status.Outputs) == 0 {
		if err := sandboxwebhook.ValidateOutputs(&sb.Spec); err != nil {
			refuseOutputs(&sb, "InvalidOutputs", err.Error())
			return r.fail(ctx, &sb, "InvalidOutputs", err.Error())
		}
		reason, msg, err := r.admitOutputs(ctx, &sb)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			refuseOutputs(&sb, reason, msg)
			return r.fail(ctx, &sb, reason, msg)
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if err := swiftguest.EnsureLauncherRBAC(ctx, r.Client, sb.Namespace, swiftguest.SandboxLauncher); err != nil {
		return ctrl.Result{}, err
	}

	// A cold launcher is found by name: before its grant or anything else is
	// touched, the pod by that name must be this sandbox's, or none (#772).
	if sb.Spec.PoolRef == nil || sb.Status.PodRef == sb.Name {
		reason, msg, err := r.foreignColdLauncher(ctx, &sb)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			return r.waitForReference(ctx, &sb, reason, msg)
		}
	}

	// Per-pod scoped grant (#515) for the COLD pod, which is named sb.Name.
	//
	// A pooled sandbox that claims a warm slot runs under the SLOT's pod, whose
	// grant the pool created and which the slot pod owns — so no grant is minted
	// here for it, and the checkout does not have to move one. Only a sandbox that
	// will (or already did) boot cold needs this. createLaunch ensures it again
	// unconditionally, which is what actually guarantees grant-before-pod on a
	// first-reconcile cold-fallback; this call converges drift thereafter.
	if sb.Spec.PoolRef == nil || sb.Status.PodRef == sb.Name {
		sa, err := r.coldLauncherAccount(ctx, &sb)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := swiftguest.EnsureLauncherIdentity(ctx, r.Client, r.Scheme, &sb, sb.Name, swiftguest.SandboxLauncher, sa, secretNamesFor(sa, &sb, sb.Name)); err != nil {
			if errors.Is(err, swiftguest.ErrForeignLauncherAccount) {
				return r.waitForReference(ctx, &sb, "LauncherAccountConflict", err.Error())
			}
			return ctrl.Result{}, err
		}
	}

	// The narrowing — strictly after the grants above, never fatal.
	swiftguest.NarrowToScopedRBAC(ctx, r.Client, sb.Namespace, swiftguest.SandboxLauncher)

	// Native SwiftGPU (spec.gpuProfileRef): allocate the device(s) at CONTROLLER
	// time and stamp status.gpu BEFORE the pod is built (the pod pins to
	// status.gpu.nodeName and gpu-init binds status.gpu.devices). A no-op for the
	// DRA backend (scheduler-time) and non-GPU sandboxes.
	if ready, res, err := r.reconcileNativeGPU(ctx, &sb); err != nil || !ready {
		return res, err
	}

	// Scratch disk (spec.scratchDisk): provision/bind the Block PVC and gate pod
	// creation on it so the guest never boots without its attached disk.
	if ready, res, err := r.reconcileScratchDisk(ctx, &sb); err != nil || !ready {
		return res, err
	}

	kernelName := resolveKernelProfile(&sb)

	// spec.operatingMode: suspend a running sandbox, keep a suspended one
	// without a launcher, hold one that was never started (suspend.go).
	if handled, res, err := r.reconcileOperatingMode(ctx, &sb); handled || err != nil {
		return res, err
	}

	// spec.poolRef: claim a warm slot from a SwiftSandboxPool (sub-second checkout) and
	// inject the workload over vsock, else cold-fallback. Own path (its pod is a re-parented
	// pool slot, or a cold pod named sb.Name — see reconcilePooled).
	if sb.Spec.PoolRef != nil {
		return r.reconcilePooled(ctx, &sb, kernelName)
	}

	var pod corev1.Pod
	err = r.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, &pod)
	switch {
	case apierrors.IsNotFound(err):
		return r.createLaunch(ctx, &sb, kernelName)
	case err != nil:
		return ctrl.Result{}, err
	}
	if reason, msg, _ := foreignPodReason(&sb, &pod); reason != "" {
		return r.waitForReference(ctx, &sb, reason, msg)
	}
	return r.reconcilePodState(ctx, &sb, &pod)
}

// createLaunch resolves the image and creates the intent ConfigMap + launcher pod.
func (r *SwiftSandboxReconciler) createLaunch(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, kernelName string) (ctrl.Result, error) {
	// Every launcher pod of a sandbox (cold, or a pool miss) is created here,
	// so this is where the kernel it boots must exist and be Ready. Checked
	// before the image resolve, which is a registry request.
	reason, msg, err := checkKernel(ctx, r.Client, sb, kernelName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		return r.waitForReference(ctx, sb, reason, msg)
	}
	// A pool miss reaches here without the check in Reconcile (#772).
	if reason, msg, err := r.foreignColdLauncher(ctx, sb); err != nil || reason != "" {
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.waitForReference(ctx, sb, reason, msg)
	}

	// spec.podMetadata lands on a privileged pod; refuse KubeSwift's own keys
	// here too, since the webhook that also does is off by default.
	if err := sandboxwebhook.ValidatePodMetadata(sb.Spec.PodMetadata); err != nil {
		return r.fail(ctx, sb, "InvalidPodMetadata", err.Error())
	}
	if err := sandboxwebhook.ValidateProbes(&sb.Spec); err != nil {
		return r.fail(ctx, sb, "InvalidProbe", err.Error())
	}
	if err := sandboxwebhook.ValidateEnv(sb.Spec.Env); err != nil {
		return r.fail(ctx, sb, "InvalidEnv", err.Error())
	}
	if err := sandboxwebhook.ValidateSecretFiles(&sb.Spec); err != nil {
		return r.fail(ctx, sb, "InvalidSecretFiles", err.Error())
	}
	if err := sandboxwebhook.ValidateArtifacts(&sb.Spec); err != nil {
		return r.fail(ctx, sb, "InvalidArtifacts", err.Error())
	}
	if err := sandboxwebhook.ValidateIdentity(sb.Spec.Identity, sb.Spec.Network); err != nil {
		return r.fail(ctx, sb, "InvalidIdentity", err.Error())
	}
	// A referenced Secret or key that does not exist (yet) keeps the sandbox
	// Pending, named, before any launcher exists.
	if reason, msg, err := checkSecretEnv(ctx, r.APIReader, sb); err != nil {
		return ctrl.Result{}, err
	} else if reason != "" {
		return r.waitForReference(ctx, sb, reason, msg)
	}

	// spec.network (egress allowlist, ports, ingress). An invalid rule fails
	// the sandbox (the webhook is off by default, and no launcher exists yet);
	// a Service that is missing or has no ClusterIP keeps it Pending until it
	// does.
	allowed, problem, err := resolveEgress(ctx, r.APIReader, sb.Namespace, sb.Spec.Network)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != nil {
		if problem.Invalid {
			return r.fail(ctx, sb, problem.Reason, problem.Message)
		}
		return r.waitForReference(ctx, sb, problem.Reason, problem.Message)
	}
	setEgressAllowed(sb, allowed)
	// What the egress proxy itself may reach, resolved the same way.
	ups, problem, err := resolveUpstreams(ctx, r.APIReader, sb.Namespace, sb.Spec.Network)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != nil {
		return r.waitForReference(ctx, sb, problem.Reason, problem.Message)
	}
	setProxyUpstreams(sb, ups)

	auth, err := pullSecretAuth(ctx, r.APIReader, sb.Namespace, sb.Spec.ImagePullSecret, sb.Spec.Image)
	if err != nil {
		return r.fail(ctx, sb, "ImagePullSecretInvalid", err.Error())
	}
	// A resume resolves the image by the digest it was suspended with
	// (suspend.go): its rootfs must be the one the restored guest has open.
	imgSB := sb
	if resuming(sb) {
		pinned, err := pinnedImage(sb)
		if err != nil {
			return r.snapshotLost(ctx, sb, "cannot pin the image the sandbox was suspended with: "+err.Error())
		}
		imgSB = sb.DeepCopy()
		imgSB.Spec.Image = pinned
	}
	// Every registry request starts at once, off this worker (resolver.go),
	// and the pass waits for them together.
	lookup := r.lookup(sb)
	prime(lookup, imageRequest(imgSB, auth))
	// The image that reads the egress-intent file must say it reads v1.
	irReq, irImage, irWanted := intentReaderRequest(sb)
	if irWanted {
		prime(lookup, irReq)
	}
	// A GPU sandbox's image must carry kernel modules built for its kernel
	// (WS1.5): read the kernel artifact's module-abi alongside the image.
	var abiReq resolveRequest
	if sb.UsesGPU() {
		req, ok, err := moduleABIRequest(ctx, r.Client, r.APIReader, sb.Namespace, kernelName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ok {
			abiReq = req
			prime(lookup, abiReq)
		}
	}
	var modelAuth authn.Authenticator
	var modelAuthErr error
	if sb.Spec.Model != nil {
		// The model against its OWN registry entry (same imagePullSecret,
		// which may carry auth for more than one registry), so a model on a
		// different registry than the rootfs still authenticates.
		modelAuth, modelAuthErr = pullSecretAuth(ctx, r.APIReader, sb.Namespace, sb.Spec.ImagePullSecret, sb.Spec.Model.ImageRef)
		if modelAuthErr == nil {
			prime(lookup, modelRequest(sb.Spec.Model, modelAuth))
		}
	}
	// Platform verification policies decide first: an artifact one refuses
	// is never asked of the registry (artifact_policy.go).
	decisions, err := r.sandboxDecisions(ctx, sb)
	if err != nil {
		return ctrl.Result{}, err
	}
	artReqs, artReqErr := artifactRequests(ctx, r.APIReader, sb)
	if artReqErr == nil {
		for i, req := range artReqs {
			if i >= len(decisions) || decisions[i].Denied == "" {
				prime(lookup, req)
			}
		}
	}
	ri, imageReady, imageErr := resolveImage(imgSB, auth, lookup)
	var irLabels map[string]string
	irReady := true
	var irErr error
	if irWanted {
		res, ok := lookup(irReq)
		irReady, irErr, irLabels = ok, res.err, res.config.Labels
	}
	kernelABI, kernelABIFound, kernelABIReady := "", false, true
	var kernelABIErr error
	if sb.UsesGPU() {
		kernelABI, kernelABIFound, kernelABIReady, kernelABIErr = resolveModuleABI(abiReq, lookup)
		if abiReq.credErr != nil {
			return r.fail(ctx, sb, reasonKernelResolveFailed, kernelABIErr.Error())
		}
	}
	var rm resolvedModel
	modelReady, artifactsReady := true, true
	var modelErr, artifactsErr error
	if sb.Spec.Model != nil {
		if modelAuthErr != nil {
			return r.fail(ctx, sb, "ImagePullSecretInvalid", modelAuthErr.Error())
		}
		rm, modelReady, modelErr = resolveModel(sb.Spec.Model, modelAuth, lookup)
	}
	var arts artifactResolution
	if len(sb.Spec.Artifacts) > 0 {
		if artReqErr != nil {
			artifactsErr = artReqErr
		} else {
			// A cold start waits for an optional artifact's registry until
			// its deadline, then starts without it.
			arts = resolveArtifactRequests(sb, artReqs, lookup, waitUnresolvedOptional, time.Now(), decisions)
			artifactsReady, artifactsErr = arts.ready, arts.err
		}
	}
	for _, f := range []struct {
		reason string
		err    error
	}{{"ImageResolveFailed", imageErr}, {reasonKernelResolveFailed, kernelABIErr}, {"ModelResolveFailed", modelErr}, {"ArtifactResolveFailed", artifactsErr}, {"EgressProxyImageResolveFailed", irErr}} {
		if f.err == nil {
			continue
		}
		if isPolicyDenied(f.err) {
			r.recordFailedResolve(sb, arts, "cold")
			return r.fail(ctx, sb, "ArtifactPolicyDenied", f.err.Error())
		}
		if registryRefused(f.err) {
			r.registryFailures.Delete(client.ObjectKeyFromObject(sb))
			if f.reason == "ArtifactResolveFailed" {
				r.recordFailedResolve(sb, arts, "cold")
			}
			return r.fail(ctx, sb, f.reason, f.err.Error())
		}
		return r.registryUnavailable(ctx, sb, f.err)
	}
	if !imageReady || !kernelABIReady || !modelReady || !artifactsReady || !irReady {
		res, err := r.waitForRegistry(ctx, sb)
		// An optional artifact stops being waited for at its deadline, which
		// no registry answer announces.
		if d := time.Until(arts.wakeAt); err == nil && !arts.wakeAt.IsZero() && d < res.RequeueAfter {
			res.RequeueAfter = max(d, 100*time.Millisecond)
		}
		return res, err
	}
	r.registryFailures.Delete(client.ObjectKeyFromObject(sb))
	if irWanted {
		if reason, msg := intentVersionVerdict(irImage, irLabels, sb); reason != "" {
			return r.fail(ctx, sb, reason, msg)
		}
	}
	if sb.UsesGPU() {
		switch reason, msg := moduleABIVerdict(kernelName, kernelABI, kernelABIFound, sb.Spec.Image, ri.Labels); reason {
		case reasonKernelModuleABIMismatch:
			// The registry answered; say what it answered, not "Resolving".
			apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
				Type: sandboxv1alpha1.SwiftSandboxConditionResolved, Status: metav1.ConditionFalse,
				Reason: reason, Message: msg, ObservedGeneration: sb.Generation,
			})
			return r.fail(ctx, sb, reason, msg)
		case reasonModuleABIUndeclared:
			if r.Recorder != nil {
				r.Recorder.Event(sb, corev1.EventTypeWarning, reason, msg)
			}
		}
	}
	if msg, bad := coldEnvViolation(sb, ri.Exec.Env); bad {
		apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type: sandboxv1alpha1.SwiftSandboxConditionResolved, Status: metav1.ConditionFalse,
			Reason: reasonInvalidEnvName, Message: msg, ObservedGeneration: sb.Generation,
		})
		return r.fail(ctx, sb, reasonInvalidEnvName, msg)
	}
	if msg, bad := runAsNonRootViolation(ri.Exec.User); bad {
		apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type: sandboxv1alpha1.SwiftSandboxConditionResolved, Status: metav1.ConditionFalse,
			Reason: reasonRunAsNonRootViolation, Message: msg, ObservedGeneration: sb.Generation,
		})
		return r.fail(ctx, sb, reasonRunAsNonRootViolation, msg)
	}
	// The restored guest has its model and artifacts open over virtio-fs:
	// content that changed since the suspend would not be what it sees.
	if resuming(sb) {
		if drift := resumeDrift(sb, rm.Digest, arts.statuses); drift != "" {
			return r.snapshotLost(ctx, sb, drift+" since the sandbox was suspended")
		}
	}
	sb.Status.User = userString(ri.Exec.User)
	var modelPath string
	if sb.Spec.Model != nil {
		modelPath = rm.TreePath
		sb.Status.Model = &sandboxv1alpha1.SandboxModelStatus{
			Digest: rm.Digest, MountPath: sb.Spec.Model.ModelMountPath(), CachePath: rm.TreePath,
		}
	}
	if len(sb.Spec.Artifacts) > 0 {
		r.recordArtifactStatuses(sb, arts.statuses, "cold")
	}
	// The launcher is built with each output's limits as resolved now
	// (policy ceilings applied); the destination must still be the recorded one.
	launch := sb
	if len(sb.Spec.Outputs) > 0 {
		dests, reason, msg, err := r.launchDestinations(ctx, sb)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			r.markOutputs(sb, sandboxv1alpha1.SandboxOutputFailed, reason, msg)
			return r.fail(ctx, sb, reason, msg)
		}
		launch = withOutputLimits(sb, dests)
	}
	if resuming(sb) {
		launch = sb.DeepCopy()
		launch.Spec.Image = imgSB.Spec.Image
	}
	intent := buildIntent(launch, kernelName, ri.RootfsPath, modelPath, ri.Exec, false)
	if resuming(sb) {
		resumeLaunch(sb, intent)
	}
	intentJSON, err := runtimeintent.Serialize(intent)
	if err != nil {
		return ctrl.Result{}, err
	}
	cm := buildIntentConfigMap(sb, intentJSON)
	if err := addEgressIntent(cm, sb, "SwiftSandbox", sb.Name); err != nil {
		return ctrl.Result{}, err
	}
	if err := controllerutil.SetControllerReference(sb, cm, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	if err := swiftguest.EnsureImmutableIntentConfigMap(ctx, r.Client, sb, cm); err != nil {
		var conflict *swiftguest.IntentConflictError
		if errors.As(err, &conflict) {
			return r.waitForReference(ctx, sb, reasonIntentConfigMapConflict, conflict.Error())
		}
		return ctrl.Result{}, err
	}
	pod := buildPod(launch, kernelName)
	if resuming(sb) {
		resumeLauncherImage(sb, pod)
	}
	swiftguest.SetIntentDigest(pod, intentJSON)
	if err := addArtifactRequirements(pod, decisionsByName(sb, decisions)); err != nil {
		return ctrl.Result{}, err
	}
	// The scoped grant must exist before the pod does, or swiftletd's first
	// annotation write 403s and the sandbox looks healthy while reporting nothing.
	// Reconcile only mints it for a sandbox already known to be cold; a pool miss
	// reaches here on the SAME reconcile that discovered it, so this is the call
	// that actually orders the two for a cold-fallback.
	if err := swiftguest.EnsureLauncherIdentity(ctx, r.Client, r.Scheme, sb, pod.Name, swiftguest.SandboxLauncher, pod.Spec.ServiceAccountName, secretNames(sb)); err != nil {
		if errors.Is(err, swiftguest.ErrForeignLauncherAccount) {
			return r.waitForReference(ctx, sb, "LauncherAccountConflict", err.Error())
		}
		return ctrl.Result{}, err
	}
	if err := controllerutil.SetControllerReference(sb, pod, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	// The NetworkPolicy before the pod: the launcher is never reachable
	// without it.
	if networked(sb) {
		np := buildNetworkPolicy(sb)
		if err := controllerutil.SetControllerReference(sb, np, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		ok, msg, err := ensureLauncherPolicy(ctx, r.Client, sb, np)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ok {
			return r.waitForReference(ctx, sb, "PreviousLauncherStopping", msg)
		}
	}
	// The status first, the pod second (#848). Once the pod exists, later
	// passes go to reconcilePodState, which never computes Resolved or the
	// artifact statuses again: a status write lost after the create left them
	// stale for the sandbox's life. Written first, a lost write creates
	// nothing, and with no pod the next pass comes back here and decides again.
	sb.Status.Rootfs = &sandboxv1alpha1.SandboxRootfsStatus{Digest: ri.Digest, CachePath: ri.RootfsPath}
	apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
		Type: sandboxv1alpha1.SwiftSandboxConditionResolved, Status: metav1.ConditionTrue,
		Reason: "Resolved", Message: "image digest " + ri.Digest, ObservedGeneration: sb.Generation,
	})
	phase, phaseMsg := sandboxv1alpha1.SwiftSandboxMaterializing, "materializing rootfs"
	if resuming(sb) {
		phase, phaseMsg = sandboxv1alpha1.SwiftSandboxResuming, "restoring on node "+sb.Status.SuspendedState.NodeName
	}
	if _, err := r.setPhase(ctx, sb, phase, phaseMsg); err != nil {
		return ctrl.Result{}, err
	}
	if err := launcherns.Ensure(ctx, r.Client, pod.Namespace); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Create(ctx, pod); apierrors.IsAlreadyExists(err) {
		// Ours from an earlier pass, or a pod that appeared since the check
		// above: only ours may go on (#772).
		if reason, msg, err := r.foreignColdLauncher(ctx, sb); err != nil || reason != "" {
			if err != nil {
				return ctrl.Result{}, err
			}
			return r.waitForReference(ctx, sb, reason, msg)
		}
	} else if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: pollInterval}, nil
}

func (r *SwiftSandboxReconciler) reconcilePodState(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, pod *corev1.Pod) (ctrl.Result, error) {
	// A workload that exited 0 is past spec.timeout and liveness: what is
	// left is packaging its outputs.
	if len(sb.Status.Outputs) > 0 {
		if handled, res, err := r.observeOutputs(ctx, sb, pod); handled || err != nil {
			return res, err
		}
	}
	// Run cap.
	if sb.Status.StartedAt != nil && sb.Spec.Timeout != nil &&
		time.Since(sb.Status.StartedAt.Time) > sb.Spec.Timeout.Duration {
		_ = r.Delete(ctx, pod)
		return r.fail(ctx, sb, "DeadlineExceeded", "sandbox exceeded spec.timeout")
	}

	switch pod.Status.Phase {
	case corev1.PodSucceeded, corev1.PodFailed:
		return r.finishTerminal(ctx, sb, pod)
	}

	// Materialize init failure (before the launcher starts) is an honest, specific
	// terminal state, not a generic pod failure.
	for i := range pod.Status.InitContainerStatuses {
		cs := &pod.Status.InitContainerStatuses[i]
		if cs.Name == materializeInitName && cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			return r.fail(ctx, sb, "RootfsMaterializeFailed", firstNonEmpty(cs.State.Terminated.Message, "sandbox-materialize failed"))
		}
	}
	if msg, failed := artifactInitFailure(pod); failed {
		reason := policyFailureReason(msg, "ArtifactMaterializeFailed")
		r.failArtifacts(sb, nil, reason, msg, "cold")
		return r.fail(ctx, sb, reason, msg)
	}

	if launcherReady(pod) {
		r.recordColdArtifacts(sb, pod)
		if sb.Status.StartedAt == nil {
			now := metav1.Now()
			sb.Status.StartedAt = &now
		}
		sb.Status.NodeName = pod.Spec.NodeName
		sb.Status.PodRef = pod.Name
		applyMaterializeResult(sb, pod)
		applyGuestAnnotations(sb, pod)
		applyEgressProxyReady(sb, pod)
		setIdentityStatus(sb, pod)
		apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type: sandboxv1alpha1.SwiftSandboxConditionGuestRunning, Status: metav1.ConditionTrue,
			Reason: "GuestRunning", Message: guestRunningMessage(sb), ObservedGeneration: sb.Generation,
		})
		// The kernel's bridge cannot deliver what the sandbox needs.
		if msg, failed := kernelError(pod); failed {
			_ = r.Delete(ctx, pod)
			return r.fail(ctx, sb, "KernelUnsupported", msg)
		}
		// swiftletd could not read a secret variable: the workload never ran.
		if msg, failed := secretError(pod); failed {
			_ = r.Delete(ctx, pod)
			return r.fail(ctx, sb, "SecretUnavailable", msg)
		}
		// A failed liveness probe ends the sandbox, as spec.timeout does.
		if msg, failed := livenessFailed(pod); failed {
			_ = r.Delete(ctx, pod)
			return r.fail(ctx, sb, "LivenessProbeFailed", "liveness probe failed: "+msg)
		}
		if err := r.syncWorkloadReady(ctx, sb, pod); err != nil {
			return ctrl.Result{}, err
		}
		// The launcher's bridge dropped the image USER: the workload runs as
		// root, so status.user says so, and clearing it makes this fire once.
		// Not tied to the Running transition: swiftletd advertises the bridge
		// after its container is already running.
		if msg := imageUserIgnored(statusWorkloadUser(sb), pod); msg != "" {
			sb.Status.User = ""
			if r.Recorder != nil {
				r.Recorder.Event(sb, corev1.EventTypeWarning, reasonImageUserIgnored, msg)
			}
		}
		// A restored guest runs once its clock and entropy are reset (or the
		// launcher says it could not, or never says).
		if resuming(sb) {
			// The restore never started the guest: the saved state stays
			// (and its cleanup finalizer), the sandbox fails.
			if msg := restoreError(pod); msg != "" {
				_ = r.Delete(ctx, pod)
				return r.snapshotLost(ctx, sb, "the restore failed: "+msg)
			}
			if !r.resumeSettled(sb, pod) {
				return r.setPhase(ctx, sb, sandboxv1alpha1.SwiftSandboxResuming, "waiting for the restored guest's clock sync")
			}
			if err := r.finishResume(ctx, sb); err != nil {
				return ctrl.Result{}, err
			}
		}
		return r.setPhase(ctx, sb, sandboxv1alpha1.SwiftSandboxRunning, "guest running")
	}

	// The launcher has exited but the pod is not Succeeded/Failed yet: the
	// kubelet reports the container's exit first and holds the pod at Running
	// until it has finished stopping the pod, a few seconds later. The sandbox
	// is past materializing, so it keeps its phase, and the pod's terminal
	// phase decides Completed or Failed. This case used to fall through to
	// Materializing, so a finishing sandbox went Running -> Materializing ->
	// Completed. A launcher that exited non-zero has failed whatever the pod
	// phase says: the console container keeps the pod Running for up to two
	// minutes when the launcher ends before swiftletd starts (its entrypoint
	// stops on a dnsmasq that exited), so do not wait for it.
	if code, exited := launcherExitCode(pod); exited {
		if code != 0 {
			return r.finishTerminal(ctx, sb, pod)
		}
		return ctrl.Result{RequeueAfter: pollInterval}, nil
	}

	// No node has room for the launcher (its requests are the guest's size)
	// or matches its selector: say so instead of Materializing.
	if msg, ok := unschedulable(pod); ok {
		msg = "waiting for a node: " + msg
		if resuming(sb) {
			// It can only run on the node that holds its state.
			return r.setPhase(ctx, sb, sandboxv1alpha1.SwiftSandboxResuming, msg)
		}
		if sb.Status.Phase != sandboxv1alpha1.SwiftSandboxPending && r.Recorder != nil {
			r.Recorder.Event(sb, corev1.EventTypeWarning, reasonUnschedulable, msg)
		}
		if sb.Status.Phase == sandboxv1alpha1.SwiftSandboxPending && sb.Status.Message == msg {
			return ctrl.Result{RequeueAfter: pollInterval}, nil
		}
		return r.setPhase(ctx, sb, sandboxv1alpha1.SwiftSandboxPending, msg)
	}

	// Still coming up (materializing / launcher not ready).
	if resuming(sb) {
		return r.setPhase(ctx, sb, sandboxv1alpha1.SwiftSandboxResuming, "restoring on node "+sb.Status.SuspendedState.NodeName)
	}
	return r.setPhase(ctx, sb, sandboxv1alpha1.SwiftSandboxMaterializing, "materializing rootfs")
}

// reasonUnschedulable is the Event a sandbox gets when no node can take its
// launcher pod.
const reasonUnschedulable = "Unschedulable"

// unschedulable is the scheduler's message for a launcher pod it could not
// place.
func unschedulable(pod *corev1.Pod) (string, bool) {
	if pod.Status.Phase != corev1.PodPending || pod.Spec.NodeName != "" {
		return "", false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			return firstNonEmpty(c.Message, "no node can run the launcher pod"), true
		}
	}
	return "", false
}

// finishTerminal maps a terminated launcher pod to Completed/Failed. It prefers the
// WORKLOAD's exit code — swiftletd writes it to kubeswift.io/sandbox-exit-code from the
// guest console's KUBESWIFT-EXIT-CODE marker — because CH/the launcher exit 0 on a
// clean power-off regardless of what the workload returned. When the marker is absent
// (e.g. the guest died before the bridge emitted it), it falls back to the pod phase +
// the launcher container's exit code.
func (r *SwiftSandboxReconciler) finishTerminal(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, pod *corev1.Pod) (ctrl.Result, error) {
	applyMaterializeResult(sb, pod)
	// The restoring launcher ended before the guest ran: the saved state
	// could not be restored (swiftletd logged why: rootfs replaced, state
	// file unreadable, Cloud Hypervisor refused it).
	if resuming(sb) {
		return r.snapshotLost(ctx, sb, "the restore failed: "+firstNonEmpty(restoreError(pod), podFailureMessage(pod)))
	}
	// swiftletd refused an intent that is not the one its pod was built for.
	if msg, failed := intentError(pod); failed {
		return r.fail(ctx, sb, reasonIntentMismatch, msg)
	}
	if msg, failed := kernelError(pod); failed {
		return r.fail(ctx, sb, "KernelUnsupported", msg)
	}
	if msg, failed := egressError(pod); failed {
		reason := "EgressBrokerFailed"
		if hasEgressProxy(pod) {
			reason = "EgressProxyNotReady"
		}
		apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type: sandboxv1alpha1.SwiftSandboxConditionEgressProxyReady, Status: metav1.ConditionFalse,
			Reason: reason, Message: msg, ObservedGeneration: sb.Generation,
		})
		return r.fail(ctx, sb, reason, msg)
	}
	// swiftletd could not read a secret variable and ended the launcher.
	if msg, failed := secretError(pod); failed {
		return r.fail(ctx, sb, "SecretUnavailable", msg)
	}
	// The pod ended after its liveness probe failed: that is why.
	if msg, failed := livenessFailed(pod); failed {
		return r.fail(ctx, sb, "LivenessProbeFailed", "liveness probe failed: "+msg)
	}
	if code, ok := sandboxWorkloadExitCode(pod); ok {
		sb.Status.ExitCode = &code
		if code == 0 {
			return r.terminal(ctx, sb, sandboxv1alpha1.SwiftSandboxCompleted, "Completed", "workload exited 0")
		}
		return r.terminal(ctx, sb, sandboxv1alpha1.SwiftSandboxFailed, "WorkloadFailed", fmt.Sprintf("workload exited %d", code))
	}
	launcherFailed := false
	if code, ok := launcherExitCode(pod); ok {
		sb.Status.ExitCode = &code
		launcherFailed = code != 0
	}
	if pod.Status.Phase == corev1.PodFailed || launcherFailed {
		return r.terminal(ctx, sb, sandboxv1alpha1.SwiftSandboxFailed, "GuestFailed", podFailureMessage(pod))
	}
	// Without the exit line the outputs may be incomplete: never export
	// them, and never report the sandbox Completed.
	if len(sb.Spec.Outputs) > 0 {
		return r.fail(ctx, sb, reasonOutputCollectionFailed, "the workload's exit code was not reported, so its outputs are not exported")
	}
	return r.terminal(ctx, sb, sandboxv1alpha1.SwiftSandboxCompleted, "Completed", "workload exited")
}

func (r *SwiftSandboxReconciler) fail(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, reason, msg string) (ctrl.Result, error) {
	// A platform verification refusal is announced as well as recorded.
	switch reason {
	case "ArtifactPolicyDenied", "ArtifactVerificationFailed", "ArtifactClaimMismatch", reasonKernelModuleABIMismatch:
		if r.Recorder != nil && sb.Status.Phase != sandboxv1alpha1.SwiftSandboxFailed {
			r.Recorder.Event(sb, corev1.EventTypeWarning, reason, msg)
		}
	}
	return r.terminal(ctx, sb, sandboxv1alpha1.SwiftSandboxFailed, reason, msg)
}

// terminal stamps the terminal phase + terminalAt (once) and persists.
func (r *SwiftSandboxReconciler) terminal(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, phase sandboxv1alpha1.SwiftSandboxPhase, reason, msg string) (ctrl.Result, error) {
	if sb.Status.TerminalAt == nil {
		now := metav1.Now()
		sb.Status.TerminalAt = &now
		// Once per sandbox, on the non-terminal -> terminal transition.
		result := "failed"
		if phase == sandboxv1alpha1.SwiftSandboxCompleted {
			result = "completed"
		}
		metrics.SandboxTotal.WithLabelValues(result).Inc()
	}
	sb.Status.Phase = phase
	sb.Status.Message = msg
	// An output not yet exported when the sandbox fails never will be.
	if phase == sandboxv1alpha1.SwiftSandboxFailed {
		r.markOutputs(sb, sandboxv1alpha1.SandboxOutputSkipped, reason, "the sandbox failed: "+truncate(msg, 400))
	}
	apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
		Type: sandboxv1alpha1.SwiftSandboxConditionGuestRunning, Status: metav1.ConditionFalse,
		Reason: reason, Message: msg, ObservedGeneration: sb.Generation,
	})
	if apimeta.FindStatusCondition(sb.Status.Conditions, sandboxv1alpha1.SwiftSandboxConditionWorkloadReady) != nil {
		apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type: sandboxv1alpha1.SwiftSandboxConditionWorkloadReady, Status: metav1.ConditionFalse,
			Reason: reason, Message: msg, ObservedGeneration: sb.Generation,
		})
	}
	if err := r.Status().Update(ctx, sb); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// waitForReference holds the sandbox Pending, with no launcher pod, while
// something it references is not usable yet -- its SwiftKernel is missing or
// not Ready (checkKernel), or a Service its egress allowlist names is missing
// or has no ClusterIP (resolveEgress) -- and says so on Resolved=False. Not
// terminal: the reference may still appear.
func (r *SwiftSandboxReconciler) waitForReference(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, reason, msg string) (ctrl.Result, error) {
	apimeta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
		Type: sandboxv1alpha1.SwiftSandboxConditionResolved, Status: metav1.ConditionFalse,
		Reason: reason, Message: msg, ObservedGeneration: sb.Generation,
	})
	// A resume waits as Resuming: Pending would drop the resume, and the
	// next pass would boot the sandbox cold (suspend.go).
	if !resuming(sb) {
		sb.Status.Phase = sandboxv1alpha1.SwiftSandboxPending
	}
	sb.Status.Message = msg
	if err := r.Status().Update(ctx, sb); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: kernelRecheckInterval}, nil
}

func (r *SwiftSandboxReconciler) setPhase(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, phase sandboxv1alpha1.SwiftSandboxPhase, msg string) (ctrl.Result, error) {
	sb.Status.Phase = phase
	sb.Status.Message = msg
	if err := r.Status().Update(ctx, sb); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: pollInterval}, nil
}

// handleRetention deletes a terminal sandbox once terminalAt+ttl has elapsed
// (mirrors swiftmigration.handleTerminalRetention; the 1h requeue cap).
func (r *SwiftSandboxReconciler) handleRetention(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox) (ctrl.Result, error) {
	if sb.Spec.TTL == nil || sb.Status.TerminalAt == nil {
		return ctrl.Result{}, nil
	}
	expiry := sb.Status.TerminalAt.Add(sb.Spec.TTL.Duration)
	if wait := time.Until(expiry); wait > 0 {
		if wait > retentionMaxRequeue {
			wait = retentionMaxRequeue
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	log.FromContext(ctx).Info("SwiftSandbox TTL expired; deleting", "sandbox", sb.Name)
	if err := r.Delete(ctx, sb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

func (r *SwiftSandboxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.resolved = make(chan event.GenericEvent, resolvedEventBuffer)
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.SwiftSandbox{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&networkingv1.NetworkPolicy{}).
		// Export Jobs and spool cleanup pods live in the KubeSwift namespace
		// and are matched to their sandbox by annotation (export.go).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(exportObjectToSandbox)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(exportObjectToSandbox)).
		WatchesRawSource(source.Channel(r.resolved, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

// --- pod-state helpers ---

func launcherReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == launcherName {
			return cs.Ready || cs.State.Running != nil
		}
	}
	return false
}

func launcherExitCode(pod *corev1.Pod) (int32, bool) {
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == launcherName && cs.State.Terminated != nil {
			return cs.State.Terminated.ExitCode, true
		}
	}
	return 0, false
}

// annSandboxExitCode carries the workload's real exit code, written by swiftletd from
// the guest console's KUBESWIFT-EXIT-CODE marker (see rust/swiftletd/src/report.rs).
const annSandboxExitCode = "kubeswift.io/sandbox-exit-code"

// sandboxWorkloadExitCode reads the workload exit code swiftletd recorded on the
// launcher pod. Absent when the guest died before the bridge-init could emit it.
func sandboxWorkloadExitCode(pod *corev1.Pod) (int32, bool) {
	v := pod.Annotations[annSandboxExitCode]
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(n), true
}

// podFailureMessage says why a failed launcher pod stopped. The launcher
// writes no termination message, so after the pod's own message (an
// eviction, a node shutdown) it falls back to what the kubelet recorded: a
// failed init container, or the launcher's exit code and reason (Error,
// OOMKilled). The launcher's log is not copied in: it can hold the
// workload's output, which only swiftsandboxes/log may read.
func podFailureMessage(pod *corev1.Pod) string {
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == launcherName && cs.State.Terminated != nil && cs.State.Terminated.Message != "" {
			return cs.State.Terminated.Message
		}
	}
	if pod.Status.Message != "" {
		return pod.Status.Message
	}
	for i := range pod.Status.InitContainerStatuses {
		cs := &pod.Status.InitContainerStatuses[i]
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Sprintf("init container %s exited %d (%s)", cs.Name, t.ExitCode, t.Reason)
		}
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if t := cs.State.Terminated; cs.Name == launcherName && t != nil {
			return fmt.Sprintf("launcher exited %d (%s)", t.ExitCode, t.Reason)
		}
	}
	if pod.Status.Reason != "" {
		return "launcher pod failed: " + pod.Status.Reason
	}
	return "launcher pod failed"
}

// applyMaterializeResult reads the sandbox-materialize init container's
// termination message (best-effort) into status.rootfs (mirrors the snapshot
// clonecommon.JobTransferReport pattern). Missing/unparseable = no-op.
func applyMaterializeResult(sb *sandboxv1alpha1.SwiftSandbox, pod *corev1.Pod) {
	for i := range pod.Status.InitContainerStatuses {
		cs := &pod.Status.InitContainerStatuses[i]
		if cs.Name != materializeInitName || cs.State.Terminated == nil || cs.State.Terminated.Message == "" {
			continue
		}
		var res materialize.Result
		if json.Unmarshal([]byte(cs.State.Terminated.Message), &res) != nil {
			return
		}
		if sb.Status.Rootfs == nil {
			sb.Status.Rootfs = &sandboxv1alpha1.SandboxRootfsStatus{}
		}
		if res.Digest != "" {
			sb.Status.Rootfs.Digest = res.Digest
		}
		if res.RootfsPath != "" {
			sb.Status.Rootfs.CachePath = res.RootfsPath
		}
		sb.Status.Rootfs.SizeBytes = res.SizeBytes
		return
	}
}

// applyGuestAnnotations maps swiftletd's launcher-pod annotations onto the sandbox
// status — the same reporting path SwiftGuest uses (see
// internal/controller/swiftguest/status.go::MapPodToStatus). swiftletd writes these
// once CH reaches socket-ready (runtime) and once the guest DHCPs (network).
// Best-effort: a missing/blank annotation leaves the field untouched, so a
// network:none sandbox (no lease) simply keeps status.network nil.
func applyGuestAnnotations(sb *sandboxv1alpha1.SwiftSandbox, pod *corev1.Pod) {
	if pidStr := pod.Annotations[swiftguest.PodAnnotationGuestRuntimePID]; pidStr != "" {
		if pid, err := strconv.ParseInt(pidStr, 10, 64); err == nil {
			hypervisor := pod.Annotations[swiftguest.PodAnnotationGuestHypervisor]
			if hypervisor == "" {
				hypervisor = "cloud-hypervisor"
			}
			sb.Status.Runtime = &sandboxv1alpha1.SandboxRuntimeStatus{PID: pid, Hypervisor: hypervisor}
		}
	}
	if ip := pod.Annotations[swiftguest.PodAnnotationGuestIP]; ip != "" {
		// A sandbox guest always sits behind its launcher's nat, on the in-pod
		// bridge, whose subnet and DHCP range are the same in every launcher:
		// the address repeats across sandboxes, and the pod IP tells them apart.
		sb.Status.Network = &sandboxv1alpha1.SandboxNetworkStatus{
			PrimaryIP:      ip,
			PrimaryIPScope: swiftv1alpha1.PrimaryIPScopePod,
			PodIP:          pod.Status.PodIP,
			EgressAllowed:  egressAllowed(sb),
			ProxyUpstreams: proxyUpstreams(sb),
		}
	}
}

// guestRunningMessage describes the GuestRunning=True condition. It prefers the
// swiftletd-reported runtime (real guest confirmation) over the bare
// launcher-readiness proxy, so `kubectl describe` shows the pid/IP when known.
func guestRunningMessage(sb *sandboxv1alpha1.SwiftSandbox) string {
	if sb.Status.Runtime != nil && sb.Status.Runtime.PID > 0 {
		msg := fmt.Sprintf("cloud-hypervisor running (pid %d)", sb.Status.Runtime.PID)
		if sb.Status.Network != nil && sb.Status.Network.PrimaryIP != "" {
			msg += ", ip " + sb.Status.Network.PrimaryIP
		}
		return msg
	}
	return "launcher ready (guest starting)"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// coldLauncherAccount is the ServiceAccount sb's cold launcher runs as: the
// one an existing pod already names (a pod created before launchers had their
// own keeps the shared account), else the pod's own.
func (r *SwiftSandboxReconciler) coldLauncherAccount(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox) (string, error) {
	var pod corev1.Pod
	err := r.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, &pod)
	if apierrors.IsNotFound(err) {
		return swiftguest.SandboxLauncherServiceAccountFor(sb.Name), nil
	}
	if err != nil {
		return "", err
	}
	if pod.Spec.ServiceAccountName == "" {
		return swiftguest.LauncherServiceAccountFor(swiftguest.SandboxLauncher), nil
	}
	return pod.Spec.ServiceAccountName, nil
}

// lookup asks the registry resolver on sb's behalf; sb is enqueued when a
// request it waits for finishes.
func (r *SwiftSandboxReconciler) lookup(sb *sandboxv1alpha1.SwiftSandbox) lookupFunc {
	res := r.resolver
	if res == nil {
		res = sharedResolver
	}
	w := waiter{obj: &sandboxv1alpha1.SwiftSandbox{ObjectMeta: metav1.ObjectMeta{Namespace: sb.Namespace, Name: sb.Name}}}
	if r.resolved != nil {
		w.ch = r.resolved
	} else {
		w.obj = nil // no channel (a test): the periodic recheck reads the result
	}
	// One deadline for the pass: its lookups share the inline wait.
	var deadline time.Time
	// A request asked for again in the same pass (primed, then waited for) is
	// a follow-up: counted once.
	seen := map[resolveKey]bool{}
	return func(req resolveRequest) (resolveResult, bool) {
		req.namespace = sb.Namespace
		if deadline.IsZero() {
			deadline = res.now().Add(res.inlineWait)
		}
		req.deadline = deadline
		req.followUp = req.followUp || seen[req.key]
		seen[req.key] = true
		return res.get(req, w)
	}
}

// waitForRegistry keeps sb Pending while its registry requests run. The
// condition is written once, not on every pass.
func (r *SwiftSandboxReconciler) waitForRegistry(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox) (ctrl.Result, error) {
	const reason, msg = "Resolving", "waiting for the registry to answer"
	if c := apimeta.FindStatusCondition(sb.Status.Conditions, sandboxv1alpha1.SwiftSandboxConditionResolved); c == nil ||
		c.Reason != reason || (sb.Status.Phase != sandboxv1alpha1.SwiftSandboxPending && !resuming(sb)) {
		if _, err := r.waitForReference(ctx, sb, reason, msg); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: registryPendingRecheck}, nil
}

// registryUnavailable keeps sb Pending after a transient registry failure
// (unreachable, timed out, overloaded) and retries with backoff. It used to
// fail the sandbox for good.
func (r *SwiftSandboxReconciler) registryUnavailable(ctx context.Context, sb *sandboxv1alpha1.SwiftSandbox, cause error) (ctrl.Result, error) {
	wait := registryBackoff(&r.registryFailures, client.ObjectKeyFromObject(sb))
	msg := fmt.Sprintf("%v (next attempt in %s)", cause, wait)
	if _, err := r.waitForReference(ctx, sb, "RegistryUnavailable", msg); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}
