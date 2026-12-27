// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// StoragePool in the shape design-storagepool.md specifies: one tenancy unit
// within a StorageCluster, with its own capacity limit and QoS ceilings.
//
// The kind shipped under v1alpha1 and this version supersedes it, so the spoke
// beside the older type converts between the two. What moves (§11):
//
//   - spec.clusterName becomes spec.clusterRef, matching every other reference
//     in the group.
//   - spec.capacityLimit, spec.logicalVolumeMaxSize, and spec.qos.* regroup under
//     spec.limits, which is what the pool as a whole is held to.
//   - spec.storageClassParameters.* regroups under spec.volumeDefaults, which is
//     what each volume in the pool gets. The two groups now use the same units,
//     so a reader can compare a pool's ceiling against a volume's.
//   - spec.dhchap becomes spec.volumeDefaults.enableDHCHAP, and encryption and
//     replicate take the same enable form.
//   - spec.action and spec.status are removed. Both were marked unused and
//     neither ever had an effect; the operations they gestured at are
//     StoragePoolOps.
//
// The grouping is the point of the rework. The registered spec had the pool's
// IOPS ceiling at spec.qos.iops and a volume's default IOPS at
// spec.storageClassParameters.qosRwIops — one an integer, the other a string,
// one enforced against the pool and the other against each volume, both called
// QoS. Naming the groups for what they limit is what makes that legible.

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StoragePoolPhase is where the operator has got to with this pool.
// +kubebuilder:validation:Enum=Pending;Ready;Deleting
type StoragePoolPhase string

const (
	// StoragePoolPhasePending is a pool that has no backend UUID yet, whether
	// because its cluster is not finished or because the create has not landed.
	StoragePoolPhasePending StoragePoolPhase = "Pending"
	// StoragePoolPhaseReady is a pool the control plane has created and that
	// volumes can be provisioned from.
	StoragePoolPhaseReady StoragePoolPhase = "Ready"
	// StoragePoolPhaseDeleting is a pool being torn down, which may be held for
	// a long time behind an assigned class or a bound volume.
	StoragePoolPhaseDeleting StoragePoolPhase = "Deleting"
)

// ThroughputLimits are throughput ceilings in megabytes per second. The unit is
// the field's rather than the value's, which is why the class keys these reach
// spell it out: a parameter map has no type to carry it.
type ThroughputLimits struct {
	// Read is the read-only ceiling, written as max_read_mbytes_per_sec.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Read *int32 `json:"read,omitempty"`

	// Write is the write-only ceiling, written as max_write_mbytes_per_sec.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Write *int32 `json:"write,omitempty"`

	// ReadWrite is the ceiling on both directions together, written as
	// max_mbytes_per_sec. It is not an access mode, which is the confusion the
	// older class key qos_rw_mbytes invited.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReadWrite *int32 `json:"readWrite,omitempty"`
}

// PoolLimits are the ceilings the pool as a whole is held to. They are the
// pool's budget rather than a volume's: a volume's own defaults are in
// StoragePoolSpec.VolumeDefaults, and the two use the same units so that a
// reader can compare them.
// +kubebuilder:validation:XValidation:rule="!has(self.iops) && !has(self.throughput)",message="limits.iops and limits.throughput cannot be set yet"
type PoolLimits struct {
	// Capacity is the total capacity the pool may allocate, written the way an
	// administrator writes one: `10T`, `500G`. Empty is unlimited.
	// +optional
	Capacity string `json:"capacity,omitempty"`

	// MaxVolumeSize is the largest single logical volume the pool will create.
	// Empty is unlimited.
	// +optional
	MaxVolumeSize string `json:"maxVolumeSize,omitempty"`

	// IOPS is the pool-wide ceiling on operations per second, both directions
	// together. Zero is unlimited, which is the control plane's own convention
	// for these values. Not yet settable: the rule on PoolLimits refuses it, and
	// it is immutable so the console shows it locked rather than offering an
	// edit the API server refuses.
	// +kubebuilder:validation:Minimum=0
	// +optional
	// +k8s:immutable
	IOPS *int32 `json:"iops,omitempty"`

	// Throughput is the pool-wide throughput ceiling. Not yet settable, for the
	// reason IOPS is not, and immutable so the console shows it locked.
	// +optional
	// +k8s:immutable
	Throughput *ThroughputLimits `json:"throughput,omitempty"`
}

