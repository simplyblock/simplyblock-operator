// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// One operation performed against the operator itself.
//
// Every other Ops kind in this group names the entity it acts on. This one acts
// on the operator process, which is not a resource in this API group, and the
// absent target reference is the signal: the kind's name is the target.
//
// Today, it carries one action. A discovery run inspects the workers of a
// Kubernetes cluster and writes a ClusterDeploymentConfig describing what they
// have, which is a one-shot operation against no resource that produces a
// resource — exactly the shape an Ops kind exists for.
//
// Specified by
// operator/docs/designs/crd-redesign/design-clusterdeploymentconfig.md, whose
// Appendix B is this file.

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/statemachine"
)

// OperatorOpsAction is the operation an OperatorOps performs.
//
// The field stays with one value in it. Every Ops kind in this group is
// dispatched on spec.action, so a kind that left its single action implicit
// would be the one kind whose shape has to change the day it gains a second.
// +kubebuilder:validation:Enum=Discover
type OperatorOpsAction string

const (
	OperatorOpsActionDiscover OperatorOpsAction = "Discover"
)

// OperatorOpsPhase is the operation's own progress.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Aborted
type OperatorOpsPhase string

const (
	OperatorOpsPhasePending   OperatorOpsPhase = "Pending"
	OperatorOpsPhaseRunning   OperatorOpsPhase = "Running"
	OperatorOpsPhaseSucceeded OperatorOpsPhase = "Succeeded"
	OperatorOpsPhaseFailed    OperatorOpsPhase = "Failed"
	OperatorOpsPhaseAborted   OperatorOpsPhase = "Aborted"
)

// OperatorOpsStep is one step of a running operator operation. Which steps
// belong to which action is declared by that action's graph rather than by this
// type, which is why the enum stays flat as actions are added.
// +kubebuilder:validation:Enum=Inspecting;Probing;Writing;Completed
type OperatorOpsStep string

const (
	// OperatorOpsStepInspecting reads the cluster: which workers there are,
	// which distribution installed the kubelet, and what is already taken.
	OperatorOpsStepInspecting OperatorOpsStep = "Inspecting"

	// OperatorOpsStepProbing runs one probe Job per worker and waits for the
	// reports.
	OperatorOpsStepProbing OperatorOpsStep = "Probing"

	// OperatorOpsStepWriting turns the reports into a ClusterDeploymentConfig.
	OperatorOpsStepWriting OperatorOpsStep = "Writing"
	// OperatorOpsStepCompleted is the terminal step of an operation that succeeded.
	OperatorOpsStepCompleted OperatorOpsStep = "Completed"
)

