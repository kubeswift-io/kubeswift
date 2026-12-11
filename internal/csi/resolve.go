package csi

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ProviderIDPrefix is the scheme of a CAPKS tenant Node's providerID:
// kubeswift://<namespace>/<SwiftGuest>.
const ProviderIDPrefix = "kubeswift://"

// GuestResolver maps a CSI node id (a tenant node name) to the SwiftGuest
// that runs it.
type GuestResolver interface {
	Guest(ctx context.Context, nodeID string) (string, error)
}

// errNodeUnknown: the node cannot be mapped (yet). Retried by the caller.
type errNodeUnknown struct{ msg string }

func (e *errNodeUnknown) Error() string { return e.msg }

// TenantResolver reads the tenant Node's providerID through the tenant API.
// The providerID is set by the infrastructure provider, not by the node, and
// cannot be changed once set, so a tenant node cannot claim another guest. Only
// a guest in Namespace is accepted.
type TenantResolver struct {
	Tenant    kubernetes.Interface
	Namespace string
}

func (t *TenantResolver) Guest(ctx context.Context, nodeID string) (string, error) {
	node, err := t.Tenant.CoreV1().Nodes().Get(ctx, nodeID, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", &errNodeUnknown{fmt.Sprintf("tenant node %q not found", nodeID)}
		}
		return "", fmt.Errorf("get tenant node %q: %w", nodeID, err)
	}
	return GuestFromProviderID(node.Spec.ProviderID, t.Namespace, nodeID)
}

// GuestFromProviderID returns the guest a providerID names, refusing one in
// another namespace.
func GuestFromProviderID(providerID, namespace, nodeID string) (string, error) {
	if providerID == "" {
		return "", &errNodeUnknown{fmt.Sprintf("tenant node %q has no providerID yet", nodeID)}
	}
	rest, ok := strings.CutPrefix(providerID, ProviderIDPrefix)
	ns, name, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 || ns == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("tenant node %q has providerID %q, not %s<namespace>/<guest>", nodeID, providerID, ProviderIDPrefix)
	}
	if ns != namespace {
		return "", fmt.Errorf("tenant node %q runs on a SwiftGuest in namespace %q, not %q", nodeID, ns, namespace)
	}
	return name, nil
}

// NodeNameResolver takes the node id as the guest name. For a tenant whose
// node names are its guests' names and where the driver gets no tenant API
// access.
type NodeNameResolver struct{}

func (NodeNameResolver) Guest(_ context.Context, nodeID string) (string, error) { return nodeID, nil }
