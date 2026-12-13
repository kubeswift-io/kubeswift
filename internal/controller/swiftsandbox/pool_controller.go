package swiftsandbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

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
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"

	sandboxv1alpha1 "github.com/kubeswift-io/kubeswift/api/sandbox/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftgpu"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftguest"
	"github.com/kubeswift-io/kubeswift/internal/launcherns"
	"github.com/kubeswift-io/kubeswift/internal/namespaces"
	"github.com/kubeswift-io/kubeswift/internal/runtimeintent"
	sandboxwebhook "github.com/kubeswift-io/kubeswift/internal/webhook/swiftsandbox"
)

const (
	// PoolLabelKey ties a warm slot (its launcher pod / intent ConfigMap /
	// NetworkPolicy) to the owning SwiftSandboxPool.
	PoolLabelKey = "sandbox.kubeswift.io/pool"
	// SlotStateLabelKey marks a slot's checkout state: warm (unclaimed) vs claimed.
	SlotStateLabelKey = "sandbox.kubeswift.io/slot-state"
	slotStateWarm     = "warm"
	slotStateClaimed  = "claimed"

	poolPollInterval = 10 * time.Second

	// SlotReadinessAnnotation, stamped on a warm slot's pod when it is
	// created, says the slot is ready only once its launcher reports that the
	// guest agent answers (GuestAgentReadyAnnotation). A slot without it was
	// created before launchers reported that, and is ready when its launcher
	// runs, as before.
	SlotReadinessAnnotation = "sandbox.kubeswift.io/slot-readiness"
	slotReadinessGuestAgent = "guest-agent"
	// GuestAgentReadyAnnotation is written by swiftletd on a warm slot the
	// first time its guest agent answers over vsock (rust/swiftletd/src/
	// agent_ready.rs): the rootfs is mounted, the network configured, and a
	// checkout's exec has something to talk to.
	GuestAgentReadyAnnotation = "kubeswift.io/guest-agent-ready"
)

// slotReady reports whether a warm slot can take a checkout now. A running
// launcher is not enough: the microVM boots after it starts, and an exec
// sent before the guest agent listens fails the checkout (ExecFailed). The
// pool counts only these slots as warm, and a checkout claims only these.
func slotReady(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || !launcherReady(p) {
		return false
	}
	if p.Annotations[SlotReadinessAnnotation] != slotReadinessGuestAgent {
		return true
	}
	return p.Annotations[GuestAgentReadyAnnotation] != ""
}

// SwiftSandboxPoolReconciler maintains a warm buffer of pre-booted, workload-less
// sandbox slots so a SwiftSandbox can check out sub-second. Co-located with the
// SwiftSandbox controller to reuse its launch builders (buildIntent/buildPod/…) via a
// synthetic per-slot SwiftSandbox carrying the pool's slot shape; the slot boots as a
// bridge-side idle keeper (kubeswift.idle=1), image-independent.
type SwiftSandboxPoolReconciler struct {
	client.Client
	// APIReader is an uncached reader (mgr.GetAPIReader) used to Get the pool's
	// imagePullSecret without opening a cluster-wide secrets informer.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder

	// resolveFailures counts consecutive registry-resolve failures per pool, so
	// the requeue can back off instead of asking again every poll interval. Keyed
	// by pool NamespacedName; cleared on the first success. In memory on purpose:
	// it is a retry rhythm, not state worth a status field or an API round trip.
	resolveFailures sync.Map

	// resolver and resolved: as on SwiftSandboxReconciler.
	resolver *registryResolver
	resolved chan event.GenericEvent

	// SlotReadyTimeout replaces a warm slot whose guest agent has not
	// answered this long after its launcher started (slot_not_ready.go);
	// 0 never does. notReadyStreak counts a pool's consecutive replacements,
	// for the backoff. In memory: a retry rhythm.
	SlotReadyTimeout time.Duration
	notReadyStreak   sync.Map
	now              func() time.Time
}

// lookup asks the registry resolver on pool's behalf.
func (r *SwiftSandboxPoolReconciler) lookup(pool *sandboxv1alpha1.SwiftSandboxPool) lookupFunc {
	res := r.resolver
	if res == nil {
		res = sharedResolver
	}
	w := waiter{obj: &sandboxv1alpha1.SwiftSandboxPool{ObjectMeta: metav1.ObjectMeta{Namespace: pool.Namespace, Name: pool.Name}}}
	if r.resolved != nil {
		w.ch = r.resolved
	} else {
		w.obj = nil
	}
	var deadline time.Time
	// A request asked for again in the same pass (primed, then waited for) is
	// a follow-up: counted once.
	seen := map[resolveKey]bool{}
	return func(req resolveRequest) (resolveResult, bool) {
		req.namespace = pool.Namespace
		if deadline.IsZero() {
			deadline = res.now().Add(res.inlineWait)
		}
		req.deadline = deadline
		req.followUp = req.followUp || seen[req.key]
		seen[req.key] = true
		return res.get(req, w)
	}
}

