// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The reasons this package emits events under.
//
// They are collected here rather than declared beside the code that raises them
// because a reason is a contract with whoever is reading `kubectl describe`: it
// is what an administrator greps for and what an alert matches on, so it outlives
// the function that happens to raise it today.
//
// Events need a target object and this pairing has two candidates that are both
// right for different things. An event about the node's own lifecycle goes on the
// StorageNode, which is what an administrator looking at a worker has open. An
// event about an operation goes on the StorageNodeOps, which outlives the
// operation as its audit record. An operation's events are mirrored onto its
// target node as well, because the node is where someone investigating a stuck
// cluster starts and the operation's name is not something they know yet.
//
// design-storagenode.md §13.1 is the specification.

package node

const (
	// The node's own lifecycle, raised on the StorageNode.
	//
	// The three holding reasons are the load-bearing ones. A provisioning node
	// waiting for a slot, one waiting for a fault group, and one whose worker
	// does not answer are all correct behavior that looks exactly like a stalled
	// controller, and the event is the only thing that distinguishes them.
	ClusterNotReady      = "ClusterNotReady"
	FailureDomainMissing = "FailureDomainMissing"
	HostUnreachable      = "HostUnreachable"
	AwaitingSlot         = "AwaitingSlot"

	// AwaitingArray is a node of a multi-attach cluster held before its add,
	// because adding it creates its LUN on the cluster's storage array and the
	// array is not registered yet.
	AwaitingArray = "AwaitingArray"

	// WorkerAlreadyAdded is a node asking for its own add after it waited on
	// the add of another node of its worker: one add covers every socket of
	// a worker, so that add was taken to be producing this node too. For a
	// node that replaces a removed one it was not. The event is emitted when
	// the wait ends without a node and no add is in flight, in place of
	// NodeAddGaveUp, because no add of this node's own ever ran. An ordinary
	// socket of a worker being added gets its node from that add and says
	// nothing.
	WorkerAlreadyAdded = "WorkerAlreadyAdded"

	// WorkerAway is the machine this node is being added to being not Ready or
	// cordoned, which is every MachineConfig reboot and every drain.
	WorkerAway = "WorkerAway"

	// WorkerReturned is that machine coming back, and the path being walked
	// again from its first step.
	WorkerReturned = "WorkerReturned"

	// NodeAddGaveUp is the add this node was waiting on leaving the control
	// plane's task window without having produced a node.
	NodeAddGaveUp = "NodeAddGaveUp"

	// NodeAddFailing is the add this node waits on having failed and being retried.
	NodeAddFailing = "NodeAddFailing"

	// NodeAdopted says an existing backend node was taken over rather than
	// added, which is the difference between a migration and a mistake.
	NodeAdopted = "NodeAdopted"

	// NodeOnline says the node came up and is carrying its share, or came back
	// from Degraded, Offline or Failed, which the message names.
	NodeOnline = "NodeOnline"

	// ImageOutOfDate says the node runs images other than its desired ones,
	// so its next restart moves it.
	ImageOutOfDate = "ImageOutOfDate"

	// SpdkCoreAnalyzed says what the core of a crashed SPDK shows: the signal
	// and the faulting thread's top frames, read with gdb by the SPDK launcher
	// as the process ended.
	SpdkCoreAnalyzed = "SpdkCoreAnalyzed"

	// SpdkCoreAnalysisFailed says the core of a crashed SPDK could not be read,
	// and why: too little disk to decompress it, gdb stopped by the pod's
	// delete, or no stack in the core.
	SpdkCoreAnalysisFailed = "SpdkCoreAnalysisFailed"

	// SpdkCoreMissing says a crashed SPDK left no core to read, and why: the
	// host's core_pattern keeps it where the SPDK container cannot read it,
	// or none came. The CoreDumpsNotKept problem says so before any crash.
	SpdkCoreMissing = "SpdkCoreMissing"

	// PodSchedulingFailed says the node's storage pod cannot be placed, which is
	// the one Kubernetes-side failure a node's own status cannot show.
	PodSchedulingFailed = "PodSchedulingFailed"

	// DeprecatedFields says the node sets a field that is removed in the next
	// release. It is raised once, when the Deprecated condition turns True.
	DeprecatedFields = "DeprecatedFields"

	// The storage network reasons, raised on the StorageNode. Each one holds the
	// node in Pending or takes it out of service for a named cause, because the
	// phase alone cannot tell a cluster without Multus from a mistyped
	// definition name.
	NetworkAttachmentUnsupported = "NetworkAttachmentUnsupported"
	NetworkAttachmentNotFound    = "NetworkAttachmentNotFound"
	NetworkAttachmentFailed      = "NetworkAttachmentFailed"
	NetworkAddressPoolExhausted  = "NetworkAddressPoolExhausted"
	NetworkHostCheckUnavailable  = "NetworkHostCheckUnavailable"
	NetworkInterfaceNoAddress    = "NetworkInterfaceNoAddress"
	NetworkAddressMismatch       = "NetworkAddressMismatch"
	DataNetworkHostUnreachable   = "DataNetworkHostUnreachable"
	NetworkAttachmentLost        = "NetworkAttachmentLost"

	// NetworkAttached says every declared network is attached and verified.
	NetworkAttached = "NetworkAttached"

	// The operation reasons, raised on the StorageNodeOps rather than the node.
	//
	// OperationSucceeded is one reason for all seven actions rather than one
	// each: the action is already in spec.action and on a print column, so
	// encoding it in the reason name tells a reader nothing and gives anyone
	// alerting on completion seven reasons to match instead of one.
	OperationQueued    = "OperationQueued"
	OperationStarted   = "OperationStarted"
	OperationSucceeded = "OperationSucceeded"
	OperationFailed    = "OperationFailed"
	OperationAborted   = "OperationAborted"

	// AbortRefused says spec.abort arrived at a step that cannot be stopped,
	// and that the operation is running on.
	AbortRefused = "AbortRefused"

	// TargetNotPrepared says a relocation is holding its restart until the
	// worker it is aimed at can run the node: Ready, not cordoned, and on the
	// machine configuration of the cluster's storage workers.
	TargetNotPrepared = "TargetNotPrepared"

	// TargetSlotHeld says a relocation is waiting in Preparing for the slot its
	// node keeps, while a relocation that started before it prepares to move a
	// node into that slot of the same worker.
	TargetSlotHeld = "TargetSlotHeld"

	// RelocationNotLanded says the node of a relocation is not on the target:
	// its restart failed, or something else brought it back where it was.
	RelocationNotLanded = "RelocationNotLanded"

	// RestartNotLanded says a Restart's node is not back and the operation no
	// longer acts on it: the node is offline after the restart with no answer
	// from the control plane, or the control plane kept answering `not now` after
	// the restart was asked for again as often as it is. The operation waits
	// until its deadline, and the message says that spec.abort or a delete stops
	// the wait.
	RestartNotLanded = "RestartNotLanded"

	// ActionLeftRunning says a Restart or a Shutdown ended, by an abort, a
	// delete, or its deadline, after its call, so the control plane may still
	// carry out the action, which nothing watches any more. For a Restart that
	// adds devices it names the devices that are not listed on the node.
	ActionLeftRunning = "ActionLeftRunning"

	// StepDeadlineExceeded distinguishes an operation still working from one
	// that stopped, which is the distinction status.message cannot express.
	StepDeadlineExceeded = "StepDeadlineExceeded"

	// DrainBlocked is one reason for two conditions, with the volume names and
	// the resolution in the message. A pinned volume and an unmanaged one are the
	// same situation from an alerting perspective — a drain that will not proceed
	// until somebody acts — and the difference is what the message says to do.
	DrainBlocked = "DrainBlocked"

	// NoMigrationTarget says a drain has no online peer to move volumes to. It is
	// a stall rather than a failure: the condition is resolved by another node
	// coming back, and failing the operation would only mean starting it again
	// afterward.
	NoMigrationTarget = "NoMigrationTarget"

	// MigrationRetried says one volume's move failed and is being retried
	// against a fresh target.
	MigrationRetried = "MigrationRetried"

	// RemovalDeferred says the control plane refused the removal's shutdown,
	// prepare-removal, or the node DELETE for a reason that passes by itself,
	// such as a peer restarting, a cluster still rebalancing, or an active task
	// on the node, and the operation asks again rather than failing.
	RemovalDeferred = "RemovalDeferred"

	// ActionDeferred says the control plane answered an action's call with 409,
	// a call it cannot run yet, and the operation asks again until its deadline.
	ActionDeferred = "ActionDeferred"

	// RemovalNotAdmitted says the removal's admission refused the node while it
	// still serves: a failure-domain balance the removal would break, or the
	// control plane's own refusal. The drain holds in Validating, where nothing
	// has been done, until the condition changes or somebody decides.
	RemovalNotAdmitted = "RemovalNotAdmitted"

	// RemovalAdmissionUnchecked says the control plane offers no read-only
	// removal admission, so the drain shuts the node down before the admission
	// runs. A refusal in prepare-removal then leaves the node offline, which the
	// warning says before the shutdown rather than after it.
	RemovalAdmissionUnchecked = "RemovalAdmissionUnchecked"

	// DrainCompleted says every volume has been migrated off the node.
	DrainCompleted = "DrainCompleted"

	// MaintenanceQueued says a maintenance window is holding for another worker,
	// which is correct behavior and looks like a stalled controller without it.
	MaintenanceQueued = "MaintenanceQueued"

	// MaintenanceMarkersLeft is the other one that cannot be retried away. A
	// window's terminal teardown is best-effort, and a budget it could not
	// delete leaves the worker undrainable by anything until somebody removes
	// it, with nothing but this event saying so.
	MaintenanceMarkersLeft = "MaintenanceMarkersLeft"
)

// Phase change reasons, raised on the StorageNode once, when the phase the
// control plane's report reads as changes, under the SyncStatus action. The
// Warnings are a node that carries less than before; the rest is progress.
const (
	// actionSyncStatus is the operation these report: reading the node's state
	// from the control plane.
	actionSyncStatus = "SyncStatus"

	NodeDegraded       = "NodeDegraded"
	NodeOffline        = "NodeOffline"
	NodeFailed         = "NodeFailed"
	NodeRestarting     = "NodeRestarting"
	NodeRemoving       = "NodeRemoving"
	NodeRemoved        = "NodeRemoved"
	BackendNodeMissing = "BackendNodeMissing"
)
