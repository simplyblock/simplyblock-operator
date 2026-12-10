// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// StorageNode in the shape design-storagenode.md Appendix A specifies: one
// backend storage node, meaning one SPDK process bound to one NUMA socket of one
// Kubernetes worker.
//
// What moves against the registered v1alpha1 type is §15.1 of that document, and
// the conversion in api/v1alpha1/storagenode_conversion.go is the whole of the
// translation. The headline changes are spec.storageNodeSetRef becoming
// spec.clusterRef plus spec.nodeSet, spec.overrides becoming spec.config and
// stopping being an override of anything, spec.socketIndex becoming spec.slot,
// the failure domain becoming a label rather than an index, the four per-node
// fields that reached nothing moving to StorageCluster.spec.storageNodes, and
// status gaining a typed phase, a provisioning step, a device summary that is two
// counts rather than a string, and observedGeneration.
//
// NodeLatencyMetrics is declared here rather than on the retired StorageNodeSet,
// because the reading is one node's and the fleet object that used to collect
// them is gone (§15.3).

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/statemachine"
)

// StorageNodePhase is where the operator has got to with this node. The first two
// values are the operator's own provisioning path; the rest are its reading of the
// lifecycle status.status carries in the control plane's own spelling.
// +kubebuilder:validation:Enum=Pending;Provisioning;Online;Removing;Removed;Offline;Degraded;Failed
type StorageNodePhase string

const (
	// StorageNodePhasePending: the object exists and no slot has been claimed
	// for it yet.
	StorageNodePhasePending StorageNodePhase = "Pending"

	// StorageNodePhaseProvisioning: the provisioning machine is running.
	StorageNodePhaseProvisioning StorageNodePhase = "Provisioning"

	// StorageNodePhaseOnline: the control plane reports the node online and
	// carrying its share.
	StorageNodePhaseOnline StorageNodePhase = "Online"

	// StorageNodePhaseRemoving: the control plane is removing the node, from the
	// removal being accepted until its devices and volumes have moved off.
	StorageNodePhaseRemoving StorageNodePhase = "Removing"

	// StorageNodePhaseRemoved: the control plane has removed the node. It is the
	// last phase a node reaches, and nothing brings it back into service.
	StorageNodePhaseRemoved StorageNodePhase = "Removed"

	// StorageNodePhaseOffline: out of service and reachable, which is where
	// Shutdown, Suspend, and a host maintenance window leave it.
	StorageNodePhaseOffline StorageNodePhase = "Offline"

	// StorageNodePhaseDegraded: serving with less than its devices, which is the
	// node-level half of what StorageDevice reports per device.
	StorageNodePhaseDegraded StorageNodePhase = "Degraded"

	// StorageNodePhaseFailed: unreachable, timed out, or provisioning that will
	// not complete.
	StorageNodePhaseFailed StorageNodePhase = "Failed"
)

// StorageNodeStep is one step of the provisioning path. There is one graph rather
// than a MultiConfig, because an entity has no spec.action to key one on.
// +kubebuilder:validation:Enum=CheckingHost;CheckingConfig;CheckingNetwork;AwaitingSlot;Posting;Resolving;Adopting;AwaitingWorker
type StorageNodeStep string

const (
	// StorageNodeStepCheckingHost waits for the worker's storage-node API to
	// answer, which is the precondition for adding the node at all.
	StorageNodeStepCheckingHost StorageNodeStep = "CheckingHost"

	// StorageNodeStepCheckingConfig holds until the node declares a fault group,
	// where its cluster requires one. It is a gate rather than a validation: the
	// value can arrive later, and holding is what makes filling it in sufficient.
	StorageNodeStepCheckingConfig StorageNodeStep = "CheckingConfig"

	// StorageNodeStepCheckingNetwork runs the probe pod that attaches to the
	// declared networks the way the SPDK pod will, and holds the node until the
	// attach, the address, and the peers check out. A node on the host network
	// never enters it.
	StorageNodeStepCheckingNetwork StorageNodeStep = "CheckingNetwork"

	// StorageNodeStepAwaitingSlot holds until the cluster is under its
	// parallel-add limit and no FoundationDB worker is in flight.
	StorageNodeStepAwaitingSlot StorageNodeStep = "AwaitingSlot"

	// StorageNodeStepPosting is the claim: the transition into it is the
	// optimistic-lock patch that makes the node-add single-shot, and the POST
	// follows it.
	StorageNodeStepPosting StorageNodeStep = "Posting"

	// StorageNodeStepResolving matches this node's slot against the cluster's
	// node list until the backend UUID appears.
	StorageNodeStepResolving StorageNodeStep = "Resolving"

	// StorageNodeStepAdopting takes over a backend node the operator did not add.
	StorageNodeStepAdopting StorageNodeStep = "Adopting"

	// StorageNodeStepAwaitingWorker holds while the machine the node is being
	// added to is not there: not Ready, or cordoned ahead of a drain.
	//
	// A worker is rebooted whenever a MachineConfig reaches it, and the storage
	// pool's own config is one, so the first node of a fresh cluster is rebooted
	// in the middle of being added. Every other step is waiting on something the
	// worker does, so none of them can make progress meanwhile, and the step's
	// deadline would be spent on a machine that is coming back. This is the wait
	// written down: it carries its own budget, and it leaves for CheckingHost so
	// the path is walked again rather than resumed in the middle of a claim.
	StorageNodeStepAwaitingWorker StorageNodeStep = "AwaitingWorker"
)

