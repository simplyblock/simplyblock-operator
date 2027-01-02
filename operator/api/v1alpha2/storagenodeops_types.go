// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// StorageNodeOps in the shape design-storagenode.md Appendix B specifies: a
// single operation performed against one StorageNode, which runs to a terminal
// phase and stays afterward as the audit record of what was done.
//
// What moves against the registered v1alpha1 type is §15.2 of that document. The
// property renames landed first (spec.storageNodeRef becoming spec.nodeRef,
// spec.drain becoming spec.remove, the migrate parameters regrouping under
// spec.migrate, and the action enum becoming PascalCase), and the step machine is
// what arrives here: status.subPhase becomes a status.step holding a declared
// statemachine graph per action, status.triggered goes with nothing replacing it,
// the Aborted phase and the spec.abort that reaches it arrive, the seventh
// HostMaintenance action retires a controller of its own, and the two drain
// counters regroup under status.drain.

package v1alpha2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/statemachine"
)

// StorageNodeOpsAction is the operation a StorageNodeOps performs. Values are
// PascalCase, which is the casing every enum this API group defines carries;
// v1alpha1 spelled them lowercase, and the conversion maps between the two.
// +kubebuilder:validation:Enum=Shutdown;Restart;Suspend;Resume;Remove;Migrate;HostMaintenance
type StorageNodeOpsAction string

const (
	StorageNodeOpsActionShutdown StorageNodeOpsAction = "Shutdown"
	StorageNodeOpsActionRestart  StorageNodeOpsAction = "Restart"
	StorageNodeOpsActionSuspend  StorageNodeOpsAction = "Suspend"
	StorageNodeOpsActionResume   StorageNodeOpsAction = "Resume"
	StorageNodeOpsActionRemove   StorageNodeOpsAction = "Remove"
	StorageNodeOpsActionMigrate  StorageNodeOpsAction = "Migrate"

	// StorageNodeOpsActionHostMaintenance takes a node down deliberately so that
	// its Kubernetes worker can be drained and rebooted, then brings it back. The
	// operator raises it when it sees the worker cordoned, and a user creating
	// one by hand behaves identically.
	StorageNodeOpsActionHostMaintenance StorageNodeOpsAction = "HostMaintenance"
)

// StorageNodeOpsPhase is the operation's own progress. Aborted is terminal and
// distinct from Failed, because a canceled operation did not go wrong.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Aborted
type StorageNodeOpsPhase string

const (
	// StorageNodeOpsPhasePending: the operation holds no lock and has issued
	// nothing.
	StorageNodeOpsPhasePending StorageNodeOpsPhase = "Pending"

	// StorageNodeOpsPhaseRunning: it holds its node's lock and its first side
	// effect may have been issued.
	StorageNodeOpsPhaseRunning StorageNodeOpsPhase = "Running"

	StorageNodeOpsPhaseSucceeded StorageNodeOpsPhase = "Succeeded"
	StorageNodeOpsPhaseFailed    StorageNodeOpsPhase = "Failed"

	// StorageNodeOpsPhaseAborted: called off rather than gone wrong. A drain an
	// administrator stops after an hour reported as Failed would sit in the same
	// bucket as one the control plane rejected.
	StorageNodeOpsPhaseAborted StorageNodeOpsPhase = "Aborted"
)

// StorageNodeOpsStep is one step of a running node operation. The enum is the
// union of every action's steps; which steps belong to which action is declared by
// the graph rather than by this type.
// +kubebuilder:validation:Enum=Requesting;Departing;Awaiting;Validating;MigratingDevices;MigratingVolumes;Verifying;Removing;AwaitingRemoval;Preparing;Relocating;AwaitingNode;Promoting;Holding;ShuttingDown;Releasing;AwaitingHost;Restarting;Cleanup;Completed
type StorageNodeOpsStep string

