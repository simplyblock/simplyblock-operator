// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Conversion of StoragePool between this version and the v1alpha2 hub.
//
// This is the widest conversion in the migration, because the pool is the kind
// whose spec was regrouped rather than only renamed (design-storagepool.md §11,
// design-property-renames.md §2.1 and §2.4):
//
//   - spec.clusterName becomes spec.clusterRef.
//   - spec.capacityLimit, spec.logicalVolumeMaxSize, and spec.qos.* gather under
//     spec.limits, which is what the pool as a whole is held to.
//   - spec.storageClassParameters.* gathers under spec.volumeDefaults, which is
//     what each volume in the pool gets, and the four QoS ceilings stop being
//     strings on the way.
//   - spec.dhchap moves into that block as enableDHCHAP. Encryption has no home
//     there: it is a StorageClass parameter, so storageClassParameters.encryption
//     is stashed (see below).
//   - status.qos becomes status.limits.
//
// **A regrouping allocates its parent only when it has something to put in it**
// (design-property-renames.md §3.3). An all-empty spec.limits or
// spec.volumeDefaults written by the conversion is a value nobody authored, and
// for spec.volumeDefaults it is worse than noise: the field is immutable once
// set, so a pool that arrived with an empty block could never be given a real
// one.
//
// **Nothing that cannot be represented on both sides is allowed to disappear**
// (design-api-upgrade.md §6.2), and the two directions of that have separate
// annotation keys because they are separate problems:
//
//   - A field this version has and the hub removed is stashed on the way *up*
//     under storage.simplyblock.io/v1alpha1-<field> and read back on the way
//     down. spec.action and spec.status are two, and what is preserved is the
//     text a user typed rather than any behavior: both were marked unused here
//     and neither ever had an effect. The third is
//     spec.storageClassParameters.encryption, which the hub leaves to the
//     StorageClass.
//   - A field the hub has and this version cannot express is stashed on the way
//     *down* under storage.simplyblock.io/conversion-<field> and restored on the
//     way up. Without it, every one of them would be lost on each write for as
//     long as v1alpha1 is the storage version, which is not an upgrade-time cost
//     but a per-write one: a controller writing status.phase would read back a
//     pool that had never had a phase.
//
// Both sets are conversion state and nothing else. Nothing but this file reads
// them, and they go when v1alpha1 does.

package v1alpha1