const (
	// resolveBackoffBase is the first wait after a resolve failure, and the step
	// that doubles.
	resolveBackoffBase = 10 * time.Second
	// resolveBackoffMax caps it. Docker Hub's anonymous limit resets on the order
	// of tens of minutes, so a capped 10 minutes keeps a stuck pool under ~11
	// manifest requests an hour instead of ~360.
	resolveBackoffMax = 10 * time.Minute
)

// nextResolveBackoff records one more consecutive resolve failure for this pool
// and returns how long to wait before trying again: 10s, 20s, 40s ... capped at
// 10m.
func (r *SwiftSandboxPoolReconciler) nextResolveBackoff(key types.NamespacedName) time.Duration {
	n := 1
	if v, ok := r.resolveFailures.Load(key); ok {
		n = v.(int) + 1
	}
	r.resolveFailures.Store(key, n)
	d := time.Duration(float64(resolveBackoffBase) * math.Pow(2, float64(n-1)))
	if d > resolveBackoffMax || d <= 0 {
		d = resolveBackoffMax
	}
	return d
}

// clearResolveBackoff forgets a pool's failure streak after a successful
// resolve, so a later failure starts from the base wait again.
func (r *SwiftSandboxPoolReconciler) clearResolveBackoff(key types.NamespacedName) {
	r.resolveFailures.Delete(key)
}