const (
	// Shutdown, Restart, Suspend, and Resume. Departing belongs to Restart alone:
	// a restart is asynchronous and the node keeps reporting online for a moment
	// after the call, so the operation waits for it to leave before it waits for
	// it to return.
	StorageNodeOpsStepRequesting StorageNodeOpsStep = "Requesting"
	StorageNodeOpsStepDeparting  StorageNodeOpsStep = "Departing"
	StorageNodeOpsStepAwaiting   StorageNodeOpsStep = "Awaiting"

	// Remove, which also runs ShuttingDown, declared with HostMaintenance below.
	StorageNodeOpsStepValidating       StorageNodeOpsStep = "Validating"
	StorageNodeOpsStepMigratingDevices StorageNodeOpsStep = "MigratingDevices"
	StorageNodeOpsStepMigratingVolumes StorageNodeOpsStep = "MigratingVolumes"
	StorageNodeOpsStepVerifying        StorageNodeOpsStep = "Verifying"
	StorageNodeOpsStepRemoving         StorageNodeOpsStep = "Removing"
	StorageNodeOpsStepAwaitingRemoval  StorageNodeOpsStep = "AwaitingRemoval"

	// Migrate.
	StorageNodeOpsStepPreparing    StorageNodeOpsStep = "Preparing"
	StorageNodeOpsStepRelocating   StorageNodeOpsStep = "Relocating"
	StorageNodeOpsStepAwaitingNode StorageNodeOpsStep = "AwaitingNode"
	StorageNodeOpsStepPromoting    StorageNodeOpsStep = "Promoting"

	// HostMaintenance.
	StorageNodeOpsStepHolding      StorageNodeOpsStep = "Holding"
	StorageNodeOpsStepShuttingDown StorageNodeOpsStep = "ShuttingDown"
	StorageNodeOpsStepReleasing    StorageNodeOpsStep = "Releasing"
	StorageNodeOpsStepAwaitingHost StorageNodeOpsStep = "AwaitingHost"
	StorageNodeOpsStepRestarting   StorageNodeOpsStep = "Restarting"
	StorageNodeOpsStepCleanup      StorageNodeOpsStep = "Cleanup"
	// StorageNodeOpsStepCompleted is the terminal step of an operation that succeeded.
	StorageNodeOpsStepCompleted StorageNodeOpsStep = "Completed"
)

// MigrateSpec parameterizes the Migrate action and is ignored by the others.
//
// A migration is not a removal followed by an add: the node keeps its backend
// UUID, its partitions, and its logical-volume assignments, and what changes is
// the machine the SPDK process runs on. No PersistentVolumeOps is created.
type MigrateSpec struct {
	// TargetWorkerNode is the Kubernetes worker the node is relocated onto.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	TargetWorkerNode string `json:"targetWorkerNode"`

	// NewSsdPcie lists additional devices to use on the target host, passed
	// through to the control-plane restart as new_ssd_pcie and merged into the
	// node's spec.config.deviceNames so they survive a later rebuild. An entry is
	// spelled the way deviceNames spells it: a PCI address in
	// domain:bus:device.function form, such as 0000:3b:00.0, on an NVMe cluster,
	// and a device path, such as /dev/disk/by-id/nvme-..., on a logical block
	// one. The StorageNodeOps webhook refuses the spelling the cluster's class is
	// not, a kernel name (sdb, /dev/sdb) on a logical block cluster, and a device
	// a node of another cluster on the target worker already lists.
	//
	// A device the node names by its identity, a /dev/disk link other than
	// by-path such as by-id or by-partuuid, is named by what the disk carries,
	// and the target has it only if the disk moved there or a disk of its own
	// carries the same name. It is carried onto the target only when this list
	// names it again, and the devices listed here take the place of the rest.
	// On a logical block cluster the webhook refuses a migration of a node
	// naming such a device when this list names no device path. A by-path link
	// names a slot, which the target has as well, and is carried over as it is.
	// +kubebuilder:validation:items:Pattern=`^([0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]|/dev/[a-zA-Z0-9._:/-]+|[a-zA-Z0-9._-]+)$`
	// +optional
	NewSsdPcie []string `json:"newSsdPcie,omitempty"`
}

// RemoveSpec parameterizes the Remove action and is ignored by the others.
type RemoveSpec struct {
	// SystemVolumeFilterRegex matches backend volume names that are system
	// volumes: excluded from the drain's migration and deleted during
	// verification rather than blocking it.
	// +kubebuilder:default=`^sb-fio-baseline-.*`
	// +optional
	SystemVolumeFilterRegex *string `json:"systemVolumeFilterRegex,omitempty"`
}

