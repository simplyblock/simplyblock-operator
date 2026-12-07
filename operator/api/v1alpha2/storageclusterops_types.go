// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// StorageClusterOps in the shape design-storagecluster.md Appendix B
// specifies: one operation performed against one StorageCluster, which runs to
// a terminal phase and stays afterward as the record of what was done.
//
// The version that shipped first carried only the property renames of
// design-property-renames.md §2.1, §2.2, and §2.5. What this adds is the rest
// of §5 and §7: a status.step holding a declared state machine's snapshot, an
// Aborted phase and the spec.abort that reaches it, the CancelTask action, and
// a rolling-restart status re-shaped from two draining lists into one immutable
// list and an index into it.
//
// Two fields go with that, and their absence is the point (§6.2).
// status.triggered and status.rollingRestart.phaseTriggered each answered
// "has this step's call already fired," and the persisted step answers it
// instead: every step's completion condition is a predicate over current state
// rather than an observation of a transition, and every call is skipped when
// its target is already at or past what the call would produce. A step recorded
// without its side effect having fired is therefore indistinguishable from one
// whose did, and safe.

package v1alpha2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/statemachine"
)

// StorageClusterOpsPhase is the operation's own progress. Aborted is terminal
// and distinct from Failed, because a canceled operation did not go wrong.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Aborted
type StorageClusterOpsPhase string

const (
	// StorageClusterOpsPhasePending: the operation holds no lock and has
	// issued nothing. It is both where an operation starts and where it waits
	// behind another one's lock.
	StorageClusterOpsPhasePending StorageClusterOpsPhase = "Pending"

	// StorageClusterOpsPhaseRunning: the operation holds the lock and its
	// first side effect may have been issued.
	StorageClusterOpsPhaseRunning StorageClusterOpsPhase = "Running"

	StorageClusterOpsPhaseSucceeded StorageClusterOpsPhase = "Succeeded"
	StorageClusterOpsPhaseFailed    StorageClusterOpsPhase = "Failed"

	// StorageClusterOpsPhaseAborted: the operation was called off. A rolling
	// restart holding on a degraded cluster is the one operation an
	// administrator has a reason to stop, and stopping it is not a failure.
	StorageClusterOpsPhaseAborted StorageClusterOpsPhase = "Aborted"
)

// StorageClusterOpsAction is the operation a StorageClusterOps performs. The
// values are PascalCase, as every enum in the group is; v1alpha1 spelled them
// lowercase and hyphenated, and the conversion maps between the two.
// +kubebuilder:validation:Enum=Activate;Expand;Shutdown;Start;Restart;RollingRestart;CancelTask;GrowDevices;SwitchWriteProtection
type StorageClusterOpsAction string

const (
	StorageClusterOpsActionActivate       StorageClusterOpsAction = "Activate"
	StorageClusterOpsActionExpand         StorageClusterOpsAction = "Expand"
	StorageClusterOpsActionShutdown       StorageClusterOpsAction = "Shutdown"
	StorageClusterOpsActionStart          StorageClusterOpsAction = "Start"
	StorageClusterOpsActionRestart        StorageClusterOpsAction = "Restart"
	StorageClusterOpsActionRollingRestart StorageClusterOpsAction = "RollingRestart"

	// StorageClusterOpsActionCancelTask is the one action whose target is
	// inside the cluster: it names a task of the cluster's status.tasks by its
	// control-plane ID.
	StorageClusterOpsActionCancelTask StorageClusterOpsAction = "CancelTask"

	// StorageClusterOpsActionGrowDevices grows every Linux block device (lblk)
	// of the cluster online by the same factor, after the LUNs were grown on
	// the storage array: the smallest growth of any of their block devices.
	// Device weights and data placement never change, so the part of a LUN
	// that grew by more stays unused (status.deviceGrowth.devices). If one
	// block device did not grow, nothing grows. A block device that shrank,
	// or a device that is not online, fails the operation without growing
	// anything; a shrink also raises the control plane's device_shrunk alert.
	StorageClusterOpsActionGrowDevices StorageClusterOpsAction = "GrowDevices"

	// StorageClusterOpsActionSwitchWriteProtection moves the cluster's
	// distribs from v1 to v2 write protection. The control plane switches every
	// online node at runtime and stores v2 for the others, so nothing restarts.
	StorageClusterOpsActionSwitchWriteProtection StorageClusterOpsAction = "SwitchWriteProtection"
)