func (r *SwiftSandboxPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	defer requeueOnConflict(ctx, &res, &err)
	var pool sandboxv1alpha1.SwiftSandboxPool
	if err := r.Get(ctx, req.NamespacedName, &pool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if pool.DeletionTimestamp != nil {
		// Warm slots (pods / intent ConfigMaps / NetworkPolicies) are owned by the pool
		// and cascade-GC with it. A GPU pool additionally carries a finalizer so its
		// per-slot SwiftGPU allocations (status fields on separate SwiftGPUNodes, not
		// owner-ref'd) are released before the pool goes.
		if controllerutil.ContainsFinalizer(&pool, poolGPUFinalizer) {
			// Release only what no pod still holds. This used to pass an EMPTY
			// live set, freeing the GPUs of claimed slots whose checkouts were
			// still running (their pods belong to the claiming SwiftSandbox and
			// outlive the pool) and of warm pods still terminating — the device
			// was then allocated again while in use.
			if err := r.deleteWarmSlots(ctx, &pool); err != nil {
				return ctrl.Result{}, err
			}
			held, err := r.reconcileSlotGPUGC(ctx, &pool)
			if err != nil {
				return ctrl.Result{}, err
			}
			if held {
				ctrllog.FromContext(ctx).Info("pool deletion waiting: a slot pod still holds a GPU (terminating, or a checkout still running)",
					"pool", req.NamespacedName)
				return ctrl.Result{RequeueAfter: poolGPUReleaseRecheck}, nil
			}
			if err := patchFinalizers(ctx, r.Client, &pool, func() { controllerutil.RemoveFinalizer(&pool, poolGPUFinalizer) }); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}
	// A GPU pool needs the release finalizer before it warms any GPU slot.
	if pool.Spec.GPUProfileRef != nil && !controllerutil.ContainsFinalizer(&pool, poolGPUFinalizer) {
		if err := patchFinalizers(ctx, r.Client, &pool, func() { controllerutil.AddFinalizer(&pool, poolGPUFinalizer) }); err != nil {
			return ctrl.Result{}, err
		}
	}
	// No slot can be warmed in a namespace being deleted. The pool is deleted
	// next, and its deletion path above releases what it holds.
	if terminating, err := namespaces.Terminating(ctx, r.Client, pool.Namespace); err != nil || terminating {
		return ctrl.Result{}, err
	}
	// Warm slots run swiftletd, which reports via pod annotations — ensure the
	// per-namespace reporter RoleBinding (idempotent), as the sandbox controller does.
	if err := swiftguest.EnsureLauncherRBAC(ctx, r.Client, pool.Namespace, swiftguest.SandboxLauncher); err != nil {
		return ctrl.Result{}, err
	}

	// The slot shape carries the pool's gpuProfileRef, so the rule a standalone
	// sandbox uses gives a GPU pool the module-capable gpu-sandbox kernel. The
	// pool used to read only kernelProfileRef, and its GPU slots booted the
	// base kernel, which cannot load the NVIDIA driver.
	slotShape := r.slotTemplate(&pool, "")
	kernelName := resolveKernelProfile(slotShape)

	// The egress allowlist, with each Service resolved now. A warm slot booted
	// with other addresses (a Service recreated since) is replaced below, and
	// while a Service is not usable no slot carrying rules is kept or warmed.
	egress, egressWait, err := resolveEgress(ctx, r.APIReader, pool.Namespace, pool.Spec.Network)
	if err != nil {
		return ctrl.Result{}, err
	}
	if egressWait == nil {
		if err := sandboxwebhook.ValidateIdentity(pool.Spec.Identity, pool.Spec.Network); err != nil {
			egressWait = &egressProblem{Reason: "InvalidIdentity", Message: err.Error(), Invalid: true}
		}
	}
	ups, upsWait, err := resolveUpstreams(ctx, r.APIReader, pool.Namespace, pool.Spec.Network)
	if err != nil {
		return ctrl.Result{}, err
	}
	if egressWait == nil {
		egressWait = upsWait
	}
	egressNow := egressAllowedJSON(egress)
	upstreamsNow := egressAllowedJSON(ups)

	// Census of the pool's live slots.
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(pool.Namespace), client.MatchingLabels{PoolLabelKey: pool.Name}); err != nil {
		return ctrl.Result{}, err
	}
	var ready, warmLive, claimed, mountCapable, unsched int
	var unschedMsg string
	var warmPods []*corev1.Pod
	profile := poolSlotProfile(&pool)
	notReadyTimeout := r.slotReadyTimeout(req.NamespacedName)
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		// Terminating slots don't count; warming below replaces them.
		if p.DeletionTimestamp != nil {
			continue
		}
		if slotEnded(p) {
			// A slot whose launcher has exited never becomes Ready again
			// (RestartPolicy Never). A warm one used to be left in place:
			// owner GC removes it only with the pool, so it stayed, and on a
			// GPU pool it kept its GPU from any replacement. Delete it here,
			// ahead of the kernel and image checks below that can end the
			// pass early; the GC below releases its GPU. A claimed slot is
			// its sandbox's to delete.
			if p.Labels[SlotStateLabelKey] == slotStateWarm {
				if err := deleteWarmSlot(ctx, r.Client, p); err != nil {
					return ctrl.Result{}, err
				}
				r.Recorder.Eventf(&pool, corev1.EventTypeWarning, "SlotEnded",
					"warm slot %s ended (%s): %s; deleted it", p.Name, p.Status.Phase, slotEndMessage(p))
			}
			continue
		}
		// Converge the scoped grant (#515) for every LIVE slot, warm or claimed.
		// createWarmSlot only covers slots this controller is creating now; slots
		// that predate the gate have no grant at all, and retiring the shared
		// binding under them would 403 every annotation write on a running slot.
		// Also the self-heal for a create that crashed between the two phases —
		// owner is the pod, so this adopts a still-pool-owned grant.
		// Warm slots only: a claimed slot's grant is its sandbox's to converge
		// (reconcileClaimedSlot), with that sandbox's Secrets; converging it
		// here would strip them.
		if p.Labels[SlotStateLabelKey] == slotStateWarm {
			if err := swiftguest.EnsureLauncherIdentity(ctx, r.Client, r.Scheme, p, p.Name, swiftguest.SandboxLauncher, slotAccount(p), nil); err != nil {
				return ctrl.Result{}, err
			}
		}
		// egressNow is "" while a Service is not usable, so a slot carrying
		// rules is replaced then too: its addresses can no longer be confirmed.
		staleEgress := p.Annotations[EgressAllowedAnnotation] != egressNow ||
			(hasEgressProxy(p) && p.Annotations[EgressUpstreamsAnnotation] != upstreamsNow)
		if p.Labels[SlotStateLabelKey] == slotStateWarm && (p.Annotations[SlotProfileAnnotation] != profile || staleEgress) {
			// Booted under an earlier pool spec (any slot-shape field changed
			// since) -- or before slots recorded one -- or allowed egress to
			// addresses its Services no longer have. It would never be handed
			// to a sandbox asking for the current settings, so replace it
			// rather than keep it warm.
			if err := deleteWarmSlot(ctx, r.Client, p); err != nil {
				return ctrl.Result{}, err
			}
			continue
		}
		if p.Labels[SlotStateLabelKey] == slotStateWarm {
			if waited, never := slotNeverReady(p, notReadyTimeout, now); never {
				if err := deleteWarmSlot(ctx, r.Client, p); err != nil {
					return ctrl.Result{}, err
				}
				r.recordNotReady(req.NamespacedName, now)
				r.Recorder.Eventf(&pool, corev1.EventTypeWarning, "SlotNotReady",
					"warm slot %s: its guest agent had not answered %s after the launcher started (timeout %s); deleted it, the next timeout is %s",
					p.Name, waited.Round(time.Second), notReadyTimeout, r.slotReadyTimeout(req.NamespacedName))
				continue
			}
		}
		if p.Labels[SlotStateLabelKey] == slotStateWarm {
			warmLive++
			warmPods = append(warmPods, p)
			if slotReady(p) {
				r.slotGotReady(req.NamespacedName, p)
				ready++
				if slotSupportsWarmMounts(p) {
					mountCapable++
				}
			} else if msg, ok := unschedulable(p); ok {
				unsched++
				unschedMsg = msg
			}
		} else {
			claimed++ // claimed slots (Phase 3) are tracked but not replenished here
		}
	}

	// Slots that exist but cannot take a checkout yet: still scheduling,
	// materializing or booting. Reported apart from the warm ones.
	pool.Status.WarmingReplicas = int32(warmLive - ready)
	setCheckoutArtifactsCondition(&pool, ready, mountCapable)

	// The narrowing — only once every LIVE slot above holds its own grant, so no
	// running slot loses access. Never fatal.
	swiftguest.NarrowToScopedRBAC(ctx, r.Client, pool.Namespace, swiftguest.SandboxLauncher)

	// Release the GPU of any slot whose pod is gone (drain / checkout completion /
	// churn). Runs before warming so freed GPUs are available for new slots.
	if _, err := r.reconcileSlotGPUGC(ctx, &pool); err != nil {
		return ctrl.Result{}, err
	}

	want := slotsToCreate(int(pool.Spec.MinWarm), int(pool.Spec.MaxWarm), warmLive)
	if egressWait != nil && want > 0 {
		return r.degradedAfter(ctx, &pool, ready, claimed, egressWait.Reason, egressWait.Message, kernelRecheckInterval)
	}
	if want > 0 {
		// A slot whose kernel is missing or not Ready boots on an empty kernel
		// directory and fails, and the census then replaces it with another
		// that fails the same way. Warm nothing until the kernel can be booted,
		// and say why on the pool. Slots already running are left alone.
		//
		// This runs before a GPU pool allocates a slot's GPU, so no GPU is held
		// for a slot that cannot boot. The slot is not pinned to its GPU's node
		// yet, so unless the pool's nodeSelector names a host, the kernel's
		// overall phase decides (checkKernel).
		reason, msg, err := checkKernel(ctx, r.Client, slotShape, kernelName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			return r.degradedAfter(ctx, &pool, ready, claimed, reason, msg, kernelRecheckInterval)
		}
	}

	// Resolve the image only when we must — creating slots, or not yet resolved — so a
	// steady Ready pool does no per-reconcile registry calls.
	var ri *resolvedImage
	var modelPath string
	if want > 0 || pool.Status.Rootfs == nil || pool.Status.Rootfs.Digest == "" {
		auth, err := pullSecretAuth(ctx, r.APIReader, pool.Namespace, pool.Spec.ImagePullSecret, pool.Spec.Image)
		if err != nil {
			return r.degraded(ctx, &pool, ready, claimed, "ImagePullSecretInvalid", err.Error())
		}
		// Image and model resolve at once, off this worker (resolver.go).
		lookup := r.lookup(&pool)
		// A GPU pool's image must carry kernel modules built for its kernel
		// (WS1.5); read the kernel artifact's module-abi alongside the image.
		gpuPool := pool.Spec.GPUProfileRef != nil
		var abiReq resolveRequest
		if gpuPool {
			areq, ok, aerr := moduleABIRequest(ctx, r.Client, r.APIReader, pool.Namespace, kernelName)
			if aerr != nil {
				return ctrl.Result{}, aerr
			}
			if ok {
				abiReq = areq
				prime(lookup, abiReq)
			}
		}
		// The image that reads the egress-intent file must say it reads v1,
		// checked before any slot boots.
		irReq, irImage, irWanted := intentReaderRequest(r.slotTemplate(&pool, "resolve"))
		if irWanted {
			prime(lookup, irReq)
		}
		resolved, imageReady, err := resolveImage(r.slotTemplate(&pool, "resolve"), auth, lookup)
		var rm resolvedModel
		modelReady := true
		var merr error
		if pool.Spec.Model != nil {
			// Resolve the pool-shared model once (every warm slot shares the same
			// node-cached tree). Its own registry entry (same imagePullSecret) so a
			// model on a different registry than the rootfs still authenticates.
			modelAuth, aerr := pullSecretAuth(ctx, r.APIReader, pool.Namespace, pool.Spec.ImagePullSecret, pool.Spec.Model.ImageRef)
			if aerr != nil {
				return r.degraded(ctx, &pool, ready, claimed, "ImagePullSecretInvalid", aerr.Error())
			}
			rm, modelReady, merr = resolveModel(pool.Spec.Model, modelAuth, lookup)
		}
		if err != nil {
			// Back off. resolveImage issues a manifest GET -- the request a
			// registry counts as a pull -- and the old flat 10s requeue meant a
			// pool that wanted a slot and could not resolve issued ~360 an hour
			// against an anonymous allowance of 100, spending its whole retry
			// budget arguing with a registry that had already said no.
			wait := r.nextResolveBackoff(req.NamespacedName)
			return r.degradedAfter(ctx, &pool, ready, claimed, "ImageResolveFailed",
				fmt.Sprintf("%s (next attempt in %s)", err.Error(), wait), wait)
		}
		if merr != nil {
			// Same reasoning as the rootfs resolve above: this talks to a
			// registry, so it must not retry at the poll rate.
			wait := r.nextResolveBackoff(req.NamespacedName)
			return r.degradedAfter(ctx, &pool, ready, claimed, "ModelResolveFailed",
				fmt.Sprintf("%s (next attempt in %s)", merr.Error(), wait), wait)
		}
		kernelABI, kernelABIFound, kernelABIReady := "", false, true
		if gpuPool {
			var aerr error
			kernelABI, kernelABIFound, kernelABIReady, aerr = resolveModuleABI(abiReq, lookup)
			if aerr != nil {
				wait := r.nextResolveBackoff(req.NamespacedName)
				return r.degradedAfter(ctx, &pool, ready, claimed, reasonKernelResolveFailed,
					fmt.Sprintf("%s (next attempt in %s)", aerr.Error(), wait), wait)
			}
		}
		irReady := true
		var irLabels map[string]string
		if irWanted {
			res, ok := lookup(irReq)
			irReady, irLabels = ok, res.config.Labels
			if ok && res.err != nil {
				wait := r.nextResolveBackoff(req.NamespacedName)
				return r.degradedAfter(ctx, &pool, ready, claimed, "EgressProxyImageResolveFailed",
					fmt.Sprintf("%s (next attempt in %s)", res.err.Error(), wait), wait)
			}
		}
		if !imageReady || !modelReady || !kernelABIReady || !irReady {
			// Enqueued again when the requests finish.
			return ctrl.Result{RequeueAfter: registryPendingRecheck}, nil
		}
		if irWanted {
			if reason, msg := intentVersionVerdict(irImage, irLabels, r.slotTemplate(&pool, pool.Name)); reason != "" {
				wait := r.nextResolveBackoff(req.NamespacedName)
				return r.degradedAfter(ctx, &pool, ready, claimed, reason, msg, wait)
			}
		}
		if gpuPool {
			// Checked before any slot allocates a GPU: a pool whose image
			// cannot run on its kernel holds none.
			switch reason, msg := moduleABIVerdict(kernelName, kernelABI, kernelABIFound, pool.Spec.Image, resolved.Labels); reason {
			case reasonKernelModuleABIMismatch:
				wait := r.nextResolveBackoff(req.NamespacedName)
				return r.degradedAfter(ctx, &pool, ready, claimed, reason, msg, wait)
			case reasonModuleABIUndeclared:
				if r.Recorder != nil {
					r.Recorder.Event(&pool, corev1.EventTypeWarning, reason, msg)
				}
			}
		}
		r.clearResolveBackoff(req.NamespacedName)
		ri = &resolved
		if pool.Spec.Model != nil {
			modelPath = rm.TreePath
		}
	}
	for i := 0; i < want; i++ {
		if err := r.createWarmSlot(ctx, &pool, kernelName, *ri, modelPath, egress, ups); err != nil {
			// A GPU pool sized above the free-GPU count stops warming here (holds
			// what it could) instead of erroring every reconcile — minWarm > GPUs
			// is an operator sizing choice, surfaced as ready < minWarm.
			if pool.Spec.GPUProfileRef != nil && errors.Is(err, swiftgpu.ErrNoCapacity) {
				break
			}
			// A slot name whose launcher account someone else created: say so;
			// the next pass picks a new random name.
			if errors.Is(err, swiftguest.ErrForeignLauncherAccount) {
				return r.degraded(ctx, &pool, ready, claimed, "LauncherAccountConflict", err.Error())
			}
			return ctrl.Result{}, err
		}
	}
	// Drain excess warm slots when the desired count dropped below the live count
	// (a `kubectl scale`/HPA scale-down). want>0 and this are mutually exclusive.
	for _, p := range pickWarmToDrain(warmPods, slotsToDelete(int(pool.Spec.MinWarm), warmLive)) {
		if err := deleteWarmSlot(ctx, r.Client, p); err != nil {
			return ctrl.Result{}, err
		}
	}
	// (scale-to-zero on a quiet pool is done via the scale subresource + an HPA on
	// minWarm, not a pool-side idle timer; node-spread is applied per slot in
	// createWarmSlot via warmSlotTopologySpread.)

	return r.updateStatus(ctx, &pool, ready, claimed, ri, unsched, unschedMsg)
}