// StorageNodeOpsSpec is one operation to perform against one StorageNode.
// +kubebuilder:validation:XValidation:rule="has(self.force) == has(oldSelf.force) && (!has(self.force) || self.force == oldSelf.force)",message="spec.force is immutable: it is read once, at the step that issues the restart, so a change is honored or ignored by when it lands, and the record would not say which"
// +kubebuilder:validation:XValidation:rule="has(self.reattachVolume) == has(oldSelf.reattachVolume) && (!has(self.reattachVolume) || self.reattachVolume == oldSelf.reattachVolume)",message="spec.reattachVolume is immutable: it is read once, at the step that issues the restart, so a change is honored or ignored by when it lands, and the record would not say which"
// +kubebuilder:validation:XValidation:rule="has(self.migrate) == has(oldSelf.migrate) && (!has(self.migrate) || self.migrate == oldSelf.migrate)",message="spec.migrate is immutable: Preparing, Relocating, and Promoting each read it, and the placement of the relocated node follows it, so a change or a removal mid-relocation binds one set of drives and records another, or fails the operation after the restart onto the target"
// +kubebuilder:validation:XValidation:rule="has(self.restart) == has(oldSelf.restart) && (!has(self.restart) || self.restart == oldSelf.restart)",message="spec.restart is immutable: the restart sends its devices and lists them on the node once it is back, so a change in between lists devices the node never restarted with"
// +kubebuilder:validation:XValidation:rule="has(self.remove) == has(oldSelf.remove) && (!has(self.remove) || self.remove == oldSelf.remove)",message="spec.remove is immutable: Validating, MigratingVolumes, and Verifying each read the system-volume pattern, and Verifying deletes the volumes it matches, so a pattern changed mid-drain deletes volumes the drain should have moved"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.abort) || !oldSelf.abort || (has(self.abort) && self.abort)",message="spec.abort cannot be withdrawn: the operation may already be unwinding, and resuming it would run the forward steps against a partly undone operation"
type StorageNodeOpsSpec struct {
	// NodeRef names the StorageNode this operation acts on. The operation never
	// owns its target, because deleting the record of an operation must not delete
	// the node it operated on.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	NodeRef string `json:"nodeRef"`

	// Action is the operation to perform.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	Action StorageNodeOpsAction `json:"action"`

	// Abort asks a running operation to stop at its next step and unwind. It is
	// the only mutable field on this spec, because it is the only thing about an
	// operation that can legitimately be decided after it started; the rules on
	// this type freeze every parameter block and flag. Whether an
	// abort is expressible from the current step is declared by that action's
	// graph rather than checked here.
	// Setting it is final: an unwind withdrawn midway would resume the forward
	// steps against a partly undone operation, so it cannot be withdrawn.
	// +optional
	Abort bool `json:"abort,omitempty"`

	// Force passes the control plane's force flag where the action supports it.
	// Migrate defaults it to true, because the control plane rejects a non-forced
	// restart of a node that is not already offline. On a Shutdown it shuts the
	// node down past the control plane's resource floors and shutdown checks. On
	// a Remove it shuts the node down and removes it past the floors only, so the
	// cluster loses fault tolerance until it grows again; the shutdown still
	// waits for the control plane's other checks (a rebalancing still running, a
	// peer down, a migration in flight), under which it would lose data. It does not
	// remove a node of a single-node seed below three nodes that still hosts
	// volumes: their only path is on that node, so the Remove fails before the
	// shutdown.
	// +optional
	Force *bool `json:"force,omitempty"`

	// ReattachVolume has the control plane move the node's AWS EBS volumes, its
	// storage devices, from the instance it ran on to the instance it restarts
	// on, and bind them to SPDK there. It takes effect only when the restart
	// moves the node to another host, which is Migrate; Restart and
	// HostMaintenance bring the node back where it was and pass it on unused.
	//
	// The control plane ignores it for a node with partitioned devices, which
	// every NVMe node has unless enableJournalDevice is set. It fails the restart
	// of a node on logical block devices, and of one whose old instance has no
	// EBS volume with `simplyblock-jm` or `simplyblock-storage` in a tag value.
	// +optional
	ReattachVolume *bool `json:"reattachVolume,omitempty"`

	// Migrate parameterizes action Migrate and is ignored by the others.
	// +optional
	Migrate *MigrateSpec `json:"migrate,omitempty"`

	// Remove parameterizes action Remove and is ignored by the others.
	// +optional
	Remove *RemoveSpec `json:"remove,omitempty"`

	// Restart parameterizes action Restart and is ignored by the others.
	// +optional
	Restart *NodeRestartSpec `json:"restart,omitempty"`
}

