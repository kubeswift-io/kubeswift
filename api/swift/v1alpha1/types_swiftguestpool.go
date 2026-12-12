package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SwiftGuestPool manages a fleet of identical SwiftGuest replicas.
// It creates, deletes, and monitors SwiftGuests to maintain the desired count.
// Similar to ReplicaSet but for VMs -- stable names (<pool>-<index>), highest-index-first
// scale-down, automatic replacement of failed VMs, rolling updates, topology spread,
// and per-replica persistent storage.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=sgpool
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Updated",type=integer,JSONPath=`.status.updatedReplicas`
// +kubebuilder:printcolumn:name="Available",type=integer,JSONPath=`.status.availableReplicas`
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failedReplicas`
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.status.serviceRef`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SwiftGuestPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SwiftGuestPoolSpec   `json:"spec"`
	Status            SwiftGuestPoolStatus `json:"status,omitempty"`
}

// SwiftGuestPoolSpec defines the desired state of a SwiftGuestPool.
// +kubebuilder:validation:XValidation:rule="!has(self.template.spec.rootPVCRef)",message="rootPVCRef cannot be used in a SwiftGuestPool template: every replica would boot from the same disk"
type SwiftGuestPoolSpec struct {
	// Replicas is the desired number of SwiftGuest replicas.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	Replicas int32 `json:"replicas"`

	// Template describes the SwiftGuest to create for each replica.
	Template SwiftGuestTemplateSpec `json:"template"`

	// UpdateStrategy controls how VMs are replaced when the template changes.
	// +optional
	UpdateStrategy *UpdateStrategy `json:"updateStrategy,omitempty"`

	// SpreadPolicy is a shorthand for topology spread.
	// "Spread" adds a hostname-based topology constraint to each replica.
	// "Pack" (default) adds no constraints.
	// TopologySpreadConstraints takes precedence if both are set.
	// +kubebuilder:validation:Enum=Pack;Spread
	// +kubebuilder:default=Pack
	// +optional
	SpreadPolicy string `json:"spreadPolicy,omitempty"`

	// TopologySpreadConstraints specifies how to spread replicas across topology domains.
	// Applied to each SwiftGuest created by the pool. Takes precedence over SpreadPolicy.
	// +optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// VolumeClaimTemplates defines PVCs to create per replica.
	// Each replica gets its own PVC named <template-name>-<pool-name>-<index>.
	// PVCs survive VM replacement and are deleted when the pool is deleted.
	// +optional
	VolumeClaimTemplates []PersistentVolumeClaimTemplate `json:"volumeClaimTemplates,omitempty"`

	// Service, when set, exposes ONE load-balanced Service across all replicas
	// (service exposure §6). The controller mints a selector Service on the
	// pool label and injects spec.service.ports into every replica's
	// spec.network.ports (nat binding, no per-replica Service), so each
	// replica installs the in-pod DNAT podIP:port -> vmIP:targetPort and a
	// readiness probe on the first TCP port. Kubernetes endpoint management
	// then load-balances across the replica pods, and an endpoint becomes
	// Ready only once the in-guest service answers — honest readiness, no
	// EndpointSlice bookkeeping in the controller. The pool's existing scale
	// subresource is the HPA seam: scaling the pool grows/shrinks the backend
	// set automatically. Requires the template's primary binding to be nat
	// (the default); a bridge-bound template is rejected at admission.
	// +optional
	Service *PoolServiceSpec `json:"service,omitempty"`
}

// PoolServiceSpec describes the load-balanced Service fronting a pool's replicas.
type PoolServiceSpec struct {
	// Ports are the service ports load-balanced across replicas. Each port is
	// injected into every replica's spec.network.ports (Expose is ignored here —
	// the pool's Type governs the single Service). Name is REQUIRED when more
	// than one port is declared.
	// +kubebuilder:validation:MinItems=1
	Ports []GuestPort `json:"ports"`

	// Type is the Service type. ClusterIP (default) load-balances inside the
	// cluster; NodePort and LoadBalancer additionally publish externally.
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +kubebuilder:default=ClusterIP
	// +optional
	Type string `json:"type,omitempty"`

	// Headless makes the Service headless (clusterIP: None): DNS returns one
	// A record per ready replica pod instead of a single virtual IP. Use for
	// client-side load balancing or sharded workloads (e.g. per-shard
	// inference). Mutually exclusive with NodePort/LoadBalancer Type.
	// +optional
	Headless bool `json:"headless,omitempty"`

	// Annotations are copied onto the load-balanced Service. The ecosystem seam
	// (same as SwiftGuest.spec.network.serviceAnnotations): MetalLB address-pool,
	// Tailscale (tailscale.com/expose), cloud LB tuning, external-dns, etc. The
	// pool Service is a normal Service, so the whole north-south stack composes.
	// See docs/networking/ecosystem-integrations.md.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// LoadBalancerClass selects a specific load-balancer implementation for a
	// Type=LoadBalancer pool Service (e.g. "tailscale", "metallb.universe.tf/metallb").
	// Only meaningful with Type=LoadBalancer; the apiserver rejects it otherwise.
	// +optional
	LoadBalancerClass *string `json:"loadBalancerClass,omitempty"`
}