// slotsToCreate is the pure warm-slot arithmetic: how many new slots to bring up this
// pass to reach minWarm, capped by the effective max. spec.maxWarm=0 means "no cap
// beyond minWarm", and a max set below minWarm is a misconfiguration where minWarm
// wins — both fold into effMax = max(maxWarm, minWarm). (Sane min/max bounds are the
// webhook's job; the operator owns the number, like SwiftGuestPool replicas.)
func slotsToCreate(minWarm, maxWarm, warmLive int) int {
	effMax := maxWarm
	if effMax < minWarm {
		effMax = minWarm
	}
	want := minWarm - warmLive
	if room := effMax - warmLive; want > room {
		want = room
	}
	if want < 0 {
		want = 0
	}
	return want
}

// slotsToDelete is the drain-side arithmetic: how many warm slots to remove this
// pass because the live count exceeds the desired minWarm — e.g. after
// `kubectl scale sboxpool --replicas=N` or an HPA lowered it. Without this the
// scale subresource could only ratchet the buffer up. Claimed slots are never
// counted here (they belong to a SwiftSandbox).
func slotsToDelete(minWarm, warmLive int) int {
	if warmLive > minWarm {
		return warmLive - minWarm
	}
	return 0
}

// pickWarmToDrain selects up to n warm slot pods to delete, preferring
// not-yet-ready (still-warming) slots so a ready, checkout-serviceable slot
// is drained last.
func pickWarmToDrain(warm []*corev1.Pod, n int) []*corev1.Pod {
	if n >= len(warm) {
		return warm
	}
	sort.SliceStable(warm, func(i, j int) bool {
		return !slotReady(warm[i]) && slotReady(warm[j])
	})
	return warm[:n]
}