// VolumeDefaults are the defaults every volume in the pool is created with. They
// are what a StorageClass assigned to this pool is expected to carry in its
// parameters, which is how they reach the CSI driver, and the whole block is
// immutable once set for that reason: StorageClass.parameters is immutable in
// the Kubernetes API, so a pool whose defaults changed would have a class the
// operator cannot update and a spec that no longer describes it.
//
// The striping rules repeat what the CSI driver refuses at CreateVolume, so a
// pool that could never provision a volume is refused when it is written rather
// than on every claim. Whether the width fits the cluster is the admission
// webhook's, since it needs the cluster's storage nodes.
//
// The pNFS rules do the same for a pool whose filesystem is pnfs: the CSI
// driver refuses a striped pNFS claim, and one with client-side compression or
// deduplication, so the pool's claims would stay Pending.
// +kubebuilder:validation:XValidation:rule="!has(self.stripeSize) || (has(self.stripeWidth) && self.stripeWidth >= 2)",message="stripeSize requires a stripeWidth of 2 or more"
// +kubebuilder:validation:XValidation:rule="!has(self.stripeWidth) || self.stripeWidth < 2 || !((has(self.enableClientCompression) && self.enableClientCompression) || (has(self.enableClientDeduplication) && self.enableClientDeduplication))",message="a striped volume (stripeWidth of 2 or more) cannot use client-side compression or deduplication"
// +kubebuilder:validation:XValidation:rule="!has(self.stripeWidth) || self.stripeWidth < 2 || !(has(self.enableReplication) && self.enableReplication)",message="a striped volume (stripeWidth of 2 or more) cannot be replicated"
// +kubebuilder:validation:XValidation:rule="!has(self.filesystem) || self.filesystem != 'pnfs' || !has(self.stripeWidth) || self.stripeWidth < 2",message="a pNFS pool (filesystem: pnfs) cannot be striped"
// +kubebuilder:validation:XValidation:rule="!has(self.filesystem) || self.filesystem != 'pnfs' || !((has(self.enableClientCompression) && self.enableClientCompression) || (has(self.enableClientDeduplication) && self.enableClientDeduplication))",message="a pNFS pool (filesystem: pnfs) cannot use client-side compression or deduplication"
type VolumeDefaults struct {
	// IOPS is each volume's ceiling on operations per second, both directions
	// together. Zero is unlimited. It is written into the class as max_iops.
	// +kubebuilder:validation:Minimum=0
	// +optional
	IOPS *int32 `json:"iops,omitempty"`

	// Throughput is each volume's throughput ceiling, in megabytes per second.
	// +optional
	Throughput *ThroughputLimits `json:"throughput,omitempty"`

	// Filesystem is what a volume is formatted with. The values are the kernel's
	// names for filesystems, which is why they are not recased: this group did
	// not invent the words.
	//
	// pnfs is the exception: it makes every volume of the pool a pNFS export,
	// which ReadWriteMany claims and the buckets of an ObjectStore need. The
	// export's own filesystem is the metadata server's, so pnfs names a kind of
	// volume rather than a format. A pNFS pool cannot be striped, cannot use
	// client-side compression or deduplication, and cannot restrict
	// allowedNodes. A pool for buckets also states
	// storageClass.volumeBindingMode: Immediate, since no pod mounts a bucket's
	// claim.
	//
	// ext4 is no longer created. The value stays in the enum so that a pool that
	// already has it can still be read and updated, and a new pool cannot state it.
	// +kubebuilder:validation:Enum=ext4;xfs;pnfs
	// +kubebuilder:validation:XValidation:rule="self != 'ext4' || (oldSelf.hasValue() && oldSelf.value() == 'ext4')",message="ext4 is no longer supported for new pools: use xfs",optionalOldSelf=true
	// +kubebuilder:default=xfs
	// +optional
	Filesystem string `json:"filesystem,omitempty"`

	// EnableCompression compresses logical volumes.
	// +optional
	EnableCompression *bool `json:"enableCompression,omitempty"`

	// EnableClientCompression compresses each volume on the node that consumes
	// it (VDO), before a write ever reaches the wire, rather than on the storage
	// node. Distinct from EnableCompression, and independent of
	// EnableClientDeduplication: either, both, or neither may be set. A volume
	// requesting this is pinned to a node whose kernel can run dm-vdo.
	// +optional
	EnableClientCompression *bool `json:"enableClientCompression,omitempty"`

	// EnableClientDeduplication deduplicates each volume on the node that
	// consumes it (VDO), independent of EnableClientCompression. It carries a
	// significant fixed RAM cost per volume for VDO's index, so it is meant for
	// the pools where duplicate data is actually expected (VM images, container
	// layers, backup targets) rather than enabled by default.
	// +optional
	EnableClientDeduplication *bool `json:"enableClientDeduplication,omitempty"`

	// EnableReplication replicates logical volumes.
	// +optional
	EnableReplication *bool `json:"enableReplication,omitempty"`

	// EnableDHCHAP authenticates NVMe-oF connections to this pool's volumes.
	// Authentication is only enforced when AllowedNodes is non-empty, because
	// the generated class gets its node selector from that list and a class's
	// parameters cannot be edited afterward.
	// +optional
	EnableDHCHAP *bool `json:"enableDHCHAP,omitempty"`

	// PriorityClass is the I/O service class the pool's volumes run in: the
	// name of one of the cluster's spec.serviceClasses.classes. Omitted, they
	// run in Default. A volume whose class the cluster does not define is not
	// created.
	// +optional
	PriorityClass string `json:"priorityClass,omitempty"`

	// Fabric is the storage fabric a volume is served over, defaulting to the
	// cluster's.
	// +optional
	Fabric string `json:"fabric,omitempty"`

	// MaxNamespacesPerSubsystem caps how many namespaces share one NVMe-oF
	// subsystem.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxNamespacesPerSubsystem *int32 `json:"maxNamespacesPerSubsystem,omitempty"`

	// Tune2fsReservedBlocks was the ext4 reserved-block percentage.
	//
	// Deprecated: the driver no longer creates ext4 filesystems and ignores it.
	// +optional
	Tune2fsReservedBlocks string `json:"tune2fsReservedBlocks,omitempty"`

	// StripeWidth stripes each volume across this many storage nodes of the
	// cluster: the CSI driver creates that many logical volumes of equal size,
	// each on a different node, and the node consuming the volume stripes them
	// into one device with LVM. Omitted, 0, or 1 is an ordinary volume. It has to
	// be no more than the cluster's storage nodes, or every claim is refused, and
	// it cannot be combined with client-side compression or deduplication or with
	// replication. Written into the class as stripe_width
	// (csi-driver/docs/striped-volumes.md).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128
	// +optional
	StripeWidth *int32 `json:"stripeWidth,omitempty"`

	// StripeSize is how much of a striped volume each member takes before the
	// next one does. Omitted, the CSI driver uses 64Ki. Requires a StripeWidth of
	// 2 or more. Written into the class as stripe_size.
	// +kubebuilder:validation:Enum="4Ki";"8Ki";"16Ki";"32Ki";"64Ki";"128Ki";"256Ki";"512Ki";"1Mi"
	// +optional
	StripeSize string `json:"stripeSize,omitempty"`
}