// JournalManagerSpec tunes the journal managers on one storage node.
type JournalManagerSpec struct {
	// Count is the number of journal managers to configure. The control plane
	// requires at least 3.
	// +kubebuilder:validation:Minimum=3
	// +optional
	Count *int32 `json:"count,omitempty"`

	// PercentPerDevice is the share of each device given to the journal.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	PercentPerDevice *int32 `json:"percentPerDevice,omitempty"`
}

// StorageNodeSizing is what this node's SPDK core layout and huge-page floor were
// sized from. It is stamped from StorageCluster.spec when the node is created and
// is equal across the fleet in steady state; a rolling hardware upgrade is what
// makes two nodes differ, and only for as long as the roll takes. The StorageNode
// validating webhook admits a change from the operator and rejects it from
// everyone else, because unmanaged divergence is what stops the control plane
// placing erasure-coding chunks evenly.
//
// The cluster's maxSubsystemCount is not copied in here. It bounds how many
// volumes a node can serve rather than describing the host the node runs on, so
// it is the same for every node of a cluster and is read from the cluster when the
// node's configuration is generated.
type StorageNodeSizing struct {
	// VCPUCount is the number of vCPUs allocated to SPDK on this node's worker,
	// as an explicit core count rather than a percentage. It is the cluster's
	// vcpuCount: a budget for the whole worker, which the control plane divides
	// evenly across the sockets in use and then between the storage nodes on
	// each socket. A worker running two storage nodes on one socket with a
	// vcpuCount of 8 gives each of them 4.
	// +kubebuilder:validation:Minimum=4
	// +kubebuilder:validation:Required
	// +k8s:immutable
	VCPUCount *int32 `json:"vcpuCount"`

	// MinHugePagesSize is the smallest huge-page allocation this node makes, as a
	// size string such as 100G or 1T, where a bare number is gigabytes. It is a
	// floor rather than a limit: the effective allocation is the larger of this
	// value and the minimum the node's device and subsystem count requires.
	// +optional
	// +k8s:immutable
	MinHugePagesSize string `json:"minHugePagesSize,omitempty"`
}