// StorageClusterOpsStep is one step of a running cluster operation. The enum is
// the union of every action's steps; which steps belong to which action is
// declared by the graph rather than by this type.
// +kubebuilder:validation:Enum=Requesting;Awaiting;ShuttingDown;Starting;CheckingPeers;ShuttingDownNode;RefreshingPod;AwaitingPod;RestartingNode;Rebalancing;Switching;Completed
type StorageClusterOpsStep string

const (
	// Activate, Expand, Shutdown, Start, and CancelTask.
	StorageClusterOpsStepRequesting StorageClusterOpsStep = "Requesting"
	StorageClusterOpsStepAwaiting   StorageClusterOpsStep = "Awaiting"

	// Restart.
	StorageClusterOpsStepShuttingDown StorageClusterOpsStep = "ShuttingDown"
	StorageClusterOpsStepStarting     StorageClusterOpsStep = "Starting"

	// RollingRestart, one machine lifetime per node.
	StorageClusterOpsStepCheckingPeers    StorageClusterOpsStep = "CheckingPeers"
	StorageClusterOpsStepShuttingDownNode StorageClusterOpsStep = "ShuttingDownNode"
	StorageClusterOpsStepRefreshingPod    StorageClusterOpsStep = "RefreshingPod"
	StorageClusterOpsStepAwaitingPod      StorageClusterOpsStep = "AwaitingPod"
	StorageClusterOpsStepRestartingNode   StorageClusterOpsStep = "RestartingNode"
	StorageClusterOpsStepRebalancing      StorageClusterOpsStep = "Rebalancing"

	// SwitchWriteProtection: the switch call, and the wait for the cluster to
	// report V2. It follows CheckingPeers.
	StorageClusterOpsStepSwitching StorageClusterOpsStep = "Switching"
	// StorageClusterOpsStepCompleted is the terminal step of an operation that succeeded.
	StorageClusterOpsStepCompleted StorageClusterOpsStep = "Completed"
)

// RollingRestartSpec parameterizes the RollingRestart action.
type RollingRestartSpec struct {
	// RefreshSNodeAPI restarts each node's storage-node DaemonSet pod between
	// its shutdown and its restart, so the latest image is running when the
	// node returns.
	// +optional
	RefreshSNodeAPI bool `json:"refreshSNodeAPI,omitempty"`

	// Selection decides which nodes the walk restarts. All restarts every node
	// that is not leaving the cluster. OutOfDate restarts only the nodes whose
	// running images differ from their desired images, so a rerun continues
	// where a stopped walk ended. Every restart carries the node's desired
	// images whatever the selection.
	// +kubebuilder:validation:Enum=All;OutOfDate
	// +kubebuilder:default=All
	// +optional
	Selection RollingRestartSelection `json:"selection,omitempty"`
}

// RollingRestartSelection decides which nodes a rolling restart walks.
// +kubebuilder:validation:Enum=All;OutOfDate
type RollingRestartSelection string

const (
	// RollingRestartSelectionAll restarts every node not leaving the cluster.
	RollingRestartSelectionAll RollingRestartSelection = "All"
	// RollingRestartSelectionOutOfDate restarts only the nodes whose running
	// images differ from their desired images.
	RollingRestartSelectionOutOfDate RollingRestartSelection = "OutOfDate"
)

// CancelTaskSpec parameterizes the CancelTask action.
type CancelTaskSpec struct {
	// TaskID names the entry of StorageCluster.status.tasks to cancel, by the
	// control plane's identifier for it rather than by its position in the
	// list.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	TaskID string `json:"taskID"`
}