// warmSlotTopologySpread spreads a pool's warm slots one-per-node across kernel-nodes
// (MaxSkew 1 over the hostname), soft so it never blocks warming.
func warmSlotTopologySpread(poolName string) []corev1.TopologySpreadConstraint {
	return []corev1.TopologySpreadConstraint{{
		MaxSkew:           1,
		TopologyKey:       "kubernetes.io/hostname",
		WhenUnsatisfiable: corev1.ScheduleAnyway,
		LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{PoolLabelKey: poolName}},
	}}
}

// slotTemplate builds the synthetic (unpersisted) SwiftSandbox for a warm slot: the
// pool's slot shape, with NO workload command — the slot boots as a bridge-side idle
// keeper (kubeswift.idle=1) and a checkout injects the workload later over vsock. The
// launch builders read only its fields; the resulting pod/ConfigMap/NetworkPolicy are
// owned by the POOL. It carries the pool's gpuProfileRef so resolveKernelProfile
// picks the kernel a GPU slot needs; the GPU itself is allocated per slot, by
// allocateSlotGPU.
func (r *SwiftSandboxPoolReconciler) slotTemplate(pool *sandboxv1alpha1.SwiftSandboxPool, name string) *sandboxv1alpha1.SwiftSandbox {
	return &sandboxv1alpha1.SwiftSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pool.Namespace},
		Spec: sandboxv1alpha1.SwiftSandboxSpec{
			Image:                pool.Spec.Image,
			ImagePullSecret:      pool.Spec.ImagePullSecret,
			VerifyKeySecretRef:   pool.Spec.VerifyKeySecretRef,
			RootfsMode:           pool.Spec.RootfsMode,
			CPU:                  pool.Spec.CPU,
			Memory:               pool.Spec.Memory,
			Network:              pool.Spec.Network,
			KernelProfileRef:     pool.Spec.KernelProfileRef,
			NestedVirtualization: pool.Spec.NestedVirtualization,
			GPUProfileRef:        pool.Spec.GPUProfileRef,
			NodeSelector:         pool.Spec.NodeSelector,
			Model:                pool.Spec.Model,
			Identity:             pool.Spec.Identity,
		},
	}
}