// StorageNodeConfig is a storage node's complete configuration, copied from the
// ClusterDeploymentConfig entry that produced the node. It is a copy rather than a
// projection, because that document is ephemeral and nothing reads it once the
// node exists.
//
// Most of it is immutable: by marker where a field has no legitimate writer, and
// by the validating webhook where it has exactly one.
type StorageNodeConfig struct {
	// Sizing is what this node's huge pages and core layout were sized from.
	// Writable by the operator alone.
	// +kubebuilder:validation:Required
	// +simplyblock:invisible
	Sizing StorageNodeSizing `json:"sizing"`

	// SpdkImage overrides the SPDK image the control plane starts for this node,
	// which is what makes a phased image rollout expressible per node.
	// +optional
	// +simplyblock:invisible
	SpdkImage string `json:"spdkImage,omitempty"`

	// SpdkImagePullPolicy controls when that image is pulled, and defaults to
	// Always because the images this product ships are moving tags.
	//
	// The control plane starts the SPDK pod, not the operator, and its
	// spdk_process_start takes no pull policy: the pod template it renders writes
	// Always itself. So a node states the policy here and the node-add call does
	// not yet carry it, which is a gap the control plane closes rather than this
	// kind. Stating anything but Always is therefore recorded and not yet obeyed.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default=Always
	// +optional
	// +simplyblock:invisible
	SpdkImagePullPolicy corev1.PullPolicy `json:"spdkImagePullPolicy,omitempty"`

	// SpdkProxyImage overrides the SPDK proxy image for this node.
	// +optional
	// +simplyblock:invisible
	SpdkProxyImage string `json:"spdkProxyImage,omitempty"`

	// SpdkProxyImagePullPolicy controls when that image is pulled. It is stated
	// apart from SpdkImagePullPolicy because a node may pin the proxy and follow
	// the SPDK image, and it carries the same not-yet-spent caveat: the template
	// the control plane renders writes Always for both containers.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default=Always
	// +optional
	// +simplyblock:invisible
	SpdkProxyImagePullPolicy corev1.PullPolicy `json:"spdkProxyImagePullPolicy,omitempty"`

	// SpdkSystemMemory is the memory the control plane starts this node's SPDK
	// with, as a size string such as 4G or 512M. It can be raised, because a
	// node whose device count grew legitimately needs more, and who may raise it
	// is decided at admission.
	//
	// Deprecated: the control plane sizes SPDK's memory itself, and the field is
	// removed in the next release. It is still sent when the node is added, so a
	// node that had it raised keeps that memory through a rebuild or a
	// migration, and the node reports a Deprecated condition while it is set.
	// +kubebuilder:validation:Pattern=`^[0-9]+(G|GI|GB|GiB|M|MI|MB|MiB|g|gi|gb|gib|m|mi|mb|mib)?$`
	// +optional
	// +simplyblock:invisible
	SpdkSystemMemory string `json:"spdkSystemMemory,omitempty"`

	// ReservedSystemCPU is the CPU set held back from SPDK for the system, as a
	// core list such as 0,1 or 0-3.
	//
	// It is per node and not per cluster because it names core ids: 0,1 on a
	// sixteen-core worker and 0,1 on a ninety-six-core worker are different
	// fractions of the machine, and a fleet whose groups differ in core count
	// has no one list that is right for all of them.
	// StorageCluster.spec.storageNodes.reservedSystemCPU is the fleet's value,
	// which the pod carries as an environment variable, and this overrides it
	// for the node that states it.
	//
	// On OpenShift the value reaches the kubelet through a KubeletConfig for
	// the machine config pool rather than through the node alone, so nodes
	// sharing a pool that disagree are writing over one another's pool
	// configuration. It carries no immutability marker, because the CPUs a
	// machine holds back are a tuning decision rather than a layout one, and
	// the webhook that guards spec.config is what decides who may retune
	// them.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$`
	// +optional
	// +simplyblock:invisible
	ReservedSystemCPU string `json:"reservedSystemCPU,omitempty"`

	// JournalManager tunes the journal manager count and per-device capacity
	// share for this node. Immutable: both are on-disk layout, fixed when the
	// devices were partitioned.
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	JournalManager *JournalManagerSpec `json:"journalManager,omitempty"`

	// DeviceNames names the devices to use. An entry is a PCI address
	// ("0000:5e:00.0") or a device path ("/dev/sdb,") which are the two classes
	// simplyblock accepts as backend storage, and a bare name ("nvme0n1") is read
	// as a path under /dev. One list carries both spellings, and every entry is of
	// the class its cluster declares in StorageCluster.spec.deviceClass: a list
	// mixing the two, or naming the class the cluster is not, is rejected by the
	// StorageNode validating webhook. It is where a node states its devices, and
	// only the operator changes it: a migration adds the drives it bound on the
	// target host, so they survive a later rebuild of the node, and the
	// controller folds the deprecated pcieAllowList into it. The webhook
	// refuses a change from anyone else; an immutability marker would refuse the
	// migration too.
	// +kubebuilder:validation:items:Pattern=`^([0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]|/dev/[a-zA-Z0-9._:/-]+|[a-zA-Z0-9._-]+)$`
	// +optional
	// +simplyblock:operatorManaged
	DeviceNames []string `json:"deviceNames,omitempty"`

	// PcieAllowList selects devices by PCI address. Each entry is a PCI address
	// in domain:bus:device.function form, such as 0000:3b:00.0.
	//
	// Deprecated: a node states its devices in deviceNames, and the field is
	// removed in the next release. The StorageNode controller folds it into
	// deviceNames and clears it, which is why it is operator-managed rather
	// than immutable, and until then it is merged into PCI_ALLOWED. A node
	// migrated on a v26.4.0 beta has its target's drives here.
	// +kubebuilder:validation:items:Pattern=`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`
	// +optional
	// +simplyblock:operatorManaged
	// +simplyblock:invisible
	PcieAllowList []string `json:"pcieAllowList,omitempty"`

	// PcieDenyList excludes devices by PCI address, in the same form as
	// pcieAllowList. It and the two filters below belong to an NVMe cluster:
	// the webhook refuses them on a cluster whose deviceClass is LogicalBlock,
	// because a logical block device has no PCI address to match.
	//
	// Deprecated: removed in the next release. It is still rendered, and the
	// node reports a Deprecated condition while it is set.
	// +kubebuilder:validation:items:Pattern=`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	PcieDenyList []string `json:"pcieDenyList,omitempty"`

	// PcieModel filters devices by PCI model string.
	//
	// Deprecated: removed in the next release. It is still rendered, and the
	// node reports a Deprecated condition while it is set.
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	PcieModel string `json:"pcieModel,omitempty"`

	// DriveSizeRange filters devices by size.
	//
	// Deprecated: removed in the next release. It is still rendered, and the
	// node reports a Deprecated condition while it is set.
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	DriveSizeRange string `json:"driveSizeRange,omitempty"`

	// MgmtInterface is the management NIC this node binds. Unset, the cluster's
	// spec.storageNodes.mgmtInterface applies, which is what a node created before
	// the interface was stated per node carries.
	// +optional
	// +k8s:immutable
	MgmtInterface string `json:"mgmtInterface,omitempty"`

	// DataInterfaces are the host NICs this node serves data on, for a cluster
	// whose data network is a hostInterface. Unset, the cluster's
	// spec.storageNodes.dataInterfaces applies.
	// +optional
	// +k8s:immutable
	DataInterfaces []string `json:"dataInterfaces,omitempty"`

	// FailureDomain is the label of the fault group this node belongs to
	// such as rack-b, naming the physical grouping it shares with its peers rather
	// than indexing it. Required when the cluster has enableFailureDomains set,
	// and provisioning is held with a FailureDomainMissing event until it is
	// present. Immutable once set, which is what makes it fillable later and then
	// frozen: chunk placement was computed from it.
	//
	// The value takes the shape of a Kubernetes label value, because that is what
	// it is seeded from where a cluster carries topology labels at all.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([-_.a-zA-Z0-9]*[a-zA-Z0-9])?$`
	// +optional
	// +k8s:immutable
	FailureDomain string `json:"failureDomain,omitempty"`

	// Site is the replication site this node belongs to, one of the cluster's two
	// sites, copied from the ClusterDeploymentConfig node group that produced the
	// node. Required when the cluster has enableSyncReplication=true. Immutable: a
	// host sits entirely on one site for the cluster's life.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`
	// +optional
	// +k8s:immutable
	Site string `json:"site,omitempty"`

	// Expand marks this node as an addition to an already-active cluster, which
	// the control plane reads as a request to rebalance onto it rather than to
	// treat it as part of an initial layout. Immutable once set: it describes how
	// the node joined rather than what it is.
	// +optional
	// +k8s:immutable
	Expand *bool `json:"expand,omitempty"`
}