// StorageClusterOpsSpec is one operation to perform against one StorageCluster.
// +kubebuilder:validation:XValidation:rule="has(self.rollingRestart) == has(oldSelf.rollingRestart) && (!has(self.rollingRestart) || self.rollingRestart == oldSelf.rollingRestart)",message="spec.rollingRestart is immutable: each node's step re-reads it, so a change mid-walk restarts the remaining nodes under other parameters than the first"
// +kubebuilder:validation:XValidation:rule="has(self.cancelTask) == has(oldSelf.cancelTask) && (!has(self.cancelTask) || self.cancelTask == oldSelf.cancelTask)",message="spec.cancelTask is immutable: Awaiting reads the task it cancels on every pass, so removing or replacing the block mid-operation waits on no task or on another"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.abort) || !oldSelf.abort || (has(self.abort) && self.abort)",message="spec.abort cannot be withdrawn: the operation may already be unwinding, and resuming it would run the forward steps against a partly undone operation"
type StorageClusterOpsSpec struct {
	// ClusterRef names the StorageCluster this operation acts on. The operation
	// never owns its target, because deleting the record of an operation must
	// not delete the cluster it operated on.
	//
	// Bounded at what a StorageCluster name may be, since a longer value names
	// nothing that can exist.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Required
	// +k8s:immutable
	ClusterRef string `json:"clusterRef"`

	// Action is the operation to perform.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	Action StorageClusterOpsAction `json:"action"`

	// Abort asks a running operation to stop at its next step and unwind.
	// Whether an abort is expressible from the current step is declared by that
	// action's graph rather than checked here.
	// Setting it is final: an unwind withdrawn midway would resume the forward
	// steps against a partly undone operation, so it cannot be withdrawn.
	// +optional
	Abort bool `json:"abort,omitempty"`

	// CancelTask parameterizes action CancelTask and is ignored by the others.
	// +optional
	CancelTask *CancelTaskSpec `json:"cancelTask,omitempty"`

	// RollingRestart parameterizes action RollingRestart and is ignored by the
	// others.
	// +optional
	RollingRestart *RollingRestartSpec `json:"rollingRestart,omitempty"`
}

// ClusterDeviceGrowthStatus is what one GrowDevices did to the devices of a
// cluster.
type ClusterDeviceGrowthStatus struct {
	// Grown reports whether the devices grew. Nothing grows unless every data
	// device can grow by the same factor; Reason says why not.
	Grown bool `json:"grown"`

	// Factor is the growth factor applied to every data device, as a decimal
	// string ("1.5"), or "1" when nothing grew.
	Factor string `json:"factor"`

	// Reason says why nothing grew.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Devices lists every data device with its new size and the part of its
	// block device that stays unused.
	// +optional
	Devices []DeviceGrowthStatus `json:"devices,omitempty"`

	// UnusedBytes is the sum of the devices' unused capacity.
	// +optional
	UnusedBytes int64 `json:"unusedBytes,omitempty"`

	// Errors maps the control-plane ID of each device that stopped the growth
	// to the reason.
	// +optional
	Errors map[string]string `json:"errors,omitempty"`

	// Shrunk lists the control-plane IDs of the devices whose block device is
	// smaller than the device. Shrinking is not supported; restore the LUN.
	// +optional
	Shrunk []string `json:"shrunk,omitempty"`
}

// DeviceGrowthStatus is one data device after a GrowDevices.
type DeviceGrowthStatus struct {
	// DeviceID is the control-plane ID of the device.
	DeviceID string `json:"deviceID"`

	// Size is the device's size in bytes after the growth.
	Size int64 `json:"size"`

	// UnusedBytes is the part of the device's block device beyond Size: grown
	// on the storage array by more than the cluster-wide factor.
	// +optional
	UnusedBytes int64 `json:"unusedBytes,omitempty"`
}

// RollingRestartStatus is the walk's position over the cluster's nodes. Where
// the machine has got to within the batch of nodes currently being restarted
// is status.step, and neither field is complete without the other.
type RollingRestartStatus struct {
	// Nodes is the ordered list of storage node UUIDs this action covers,
	// written once when the walk starts and not modified afterward, so a node
	// added mid-walk is not restarted and one removed mid-walk is skipped when
	// the walk reaches it. The nodes of one failure domain are listed next to
	// each other.
	// +optional
	Nodes []string `json:"nodes,omitempty"`

	// NodeIndex is the position in Nodes of the first node of the batch being
	// restarted. Advancing the walk moves it past the batch, and the walk is
	// complete when it reaches len(Nodes).
	//
	// No omitempty: zero is a valid index, and a field that disappears at zero
	// makes "the first node" and "unset" the same wire value.
	// +kubebuilder:validation:Minimum=0
	NodeIndex int32 `json:"nodeIndex"`

	// BatchSize is how many nodes, starting at NodeIndex, are being restarted
	// together. It is more than one only when the cluster is in failure-domain
	// mode and its failure domains, less status.maxFaultTolerance of the
	// StorageCluster, are at least as many as a stripe has chunks, where
	// a whole failure domain may be down at once: the batch is then the nodes
	// of one failure domain, which Nodes lists next to each other. Advancing
	// the walk moves NodeIndex past the batch and writes the next one's size
	// in the same write. Zero is an object written before the field existed
	// and reads as one.
	// +kubebuilder:validation:Minimum=0
	// +optional
	BatchSize int32 `json:"batchSize,omitempty"`

	// Calls are the control-plane calls made for the batch's nodes in the
	// current step, each trusted to be in flight until its lease runs out. A
	// batch makes one call per node in a step, so status.step.claim, which
	// holds one claim for the step, cannot say which of them were made.
	// +listType=map
	// +listMapKey=node
	// +optional
	Calls []RollingRestartCall `json:"calls,omitempty"`

	// Skipped are the nodes of Nodes the walk passed over without restarting
	// them, in walk order: a node the control plane stopped listing, or one
	// whose removal started after the walk was planned. A node leaving the
	// cluster belongs to its removal, and the walk sends it nothing.
	// +optional
	Skipped []string `json:"skipped,omitempty"`

	// Current are the nodes an OutOfDate walk passed over because they already
	// ran their desired images when the walk reached them, in walk order.
	// +optional
	Current []string `json:"current,omitempty"`
}

