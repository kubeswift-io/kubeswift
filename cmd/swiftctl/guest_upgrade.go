package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/kubeswift-io/kubeswift/api/migration/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/controller/swiftdrain"
)

// "guest upgrade-launcher" rolls running guests to the controller's current
// launcher, one live migration at a time (#866). The controller decides
// whether a guest can move; this is only the loop around it.

// launcherUpgradeTTL cleans up the migrations the rollout creates, as a
// node drain does.
const launcherUpgradeTTL = time.Hour

type launcherRollout struct {
	c             client.Client
	out           io.Writer
	namespace     string
	allNamespaces bool
	names         []string
	node          string // only guests on this node
	to            string // target node; "" picks one per guest
	allowIPChange bool
	dryRun        bool
	poll          time.Duration
}

var (
	launcherOpts        launcherRollout
	launcherAllOutdated bool
)

var guestUpgradeLauncherCmd = &cobra.Command{
	Use:          "upgrade-launcher [guest...] | --node NODE | --all-outdated",
	Short:        "Move running guests to the current launcher by live migration",
	SilenceUsage: true,
	Long: `Move running guests to the controller's current launcher (swiftletd and Cloud
Hypervisor) without restarting them.

A KubeSwift upgrade leaves running guests on the launcher they started with.
This live-migrates the guests you name, or every outdated one on a node or in a
namespace, to another node with launcher: Upgrade. It moves one guest at a time,
waits for each, and stops at the first migration that fails; that guest keeps
running where it was.

With --node and --all-outdated, guests that cannot be live-migrated or whose
launcher is too old for it are listed and skipped: restart those to update them.`,
	Example: `  swiftctl guest upgrade-launcher db --allow-ip-change
  swiftctl guest upgrade-launcher --all-outdated -A --dry-run
  swiftctl guest upgrade-launcher --all-outdated -A --allow-ip-change
  swiftctl guest upgrade-launcher --node worker-2 -A --to worker-3`,
	RunE: func(cmd *cobra.Command, args []string) error {
		o := launcherOpts
		o.names = args
		if err := validateLauncherSelection(args, o.node, launcherAllOutdated, o.allNamespaces); err != nil {
			return err
		}
		c, err := newMigrationClient()
		if err != nil {
			return err
		}
		o.c, o.out, o.namespace, o.poll = c, cmd.OutOrStdout(), getNamespace(), 2*time.Second
		return o.run(cmd.Context())
	},
}

func init() {
	f := guestUpgradeLauncherCmd.Flags()
	f.StringVar(&launcherOpts.node, "node", "", "Upgrade the outdated guests running on this node")
	f.BoolVar(&launcherAllOutdated, "all-outdated", false, "Upgrade every outdated guest in the namespace")
	f.BoolVarP(&launcherOpts.allNamespaces, "all-namespaces", "A", false, "With --node or --all-outdated: all namespaces")
	f.StringVar(&launcherOpts.to, "to", "", "Target node (default: for each guest, a schedulable node with room for it)")
	f.BoolVar(&launcherOpts.allowIPChange, "allow-ip-change", false,
		"Acknowledge that a guest on default node-local networking gets a new IP")
	f.BoolVar(&launcherOpts.dryRun, "dry-run", false, "List what would be moved and create nothing")
	guestCmd.AddCommand(guestUpgradeLauncherCmd)
}

// validateLauncherSelection requires exactly one way to choose the guests.
func validateLauncherSelection(names []string, node string, allOutdated, allNamespaces bool) error {
	n := 0
	for _, set := range []bool{len(names) > 0, node != "", allOutdated} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("name the guests, or use one of --node and --all-outdated")
	}
	if len(names) > 0 && allNamespaces {
		return fmt.Errorf("-A goes with --node or --all-outdated, not with guest names")
	}
	return nil
}