// StorageNodeSpec is the desired state of one backend storage node, meaning one
// SPDK process bound to one NUMA socket of one Kubernetes worker.
// +kubebuilder:validation:XValidation:rule="(has(self.stretched) && self.stretched.remote) || (has(self.workerNode) && size(self.workerNode) > 0)",message="workerNode is required for a node of this site"
// +kubebuilder:validation:XValidation:rule="has(self.stretched) == has(oldSelf.stretched)",message="stretched cannot be added to or removed from an existing node"
type StorageNodeSpec struct {
	// ClusterRef names the StorageCluster this node belongs to. The cluster also
	// owns this object by controller reference, so deleting the cluster deletes
	// its nodes.
	//
	// Bounded at what a StorageCluster name may be, since a longer value names
	// nothing that can exist.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Required
	// +k8s:immutable
	ClusterRef string `json:"clusterRef"`

	// NodeSet is the name of the group in ClusterDeploymentConfig.nodeSets[] this
	// node was declared under. It is a label rather than a reference: nothing is
	// fetched by it, and it exists so that a node can be traced back to the
	// document that produced it.
	// +optional
	// +k8s:immutable
	NodeSet string `json:"nodeSet,omitempty"`

	// WorkerNode is the Kubernetes worker hostname this node runs on. It is not
	// immutable, because a migration re-points it, but a change made by anything
	// outside the operator's namespace is rejected. Required for every node of
	// this site; a remote node (stretched.remote) runs on no worker of this
	// cluster and leaves it empty.
	// +optional
	// +simplyblock:operatorManaged
	WorkerNode string `json:"workerNode,omitempty"`

	// SocketID is the NUMA socket this node is bound to, as declared in the node
	// set's socket list, so 0 or 1. With NodeIndex it decomposes Slot into the
	// pair a person reads; nothing but a print column consumes either.
	//
	// It is not marked immutable, because where a node sits is a fact about the
	// host it runs on and a relocation moves it: the target worker's free socket
	// is not necessarily the source's. The StorageNode validating webhook
	// rejects a change made by an identity outside the operator's namespace,
	// which is the same treatment WorkerNode takes and for the same reason.
	// +optional
	// +simplyblock:operatorManaged
	// +simplyblock:advanced
	SocketID string `json:"socketId,omitempty"`

	// NodeIndex is the position among the nodes sharing this socket, in
	// 0..nodesPerSocket-1. See SocketID, whose guard it shares.
	// +kubebuilder:validation:Minimum=0
	// +optional
	// +simplyblock:operatorManaged
	// +simplyblock:advanced
	NodeIndex *int32 `json:"nodeIndex,omitempty"`

	// Slot is which storage-node slot on this worker the object occupies, counted
	// from zero. A worker runs one node per socket per nodesPerSocket, and the
	// slot is the position among them. It is the identity the operator keys on:
	// the topology label the CSI driver reads is
	// storage.simplyblock.io/storage-node-uuid.<clusterUUID>.<slot>, and the slot
	// outlives the node filling it, because only the UUID behind it changes when a
	// node is replaced or relocated.
	// +kubebuilder:validation:Minimum=0
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	Slot *int32 `json:"slot,omitempty"`

	// Config is this node's complete configuration, copied from the
	// ClusterDeploymentConfig entry that produced it. It is a copy rather than a
	// projection, because that document is ephemeral: nothing reads it once the
	// node exists, deleting it changes nothing, and editing it reaches only nodes
	// created afterward.
	// +kubebuilder:validation:Required
	Config StorageNodeConfig `json:"config"`

	// Stretched marks a node of a stretched cluster that is listed here but
	// belongs to the other site. Unset on every node of this site and on a
	// standalone cluster. Cannot be added or removed after creation.
	// +optional
	// +simplyblock:invisible
	Stretched *StretchedNodeSpec `json:"stretched,omitempty"`
}