// createWarmSlot brings up one warm slot: the intent ConfigMap + launcher pod (+ a
// deny-ingress NetworkPolicy when networked), all owned by the pool and labeled warm.
func (r *SwiftSandboxPoolReconciler) createWarmSlot(ctx context.Context, pool *sandboxv1alpha1.SwiftSandboxPool, kernelName string, ri resolvedImage, modelPath string, egress, upstreams []sandboxv1alpha1.SandboxEgressAllowed) error {
	slot := r.slotTemplate(pool, newSlotName(pool))
	setEgressAllowed(slot, egress)
	setProxyUpstreams(slot, upstreams)

	// Warm GPU pool: allocate a GPU for this slot and stamp its spec.gpuProfileRef
	// + status.GPU so the launch builders produce a GPU-aware slot (node pin,
	// gpu-init, explicit device intent — B1 machinery). An ErrNoCapacity here is
	// propagated so the reconcile stops warming rather than looping.
	if pool.Spec.GPUProfileRef != nil {
		if err := r.allocateSlotGPU(ctx, pool, slot); err != nil {
			return err
		}
	}

	// idle=true: a warm keeper carries no workload (execSpec{}); it boots to the
	// bridge idle loop (kubeswift.idle=1) so warming never depends on the image
	// having a sleep binary, and a distroless image can be pooled. ri.Exec.Env is
	// still stamped into the pool status for the checkout env-merge (see updateStatus).
	intent := buildIntent(slot, kernelName, ri.RootfsPath, modelPath, execSpec{}, true)
	intentJSON, err := runtimeintent.Serialize(intent)
	if err != nil {
		return err
	}
	cm := buildIntentConfigMap(slot, intentJSON)
	cm.Labels = map[string]string{PoolLabelKey: pool.Name}
	if err := addEgressIntent(cm, slot, "SwiftSandboxPool", pool.Name); err != nil {
		return err
	}
	if err := controllerutil.SetControllerReference(pool, cm, r.Scheme); err != nil {
		return err
	}
	// A conflict leaves this slot unbuilt; the next pass picks a new name.
	if err := swiftguest.EnsureImmutableIntentConfigMap(ctx, r.Client, pool, cm); err != nil {
		return err
	}

	pod := buildPod(slot, kernelName)
	swiftguest.SetIntentDigest(pod, intentJSON)
	addWarmStage(pod)
	followWorkloadLog(pod)
	pod.Labels[PoolLabelKey] = pool.Name
	pod.Labels[SlotStateLabelKey] = slotStateWarm
	pod.Labels[SlotNameLabelKey] = slot.Name
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[SlotProfileAnnotation] = poolSlotProfile(pool)
	pod.Annotations[SlotReadinessAnnotation] = slotReadinessGuestAgent
	// Spread the pool's slots across kernel-nodes so a checkout landing on any node is
	// likely to find a warm slot there (warming is node-local). Soft (ScheduleAnyway):
	// never block warming just because one node is full.
	pod.Spec.TopologySpreadConstraints = warmSlotTopologySpread(pool.Name)
	if err := controllerutil.SetControllerReference(pool, pod, r.Scheme); err != nil {
		return err
	}

	// Scoped grant (#515), phase one: owned by the POOL, because the pod it names
	// does not exist yet and the grant must precede it. Phase two below re-parents
	// it onto the pod. Pool ownership is the fail-safe: a crash between the two
	// leaves a grant that still GCs with the pool, and the census in Reconcile
	// re-parents it on the next pass.
	if err := swiftguest.EnsureLauncherIdentity(ctx, r.Client, r.Scheme, pool, pod.Name, swiftguest.SandboxLauncher, pod.Spec.ServiceAccountName, nil); err != nil {
		return err
	}
	// The NetworkPolicy before the pod: the slot is never reachable without it.
	if networked(slot) {
		np := buildNetworkPolicy(slot)
		np.Spec.PodSelector = metav1.LabelSelector{MatchLabels: map[string]string{SlotNameLabelKey: slot.Name}}
		if np.Labels == nil {
			np.Labels = map[string]string{}
		}
		np.Labels[PoolLabelKey] = pool.Name
		if err := controllerutil.SetControllerReference(pool, np, r.Scheme); err != nil {
			return err
		}
		ok, msg, err := ensureLauncherPolicy(ctx, r.Client, pool, np)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("warm slot %s: %s", slot.Name, msg)
		}
	}
	if err := launcherns.Ensure(ctx, r.Client, pod.Namespace); err != nil {
		return err
	}
	if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	// Phase two. The slot pod outlives neither CR cleanly — checkout re-parents it
	// from the pool to a SwiftSandbox — so the POD is the only owner whose lifetime
	// matches the grant's in both states. Skipped on AlreadyExists (no UID to bind
	// to); the census picks that up.
	if pod.UID != "" {
		if err := swiftguest.EnsureLauncherIdentity(ctx, r.Client, r.Scheme, pod, pod.Name, swiftguest.SandboxLauncher, pod.Spec.ServiceAccountName, nil); err != nil {
			return err
		}
	}

	return nil
}