// DeviceFilter narrows what a discovery run reports as a candidate device. It is
// an input to discovery and never appears in the document discovery writes: a
// ClusterDeploymentConfig carries the explicit list the filter produced, not the
// rule that produced it.
//
// Every member narrows the devices of the class a run scans. Choosing that
// class, choosing between whole disks and partitions, and waiving an
// availability condition are not members. They are statements about the run:
// spec.discover.enableLogicalBlockDevices decides which kind of cluster the
// draft describes, spec.discover.blockDeviceUnit decides what a logical block
// device run hands over, and spec.discover.enablePartitionedDevices widens what
// is reported. The filters come in two sets, one per class, and the rules on
// DiscoverSpec reject the set belonging to the class the run is not scanning.
type DeviceFilter struct {
	// PcieAllowList restricts candidates to these PCI addresses. This and the two
	// PCI filters below narrow the NVMe class alone, because a logical block
	// device has no PCI address to match, so setting any of them on a run that
	// scans the block class is rejected by the rule on this type. Each entry is a
	// PCI address in domain:bus:device.function form, such as 0000:3b:00.0.
	// +kubebuilder:validation:items:Pattern=`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`
	// +listType=set
	// +optional
	PcieAllowList []string `json:"pcieAllowList,omitempty"`

	// PcieDenyList excludes these PCI addresses. On a fleet that is uniform
	// about which slot holds the boot device, this is what keeps that device out
	// of every group of every draft. Entries take the same form as pcieAllowList.
	// +kubebuilder:validation:items:Pattern=`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`
	// +listType=set
	// +optional
	PcieDenyList []string `json:"pcieDenyList,omitempty"`

	// PcieModel restricts candidates to devices whose PCI model string matches.
	// +optional
	PcieModel string `json:"pcieModel,omitempty"`

	// BlockAllowList restricts candidates to these device paths: the kernel
	// path ("/dev/sdb") or any /dev/disk link of the device, by-id and by-path
	// included ("/dev/disk/by-path/virtio-pci-0000:08:00.0"). This and
	// BlockDenyList are the block class's half of the filter, and they require
	// EnableLogicalBlockDevices for the same reason the PCI filters forbid it.
	// +kubebuilder:validation:items:Pattern=`^/dev/[a-zA-Z0-9._:/-]+$`
	// +listType=set
	// +optional
	BlockAllowList []string `json:"blockAllowList,omitempty"`

	// BlockDenyList excludes these device paths, in the same forms as
	// BlockAllowList. On a fleet that boots from /dev/sda, this is the one entry
	// that keeps the root disk out of every group of every draft.
	// +kubebuilder:validation:items:Pattern=`^/dev/[a-zA-Z0-9._:/-]+$`
	// +listType=set
	// +optional
	BlockDenyList []string `json:"blockDenyList,omitempty"`

	// DriveSizeRange restricts candidates by size ("100G-2T"). Unlike the
	// per-class filters, it applies to whichever class the run is scanning.
	// +optional
	DriveSizeRange string `json:"driveSizeRange,omitempty"`
}

// BlockDeviceUnit is what a logical block device run hands to a cluster: whole
// disks or partitions. A cluster is built from one of the two and never both.
// +kubebuilder:validation:Enum=Disks;Partitions
type BlockDeviceUnit string

const (
	// BlockDeviceUnitDisks proposes whole disks and no partition. It is what
	// an unset spec.discover.blockDeviceUnit means.
	BlockDeviceUnitDisks BlockDeviceUnit = "Disks"

	// BlockDeviceUnitPartitions proposes partitions, one of each disk, and no
	// whole disk except the one a dedicated journal device needs.
	BlockDeviceUnitPartitions BlockDeviceUnit = "Partitions"
)

// DiscoverMode is what a Discover run drafts for.
// +kubebuilder:validation:Enum=New;Grow
type DiscoverMode string

const (
	// DiscoverModeNew drafts a cluster of its own.
	DiscoverModeNew DiscoverMode = "New"
	// DiscoverModeGrow drafts more workers for an existing cluster.
	DiscoverModeGrow DiscoverMode = "Grow"
)

