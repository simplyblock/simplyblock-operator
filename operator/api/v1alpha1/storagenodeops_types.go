/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StorageNodeOpsPhase is the lifecycle phase of a StorageNodeOps.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type StorageNodeOpsPhase string

const (
	StorageNodeOpsPhasePending   StorageNodeOpsPhase = "Pending"
	StorageNodeOpsPhaseRunning   StorageNodeOpsPhase = "Running"
	StorageNodeOpsPhaseSucceeded StorageNodeOpsPhase = "Succeeded"
	StorageNodeOpsPhaseFailed    StorageNodeOpsPhase = "Failed"
)

// StorageNodeOpsSubPhase is the active sub-phase during a running op: the drain
// steps when action=remove, and the Preparing → Migrating → Promoting steps when
// action=migrate.
// +kubebuilder:validation:Enum=Validating;Suspending;ShuttingDown;MigratingDevices;Migrating;Verifying;Reshuffling;Removing;Preparing;Restarting;Promoting
type StorageNodeOpsSubPhase string

const (
	StorageNodeOpsSubPhaseValidating StorageNodeOpsSubPhase = "Validating"
	StorageNodeOpsSubPhaseSuspending StorageNodeOpsSubPhase = "Suspending"
	// StorageNodeOpsSubPhaseShuttingDown stops the node before anything is
	// moved off it, which is the first thing a removal does on either path.
	//
	// Suspending only excluded the node from new volume placement and left it
	// serving, so a drain and a `sbctl sn remove` reached the migration steps
	// with the node in opposite states. Every check asking "can this node still
	// answer?" was then right for one path and wrong for the other -- a class of
	// bug found repeatedly, one live cluster at a time. With the node down on
	// both paths, its volumes are served by their replicas for the whole drain
	// and the migration steps mean one thing.
	StorageNodeOpsSubPhaseShuttingDown StorageNodeOpsSubPhase = "ShuttingDown"
	// StorageNodeOpsSubPhaseMigratingDevices marks the pre-removal step: the
	// node's devices are failed and their data rebuilt onto peers, before any
	// lvol leaves the node.
	//
	// It is a phase of its own because until now this work happened inside the
	// control plane's node delete, where it had no status, no events and no
	// progress: an operator watching a removal saw "Removing" for as long as it
	// took. The volumes still hosted here are served from their replicas while
	// it runs, which is measurably slower, so the phase reports how far along it
	// is rather than leaving that degradation unexplained.
	StorageNodeOpsSubPhaseMigratingDevices StorageNodeOpsSubPhase = "MigratingDevices"
	StorageNodeOpsSubPhaseMigrating        StorageNodeOpsSubPhase = "Migrating"
	StorageNodeOpsSubPhaseVerifying        StorageNodeOpsSubPhase = "Verifying"
	// StorageNodeOpsSubPhaseReshuffling is retained only so a CR that is
	// mid-flight across an upgrade can leave it; nothing enters it any more.
	//
	// Reallocating this node's replica roles was briefly its own drain phase,
	// calling the control plane's phase 3b on its own. That step has a
	// precondition the drain could not meet: the removal frees the departing
	// node's own replica slots in phase 3a first, and 3b relies on those slots
	// to have somewhere to move into. Run without 3a on a cluster whose replica
	// slots are all occupied, it found no free slot, walked the ring of
	// occupants and refused on a cycle -- forever, since the step retried for
	// four hours (2026-09-26, a 7-node FTT2 cluster).
	//
	// Reallocation belongs to the removal, which owns that ordering. Removing
	// issues the DELETE and the control plane does 3a, then 3b, as it always
	// did.
	StorageNodeOpsSubPhaseReshuffling StorageNodeOpsSubPhase = "Reshuffling"
	StorageNodeOpsSubPhaseRemoving    StorageNodeOpsSubPhase = "Removing"
	// StorageNodeOpsSubPhasePreparing marks that a migrate op is preparing the
	// target worker: cloning per-node config, labeling it into the storage
	// plane, and waiting until its storage-node-api pod is Ready and its per-pod
	// DNS name is published in the EndpointSlice — the precondition for the
	// control-plane restart to resolve node_address.
	StorageNodeOpsSubPhasePreparing StorageNodeOpsSubPhase = "Preparing"
	// StorageNodeOpsSubPhaseRestarting marks that a migrate op has issued the
	// control-plane restart and confirmed the node entered in_restart; it is
	// now waiting for the node to come back online on the target host. The
	// restart is asynchronous, so the op only advances to Promoting after the
	// node has left online (restart started) and returned to online (restart
	// finished) — issuing /promote earlier races the in-flight restart's node
	// writes and leaves the relocated devices stuck in "new".
	StorageNodeOpsSubPhaseRestarting StorageNodeOpsSubPhase = "Restarting"
	// StorageNodeOpsSubPhasePromoting marks that a migrate op has issued the
	// control-plane /promote for the relocated node (guards against re-promoting).
	StorageNodeOpsSubPhasePromoting StorageNodeOpsSubPhase = "Promoting"
)