// unsched counts the warm slots no node can take; unschedMsg is the
// scheduler's message for one of them.
func (r *SwiftSandboxPoolReconciler) updateStatus(ctx context.Context, pool *sandboxv1alpha1.SwiftSandboxPool, ready, claimed int, ri *resolvedImage, unsched int, unschedMsg string) (ctrl.Result, error) {
	pool.Status.WarmReplicas = int32(ready)
	pool.Status.ClaimedReplicas = int32(claimed)
	pool.Status.ObservedGeneration = pool.Generation
	// The scale subresource selectorpath — the warm-slot label selector, so
	// `kubectl scale sboxpool` and an HPA can target the pool's warm buffer.
	pool.Status.Selector = PoolLabelKey + "=" + pool.Name
	if ri != nil {
		pool.Status.Rootfs = &sandboxv1alpha1.SandboxRootfsStatus{Digest: ri.Digest, CachePath: ri.RootfsPath}
		// The slot template carries no workload env, so ri.Exec.Env is the image's
		// own config env — stamp it so a checkout can merge without re-pulling.
		pool.Status.ImageEnv = ri.Exec.Env
		pool.Status.ImageUser = ri.ImageUser
		pool.Status.ImageWorkingDir = ri.ImageCwd
		apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
			Type: sandboxv1alpha1.SwiftSandboxPoolConditionResolved, Status: metav1.ConditionTrue,
			Reason: "Resolved", Message: "image digest " + ri.Digest, ObservedGeneration: pool.Generation,
		})
	}
	msg := fmt.Sprintf("%d/%d warm slots ready", ready, pool.Spec.MinWarm)
	if w := pool.Status.WarmingReplicas; w > 0 {
		msg += fmt.Sprintf(", %d warming", w)
	}
	phase := sandboxv1alpha1.SwiftSandboxPoolWarming
	warm, reason := metav1.ConditionFalse, "Warm"
	if int32(ready) >= pool.Spec.MinWarm {
		phase, warm = sandboxv1alpha1.SwiftSandboxPoolReady, metav1.ConditionTrue
	} else if unsched > 0 {
		// The buffer cannot fill until a node has room for a slot (its
		// launcher requests the slot's memory and CPU).
		msg += fmt.Sprintf("; %d waiting for a node: %s", unsched, unschedMsg)
		if pool.Status.Phase != sandboxv1alpha1.SwiftSandboxPoolDegraded && r.Recorder != nil {
			r.Recorder.Event(pool, corev1.EventTypeWarning, reasonUnschedulable, msg)
		}
		phase, reason = sandboxv1alpha1.SwiftSandboxPoolDegraded, reasonUnschedulable
	}
	pool.Status.Phase = phase
	pool.Status.Message = msg
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: sandboxv1alpha1.SwiftSandboxPoolConditionWarm, Status: warm,
		Reason: reason, Message: msg, ObservedGeneration: pool.Generation,
	})
	if err := r.Status().Update(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: poolPollInterval}, nil
}