// UpdateStrategy controls how VMs are replaced during template changes.
type UpdateStrategy struct {
	// Type of update strategy: RollingUpdate or Recreate.
	// +kubebuilder:validation:Enum=RollingUpdate;Recreate
	// +kubebuilder:default=RollingUpdate
	Type string `json:"type,omitempty"`

	// RollingUpdate configuration. Only used when type=RollingUpdate.
	// +optional
	RollingUpdate *RollingUpdateConfig `json:"rollingUpdate,omitempty"`
}

// RollingUpdateConfig controls the pace of rolling updates.
// +kubebuilder:validation:XValidation:rule="self.maxUnavailable > 0 || self.maxSurge > 0",message="maxUnavailable and maxSurge cannot both be 0: no replica could ever be replaced"
type RollingUpdateConfig struct {
	// MaxUnavailable is the max number of VMs that can be unavailable during update.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	MaxUnavailable int32 `json:"maxUnavailable"`

	// MaxSurge is the max number of VMs above desired count during update.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	MaxSurge int32 `json:"maxSurge"`
}

// PersistentVolumeClaimTemplate describes a PVC to create per replica.
type PersistentVolumeClaimTemplate struct {
	// Metadata for the PVC. Name is required and used as a prefix in the PVC name:
	// <metadata.name>-<pool-name>-<index>.
	Metadata PoolObjectMeta `json:"metadata"`

	// Spec is the PVC spec.
	Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// SwiftGuestTemplateSpec describes the SwiftGuest that will be created per replica.
type SwiftGuestTemplateSpec struct {
	// Metadata to apply to each SwiftGuest (labels, annotations).
	// The controller adds pool-management labels in addition to these.
	// +optional
	Metadata PoolObjectMeta `json:"metadata,omitempty"`

	// Spec is the SwiftGuestSpec for each replica.
	Spec SwiftGuestSpec `json:"spec"`
}

// PoolObjectMeta contains metadata fields applied to each SwiftGuest.
// Subset of metav1.ObjectMeta -- only labels and annotations.
type PoolObjectMeta struct {
	// Name is used as a prefix for generated resource names (PVCs).
	// +optional
	Name string `json:"name,omitempty"`

	// Labels to apply to each SwiftGuest.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations to apply to each SwiftGuest.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// SwiftGuestPoolStatus defines the observed state of SwiftGuestPool.
type SwiftGuestPoolStatus struct {
	// Replicas is the total number of SwiftGuests owned by this pool.
	Replicas int32 `json:"replicas,omitempty"`

	// ReadyReplicas is the number of SwiftGuests with phase=Running and GuestRunning=True.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// AvailableReplicas is the number of available replicas (same as readyReplicas).
	AvailableReplicas int32 `json:"availableReplicas,omitempty"`

	// FailedReplicas is the number of SwiftGuests with phase=Failed.
	FailedReplicas int32 `json:"failedReplicas,omitempty"`

	// UpdatedReplicas is the number of SwiftGuests matching the current template hash.
	UpdatedReplicas int32 `json:"updatedReplicas,omitempty"`

	// CurrentTemplateHash is the hash of the current template spec.
	CurrentTemplateHash string `json:"currentTemplateHash,omitempty"`

	// ServiceRef is the name of the load-balanced Service the controller mints
	// when spec.service is set (empty otherwise). See service exposure §6.
	// +optional
	ServiceRef string `json:"serviceRef,omitempty"`

	// Conditions represent the latest observations of the pool's state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Condition types for SwiftGuestPool.
const (
	PoolConditionAvailable   = "Available"
	PoolConditionProgressing = "Progressing"
	PoolConditionUpdated     = "Updated"
	// PoolConditionServiceReady is True when spec.service is set and its
	// load-balanced Service exists with at least one ready endpoint.
	PoolConditionServiceReady = "ServiceReady"
)

// Update strategy types.
const (
	UpdateStrategyRollingUpdate = "RollingUpdate"
	UpdateStrategyRecreate      = "Recreate"
)

// Spread policy types.
const (
	SpreadPolicyPack   = "Pack"
	SpreadPolicySpread = "Spread"
)

// Pool label and annotation keys set by the controller.
const (
	LabelPoolName          = "swift.kubeswift.io/pool"
	LabelPoolIndex         = "swift.kubeswift.io/pool-index"
	AnnotationTemplateHash = "swift.kubeswift.io/template-hash"
	// AnnotationReplacementAttempt counts the replacements of a replica's index
	// that each failed soon after being created. It sets how long the pool waits
	// before replacing this replica if it fails too. Absent means zero.
	AnnotationReplacementAttempt = "swift.kubeswift.io/replacement-attempt"
)

// SwiftGuestPoolList contains a list of SwiftGuestPool.
// +kubebuilder:object:root=true
type SwiftGuestPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwiftGuestPool `json:"items"`
}