// PoolStorageClass is the StorageClass the operator writes for the pool. Its
// parameters are the pool's volumeDefaults, and these fields are the rest of
// the class. A field left out takes the default named on it.
type PoolStorageClass struct {
	// ReclaimPolicy is what happens to a volume's data when its claim is
	// deleted: Delete removes the volume, and Retain keeps it until an
	// administrator deletes the PersistentVolume.
	// +kubebuilder:validation:Enum=Delete;Retain
	// +kubebuilder:default=Delete
	// +optional
	ReclaimPolicy corev1.PersistentVolumeReclaimPolicy `json:"reclaimPolicy,omitempty"`

	// VolumeBindingMode is when a claim is bound. WaitForFirstConsumer creates
	// the volume once a pod using it is scheduled, so it is placed where the
	// pod runs. Immediate creates it as soon as the claim is written.
	// +kubebuilder:validation:Enum=WaitForFirstConsumer;Immediate
	// +kubebuilder:default=WaitForFirstConsumer
	// +optional
	VolumeBindingMode storagev1.VolumeBindingMode `json:"volumeBindingMode,omitempty"`

	// DisableVolumeExpansion stops claims of the class from being resized.
	// Omitted or false, the class allows volume expansion.
	// +optional
	DisableVolumeExpansion bool `json:"disableVolumeExpansion,omitempty"`

	// MountOptions are passed to the mount of every volume of the class, for
	// example `noatime`. Omitted, the class carries none.
	// +optional
	// +listType=atomic
	MountOptions []string `json:"mountOptions,omitempty"`

	// EnableClusterDefault marks the class as the Kubernetes cluster's default
	// StorageClass, so that a claim naming no class is provisioned from this
	// pool. When several classes are marked default, Kubernetes uses the most
	// recently created one, so set it on one pool at most, and only when no
	// other provisioner's class is the default.
	// +optional
	EnableClusterDefault bool `json:"enableClusterDefault,omitempty"`
}