// DiscoverSpec parameterizes the Discover action.
//
// Which workers a run inspects is stated one of two ways and never both: by name
// in Workers, or by label in NodeSelector. They are exclusive rather than
// intersected because the intersection of a name list and a label selector is a
// question nobody asks deliberately, and reading one as narrowing the other
// would make a run inspect fewer machines than either field says.
//
// The device filters come in two sets, one per device class, and a run scans
// one class. The two class rules reject the set belonging to the class this run
// is not scanning, because a filter that will never be applied is one an
// administrator reads as having narrowed a draft that was never narrowed.
// +kubebuilder:validation:XValidation:rule="!(has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices) || !has(self.deviceFilter) || !(has(self.deviceFilter.pcieAllowList) || has(self.deviceFilter.pcieDenyList) || has(self.deviceFilter.pcieModel))",message="the PCI filters select NVMe devices and cannot be combined with enableLogicalBlockDevices; use blockAllowList and blockDenyList"
// +kubebuilder:validation:XValidation:rule="(has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices) || !has(self.deviceFilter) || !(has(self.deviceFilter.blockAllowList) || has(self.deviceFilter.blockDenyList))",message="blockAllowList and blockDenyList select logical block devices and require enableLogicalBlockDevices"
// +kubebuilder:validation:XValidation:rule="!has(self.blockDeviceUnit) || (has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices)",message="blockDeviceUnit chooses between whole disks and partitions of logical block devices and requires enableLogicalBlockDevices; remove it from an NVMe run, where enablePartitionedDevices is what takes a disk that a previous use left formatted"
// +kubebuilder:validation:XValidation:rule="!(has(self.workers) && size(self.workers) > 0 && has(self.nodeSelector) && size(self.nodeSelector) > 0)",message="spec.discover names workers and also carries a nodeSelector; state one or the other"
// +kubebuilder:validation:XValidation:rule="!has(self.multiAttach) || (has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices && !has(self.clusterRef))",message="multiAttach drafts a new cluster on logical block devices: it requires enableLogicalBlockDevices and cannot be combined with clusterRef"
// +kubebuilder:validation:XValidation:rule="!has(self.network) || !has(self.network.spdkOnHostNetwork) || !self.network.spdkOnHostNetwork || !has(self.networkAttachment)",message="network.spdkOnHostNetwork cannot be combined with networkAttachment, which attaches the storage nodes through Multus"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'Grow' || (has(self.clusterRef) && size(self.clusterRef) > 0)",message="mode Grow adds the workers to an existing cluster and requires clusterRef, the name of that cluster"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'New' || !has(self.clusterRef) || size(self.clusterRef) == 0",message="mode New drafts a new cluster and cannot be combined with clusterRef; state mode Grow to add the workers to that cluster"
type DiscoverSpec struct {
	// ConfigName is the ClusterDeploymentConfig to write. Absent names it
	// `discovered-<run name>`. A run never overwrites a document: when one of
	// that name already exists, the run leaves it as it is and reports it in
	// status.configRef, so a fresh draft needs a new run name or ConfigName.
	// +optional
	ConfigName string `json:"configName,omitempty"`

	// Workers are the workers to inspect, by node name.
	//
	// It is the answer to inspecting two named machines, which a label selector
	// can only express by labeling them first: a selector's entries are ANDed,
	// so two hostnames in one selector match nothing at all.
	//
	// A named worker that does not exist, or that is declined for one of the
	// reasons any worker is declined, is reported by the same event the selector
	// path reports it by. Naming a worker is a statement about which machines to
	// consider, not a claim that each of them will be used.
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	Workers []string `json:"workers,omitempty"`

	// NodeSelector restricts which workers are inspected. Empty inspects every
	// schedulable worker, and it is exclusive with Workers.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations are what the probe pods tolerate, and what the draft states
	// for the storage nodes it proposes.
	//
	// A worker carrying a NoSchedule or NoExecute taint that none of these
	// tolerates is not inspected, and its WorkerDeclined event names that taint.
	// A probe is pinned to its worker with spec.nodeName, so only a NoExecute
	// taint would stop the probe itself, but the storage-node DaemonSet is
	// scheduled and lands on neither, so both effects decline the worker. A
	// fleet that dedicates machines to storage taints them, so a run against one
	// that tolerates nothing inspects nothing. PreferNoSchedule is ignored.
	//
	// Two kinds of taint are handled without an entry here. A run that includes
	// control-plane nodes tolerates the control-plane taint on them, and the
	// draft states that toleration for the ones it includes. A taint Kubernetes
	// sets for a node condition, such as node.kubernetes.io/not-ready or
	// node.kubernetes.io/memory-pressure, declines the worker until it clears,
	// and tolerating one here would copy it onto every storage node.
	//
	// They reach the draft as well, because the taints a run was allowed to
	// probe through are the taints the cluster it proposes has to live with.
	// Stating them in one place is what keeps a reviewer from approving a
	// document whose DaemonSet schedules nowhere.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// EnableControlPlaneNodes lets the run consider machines that run the API
	// server and etcd.
	//
	// It is off by default because a storage node is a data path, and putting one
	// on an etcd host is a placement almost nobody intends. The approval gate is a
	// poor place to catch it: a fifty-worker draft is not a document anybody reads
	// closely enough to spot three control-plane nodes in it. A combined three-node
	// or single-node deployment is the case that wants it, and those are set up
	// deliberately.
	//
	// Left unset, it follows the cluster: when every node is a control-plane node
	// that also carries the worker role, as on an OpenShift compact cluster, there
	// is no other machine to use, and the run includes them. An explicit false
	// keeps them out even then.
	//
	// Including them tolerates the taint that marks them,
	// node-role.kubernetes.io/control-plane or the older
	// node-role.kubernetes.io/master, on control-plane nodes only, and the
	// draft adds that toleration for the ones it includes. Any other taint on
	// them still needs an entry in Tolerations.
	//
	// There is no field beside it for infrastructure nodes, because those are used
	// without asking: an OpenShift infra node is the tier a cluster's own
	// infrastructure runs on, and simplyblock storage is infrastructure. A fleet
	// with disks in its infra nodes meant those disks to be the storage, so a draft
	// proposes them ahead of the workers rather than leaving them out.
	// +optional
	EnableControlPlaneNodes *bool `json:"enableControlPlaneNodes,omitempty"`

	// FailureDomainLabel is the Node label whose value becomes each worker's
	// failure domain in the draft, for fleets that label racks or power feeds.
	// Defaults to topology.kubernetes.io/zone. A worker without the label gets
	// no failure domain, and the run reports it. A value that is not a valid
	// failure domain is reported as well, naming the worker, and not used.
	// +kubebuilder:validation:MaxLength=317
	// +kubebuilder:default="topology.kubernetes.io/zone"
	// +optional
	FailureDomainLabel string `json:"failureDomainLabel,omitempty"`

	// EnableFailureDomains overrides whether the draft proposes failure-domain
	// mode, which a run otherwise decides from the workers' topology: on when
	// every worker carries a failure-domain label in a layout the control plane
	// accepts, and off otherwise.
	//
	// false turns the mode off and reads no failure domains at all, so a fleet
	// spread over zones it does not want treated as failure domains is grouped by
	// hardware alone, into one cluster the draft marks enableFailureDomains false.
	// true proposes the mode on; the layout still has to pass the control plane's
	// activation rules, which approval checks. Unset leaves the decision to the
	// run, and is the usual first run.
	// +optional
	EnableFailureDomains *bool `json:"enableFailureDomains,omitempty"`

	// EnableLogicalBlockDevices scans a worker's available logical block devices
	// instead of its available NVMe devices. It selects the class rather than
	// adding one, because the draft a run writes describes one cluster and a
	// cluster is built out of one class. Unset scans NVMe, so that upgrading to
	// 26.4 does not change what a discovery run reports.
	//
	// It is a statement about the run rather than a member of DeviceFilter,
	// because it does not narrow the devices reported: it decides which class of
	// them is looked at, which filters in DeviceFilter apply, and what
	// EnableJournalDevice resolves, since the two classes lay out a journal
	// differently.
	// +optional
	EnableLogicalBlockDevices *bool `json:"enableLogicalBlockDevices,omitempty"`

	// BlockDeviceUnit chooses what a logical block device run proposes: whole
	// disks or partitions. Unset means Disks. It is valid only together with
	// EnableLogicalBlockDevices, because an NVMe device is always taken whole.
	//
	// Disks proposes whole disks and no partition. A disk carrying a partition
	// table is refused, with two exceptions. A disk whose every partition is
	// what a previous simplyblock deployment left is taken whole again. With
	// EnablePartitionedDevices, a disk whose only refusals are what a previous
	// use left on it is taken whole as well.
	//
	// Partitions proposes partitions and no whole disk: of each disk the largest
	// usable partition. A run that also sets EnableJournalDevice to true keeps one
	// whole disk per worker beside the partitions, for the journal.
	// EnablePartitionedDevices has no effect in this mode.
	// +optional
	BlockDeviceUnit BlockDeviceUnit `json:"blockDeviceUnit,omitempty"`

	// EnablePartitionedDevices reports a disk that a previous use left
	// formatted alongside the available ones, and the disk is taken whole. Such
	// a disk carries a partition table, a filesystem or another format, or an
	// LVM physical volume: a Ceph OSD of ODF or Rook, raw or made by
	// ceph-volume, or a disk VMware ESXi formatted for vSAN or VMFS. It is for
	// the administrator who knows the disk is no longer used and intends to hand
	// it over anyway. Its contents are lost.
	//
	// What a previous use left is the only one of the three availability
	// conditions that can be waived: a mounted or otherwise busy device is never
	// reported, because simplyblock taking it would corrupt whatever is using it.
	//
	// It applies to an NVMe run and to a logical block device run that proposes
	// whole disks. It has no effect on a run whose BlockDeviceUnit is
	// Partitions, which takes no disk for its table.
	//
	// It is a statement about the run rather than a member of DeviceFilter for
	// the reason EnableLogicalBlockDevices is: it decides which devices are looked
	// at, where every member of the filter narrows them.
	// +optional
	EnablePartitionedDevices *bool `json:"enablePartitionedDevices,omitempty"`

	// EnableJournalDevice asks the run to give every storage node a dedicated
	// journal device, a whole disk that carries the journal and no data.
	//
	// Unset, the run decides. An NVMe run proposes a dedicated journal device
	// when every worker hands over one disk smaller than its others, because a
	// fleet built that way was built that way on purpose; where several disks
	// share the smallest size it proposes none, and every drive gets a journal
	// partition. A logical block device run proposes none: each node's journal is
	// carved from its devices, and every device carries data.
	//
	// True, the run dedicates one. On whole disks that is the smallest disk of
	// every node, the first by address where several share the smallest size. In
	// a logical block device run of partitions (BlockDeviceUnit Partitions) it is
	// one whole disk per worker, kept beside the partitions: the smallest that
	// carries no proposed partition and is no larger than the smallest of them.
	//
	// It does not ask for the impossible. A worker handing over a single disk
	// keeps the journal split, and so does a worker of partitions with no such
	// whole disk; one worker like that leaves the dedicated journal device unset
	// for the whole fleet, and the draft says which worker it was.
	//
	// False, the run proposes none, also where an NVMe fleet has a smaller disk
	// on every worker.
	//
	// The draft states the outcome in its own enableJournalDevice, which is what
	// the cluster is built with.
	// +optional
	EnableJournalDevice *bool `json:"enableJournalDevice,omitempty"`

	// NetworkAttachment attaches the proposed storage nodes through Multus
	// NetworkAttachmentDefinitions in the run's namespace instead of host
	// networking. Absent keeps host networking, and the draft names each
	// group's interfaces.
	//
	// The draft names the definitions in place of interfaces, and a worker
	// whose host lacks the interface a definition builds on is left out with
	// the reason. A definition the namespace does not hold fails the run before
	// any worker is probed, naming the definitions the namespace does hold. A
	// cluster that does not serve the NetworkAttachmentDefinition kind keeps
	// host networking, and the run says so with a Warning event.
	// +optional
	NetworkAttachment *NetworkAttachmentSelection `json:"networkAttachment,omitempty"`

	// Network states the cluster network the draft proposes. Absent, a run
	// proposes spdkOnHostNetwork, binding the host's primary NIC on workers with
	// no additional interface. Set podNetwork: true to run the SPDK pods on the
	// pod network instead. A cluster's network is fixed once it is created.
	// +optional
	Network *StorageNetworkSpec `json:"network,omitempty"`

	// DeviceFilter narrows which of an inspected worker's devices reach the
	// draft. Empty reports every device the worker advertises, including the one
	// it boots from, which is what the approval gate then has to catch.
	// +optional
	DeviceFilter *DeviceFilter `json:"deviceFilter,omitempty"`

	// MultiAttach drafts a cluster on LUNs of an external storage array. The
	// LUNs do not exist yet: the control plane creates each node's LUN on the
	// array and presents it when the node is added, which needs the array's
	// address and login, so they are stated here, before discovery, and go
	// into the draft as its cluster's multiAttach. The run then names one
	// local device per storage node, its journal, and reports every worker
	// that has no initiator for the array's protocol.
	// +optional
	MultiAttach *MultiAttachSpec `json:"multiAttach,omitempty"`

	// ClusterRef names an existing StorageCluster the draft grows rather than
	// creates. It is copied to the draft's own clusterRef, so that re-running
	// discovery after an expansion produces a growth document naming the same
	// cluster.
	//
	// Bounded at what a StorageCluster name may be, since a longer value names
	// nothing that can exist.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	ClusterRef string `json:"clusterRef,omitempty"`

	// Mode states what the run drafts for: New, a cluster of its own, or
	// Grow, more workers for the cluster clusterRef names. It is the intent
	// that clusterRef alone cannot carry, because a run without clusterRef is
	// what both a run for a new cluster and a growth run that left the field
	// out look like.
	//
	// Stated, it is checked against clusterRef when the run is created: Grow
	// requires clusterRef, and New refuses it. Unstated, clusterRef alone
	// decides as before, and a run that drafts a new cluster in a namespace
	// that already holds one says so in a warning, which New leaves out
	// because the second cluster was asked for.
	// +optional
	Mode DiscoverMode `json:"mode,omitempty"`

	// Images are the container images the draft pins, copied into its
	// spec.images, so that an installation testing an SPDK or SPDK proxy build
	// states it once rather than editing every draft before approving it.
	// Unstated, each takes the default the draft's own field documents.
	// +optional
	Images *DeploymentImages `json:"images,omitempty"`
}