// NodeRestartSpec parameterizes the Restart action and is ignored by the others.
// It is not named RestartSpec, which is ControlPlaneOps's.
type NodeRestartSpec struct {
	// NewSsdPcie lists devices to add to the node on this restart, passed
	// through to the control-plane restart as new_ssd_pcie. Once the node is
	// back online they are merged into spec.config.deviceNames of the node and
	// of its cluster's other nodes on the worker, so they survive the next start
	// of the node's pod. An entry is spelled the way deviceNames spells it: a
	// PCI address on an NVMe cluster (sent and listed in lower case), a
	// persistent device path on a logical block one. The StorageNodeOps webhook
	// refuses the spelling the cluster's class is not, a kernel name (sdb,
	// /dev/sdb), and a device a node of another cluster on the worker lists.
	//
	// The control plane adds a device it does not know as a new device, which
	// joins the cluster when it is added (sbctl sn device add). A device that
	// carries one of the node's own alceml headers is that device.
	// +kubebuilder:validation:items:Pattern=`^([0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]|/dev/[a-zA-Z0-9._:/-]+|[a-zA-Z0-9._-]+)$`
	// +optional
	NewSsdPcie []string `json:"newSsdPcie,omitempty"`
}

// MigrateParams returns the Migrate block, or a zero-valued one when the operation
// did not set it.
//
// The block is optional on every action, so four of the migrate workflow's steps
// would otherwise each need their own nil check. A Migrate operation that arrives
// without one has an empty target worker, which the workflow already rejects with
// a message naming the field — a better outcome than a nil dereference, and the
// same one the flat v1alpha1 fields produced.
func (s *StorageNodeOpsSpec) MigrateParams() MigrateSpec {
	if s.Migrate == nil {
		return MigrateSpec{}
	}
	return *s.Migrate
}

// RestartParams returns the Restart block, or a zero-valued one when the
// operation did not set it, for the reason MigrateParams does.
func (s *StorageNodeOpsSpec) RestartParams() NodeRestartSpec {
	if s.Restart == nil {
		return NodeRestartSpec{}
	}
	return *s.Restart
}

// RemoveParams returns the Remove block, or a zero-valued one when the operation
// did not set it, for the reason MigrateParams does.
func (s *StorageNodeOpsSpec) RemoveParams() RemoveSpec {
	if s.Remove == nil {
		return RemoveSpec{}
	}
	return *s.Remove
}

// DrainStatus is the drain's progress over the volumes on the node being removed.
// Neither field takes omitempty: zero is meaningful for both, and a field that
// disappears at zero makes "nothing to move" and "not yet counted" the same wire
// value.
type DrainStatus struct {
	// VolumesTotal is the number of PV-managed volumes the drain has to move,
	// written once at the end of Validating and not modified afterward.
	// +kubebuilder:validation:Minimum=0
	VolumesTotal int32 `json:"volumesTotal"`

	// VolumesMigrated is how many of them have completed.
	// +kubebuilder:validation:Minimum=0
	VolumesMigrated int32 `json:"volumesMigrated"`
}