// run moves the selected guests one after another.
func (o *launcherRollout) run(ctx context.Context) error {
	guests, err := o.selectGuests(ctx)
	if err != nil {
		return err
	}
	named := len(o.names) > 0
	var upgraded, skipped int
	for i, key := range guests {
		skip, err := o.upgrade(ctx, key)
		switch {
		case err != nil:
			if left := len(guests) - i - 1; left > 0 {
				fmt.Fprintf(o.out, "Stopped: %d guest(s) not attempted.\n", left)
			}
			return fmt.Errorf("%s: %w", key, err)
		case skip != "":
			skipped++
			fmt.Fprintf(o.out, "%s: skipped: %s\n", key, skip)
		default:
			upgraded++
		}
	}
	verb := "upgraded"
	if o.dryRun {
		verb = "to upgrade"
	}
	fmt.Fprintf(o.out, "%d %s, %d skipped.\n", upgraded, verb, skipped)
	// A guest asked for by name and not moved is not a success, unless it was
	// already there.
	if named && !o.dryRun && skipped > 0 {
		for _, key := range guests {
			var g swiftv1alpha1.SwiftGuest
			if err := o.c.Get(ctx, key, &g); err != nil {
				return err
			}
			if !launcherCurrent(&g) {
				return fmt.Errorf("%s was not upgraded", key)
			}
		}
	}
	return nil
}