// StretchedNodeSpec describes a node of a stretched cluster's other site.
type StretchedNodeSpec struct {
	// Remote marks a node of the other site, listed on this cluster from the
	// control plane so that either site shows every node. A remote node runs no
	// workload on this cluster, admits no StorageNodeOps, and is recreated from
	// the control plane if deleted; its own site's operator manages it.
	// Immutable.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	Remote bool `json:"remote,omitempty"`
}

// NodeLatencyMetrics is the fio-measured 4K NVMe-oF write latency of one backend
// storage node, which is the denominator of the rebalancer's deviation signal.
//
// It is a node's reading and it lives on the node. The retired StorageNodeSet
// collected one entry per node in a fleet-wide list, which made every node's
// measurement a write to one object shared by all of them.
type NodeLatencyMetrics struct {
	// NodeUUID is the backend storage node the reading was taken against. It is
	// carried beside the reading rather than inferred from status.uuid, because a
	// baseline measured against one backend node stops describing the slot once a
	// replacement fills it.
	// +kubebuilder:validation:Required
	NodeUUID string `json:"nodeUUID"`

	// BaselineP50NS is the p50 write latency, in nanoseconds, of the initial
	// empty-cluster benchmark.
	// +kubebuilder:validation:Minimum=0
	// +optional
	BaselineP50NS int64 `json:"baselineP50NS,omitempty"`

	// BaselineP99NS is the p99 write latency, in nanoseconds, of the same
	// benchmark.
	// +kubebuilder:validation:Minimum=0
	// +optional
	BaselineP99NS int64 `json:"baselineP99NS,omitempty"`

	// BaselineMeasuredAt is when the baseline was established.
	// +optional
	BaselineMeasuredAt *metav1.Time `json:"baselineMeasuredAt,omitempty"`
}

// StorageNodeDevices counts the NVMe devices on a node and how many of them are
// online. It is a summary rather than an inventory: per-device capacity, health,
// and conditions belong to StorageDevice.
//
// Neither field takes omitempty. Zero online devices is the condition worth
// seeing, and a field that disappears at zero would report it as nothing at all. A
// node the control plane has not reported on is the absent parent instead.
type StorageNodeDevices struct {
	// Online is how many of the node's devices the control plane reports as
	// usable.
	// +kubebuilder:validation:Minimum=0
	Online int32 `json:"online"`

	// Total is how many devices the node has.
	// +kubebuilder:validation:Minimum=0
	Total int32 `json:"total"`
}

// StorageNodeCapacity is a node's storage occupancy, as the control plane last
// measured it.
//
// It carries the same two numbers as a device's capacity, because a node's is the
// sum of its devices' and a reader comparing the two should not have to reconcile
// different shapes. It is written only when the reading has moved materially: a
// sample that changed by a few blocks is not worth an etcd write, and writing
// every sample would make the reconciler retrigger itself on its own status
// update.
type StorageNodeCapacity struct {
	// TotalBytes is the storage the node's devices provide.
	// +kubebuilder:validation:Minimum=0
	// +optional
	TotalBytes *int64 `json:"totalBytes,omitempty"`

	// UsedBytes is what they currently hold.
	// +kubebuilder:validation:Minimum=0
	// +optional
	UsedBytes *int64 `json:"usedBytes,omitempty"`

	// SampledAt is when the control plane took the reading. It is not when the
	// object was written, and it may be considerably older if metrics collection
	// has stopped.
	// +optional
	SampledAt *metav1.Time `json:"sampledAt,omitempty"`
}