// DrainOpsSpec configures the drain workflow for action=remove.
type DrainOpsSpec struct {
	// SystemVolumeFilterRegex is a Go regular expression matched against backend
	// volume names. Matching volumes are treated as system volumes: excluded from
	// drain migration and deleted inline during the Verifying phase.
	// Defaults to "^sb-fio-baseline-.*".
	// +optional
	SystemVolumeFilterRegex *string `json:"systemVolumeFilterRegex,omitempty"`
}

// StorageNodeOpsSpec defines the desired state of a StorageNodeOps.
type StorageNodeOpsSpec struct {
	// StorageNodeRef is the name of the target StorageNode. Immutable.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	StorageNodeRef string `json:"storageNodeRef"`

	// Action is the operation to perform. Immutable.
	// +kubebuilder:validation:Enum=shutdown;restart;suspend;resume;remove;migrate
	// +kubebuilder:validation:Required
	// +k8s:immutable
	Action string `json:"action"`

	// TargetWorkerNode is the Kubernetes worker hostname the storage node is
	// relocated onto. Required (and only used) when action=migrate.
	//
	// A migration is NOT a drain/remove: the storage node keeps its backend UUID
	// and its partition / logical-volume assignments follow it. The operator
	// issues a control-plane restart pointed at the target host's
	// storage-node-api (node_address), waits for the node to come back online
	// there, then /promotes it (starting a rebalance) and re-points the
	// StorageNode's spec.workerNode and the owning StorageNodeSet.workerNodes
	// from the source worker to this one. No fresh storage node is provisioned
	// and no VolumeMigration CRs are created. Immutable.
	// +optional
	// +k8s:immutable
	TargetWorkerNode string `json:"targetWorkerNode,omitempty"`

	// Force enables forced execution where the backend supports it.
	// +optional
	Force *bool `json:"force,omitempty"`

	// ReattachVolume reattaches volumes during the node restart.
	// Applicable when action=restart or action=migrate.
	// +optional
	ReattachVolume *bool `json:"reattachVolume,omitempty"`

	// WipeCorruptJM lets the restart wipe the node's journal (JM) if it cannot
	// be loaded, and resync it from the other nodes. A restart never wipes the
	// journal unless this is set, and the control plane still refuses unless
	// every journal on the device has an online copy on another node. The wipe
	// cannot be undone. Only applicable when action=restart.
	// +optional
	WipeCorruptJM bool `json:"wipeCorruptJM,omitempty"`

	// NewSsdPcie lists additional NVMe PCIe addresses to bind on the target host
	// during a migration. Passed through to the control-plane restart as
	// new_ssd_pcie. Only applicable when action=migrate.
	// +optional
	NewSsdPcie []string `json:"newSsdPcie,omitempty"`

	// Drain configures the drain workflow. Only applicable when action=remove.
	// +optional
	Drain *DrainOpsSpec `json:"drain,omitempty"`
}

// VolumeDrainTargets is the set of migration targets already exhausted for one
// volume during a drain. Keyed by PV name because that is what the drain builds
// its VolumeMigration CRs from, so the key survives a control-plane restart and
// matches the CR that failed.
type VolumeDrainTargets struct {
	// PVName is the PersistentVolume whose migration these targets failed for.
	PVName string `json:"pvName"`

	// Targets are storage node UUIDs that have already failed for this volume
	// and must not be chosen again for it.
	// +optional
	Targets []string `json:"targets,omitempty"`

	// Failures counts consecutive failures for this volume that could not be
	// blamed on the target -- a consumer pod that is down, an unresolvable PV, a
	// busy cluster. Such a failure must not burn the target, or one dead client
	// exhausts every candidate; but it must not be retried for ever either, or
	// the drain recreates the same migration against the same node until someone
	// notices. The count bounds the second case: past MaxUnattributedFailures the
	// target is abandoned anyway, on the grounds that something here is not
	// working even if it cannot be pinned on the node.
	//
	// Reset whenever a target is burned, so the next candidate starts fresh.
	// +optional
	Failures int `json:"failures,omitempty"`

	// FailingTarget is the target the Failures count refers to. Unattributed
	// failures are only comparable against one node: ten failures spread over
	// three candidates say nothing about the third, but a count kept per volume
	// alone would have burnt it. The count restarts whenever the failing
	// migration's target differs from this one.
	// +optional
	FailingTarget string `json:"failingTarget,omitempty"`

	// CountedFailure is the UID of the last failed VolumeMigration counted for
	// this volume. A failed CR stays until the drain deletes it, and the
	// reconcile that counts it can end before the delete lands -- the status
	// write failed, the delete failed, the operator restarted -- so the next
	// pass observes the same failure again. Recording which CR was counted
	// makes each failure count once. A recreated CR has a new UID.
	// +optional
	CountedFailure string `json:"countedFailure,omitempty"`
}