// selectGuests returns the guests to look at, in a stable order: the named
// ones, or the running ones in scope whose launcher is not known to be
// current.
func (o *launcherRollout) selectGuests(ctx context.Context) ([]client.ObjectKey, error) {
	var keys []client.ObjectKey
	for _, n := range o.names {
		keys = append(keys, client.ObjectKey{Namespace: o.namespace, Name: n})
	}
	if len(keys) > 0 {
		return keys, nil
	}
	var opts []client.ListOption
	if !o.allNamespaces {
		opts = append(opts, client.InNamespace(o.namespace))
	}
	var list swiftv1alpha1.SwiftGuestList
	if err := o.c.List(ctx, &list, opts...); err != nil {
		return nil, fmt.Errorf("list SwiftGuests: %w", err)
	}
	for i := range list.Items {
		g := &list.Items[i]
		if g.Status.Phase != swiftv1alpha1.SwiftGuestPhaseRunning || launcherCurrent(g) ||
			(o.node != "" && g.Status.NodeName != o.node) {
			continue
		}
		keys = append(keys, client.ObjectKeyFromObject(g))
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	return keys, nil
}

func launcherCurrent(g *swiftv1alpha1.SwiftGuest) bool {
	return apimeta.IsStatusConditionTrue(g.Status.Conditions, swiftv1alpha1.ConditionLauncherUpToDate)
}

// upgrade moves one guest and waits for it. skip says why it was left alone,
// with nothing started; an error ends the rollout.
func (o *launcherRollout) upgrade(ctx context.Context, key client.ObjectKey) (skip string, err error) {
	// Read again: the earlier guests took time.
	var g swiftv1alpha1.SwiftGuest
	if err := o.c.Get(ctx, key, &g); err != nil {
		if apierrors.IsNotFound(err) && len(o.names) == 0 {
			return "the guest is gone", nil
		}
		return "", err
	}
	cond := apimeta.FindStatusCondition(g.Status.Conditions, swiftv1alpha1.ConditionLauncherUpToDate)
	switch {
	case g.Status.Phase != swiftv1alpha1.SwiftGuestPhaseRunning:
		return fmt.Sprintf("the guest is %s; its next start uses the current launcher", g.Status.Phase), nil
	case cond == nil:
		return "the controller does not report whether its launcher is current (the LauncherUpToDate condition); " +
			"upgrade KubeSwift first", nil
	case cond.Status == metav1.ConditionTrue:
		return "already on the current launcher", nil
	case cond.Reason == swiftv1alpha1.LauncherReasonRestartRequired:
		return cond.Message, nil
	}
	if m := g.Annotations[migrationv1alpha1.AnnotationMigrationInProgress]; m != "" {
		return fmt.Sprintf("migration %q is already moving it", m), nil
	}
	target := o.to
	if target == "" {
		target, err = swiftdrain.SelectTarget(ctx, o.c, &g, g.Status.NodeName)
		if err != nil {
			return fmt.Sprintf("no target node: %v", err), nil
		}
	}
	if target == g.Status.NodeName {
		return fmt.Sprintf("it already runs on %s, and a live migration needs another node", target), nil
	}
	mig := &migrationv1alpha1.SwiftMigration{
		ObjectMeta: metav1.ObjectMeta{Namespace: g.Namespace, GenerateName: g.Name + "-launcher-"},
		Spec: migrationv1alpha1.SwiftMigrationSpec{
			GuestRef:      migrationv1alpha1.SwiftMigrationGuestRef{Name: g.Name},
			Target:        migrationv1alpha1.SwiftMigrationTarget{NodeName: target},
			Mode:          migrationv1alpha1.SwiftMigrationModeLive,
			Launcher:      migrationv1alpha1.SwiftMigrationLauncherUpgrade,
			AllowIPChange: o.allowIPChange,
			Reason:        "launcher-upgrade",
			TTL:           &metav1.Duration{Duration: launcherUpgradeTTL},
		},
	}
	// A dry run still goes through admission, so it reports the guests the
	// webhook would refuse.
	var opts []client.CreateOption
	if o.dryRun {
		opts = append(opts, client.DryRunAll)
	}
	if err := o.c.Create(ctx, mig, opts...); err != nil {
		// The migration webhook refuses a guest that cannot live-migrate
		// (storage, devices, an IP change not allowed). Nothing has started.
		if strings.Contains(err.Error(), "admission webhook") {
			return err.Error(), nil
		}
		return "", fmt.Errorf("create SwiftMigration: %w", err)
	}
	if o.dryRun {
		fmt.Fprintf(o.out, "%s: %s -> %s\n", key, g.Status.NodeName, target)
		return "", nil
	}
	fmt.Fprintf(o.out, "%s: %s -> %s (migration %s)\n", key, g.Status.NodeName, target, mig.Name)
	return o.wait(ctx, key, client.ObjectKeyFromObject(mig))
}

// wait follows the migration to its end. The controller bounds it with
// spec.timeout (30m by default).
func (o *launcherRollout) wait(ctx context.Context, guest, key client.ObjectKey) (skip string, err error) {
	for {
		var m migrationv1alpha1.SwiftMigration
		if err := o.c.Get(ctx, key, &m); err != nil {
			return "", fmt.Errorf("watch migration %s: %w", key.Name, err)
		}
		switch m.Status.Phase {
		case migrationv1alpha1.SwiftMigrationPhaseCompleted:
			line := "upgraded"
			if up := m.Status.LauncherUpgrade; up != nil {
				line = fmt.Sprintf("upgraded to %s (Cloud Hypervisor %s)", up.ToImage, up.ToHypervisorVersion)
			}
			if m.Status.ObservedDowntime != nil {
				line += fmt.Sprintf(", downtime %s", m.Status.ObservedDowntime.Round(time.Millisecond))
			}
			fmt.Fprintf(o.out, "%s: %s\n", guest, line)
			return "", nil
		case migrationv1alpha1.SwiftMigrationPhaseFailed:
			// Refused before a destination existed: the guest is not one this
			// can move, which is no reason to leave the others behind.
			switch m.Status.FailureReason {
			case migrationv1alpha1.FailureReasonLauncherUpgradeUnsupported, migrationv1alpha1.FailureReasonEligibilityMismatch:
				return m.Status.FailureMessage, nil
			}
			return "", fmt.Errorf("migration %s failed (%s): %s", key.Name, m.Status.FailureReason, m.Status.FailureMessage)
		case migrationv1alpha1.SwiftMigrationPhaseCancelled:
			return "", fmt.Errorf("migration %s was cancelled", key.Name)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("stopped waiting; migration %s continues: %w", key.Name, ctx.Err())
		case <-time.After(o.poll):
		}
	}
}
