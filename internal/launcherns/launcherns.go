// Package launcherns puts the namespaces that run launcher pods under the
// launcher exec gate (kubeswift-launcher-exec-gate).
//
// exec, attach and port-forward into a privileged launcher is root on its
// node. On CONNECT an admission policy sees the pod name, never the pod, so the
// gate is per namespace: its binding selects namespaces labelled
// kubeswift.io/launcher-isolation=enforced. With --launcher-namespace-isolation
// the controller sets that label on a namespace before it creates the first
// launcher there, and on every namespace that already runs one. A namespace
// that carries the label with any value is left alone, so
// kubeswift.io/launcher-isolation=disabled is the opt-out.
package launcherns

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// LabelKey selects namespaces for kubeswift-launcher-exec-gate.
	LabelKey = "kubeswift.io/launcher-isolation"
	// Enforced is the value the gate's binding matches.
	Enforced = "enforced"

	// Launcher ServiceAccounts, as in internal/controller/swiftguest/rbac.go
	// (not imported: that package imports this one).
	guestLauncherSA   = "kubeswift-launcher"
	sandboxLauncherSA = "kubeswift-sandbox-launcher"
)

var enabled atomic.Bool

// SetEnabled turns the labelling on (--launcher-namespace-isolation).
func SetEnabled(on bool) { enabled.Store(on) }

// Enabled reports whether the controller labels launcher namespaces.
func Enabled() bool { return enabled.Load() }

// Ensure labels namespace ns enforced unless it already carries the label.
// Callers run it before creating a launcher pod and return its error, so a
// launcher is never created in a namespace the gate does not cover. A no-op
// when the labelling is off.
func Ensure(ctx context.Context, c client.Client, ns string) error {
	if !Enabled() {
		return nil
	}
	var n corev1.Namespace
	if err := c.Get(ctx, types.NamespacedName{Name: ns}, &n); err != nil {
		return fmt.Errorf("launcher isolation: read namespace %s: %w", ns, err)
	}
	if _, set := n.Labels[LabelKey]; set {
		return nil
	}
	orig := n.DeepCopy()
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	n.Labels[LabelKey] = Enforced
	// Optimistic lock: a label an operator set since the cache read (the
	// disabled opt-out) must win.
	if err := c.Patch(ctx, &n, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("launcher isolation: label namespace %s %s=%s: %w", ns, LabelKey, Enforced, err)
	}
	ctrl.LoggerFrom(ctx).Info("namespace put under the launcher exec gate", "namespace", ns, "label", LabelKey+"="+Enforced)
	return nil
}

// IsLauncherPod reports whether p runs as a launcher ServiceAccount.
func IsLauncherPod(p *corev1.Pod) bool {
	sa := p.Spec.ServiceAccountName
	return sa == guestLauncherSA || sa == sandboxLauncherSA || strings.HasPrefix(sa, sandboxLauncherSA+"-")
}

// Reconciler labels the namespace of every launcher pod it sees: the ones that
// ran before the upgrade, and any created without going through Ensure.
type Reconciler struct {
	client.Client
}

// Reconcile handles one namespace (the request name).
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	return reconcile.Result{}, Ensure(ctx, r.Client, req.Name)
}

// SetupWithManager watches launcher pods and enqueues their namespace.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	launchers := predicate.NewPredicateFuncs(func(o client.Object) bool {
		p, ok := o.(*corev1.Pod)
		return ok && IsLauncherPod(p)
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("launcher-namespace").
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, o client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: o.GetNamespace()}}}
			}), builder.WithPredicates(launchers)).
		Complete(r)
}