// StorageNodeResources groups the compute and storage figures the control plane
// reports for a node.
type StorageNodeResources struct {
	// CPU is the number of SPDK cores allocated to this node.
	// +optional
	CPU *int32 `json:"cpu,omitempty"`

	// Memory is the SPDK memory allocation the control plane reports.
	// +optional
	Memory string `json:"memory,omitempty"`

	// Volumes is the current number of logical volumes on this node.
	// +optional
	Volumes *int32 `json:"volumes,omitempty"`

	// Devices summarizes the node's NVMe devices. Absent until the control plane
	// has reported, which is what tells a node that has not reported from one that
	// genuinely has no devices.
	// +optional
	Devices *StorageNodeDevices `json:"devices,omitempty"`

	// Capacity is how much of the node's storage is in use, summed over its
	// devices. It is a measurement rather than a declaration, so it is absent
	// until something has measured it, and it lags reality by the interval at
	// which the control plane's metrics are scraped.
	// +optional
	Capacity *StorageNodeCapacity `json:"capacity,omitempty"`
}

// StorageNodePorts groups the addresses and ports a node listens on.
type StorageNodePorts struct {
	// Management is the management IP address of the node.
	// +optional
	Management string `json:"management,omitempty"`

	// The NVMe-oF fabric port.
	// +optional
	NvmeOf *int32 `json:"nvmeof,omitempty"`

	// Lvol is the logical-volume subsystem port.
	// +optional
	Lvol *int32 `json:"lvol,omitempty"`

	// Rpc is the RPC and management API port.
	// +optional
	Rpc *int32 `json:"rpc,omitempty"`
}