// RemovalStatus is the control plane's progress through a node removal it has
// accepted, as the operation last read it while waiting in AwaitingRemoval.
//
// Any change in it counts as progress. Each change moves the step's deadline out
// by the full budget again, so a removal that keeps moving is waited on for as
// long as it moves, and one that stops is failed once a full budget passes with
// nothing changing.
type RemovalStatus struct {
	// NodeStatus is the node's status as the control plane last reported it,
	// in the control plane's own spelling: pending_removal, migrating_devices,
	// migrating_lvols, in_removal, removed, or removed_failed.
	// +optional
	NodeStatus string `json:"nodeStatus,omitempty"`

	// Devices is the control-plane status each of the node's StorageDevices
	// last reported, keyed by the StorageDevice's name. A device moves from
	// online through failed to failed_and_migrated, or to removed, as the
	// removal rebuilds its data onto the peers.
	// +optional
	Devices map[string]string `json:"devices,omitempty"`

	// LastProgressTime is when NodeStatus or any of Devices last changed.
	// +optional
	LastProgressTime *metav1.Time `json:"lastProgressTime,omitempty"`

	// PrepareAttempts is how many times the removal's first step was sent
	// again for a node that stayed pending_removal, because the control plane
	// reported the step failed or nothing moved for longer than a shutdown
	// takes. The operation fails once the attempts run out.
	// +kubebuilder:validation:Minimum=0
	// +optional
	PrepareAttempts int32 `json:"prepareAttempts,omitempty"`

	// LastPrepareTime is when the removal's first step was last sent again.
	// +optional
	LastPrepareTime *metav1.Time `json:"lastPrepareTime,omitempty"`
}

// RestartCallStatus is what a Restart records at each call of the control
// plane's restart. The control plane answers a restart it does not carry out on
// the node, with a time on its own clock, and records only the latest answer
// from any caller. The time read just before a call is what tells an answer to
// that call from one recorded before it.
type RestartCallStatus struct {
	// AnswerBefore is the node's last_restart_refusal_at as read just before
	// the latest call, empty when the node had none. Only an answer with
	// another time answers this operation.
	// +optional
	AnswerBefore string `json:"answerBefore,omitempty"`

	// CalledAt is when the latest call was made.
	// +optional
	CalledAt *metav1.Time `json:"calledAt,omitempty"`

	// Reissues is how many times the restart was asked for again after the
	// control plane answered `not now`.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Reissues int32 `json:"reissues,omitempty"`

	// SpdkImage and SpdkProxyImage are the images the latest call asked the
	// node to start on, empty for one it named none for.
	// +optional
	SpdkImage string `json:"spdkImage,omitempty"`
	// +optional
	SpdkProxyImage string `json:"spdkProxyImage,omitempty"`
}

// StorageNodeOpsStatus is the observed state of one node operation.
type StorageNodeOpsStatus struct {
	// Phase is the operation's own progress.
	// +optional
	Phase StorageNodeOpsPhase `json:"phase,omitempty"`

	// Removal is the control plane's progress through the removal, written by
	// a Remove while it waits in AwaitingRemoval.
	// +optional
	Removal *RemovalStatus `json:"removal,omitempty"`

	// RestartCall is what a Restart's latest call of the control plane's
	// restart left to read the answer by, written with the call.
	// +optional
	RestartCall *RestartCallStatus `json:"restartCall,omitempty"`

	// Step is the position of the running action's state machine. The value is
	// one of the steps the running action declares.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Requesting','Departing','Awaiting','Validating','MigratingDevices','MigratingVolumes','Verifying','Removing','AwaitingRemoval','Preparing','Relocating','AwaitingNode','Promoting','Holding','ShuttingDown','Releasing','AwaitingHost','Restarting','Cleanup','Completed']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as the
	// operation moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// Drain is the drain's progress over the node's volumes, set only for action
	// Remove.
	// +optional
	Drain *DrainStatus `json:"drain,omitempty"`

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
// +kubebuilder:resource:scope=Namespaced,shortName=snops
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".spec.nodeRef"
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageNodeOps is a single operation performed against one StorageNode. It runs
// to a terminal phase and stays afterward as the audit record of what was done, to
// which node, with which parameters, and how it ended.
type StorageNodeOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageNodeOpsSpec   `json:"spec,omitempty"`
	Status StorageNodeOpsStatus `json:"status,omitempty"`
}

// Hub marks this version as the conversion hub for StorageNodeOps.
func (*StorageNodeOps) Hub() {}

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