// StoragePoolSpec is the desired state of one tenancy unit within a cluster.
// +kubebuilder:validation:XValidation:rule="!has(self.allowedNodes) || size(self.allowedNodes) == 0 || (has(self.volumeDefaults) && has(self.volumeDefaults.enableDHCHAP) && self.volumeDefaults.enableDHCHAP)",message="allowedNodes requires volumeDefaults.enableDHCHAP to be true"
// +kubebuilder:validation:XValidation:rule="!has(self.allowedNodes) || size(self.allowedNodes) == 0 || !has(self.volumeDefaults) || !has(self.volumeDefaults.filesystem) || self.volumeDefaults.filesystem != 'pnfs'",message="a pNFS pool (volumeDefaults.filesystem: pnfs) cannot restrict allowedNodes, because the metadata server could not authenticate to its volumes"
type StoragePoolSpec struct {
	// ClusterRef names the StorageCluster this pool is carved out of, in this
	// pool's own namespace. The cluster owns this object by controller
	// reference, so deleting the cluster deletes its pools, held behind each
	// pool's own finalizer while classes are assigned or volumes are bound.
	//
	// A supercluster may be named: the pool is then created in every member
	// under this pool's name, and spec.limits.capacity is divided evenly among
	// the members that accept new volumes.
	//
	// Immutable from creation: which cluster a pool is in is its identity.
	//
	// The maximum is what a StorageCluster name may be rather than what a
	// reference may be: a longer value names nothing that can exist, and the
	// reference is immutable, so admitting one creates a pool whose only remedy
	// is deletion.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Required
	// +k8s:immutable
	// +simplyblock:advanced
	ClusterRef string `json:"clusterRef"`

	// AllowedNodes restricts which hosts may carry this pool's volumes, by
	// Kubernetes Node name. Empty means every node in the cluster. Narrowing it
	// stops new volumes landing on the removed nodes and leaves the existing
	// ones where they are. Requires volumeDefaults.enableDHCHAP to be true, and
	// is refused on a pNFS pool (volumeDefaults.filesystem: pnfs): the pNFS
	// metadata server connects to every volume of the pool, and DHCHAP
	// restricted to the allowed nodes would refuse it.
	//
	// The list is left exactly as authored: a name that no longer resolves is
	// dropped from Status.AllowedNodes rather than pruned from here, so a node
	// removed for maintenance and added back under the same name returns to the
	// pools that named it without anybody re-authoring them.
	// +optional
	// +listType=set
	AllowedNodes []string `json:"allowedNodes,omitempty"`

	// Limits are the ceilings the pool as a whole is held to. Mutable: raising a
	// pool's capacity is an ordinary operation the control plane supports, and it
	// does not touch any StorageClass.
	// +optional
	Limits *PoolLimits `json:"limits,omitempty"`

	// VolumeDefaults are what every volume in the pool is created with.
	// Immutable once set, because StorageClass.parameters is immutable in the
	// Kubernetes API: a pool whose defaults changed would have a class the
	// operator cannot update. Changing them means creating a new pool.
	// +optional
	// +k8s:immutable
	VolumeDefaults *VolumeDefaults `json:"volumeDefaults,omitempty"`

	// StorageClass asks the operator to write a StorageClass for this pool, and
	// says how. Present, even as `{}`, the class is written once the pool exists
	// in the control plane, named simplyblock-<namespace>-<cluster>-<pool> and
	// carrying volumeDefaults as its parameters, the DHCHAP node selector
	// included. Absent, no class is written, and classes are assigned to the
	// pool by label instead. A cluster's default pool gets a class either way,
	// named simplyblock-<namespace>-<cluster>.
	//
	// The class is written once and deleted with the pool. A class deleted by
	// hand is not written again, which is how a pool gives its class up.
	// Immutable once set, because a StorageClass's parameters, reclaim policy,
	// and binding mode cannot be changed after it is written. Adding the block
	// to a pool that has none is allowed.
	// +optional
	// +k8s:immutable
	StorageClass *PoolStorageClass `json:"storageClass,omitempty"`
}