// OperatorOpsSpec is one operation to perform against the operator itself.
//
// It carries no target reference. Every other Ops kind in this group names the
// entity it acts on; this one acts on the operator process, which is not a
// resource in this API group, and the absent field is the signal.
//
// +kubebuilder:validation:XValidation:rule="has(self.discover) == has(oldSelf.discover) && (!has(self.discover) || self.discover == oldSelf.discover)",message="spec.discover is immutable: the run reads it again at every step, so a change would mix two discoveries into one draft, and a finished run is the record of what produced its draft; create a new run instead"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.abort) || !oldSelf.abort || (has(self.abort) && self.abort)",message="spec.abort cannot be withdrawn: the operation may already be unwinding, and resuming it would run the forward steps against a partly undone operation"
type OperatorOpsSpec struct {
	// Action is the operation to perform.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	Action OperatorOpsAction `json:"action"`

	// Abort asks a running operation to stop at its next step and unwind.
	// Whether an abort is expressible from the current step is declared by that
	// action's graph rather than checked here. Discovery changes nothing, so an
	// aborted run leaves behind at most the config it had already written.
	// Setting it is final: an unwind withdrawn midway would resume the forward
	// steps against a partly undone operation, so it cannot be withdrawn.
	// +optional
	Abort bool `json:"abort,omitempty"`

	// Discover parameterizes action Discover. Immutable: a different discovery
	// is a new run.
	// +optional
	Discover *DiscoverSpec `json:"discover,omitempty"`
}