// StorageNodeStatus is the observed state of one storage node.
type StorageNodeStatus struct {
	// Phase is the operator's own view of this node, and the field its
	// provisioning branches on.
	// +optional
	Phase StorageNodePhase `json:"phase,omitempty"`

	// Step is the position of the provisioning machine. The value is one of the
	// steps that machine declares.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['CheckingHost','CheckingConfig','CheckingNetwork','AwaitingSlot','Posting','Resolving','Adopting','AwaitingWorker']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// UUID is the backend node UUID. Empty means the node has neither been
	// provisioned nor adopted, and non-empty means steady state.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// NodeAddTaskID is the control-plane task the last add of this node created. It is how
	// a node that is still being added reads why its own add is failing.
	// +optional
	NodeAddTaskID string `json:"nodeAddTaskID,omitempty"`

	// Status is the lifecycle the control plane reports: online, suspended,
	// offline, in_creation, in_restart, in_shutdown, unreachable, or timeout. The
	// values are the control plane's, which is why they are neither PascalCase nor
	// constrained by an Enum here.
	// +optional
	Status string `json:"status,omitempty"`

	// Health is the health flag the control plane reports.
	// +optional
	Health bool `json:"health"`

	// Hostname is the node hostname as the control plane reports it.
	// +optional
	Hostname string `json:"hostname,omitempty"`

	// Uptime is the node uptime as the control plane reports it.
	// +optional
	Uptime string `json:"uptime,omitempty"`

	// Resources groups the reported compute and storage figures.
	// +optional
	Resources *StorageNodeResources `json:"resources,omitempty"`

	// Ports groups the reported addresses and ports.
	// +optional
	Ports *StorageNodePorts `json:"ports,omitempty"`

	// FailureDomain is the failure-domain label the control plane actually
	// assigned, which is not necessarily the one spec.config.failureDomain
	// requested.
	// +optional
	FailureDomain string `json:"failureDomain,omitempty"`

	// ActiveOpsRef names the StorageNodeOps currently allowed to touch this node.
	// Empty when none is running.
	// +optional
	ActiveOpsRef string `json:"activeOpsRef,omitempty"`

	// SpdkImage is the SPDK image the control plane reports it starts this node
	// with. Empty when the control plane does not report one.
	// +optional
	SpdkImage string `json:"spdkImage,omitempty"`

	// SpdkProxyImage is the SPDK proxy image the control plane reports for this
	// node.
	// +optional
	SpdkProxyImage string `json:"spdkProxyImage,omitempty"`

	// DesiredSpdkImage is the SPDK image this node should run: its own
	// spec.config.spdkImage, else its cluster's spec.storageNodes.spdkImage,
	// else the control plane's default. Every restart the operator requests
	// carries it.
	// +optional
	DesiredSpdkImage string `json:"desiredSpdkImage,omitempty"`

	// DesiredSpdkProxyImage is the SPDK proxy image this node should run,
	// resolved like DesiredSpdkImage.
	// +optional
	DesiredSpdkProxyImage string `json:"desiredSpdkProxyImage,omitempty"`

	// ImagesCurrent is true when the node runs its desired images and false
	// when it does not, so a restart is due. Unset when the control plane
	// reports no images and the answer is unknown.
	// +optional
	ImagesCurrent *bool `json:"imagesCurrent,omitempty"`

	// LatencyMetrics holds the fio-measured NVMe-oF baseline the volume
	// rebalancer reads.
	// +optional
	LatencyMetrics *NodeLatencyMetrics `json:"latencyMetrics,omitempty"`

	// Network records, per storage network, what the node's SPDK pod reported
	// and whether the attachment matches the declaration. A node on the host
	// network has no entries.
	// +listType=map
	// +listMapKey=network
	// +optional
	Network []NodeNetworkStatus `json:"network,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as the
	// node moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// Remediation is what Kubernetes knows about this node's host, reported
	// for the two-node arbiter as positive fencing evidence.
	// +optional
	Remediation *NodeRemediationStatus `json:"remediation,omitempty"`

	// LastTermination is the latest end of this node's SPDK process, as the
	// node agent recorded and classified it: what ended it, the core it left,
	// and the analysis of that core. The control plane keeps the history
	// (sbctl sn list-spdk-terminations).
	// +optional
	LastTermination *StorageNodeTermination `json:"lastTermination,omitempty"`

	// Conditions are the node's standard conditions. Deprecated is True while
	// the spec sets a field that is removed in the next release, and names
	// them.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// StorageNodeTermination is one end of a node's SPDK process
// (design-spdk-termination-capture.md §9.1).
type StorageNodeTermination struct {
	// ID is the control plane's id of this end.
	ID string `json:"id"`

	// EndedAt is when the process ended, as the control plane recorded it.
	// +optional
	EndedAt string `json:"endedAt,omitempty"`

	// Category is what ended it, in the control plane's words: self_abort_jc,
	// self_abort_lvstore, self_abort, seg_fault, fatal_signal,
	// killed_by_snodeapi, killed_by_kubernetes, killed_by_docker, exited or
	// unknown.
	Category string `json:"category"`

	// Cause narrows the category: jcerr, thread_hang, unrecoverable_stripe,
	// oom, rpc_hang and the like.
	Cause string `json:"cause"`

	// Detail is what the control plane knows beyond the cause, such as the
	// deadline a restart missed.
	// +optional
	Detail string `json:"detail,omitempty"`

	// Planned is true for an end asked for on purpose: shutdown, removal,
	// cluster delete.
	// +optional
	Planned bool `json:"planned,omitempty"`

	// KillReason is why the control plane asked for a kill, when it did.
	// +optional
	KillReason string `json:"killReason,omitempty"`

	// ExitCode is the container's exit code, absent when it was not read.
	// +optional
	ExitCode *int32 `json:"exitCode,omitempty"`

	// ImageDigest is the image the process ran, as the container runtime
	// reported it: the one whose symbols match a core.
	// +optional
	ImageDigest string `json:"imageDigest,omitempty"`

	// Core is the core the process left, as the node agent found it.
	// +optional
	Core string `json:"core,omitempty"`

	// CoreAnalysis is what gdb made of the core, for an end that crashed.
	// +optional
	CoreAnalysis *StorageNodeCoreAnalysis `json:"coreAnalysis,omitempty"`
}

// The states of a core analysis.
const (
	CoreAnalysisPending  = "Pending"
	CoreAnalysisAnalyzed = "Analyzed"
	CoreAnalysisFailed   = "Failed"
)

// StorageNodeCoreAnalysis is the result of the Job that ran gdb over a crashed
// SPDK's core, from the image that crashed (design-spdk-termination-capture.md
// §9.3).
type StorageNodeCoreAnalysis struct {
	// State is Pending while the Job runs, then Analyzed or Failed.
	// +kubebuilder:validation:Enum=Pending;Analyzed;Failed
	State string `json:"state"`

	// Job is the analysis Job's name.
	// +optional
	Job string `json:"job,omitempty"`

	// Image is the image the Job ran gdb from.
	// +optional
	Image string `json:"image,omitempty"`

	// Signal is the signal the process died of, as gdb read it from the core.
	// +optional
	Signal string `json:"signal,omitempty"`

	// Frames are the faulting thread's top frames, innermost first.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Frames []string `json:"frames,omitempty"`

	// Output is where the full gdb output is on the worker.
	// +optional
	Output string `json:"output,omitempty"`

	// Message says why an analysis failed, or why a Pending one waits.
	// +optional
	Message string `json:"message,omitempty"`

	// Attempts is how many analysis Jobs were started. The worker can refuse
	// the pod before it runs, as a worker under DiskPressure does, and the
	// abort's own core can be what put it there; the analysis is then tried
	// again, a few times.
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// RetryAt is when a refused analysis is started again.
	// +optional
	RetryAt *metav1.Time `json:"retryAt,omitempty"`
}

// v1alpha2 is the storage version in the manifests this repository ships, which
// are the ones a fresh install applies. An upgrade of an existing cluster reaches
// it through the storage rewrite rather than through this marker, for the reason
// storagenodeops_types.go states.
//
// The name is bounded at a label's 63 bytes, because the StorageDevice mirror
// writes it into storage.simplyblock.io/node on every device this node reports.
// The operator's own names fit by construction — the formula that builds them
// carries the same limit — and the rule is what holds a node somebody authored
// to the same bound (design-api-upgrade.md §19.1, §19.4).
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="a StorageNode name is at most 63 characters, because it is written into the storage.simplyblock.io/node label on every StorageDevice of this node"
// +kubebuilder:storageversion
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=sn
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef"
// +kubebuilder:printcolumn:name="Worker",type=string,JSONPath=".spec.workerNode"
// +kubebuilder:printcolumn:name="Socket",type=string,JSONPath=".spec.socketId"
// +kubebuilder:printcolumn:name="Slot",type=integer,JSONPath=".spec.slot"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=".status.status"
// +kubebuilder:printcolumn:name="Health",type=boolean,JSONPath=".status.health"
// +kubebuilder:printcolumn:name="Images",type=boolean,JSONPath=".status.imagesCurrent"
// +kubebuilder:printcolumn:name="UUID",type=string,JSONPath=".status.uuid",priority=1
// +kubebuilder:printcolumn:name="FD",type=string,JSONPath=".status.failureDomain",priority=1
// +kubebuilder:printcolumn:name="Site",type=string,JSONPath=".spec.config.site",priority=1
// +kubebuilder:printcolumn:name="Remote",type=boolean,JSONPath=".spec.stretched.remote",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageNode is one backend storage node: one SPDK process bound to one NUMA
// socket of one Kubernetes worker. One object exists per (workerNode, slot) pair,
// owned by the StorageCluster it belongs to.
type StorageNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageNodeSpec   `json:"spec,omitempty"`
	Status StorageNodeStatus `json:"status,omitempty"`
}

// Hub marks this version as the conversion hub for StorageNode.
func (*StorageNode) Hub() {}

// +kubebuilder:object:root=true

// StorageNodeList contains a list of StorageNode.
type StorageNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StorageNode{}, &StorageNodeList{})
}

// NodeNetworkPhase is where a node's attachment to one network stands.
// +kubebuilder:validation:Enum=Pending;Attached;Mismatched;Unavailable
type NodeNetworkPhase string

const (
	// NodeNetworkPhasePending means the pod has not reported the network; on
	// the pod network, that the Service in front of the pod does not exist yet.
	NodeNetworkPhasePending NodeNetworkPhase = "Pending"

	// NodeNetworkPhaseAttached means the pod holds the declared address; on the
	// pod network, that the pod runs behind its Service.
	NodeNetworkPhaseAttached NodeNetworkPhase = "Attached"

	// NodeNetworkPhaseMismatched means the pod holds a different address from
	// the one the node states.
	NodeNetworkPhaseMismatched NodeNetworkPhase = "Mismatched"

	// NodeNetworkPhaseUnavailable means the interface the pod held is gone; on
	// the pod network, that the Service exists and the pod does not run.
	NodeNetworkPhaseUnavailable NodeNetworkPhase = "Unavailable"
)

// NodeNetworkStatus is what a node's SPDK pod reports for one network.
type NodeNetworkStatus struct {
	// Network is the name of the cluster network.
	Network string `json:"network"`

	// Interface is the interface's name inside the pod.
	// +optional
	Interface string `json:"interface,omitempty"`

	// Assigned is the node's address on the network, with its prefix length: the
	// one the operator took from the network's address pool, or, for a network
	// with no pool, the one the NIC the definition moves holds on the worker. It
	// is chosen once, before the node is added, and never changes, so the node
	// keeps it across restarts and reboots. It is empty until it is chosen.
	// +optional
	Assigned string `json:"assigned,omitempty"`

	// Resource is the extended resource the SPDK pod requests for the network's
	// device, from the definition's k8s.v1.cni.cncf.io/resourceName annotation:
	// a device plugin (an SR-IOV VF pool) hands the device out only to a pod
	// that requests it. It is recorded with the address, before the node is
	// added, and is empty for a definition whose plugin creates the interface
	// itself or names its device.
	// +optional
	Resource string `json:"resource,omitempty"`

	// Address is the address the pod reported.
	// +optional
	Address string `json:"address,omitempty"`

	// HostReachable is whether the initiators on the workers can reach the
	// address, which a volume attach needs. It is unset until the reachability
	// gate has run.
	// +optional
	HostReachable *bool `json:"hostReachable,omitempty"`

	// Phase is where the attachment stands.
	Phase NodeNetworkPhase `json:"phase"`
}
