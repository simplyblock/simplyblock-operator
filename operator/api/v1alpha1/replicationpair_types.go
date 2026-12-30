// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ReplicationPairSpec defines the source and target clusters for a replication relationship.
// +kubebuilder:validation:XValidation:rule="has(oldSelf.targetPoolUUID) == has(self.targetPoolUUID)",message="targetPoolUUID is fixed when the pair is created"
type ReplicationPairSpec struct {
	// SourceCluster is the name of the local StorageCluster (the replication source).
	// It cannot change once set.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	SourceCluster string `json:"sourceCluster"`

	// TargetCluster is the name or UUID of the remote cluster (the replication target).
	// Immutable after creation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetCluster is immutable"
	TargetCluster string `json:"targetCluster"`

	// Peer names the control plane that manages TargetCluster when it is not
	// this site's own: each site runs its own control plane and the two share no
	// database (the control-plane split). The backend target is then created with
	// the peer's endpoint and credential, and the CSI driver gets an entry for
	// TargetCluster through the peer, so a volume handle naming it resolves.
	// Unset: TargetCluster is in this site's control plane, as before.
	// +optional
	Peer *ReplicationPeer `json:"peer,omitempty"`

	// TargetPoolUUID is the backend UUID of the pool in TargetCluster that the
	// copies land in. Pairs toward the same target cluster with different
	// pools each get their own backend target, so each tenant's copies stay
	// in its own pool. A UUID rather than a name, because a peer control
	// plane's pools cannot be looked up by name from this site.
	// Unset: the target cluster chooses, normally its first active pool.
	// It is fixed when the pair is created: it cannot be set, changed, or
	// removed afterward.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// +optional
	// +k8s:immutable
	TargetPoolUUID string `json:"targetPoolUUID,omitempty"`
}

// ReplicationPeer is the control plane that manages a pair's target cluster.
type ReplicationPeer struct {
	// Endpoint is the root URL of the peer control plane's API, e.g.
	// http://10.70.3.21:15000.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^https?://`
	Endpoint string `json:"endpoint"`

	// CredentialsSecretRef names a Secret in the pair's namespace. Its key
	// "secret" holds the bearer credential the peer accepts for TargetCluster;
	// its optional key "ca.crt" holds the PEM bundle that signs the peer's
	// certificate (without it, the system trust store).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	CredentialsSecretRef string `json:"credentialsSecretRef"`
}

// ReplicationPairStatus holds the observed state of a ReplicationPair.
type ReplicationPairStatus struct {
	// Ready is true when the backend ReplicationTarget has been created and is available.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// BackendTargetID is the UUID of the backend ReplicationTarget resource.
	// +optional
	BackendTargetID string `json:"backendTargetID,omitempty"`

	// Message provides a human-readable description of the current state.
	// +optional
	Message string `json:"message,omitempty"`

	// Conditions holds standard Kubernetes condition types.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ActiveOpsRef is the name of the ReplicationOps currently holding the
	// target-scope lock on this pair. Only one scope=target ReplicationOps may
	// be active per pair at a time.
	// +optional
	ActiveOpsRef string `json:"activeOpsRef,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=relpair
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=".spec.sourceCluster"
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=".spec.targetCluster"
// +kubebuilder:printcolumn:name="Ready",type=boolean,JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// ReplicationPair defines the source and target clusters for a replication relationship.
// It is reusable configuration — multiple ReplicationPolicies may reference the same pair
// to replicate volumes between the same two clusters with different schedules or retention.
// The operator ensures the corresponding backend ReplicationTarget exists and stores its ID
// in status.backendTargetID for use by ReplicationPolicy resources.
type ReplicationPair struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ReplicationPairSpec   `json:"spec,omitempty"`
	Status ReplicationPairStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ReplicationPairList contains a list of ReplicationPair.
type ReplicationPairList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReplicationPair `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ReplicationPair{}, &ReplicationPairList{})
}