// StorageNodeOpsStatus holds the observed state of a StorageNodeOps.
type StorageNodeOpsStatus struct {
	// Phase is the high-level lifecycle phase.
	// +optional
	Phase StorageNodeOpsPhase `json:"phase,omitempty"`

	// SubPhase tracks the active drain step when action=remove and phase=Running.
	// +optional
	SubPhase StorageNodeOpsSubPhase `json:"subPhase,omitempty"`

	// Message is a human-readable description of the current state or failure reason.
	// +optional
	Message string `json:"message,omitempty"`

	// VolumesMigrated is the count of volumes successfully migrated (drain only).
	// +optional
	VolumesMigrated int `json:"volumesMigrated,omitempty"`

	// VolumesPending is the count of volumes awaiting migration (drain only).
	// +optional
	VolumesPending int `json:"volumesPending,omitempty"`

	// Triggered indicates the backend action POST has been sent (the once-only
	// latch of the step that starts with a POST and then polls -- ShuttingDown
	// for a removal, and the suspend/restart actions -- so a reconcile that
	// runs again does not POST again).
	// +optional
	Triggered bool `json:"triggered,omitempty"`

	// DevicesMigrated and DevicesTotal report the pre-removal device rebuild,
	// so the wait has a number attached to it rather than being a silent
	// several-minute pause in MigratingDevices.
	// +optional
	DevicesMigrated int `json:"devicesMigrated,omitempty"`
	// +optional
	DevicesTotal int `json:"devicesTotal,omitempty"`

	// DevicesTriggered is the once-only latch for the device rebuild, which
	// starts with a POST and is then polled, matching what Triggered does for
	// ShuttingDown. Its own field rather than a shared one so a later step
	// cannot inherit an earlier step's "already sent".
	// +optional
	DevicesTriggered bool `json:"devicesTriggered,omitempty"`
	// ReshuffleTriggered is retained so an upgrade does not drop the field from
	// a CR that still carries it. Nothing reads or writes it: see
	// StorageNodeOpsSubPhaseReshuffling.
	// +optional
	ReshuffleTriggered bool `json:"reshuffleTriggered,omitempty"`
	// RemoveTriggered latches that the node DELETE was accepted. The DELETE
	// queues the removal rather than performing it, so Removing sends it once
	// and then follows the node to removed / removed_failed. Its own latch
	// because the status the drain hands the node over in (migrating_lvols)
	// is also one a running removal reads as, so the status alone cannot say
	// whether the DELETE has been sent.
	// +optional
	RemoveTriggered bool `json:"removeTriggered,omitempty"`

	// DrainTargetsTried records, per volume, the migration targets that have
	// already failed for it.
	//
	// Without it a retry is not a retry: the target is re-picked from the same
	// ordered candidate list with no memory, so a volume whose migration fails
	// on one node is handed straight back to that node. With a single volume
	// the pick is the first candidate every time, which is a loop rather than
	// an escalation. Recording the failure lets the next attempt move on, and
	// lets the drain say "every target has been tried" instead of retrying for
	// ever.
	// +optional
	DrainTargetsTried []VolumeDrainTargets `json:"drainTargetsTried,omitempty"`

	// StartedAt is when the operation began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when the operation finished (successfully or not).
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=snops
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".spec.storageNodeRef"
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="SubPhase",type=string,JSONPath=".status.subPhase"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageNodeOps is a one-shot operational CR targeting a single StorageNode.
// Analogous to a Kubernetes Job — it drives an action (shutdown, restart, suspend,
// resume, remove/drain) to completion and records the result. Only one
// StorageNodeOps can be active per StorageNode at a time.
type StorageNodeOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageNodeOpsSpec   `json:"spec,omitempty"`
	Status StorageNodeOpsStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// StorageNodeOpsList contains a list of StorageNodeOps.
type StorageNodeOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageNodeOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StorageNodeOps{}, &StorageNodeOpsList{})
}