// OperatorOpsStatus is the observed state of one operator operation.
type OperatorOpsStatus struct {
	// Phase is the operation's own progress.
	// +optional
	Phase OperatorOpsPhase `json:"phase,omitempty"`

	// Step is the position of the running action's state machine.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Inspecting','Probing','Writing','Completed']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// ConfigRef names the ClusterDeploymentConfig a Discover run wrote.
	// +optional
	ConfigRef string `json:"configRef,omitempty"`

	// Workers are the workers this run is inspecting, decided once in
	// Inspecting so that a node joining the cluster mid-run does not change
	// what the run is about.
	// +optional
	// +listType=set
	Workers []string `json:"workers,omitempty"`

	// Environment is the Kubernetes distribution Inspecting concluded, which
	// Writing copies into the draft. It is recorded here as well so that a run
	// that failed later still says what it found.
	// +optional
	Environment KubernetesEnvironment `json:"environment,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the operation moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// StartedAt is when the operation started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when it reached a terminal phase.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=oops
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Config",type=string,JSONPath=".status.configRef"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// OperatorOps is a single operation performed against the operator itself,
// which today means a discovery run that writes a ClusterDeploymentConfig. It
// runs to a terminal phase and stays afterward as the audit record.
type OperatorOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   OperatorOpsSpec   `json:"spec,omitempty"`
	Status OperatorOpsStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// OperatorOpsList contains a list of OperatorOps.
type OperatorOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OperatorOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&OperatorOps{}, &OperatorOpsList{})
}