// PoolLimitsStatus is what the control plane reports the pool's ceilings
// actually are, which is not necessarily what Limits asked for.
type PoolLimitsStatus struct {
	// Host is the backend host enforcing the pool's QoS.
	// +optional
	Host string `json:"host,omitempty"`

	// Capacity is the capacity limit the control plane is enforcing, written
	// as a quantity. Empty is unlimited.
	// +optional
	Capacity string `json:"capacity,omitempty"`

	// IOPS is the combined ceiling the control plane is enforcing.
	// +optional
	IOPS *int32 `json:"iops,omitempty"`

	// Throughput is the throughput ceiling the control plane is enforcing.
	// +optional
	Throughput *ThroughputLimits `json:"throughput,omitempty"`
}

// PoolMemberStatus is the pool in one member cluster of a supercluster.
type PoolMemberStatus struct {
	// Cluster is the member StorageCluster.
	Cluster string `json:"cluster"`

	// UUID is the backend pool UUID in that member, empty until it is created.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// Phase is this member's pool's phase.
	// +optional
	Phase StoragePoolPhase `json:"phase,omitempty"`

	// Limits are what the member's control plane enforces for its pool. Its
	// capacity is this member's share of spec.limits.capacity.
	// +optional
	Limits *PoolLimitsStatus `json:"limits,omitempty"`

	// Message says why the phase is what it is.
	// +optional
	Message string `json:"message,omitempty"`
}