import (
	"encoding/json"
	"reflect"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	"github.com/simplyblock/atlas/ptr"

	"github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The annotations holding the spec fields the hub removed.
const (
	annoV1Alpha1PoolAction     = "storage.simplyblock.io/v1alpha1-action"
	annoV1Alpha1PoolStatus     = "storage.simplyblock.io/v1alpha1-status"
	annoV1Alpha1PoolEncryption = "storage.simplyblock.io/v1alpha1-encryption"
)

// The annotations holding the hub fields this version cannot express. The key
// names the field's path in the hub, so that reading the metadata of a stored
// object says which field each value belongs to without consulting this file.
const (
	annoEnableCompression         = "storage.simplyblock.io/conversion-spec.volumeDefaults.enableCompression"
	annoEnableClientCompression   = "storage.simplyblock.io/conversion-spec.volumeDefaults.enableClientCompression"
	annoEnableClientDeduplication = "storage.simplyblock.io/conversion-spec.volumeDefaults.enableClientDeduplication"
	annoEnableReplication         = "storage.simplyblock.io/conversion-spec.volumeDefaults.enableReplication"
	annoPriorityClass             = "storage.simplyblock.io/conversion-spec.volumeDefaults.priorityClass"
	annoStripeWidth               = "storage.simplyblock.io/conversion-spec.volumeDefaults.stripeWidth"
	annoStripeSize                = "storage.simplyblock.io/conversion-spec.volumeDefaults.stripeSize"
	annoStorageClass              = "storage.simplyblock.io/conversion-spec.storageClass"
	annoEnableS3                  = "storage.simplyblock.io/conversion-spec.enableS3"
	annoStatusPhase               = "storage.simplyblock.io/conversion-status.phase"
	annoStatusClassNames          = "storage.simplyblock.io/conversion-status.storageClassNames"
	annoStatusDefaultClassName    = "storage.simplyblock.io/conversion-status.defaultStorageClassName"
	annoStatusActiveOpsRef        = "storage.simplyblock.io/conversion-status.activeOpsRef"
	annoStatusMessage             = "storage.simplyblock.io/conversion-status.message"
	annoStatusObservedGeneraton   = "storage.simplyblock.io/conversion-status.observedGeneration"
	annoStatusMembers             = "storage.simplyblock.io/conversion-status.members"
	annoStatusLimitsCapacity      = "storage.simplyblock.io/conversion-status.limits.capacity"

	// enableDHCHAP is stashed for a narrower reason than the rest: v1alpha1 has
	// a field for it, but a bool rather than a pointer, so it can say true and
	// it cannot tell false from absent. An explicit false would otherwise come
	// back nil, and on a pool whose defaults are nothing else it would take the
	// whole spec.volumeDefaults block down with it — a block that is immutable
	// once set and so could never be restored.
	annoEnableDHCHAP = "storage.simplyblock.io/conversion-spec.volumeDefaults.enableDHCHAP"
)

// ConvertTo converts this StoragePool to the v1alpha2 hub.
func (src *StoragePool) ConvertTo(dstRaw conversion.Hub) error {
	dst := dstRaw.(*v1alpha2.StoragePool)

	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	stashRemoved(&dst.ObjectMeta, annoV1Alpha1PoolAction, src.Spec.Action)
	stashRemoved(&dst.ObjectMeta, annoV1Alpha1PoolStatus, src.Spec.Status)
	if params := src.Spec.StorageClassParameters; params != nil {
		stashRemovedBool(&dst.ObjectMeta, annoV1Alpha1PoolEncryption, params.Encryption)
	} else {
		clear(&dst.ObjectMeta, annoV1Alpha1PoolEncryption)
	}

	dst.Spec = v1alpha2.StoragePoolSpec{
		ClusterRef:     src.Spec.ClusterName,
		AllowedNodes:   src.Spec.AllowedNodes,
		Limits:         poolLimitsToHub(src.Spec),
		VolumeDefaults: volumeDefaultsToHub(src.Spec),
	}

	dst.Status = v1alpha2.StoragePoolStatus{
		UUID:         src.Status.UUID,
		Status:       src.Status.Status,
		Limits:       poolLimitsStatusToHub(src.Status.QoS),
		AllowedNodes: src.Status.AllowedNodes,
	}

	return restoreHubOnly(&dst.ObjectMeta, dst)
}

// ConvertFrom converts the v1alpha2 hub into this StoragePool.
func (dst *StoragePool) ConvertFrom(srcRaw conversion.Hub) error {
	src := srcRaw.(*v1alpha2.StoragePool)

	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.Spec = StoragePoolSpec{
		ClusterName:  src.Spec.ClusterRef,
		AllowedNodes: src.Spec.AllowedNodes,
		Action:       unstashRemoved(&dst.ObjectMeta, annoV1Alpha1PoolAction),
		Status:       unstashRemoved(&dst.ObjectMeta, annoV1Alpha1PoolStatus),
	}
	poolLimitsFromHub(&dst.Spec, src.Spec.Limits)
	volumeDefaultsFromHub(&dst.Spec, src.Spec.VolumeDefaults)
	if encryption := unstashRemovedBool(&dst.ObjectMeta, annoV1Alpha1PoolEncryption); encryption != nil {
		if dst.Spec.StorageClassParameters == nil {
			dst.Spec.StorageClassParameters = &StorageClassParameters{}
		}
		dst.Spec.StorageClassParameters.Encryption = encryption
	}

	dst.Status = StoragePoolStatus{
		UUID:         src.Status.UUID,
		Status:       src.Status.Status,
		QoS:          poolLimitsStatusFromHub(src.Status.Limits),
		AllowedNodes: src.Status.AllowedNodes,
	}

	return stashHubOnly(&dst.ObjectMeta, src)
}

// stashHubOnly writes every hub field this version has nowhere to put.
//
// A field at its zero value writes no annotation, so a pool that set none of
// them is not given metadata it never had, and an object stored before this
// conversion existed does not acquire nine keys on its first read.
func stashHubOnly(meta *metav1.ObjectMeta, src *v1alpha2.StoragePool) error {
	if d := src.Spec.VolumeDefaults; d != nil {
		if err := stash(meta, annoEnableCompression, d.EnableCompression); err != nil {
			return err
		}
		if err := stash(meta, annoEnableClientCompression, d.EnableClientCompression); err != nil {
			return err
		}
		if err := stash(meta, annoEnableClientDeduplication, d.EnableClientDeduplication); err != nil {
			return err
		}
		if err := stash(meta, annoEnableReplication, d.EnableReplication); err != nil {
			return err
		}
		if err := stash(meta, annoPriorityClass, d.PriorityClass); err != nil {
			return err
		}
		if err := stash(meta, annoEnableDHCHAP, d.EnableDHCHAP); err != nil {
			return err
		}
		if err := stash(meta, annoStripeWidth, d.StripeWidth); err != nil {
			return err
		}
		if err := stash(meta, annoStripeSize, d.StripeSize); err != nil {
			return err
		}
	} else {
		// The block itself is gone, so any value stashed from an earlier write
		// is stale: leaving it would restore defaults the hub no longer states.
		clear(meta, annoEnableCompression, annoEnableClientCompression, annoEnableClientDeduplication,
			annoEnableReplication, annoPriorityClass, annoEnableDHCHAP, annoStripeWidth, annoStripeSize)
	}

	// The block is stashed whole, and an empty one as {}: present and empty
	// asks for a class with every default, which absent does not.
	if err := stash(meta, annoStorageClass, src.Spec.StorageClass); err != nil {
		return err
	}
	if err := stash(meta, annoEnableS3, src.Spec.EnableS3); err != nil {
		return err
	}

	status := src.Status
	for _, field := range []struct {
		key   string
		value any
	}{
		{annoStatusPhase, string(status.Phase)},
		{annoStatusClassNames, status.StorageClassNames},
		{annoStatusDefaultClassName, status.DefaultStorageClassName},
		{annoStatusActiveOpsRef, status.ActiveOpsRef},
		{annoStatusMessage, status.Message},
		{annoStatusObservedGeneraton, status.ObservedGeneration},
		{annoStatusMembers, status.Members},
		{annoStatusLimitsCapacity, limitsCapacity(status.Limits)},
	} {
		if err := stash(meta, field.key, field.value); err != nil {
			return err
		}
	}
	return nil
}

// restoreHubOnly reads them back and removes the annotations, so an object
// converted up carries the fields rather than both the fields and the notes
// about them.
func restoreHubOnly(meta *metav1.ObjectMeta, dst *v1alpha2.StoragePool) error {
	var (
		compression         *bool
		clientCompression   *bool
		clientDeduplication *bool
		replication         *bool
		dhchap              *bool
		priority            string
		stripeWidth         *int32
		stripeSize          string
	)
	if err := unstash(meta, annoEnableCompression, &compression); err != nil {
		return err
	}
	if err := unstash(meta, annoEnableClientCompression, &clientCompression); err != nil {
		return err
	}
	if err := unstash(meta, annoEnableClientDeduplication, &clientDeduplication); err != nil {
		return err
	}
	if err := unstash(meta, annoEnableReplication, &replication); err != nil {
		return err
	}
	if err := unstash(meta, annoPriorityClass, &priority); err != nil {
		return err
	}
	if err := unstash(meta, annoEnableDHCHAP, &dhchap); err != nil {
		return err
	}
	if err := unstash(meta, annoStripeWidth, &stripeWidth); err != nil {
		return err
	}
	if err := unstash(meta, annoStripeSize, &stripeSize); err != nil {
		return err
	}
	if compression != nil || clientCompression != nil || clientDeduplication != nil ||
		replication != nil || dhchap != nil || priority != "" || stripeWidth != nil || stripeSize != "" {
		// The block is allocated only when something restored into it, for the
		// reason volumeDefaultsToHub returns nil rather than an empty struct.
		if dst.Spec.VolumeDefaults == nil {
			dst.Spec.VolumeDefaults = &v1alpha2.VolumeDefaults{}
		}
		dst.Spec.VolumeDefaults.EnableCompression = compression
		dst.Spec.VolumeDefaults.EnableClientCompression = clientCompression
		dst.Spec.VolumeDefaults.EnableClientDeduplication = clientDeduplication
		dst.Spec.VolumeDefaults.EnableReplication = replication
		dst.Spec.VolumeDefaults.PriorityClass = priority
		dst.Spec.VolumeDefaults.StripeWidth = stripeWidth
		dst.Spec.VolumeDefaults.StripeSize = stripeSize
		// The stash is the authority when there is one, because it can say
		// false and spec.dhchap cannot. An object a real v1alpha1 client wrote
		// carries no stash, and volumeDefaultsToHub has already read its
		// spec.dhchap.
		if dhchap != nil {
			dst.Spec.VolumeDefaults.EnableDHCHAP = dhchap
		}
	}

	if err := unstash(meta, annoStorageClass, &dst.Spec.StorageClass); err != nil {
		return err
	}
	if err := unstash(meta, annoEnableS3, &dst.Spec.EnableS3); err != nil {
		return err
	}

	var phase string
	if err := unstash(meta, annoStatusPhase, &phase); err != nil {
		return err
	}
	dst.Status.Phase = v1alpha2.StoragePoolPhase(phase)
	for _, field := range []struct {
		key    string
		target any
	}{
		{annoStatusClassNames, &dst.Status.StorageClassNames},
		{annoStatusDefaultClassName, &dst.Status.DefaultStorageClassName},
		{annoStatusActiveOpsRef, &dst.Status.ActiveOpsRef},
		{annoStatusMessage, &dst.Status.Message},
		{annoStatusObservedGeneraton, &dst.Status.ObservedGeneration},
		{annoStatusMembers, &dst.Status.Members},
	} {
		if err := unstash(meta, field.key, field.target); err != nil {
			return err
		}
	}
	var capacity string
	if err := unstash(meta, annoStatusLimitsCapacity, &capacity); err != nil {
		return err
	}
	if capacity != "" && dst.Status.Limits != nil {
		dst.Status.Limits.Capacity = capacity
	}
	return nil
}

// limitsCapacity is the enforced capacity the hub reports, which this version's
// QoS status has no field for.
func limitsCapacity(limits *v1alpha2.PoolLimitsStatus) string {
	if limits == nil {
		return ""
	}
	return limits.Capacity
}

// stash writes one value as JSON, or removes the annotation when the value is
// absent. Every field goes through JSON rather than each type getting its own
// formatting, because the set spans strings, pointers, a slice, and an integer,
// and one encoding that round-trips all of them is less to get wrong than five
// that each round-trip one.
func stash(meta *metav1.ObjectMeta, key string, value any) error {
	if isAbsent(value) {
		clear(meta, key)
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	meta.Annotations[key] = string(encoded)
	return nil
}

// unstash reads one value back and removes the annotation.
//
// An annotation that does not decode is dropped rather than failing the
// conversion. A hand-edited value is the only way to produce one, and refusing
// to convert would make the whole object unreadable — which is a worse outcome
// than losing the field that was edited, and the same reasoning the QoS
// ceilings' parsing takes.
func unstash(meta *metav1.ObjectMeta, key string, target any) error {
	raw, ok := meta.Annotations[key]
	if !ok {
		return nil
	}
	delete(meta.Annotations, key)
	if len(meta.Annotations) == 0 {
		meta.Annotations = nil
	}
	_ = json.Unmarshal([]byte(raw), target)
	return nil
}

// isAbsent reports whether a value is the one this conversion writes nothing
// for. A nil pointer, an empty string, an empty slice, and a zero generation are
// all "the hub did not state this," and an annotation for each would be nine
// keys on every pool that set none of them.
func isAbsent(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		// An empty slice and a nil one are the same statement here, and
		// IsZero would separate them.
		return v.Len() == 0
	default:
		// A nil pointer, an empty string, a zero count, and the zero value of
		// a struct are all "the hub did not state this."
		return v.IsZero()
	}
}

func clear(meta *metav1.ObjectMeta, keys ...string) {
	for _, key := range keys {
		delete(meta.Annotations, key)
	}
	if len(meta.Annotations) == 0 {
		meta.Annotations = nil
	}
}

// poolLimitsToHub gathers the pool's own ceilings, which this version spread over
// three top-level fields, into the one block the hub states them in. It returns
// nil when none of them is set, so that a pool that asked for no ceiling does not
// come back carrying an empty one.
func poolLimitsToHub(spec StoragePoolSpec) *v1alpha2.PoolLimits {
	limits := v1alpha2.PoolLimits{
		Capacity:      spec.CapacityLimit,
		MaxVolumeSize: spec.LogicalVolumeMaxSize,
	}
	if spec.QosSpec != nil {
		limits.IOPS = spec.QosSpec.IOPS
		if t := spec.QosSpec.Throughput; t != nil {
			limits.Throughput = &v1alpha2.ThroughputLimits{
				Read: t.Read, Write: t.Write, ReadWrite: t.ReadWrite,
			}
		}
	}
	if limits == (v1alpha2.PoolLimits{}) {
		return nil
	}
	return &limits
}

// poolLimitsFromHub spreads the hub's one block back over the three fields this
// version carries it in.
func poolLimitsFromHub(spec *StoragePoolSpec, limits *v1alpha2.PoolLimits) {
	if limits == nil {
		return
	}
	spec.CapacityLimit = limits.Capacity
	spec.LogicalVolumeMaxSize = limits.MaxVolumeSize
	if limits.IOPS == nil && limits.Throughput == nil {
		return
	}
	spec.QosSpec = &StoragePoolQoSSpec{IOPS: limits.IOPS}
	if t := limits.Throughput; t != nil {
		spec.QosSpec.Throughput = &StoragePoolQoSThroughputSpec{
			Read: t.Read, Write: t.Write, ReadWrite: t.ReadWrite,
		}
	}
}

// volumeDefaultsToHub gathers the per-volume defaults, which this version keeps
// in storageClassParameters plus the top-level dhchap toggle. The three the hub
// adds are not here: they have no field to come from, and restoreHubOnly reads
// them out of the annotations instead.
//
// The four QoS ceilings stop being strings here. A value this version stored
// that is not an integer never reached the control plane as one either, so it
// converts to an absent ceiling rather than making the object unreadable: a
// conversion webhook that errors takes the whole object out of reach, and the
// Enum and Minimum markers on each version are what reject a bad value.
func volumeDefaultsToHub(spec StoragePoolSpec) *v1alpha2.VolumeDefaults {
	defaults := v1alpha2.VolumeDefaults{}
	if spec.DHCHAP {
		defaults.EnableDHCHAP = ptr.To(true)
	}
	if p := spec.StorageClassParameters; p != nil {
		defaults.IOPS = parseInt32(p.QosRwIops)
		if throughput := (v1alpha2.ThroughputLimits{
			Read:      parseInt32(p.QosRMbytes),
			Write:     parseInt32(p.QosWMbytes),
			ReadWrite: parseInt32(p.QosRwMbytes),
		}); throughput != (v1alpha2.ThroughputLimits{}) {
			defaults.Throughput = &throughput
		}
		defaults.Filesystem = p.Filesystem
		defaults.Fabric = p.Fabric
		defaults.MaxNamespacesPerSubsystem = parseInt32(p.MaxNamespacePerSubsys)
		defaults.Tune2fsReservedBlocks = p.Tune2fsReservedBlocks
	}
	if defaults == (v1alpha2.VolumeDefaults{}) {
		return nil
	}
	return &defaults
}

// volumeDefaultsFromHub spreads the hub's block back over the parameters struct
// and the top-level toggle. The three fields with no home here are stashed by
// stashHubOnly rather than dropped.
func volumeDefaultsFromHub(spec *StoragePoolSpec, defaults *v1alpha2.VolumeDefaults) {
	if defaults == nil {
		return
	}
	spec.DHCHAP = defaults.EnableDHCHAP != nil && *defaults.EnableDHCHAP
	params := StorageClassParameters{
		QosRwIops:             formatInt32(defaults.IOPS),
		Filesystem:            defaults.Filesystem,
		Fabric:                defaults.Fabric,
		MaxNamespacePerSubsys: formatInt32(defaults.MaxNamespacesPerSubsystem),
		Tune2fsReservedBlocks: defaults.Tune2fsReservedBlocks,
	}
	if t := defaults.Throughput; t != nil {
		params.QosRMbytes = formatInt32(t.Read)
		params.QosWMbytes = formatInt32(t.Write)
		params.QosRwMbytes = formatInt32(t.ReadWrite)
	}
	if params == (StorageClassParameters{}) {
		return
	}
	spec.StorageClassParameters = &params
}

// poolLimitsStatusToHub renames the observed ceilings, which this version reports
// under status.qos and the hub under status.limits.
func poolLimitsStatusToHub(qos *StoragePoolQoSStatus) *v1alpha2.PoolLimitsStatus {
	if qos == nil {
		return nil
	}
	limits := &v1alpha2.PoolLimitsStatus{Host: qos.Host, IOPS: qos.IOPS}
	if t := qos.Throughput; t != nil {
		limits.Throughput = &v1alpha2.ThroughputLimits{
			Read: t.Read, Write: t.Write, ReadWrite: t.ReadWrite,
		}
	}
	return limits
}

// poolLimitsStatusFromHub is the inverse.
func poolLimitsStatusFromHub(limits *v1alpha2.PoolLimitsStatus) *StoragePoolQoSStatus {
	if limits == nil {
		return nil
	}
	qos := &StoragePoolQoSStatus{Host: limits.Host, IOPS: limits.IOPS}
	if t := limits.Throughput; t != nil {
		qos.Throughput = &StoragePoolQoSThroughputStatus{
			Read: t.Read, Write: t.Write, ReadWrite: t.ReadWrite,
		}
	}
	return qos
}

// parseInt32 reads one of this version's string-typed numbers. An empty or
// unparsable value is an absent ceiling; see volumeDefaultsToHub for why that is
// not an error.
func parseInt32(s string) *int32 {
	if s == "" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return nil
	}
	v := int32(n)
	return &v
}

// formatInt32 writes one back. An absent ceiling becomes the empty string rather
// than `0`, because `0` means unlimited in this vocabulary and unset does not.
func formatInt32(v *int32) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(int64(*v), 10)
}

// stashRemoved records a field this version has and the hub does not.
//
// An empty value removes the annotation rather than leaving the last one that
// was written, which is the same rule stash keeps for the hub's own fields and
// for the same reason: the note exists to say what the field said, so a note
// that outlived its field states something nobody wrote. Callers evaluate every
// key on every pass, including the keys whose parent block is gone, because a
// key nothing looked at is a key nothing can clear.
func stashRemoved(meta *metav1.ObjectMeta, key, value string) {
	if value == "" {
		clear(meta, key)
		return
	}
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	meta.Annotations[key] = value
}

// unstashRemoved takes one back out and removes the annotation, so that an
// object converted down carries the field rather than both the field and the
// note about it.
func unstashRemoved(meta *metav1.ObjectMeta, key string) string {
	value := meta.Annotations[key]
	if value != "" {
		clear(meta, key)
	}
	return value
}