// RollingRestartCall records that a step's control-plane call was made for one
// node of the batch, and until when that call is trusted to still be in flight.
type RollingRestartCall struct {
	// Node is the UUID of the storage node the call was made for.
	// +kubebuilder:validation:Required
	Node string `json:"node"`

	// Step is the step the call belongs to. An entry of an earlier step is
	// spent and is replaced by the next call for its node.
	// +kubebuilder:validation:Required
	Step StorageClusterOpsStep `json:"step"`

	// LeaseUntil is when the call may be made again, which happens only when
	// the node did not move in the meantime.
	// +kubebuilder:validation:Required
	LeaseUntil metav1.Time `json:"leaseUntil"`
}

// StorageClusterOpsStatus is the observed state of one cluster operation.
type StorageClusterOpsStatus struct {
	// Phase is the operation's own progress.
	// +optional
	Phase StorageClusterOpsPhase `json:"phase,omitempty"`

	// Step is the position of the running action's state machine. The value is
	// one of the steps the running action declares.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Requesting','Awaiting','ShuttingDown','Starting','CheckingPeers','ShuttingDownNode','RefreshingPod','AwaitingPod','RestartingNode','Rebalancing','Switching','Completed']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the operation moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// RollingRestart is the walk's position, set only for action
	// RollingRestart.
	// +optional
	RollingRestart *RollingRestartStatus `json:"rollingRestart,omitempty"`

	// DeviceGrowth is what a GrowDevices did, set only for that action.
	// +optional
	DeviceGrowth *ClusterDeviceGrowthStatus `json:"deviceGrowth,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// StartedAt is when the operation acquired its target's lock.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when it reached a terminal phase.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// v1alpha2 is the storage version in the manifests this repository ships, which
// are the ones a fresh install applies. A cluster installed today stores this
// shape from the first write and never converts anything, so the conversion
// webhook is inert there and is not deployed.
//
// An upgrade of an existing cluster is the other path, and it does not take this
// value. The upgrade tool applies these same CRDs with storage held at v1alpha1,
// because a server-side apply overwrites the live storage version and moving it
// before the conversion webhook is serving breaks every write. It flips to
// v1alpha2 with the storage rewrite once the migration has run
// (design-api-upgrade.md §24, design-property-renames.md §3.8).
// +kubebuilder:storageversion
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=scops
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef"
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageClusterOps is a single operation performed against one StorageCluster.
// It runs to a terminal phase and stays afterward as the audit record of what
// was done, to which cluster, with which parameters, and how it ended. Only one
// operation acts on a cluster at a time; a second is admitted, waits at
// Pending, and runs when the lock frees.
type StorageClusterOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageClusterOpsSpec   `json:"spec,omitempty"`
	Status StorageClusterOpsStatus `json:"status,omitempty"`
}

// Hub marks this version as the conversion hub for StorageClusterOps.
func (*StorageClusterOps) Hub() {}

// +kubebuilder:object:root=true

// StorageClusterOpsList contains a list of StorageClusterOps.
type StorageClusterOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageClusterOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StorageClusterOps{}, &StorageClusterOpsList{})
}