// slotEnded: the slot's pod has finished, or its launcher has failed while
// the console container keeps the pod Running (a launcher that ends before
// swiftletd starts, such as on a dnsmasq that exited, leaves the console
// waiting up to two minutes).
func slotEnded(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return true
	}
	code, exited := launcherExitCode(p)
	return exited && code != 0
}

// slotEndMessage says why an ended slot's launcher pod stopped, for the event
// that records its deletion (its logs go with it).
func slotEndMessage(p *corev1.Pod) string {
	if code, exited := launcherExitCode(p); p.Status.Phase == corev1.PodFailed || (exited && code != 0) {
		return podFailureMessage(p)
	}
	return "launcher exited"
}

// degraded surfaces a resolve/warm failure honestly (Resolved=False, phase=Degraded)
// rather than stalling silently.
// degradedAfter is degraded() with an explicit requeue, for the registry-facing
// failures that must not retry at the normal poll rate.
func (r *SwiftSandboxPoolReconciler) degradedAfter(ctx context.Context, pool *sandboxv1alpha1.SwiftSandboxPool, ready, claimed int, reason, msg string, requeue time.Duration) (ctrl.Result, error) {
	res, err := r.degraded(ctx, pool, ready, claimed, reason, msg)
	if err != nil {
		return res, err
	}
	res.RequeueAfter = requeue
	return res, nil
}

func (r *SwiftSandboxPoolReconciler) degraded(ctx context.Context, pool *sandboxv1alpha1.SwiftSandboxPool, ready, claimed int, reason, msg string) (ctrl.Result, error) {
	pool.Status.WarmReplicas = int32(ready)
	pool.Status.ClaimedReplicas = int32(claimed)
	pool.Status.Selector = PoolLabelKey + "=" + pool.Name
	pool.Status.Phase = sandboxv1alpha1.SwiftSandboxPoolDegraded
	pool.Status.Message = msg
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: sandboxv1alpha1.SwiftSandboxPoolConditionResolved, Status: metav1.ConditionFalse,
		Reason: reason, Message: msg, ObservedGeneration: pool.Generation,
	})
	if err := r.Status().Update(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: poolPollInterval}, nil
}

func (r *SwiftSandboxPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.resolved = make(chan event.GenericEvent, resolvedEventBuffer)
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.SwiftSandboxPool{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&networkingv1.NetworkPolicy{}).
		WatchesRawSource(source.Channel(r.resolved, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

// slotAccount is the ServiceAccount a live slot runs as: its own, or, for a
// slot created before launchers had their own, the shared class account.
func slotAccount(p *corev1.Pod) string {
	if p.Spec.ServiceAccountName == "" {
		return swiftguest.LauncherServiceAccountFor(swiftguest.SandboxLauncher)
	}
	return p.Spec.ServiceAccountName
}

// setCheckoutArtifactsCondition reports how many ready slots can mount
// artifacts at checkout. Unknown with no ready slot: nothing to say yet.
func setCheckoutArtifactsCondition(pool *sandboxv1alpha1.SwiftSandboxPool, ready, capable int) {
	c := metav1.Condition{Type: sandboxv1alpha1.SwiftSandboxPoolConditionCheckoutArtifacts, ObservedGeneration: pool.Generation}
	switch {
	case ready == 0:
		c.Status, c.Reason, c.Message = metav1.ConditionUnknown, "NoReadySlot", "no ready slot"
	case capable == ready:
		c.Status, c.Reason = metav1.ConditionTrue, "WarmMounts"
		c.Message = fmt.Sprintf("%d/%d ready slots can mount artifacts at checkout", capable, ready)
	default:
		c.Status, c.Reason = metav1.ConditionFalse, "KernelWithoutWarmMounts"
		c.Message = fmt.Sprintf("%d/%d ready slots can mount artifacts at checkout (needs kernels/sandbox 6.6.15 or kernels/gpu-sandbox 6.6.4 or newer)", capable, ready)
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, c)
}