// StoragePoolStatus is the observed state of one pool.
type StoragePoolStatus struct {
	// Phase is the operator's own view of this pool.
	// +optional
	Phase StoragePoolPhase `json:"phase,omitempty"`

	// UUID is the backend pool UUID. Empty means the pool has not been created.
	// A pool of a supercluster has one backend pool in each member and none of
	// its own, so its UUID stays empty and Members carries each member's.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// Members is the pool in each member, when spec.clusterRef names a
	// supercluster. The pool is Ready once every member that accepts new
	// volumes holds it.
	// +optional
	// +listType=map
	// +listMapKey=cluster
	Members []PoolMemberStatus `json:"members,omitempty"`

	// Status is the lifecycle the control plane reports, in the control plane's
	// own spelling, which is why it carries no Enum here.
	// +optional
	Status string `json:"status,omitempty"`

	// StorageClassNames are the classes assigned to this pool, found by the
	// three storage.simplyblock.io labels a class carries. Empty means no class
	// draws from this pool yet, which is a valid state and what a freshly
	// created cluster's default pool has before anybody writes one. Publishing
	// it is what makes the assignment readable from the pool, and what a
	// deletion is held on.
	// +optional
	// +listType=set
	StorageClassNames []string `json:"storageClassNames,omitempty"`

	// DefaultStorageClassName is the class the operator wrote for this pool:
	// the default pool's, or the one spec.storageClass asked for. It records
	// that the class was created, so a class missing while this is set was
	// deleted deliberately and is not written again.
	// +optional
	DefaultStorageClassName string `json:"defaultStorageClassName,omitempty"`

	// Limits is what the control plane reports the ceilings to be.
	// +optional
	Limits *PoolLimitsStatus `json:"limits,omitempty"`

	// AllowedNodes is Spec.AllowedNodes resolved against the Node objects that
	// exist, which is what the control plane's host list and the per-pool node
	// labels are derived from. An empty list here is not the same as an absent
	// Spec.AllowedNodes: absent means every node, and empty after resolution
	// means the pool can place nothing.
	// +optional
	// +listType=set
	AllowedNodes []string `json:"allowedNodes,omitempty"`

	// ActiveOpsRef names the StoragePoolOps currently allowed to act on this
	// pool. Empty when none is running.
	// +optional
	ActiveOpsRef string `json:"activeOpsRef,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the pool moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// v1alpha2 is the storage version in the manifests this repository ships. A
// fresh install stores this shape from the first write and converts nothing; an
// upgrade of an existing cluster applies the same CRD with storage held at
// v1alpha1 and flips it with the storage rewrite once the conversion webhook is
// serving.
//
// The name is bounded at a label's 63 bytes, because storage.simplyblock.io/pool
// carries it on every StorageClass assigned to this pool. That label is also the
// selector the pool lists its own classes with, so an overlong name is not only
// a write the API server refuses but a read: the pool would never find a class
// it had been given (design-api-upgrade.md §19.1, §19.4).
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="a StoragePool name is at most 63 characters, because it is written into the storage.simplyblock.io/pool label that assigns StorageClasses to this pool"
// +kubebuilder:storageversion
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=sp
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Capacity",type=string,JSONPath=".spec.limits.capacity"
// +kubebuilder:printcolumn:name="Classes",type=string,JSONPath=".status.storageClassNames"
// +kubebuilder:printcolumn:name="UUID",type=string,JSONPath=".status.uuid",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StoragePool carves a StorageCluster into a unit with its own capacity limit
// and QoS ceilings, and it is what a StorageClass is assigned to. It is
// therefore the join between the storage administrator's world and the
// application developer's, a join held together by three labels, an opaque
// parameter map, and a finalizer rather than by the API.
type StoragePool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StoragePoolSpec   `json:"spec,omitempty"`
	Status StoragePoolStatus `json:"status,omitempty"`
}

// Hub marks this version as the conversion hub for StoragePool.
func (*StoragePool) Hub() {}

// +kubebuilder:object:root=true

// StoragePoolList contains a list of StoragePool.
type StoragePoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StoragePool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StoragePool{}, &StoragePoolList{})
}
