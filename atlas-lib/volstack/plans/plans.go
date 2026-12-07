// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package plans is the catalog of volume-stack shapes: one constructor per row
// of the volume-stack design's plan table, each returning the layer list that
// kind of volume is brought up from.
//
// It is a package of its own because a plan is assembled out of the layer
// implementations while Plan itself is a volstack type, and layers already
// imports volstack, so the compositions have to sit above both. What it buys is
// that the shape of a stack is decided once: a caller names a kind and describes
// the volume, and which layers that means, in which order, is not a decision the
// call site repeats. The alternative is every consumer composing its own list,
// which is how the node service and its tests come to disagree about what a
// staged volume looks like.
//
// Nothing here reaches the host. Building a plan resolves no device, runs no
// command, and reads no sysfs, which is what lets a consumer unit-test the
// selection it makes without a kernel under it. Selection is the consumer's:
// deciding which kind a volume is belongs to whatever holds its provisioning
// parameters, and this package only knows what each kind is made of.
//
// This file holds the shapes themselves and the naming rule they derive from a
// volume. node.go holds what they are built with.
package plans

import (
	"github.com/simplyblock/atlas/lvm"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/volstack"
	"github.com/simplyblock/atlas/volstack/layers"
	"slices"
	"strings"
)

// The prefixes the LVM names carry. They exist to keep the group and the volume
// inside it apart, since LVM would otherwise be asked for <vg>/<vg>, and to mark
// both as this driver's when a human reads `lvs` on a node.
const (
	volumeGroupPrefix   = "vol-"
	logicalVolumePrefix = "lv-"
)

// Volume is the volume as one node presents it: the identity its LVM names
// derive from, and what the filesystem layer needs in order to serve it.
type Volume struct {
	// UUID identifies the volume. It is the volume's own and never the node's,
	// because the names below are derived from it: a plan replayed on another
	// host, or by a teardown that has only the record, has to arrive at the same
	// ones.
	UUID string

	// StagingPath is where the filesystem is mounted.
	StagingPath string

	// FsType is the filesystem this volume is. It decides what a blank device is
	// formatted as, and it is also the only filesystem that will be mounted: a
	// device carrying another is refused. Empty: whatever the device carries,
	// and DefaultFsType for a blank one.
	FsType string

	// DefaultFsType is what a blank device is formatted as when FsType names
	// nothing.
	DefaultFsType string

	// MountFlags are the flags the volume asked for, ahead of the ones the
	// filesystem layer derives from the filesystem itself.
	MountFlags []string

	// FormatOptions are passed to mkfs ahead of anything derived from the
	// geometry underneath.
	FormatOptions []string

	// PVName, PVCNamespace, and PVCName are the Kubernetes objects the volume
	// serves, as the node service was told them. They are written into the
	// group's LVM metadata as informational tags for whoever reads a node, and
	// decide nothing: a claim can be rebound, and the tags follow it on the next
	// bring-up. Empty when the node service was not told, which a volume staged
	// outside Kubernetes is.
	PVName       string
	PVCNamespace string
	PVCName      string

	// ReservedBlocksPercent is how much of the filesystem is held back for
	// privileged processes, for a filesystem that has such a notion. Empty leaves
	// it at that filesystem's own default, which is not what asking for zero
	// means. How it is spelled is the filesystem's business, not the caller's.
	ReservedBlocksPercent string

	// Encrypted says the control plane encrypts this volume beneath the
	// namespace it exports, which makes the bytes the host reads meaningless:
	// an empty encrypted volume decrypts from zeros into pseudo-random
	// plaintext. The filesystem layer needs it to know that an unrecognized
	// reading is no evidence of anything.
	Encrypted bool

	// ReadOnly says every consumer of the volume only reads it (ReadOnlyMany):
	// the dm-linear indirection is then loaded read-only, so the device handed
	// up refuses writes. Only a plan with that layer can carry it.
	ReadOnly bool
}

// VolumeGroup is the name of the group this volume's LVM layers use.
func (v Volume) VolumeGroup() string { return VolumeGroupName(v.UUID) }

// LogicalVolume is the name of the one logical volume inside that group.
func (v Volume) LogicalVolume() string { return LogicalVolumeName(v.UUID) }

// VolumeGroupName is the group-naming rule, exported for a caller that has a
// volume's identity and no plan: a teardown working from a stack record, or a
// sweep looking for what this driver left on a node, has to name the group the
// way the plan that created it did, character for character.
func VolumeGroupName(uuid string) string { return volumeGroupPrefix + uuid }

// LogicalVolumeName is the same rule for the volume inside the group.
func LogicalVolumeName(uuid string) string { return logicalVolumePrefix + uuid }

// RecognizeStack answers whether a group carrying no ownership tag is a stack of
// this driver's from before the tag existed: one named by VolumeGroupName over a
// volume named by LogicalVolumeName from the same UUID, and nothing else in it
// but the structural volumes the stack makes for itself, which preserve names.
// Nothing else makes that exact layout, so it is the one shape adoption accepts.
func RecognizeStack(preserve ...string) lvm.StackRecognizer {
	return func(volumeGroup string, logicalVolumes []string) bool {
		uuid, ok := strings.CutPrefix(volumeGroup, volumeGroupPrefix)
		if !ok || uuid == "" {
			return false
		}
		return exactStack(LogicalVolumeName(uuid), logicalVolumes, preserve)
	}
}

// exactStack reports whether logicalVolumes is the volume plus a subset of the
// structural names, and nothing else.
func exactStack(volume string, logicalVolumes, preserve []string) bool {
	if !slices.Contains(logicalVolumes, volume) {
		return false
	}
	for _, name := range logicalVolumes {
		if name != volume && !slices.Contains(preserve, name) {
			return false
		}
	}
	return true
}

// InformationalTags is what the group carries for whoever reads a node's LVM
// metadata: which volume it is, and which PersistentVolume and claim it serves
// when the node service was told.
func (v Volume) InformationalTags() []string {
	tags := []string{lvm.InformationalTag("lvol", v.UUID)}
	if v.PVName != "" {
		tags = append(tags, lvm.InformationalTag("pv", v.PVName))
	}
	if v.PVCNamespace != "" && v.PVCName != "" {
		tags = append(tags, lvm.InformationalTag("pvc", v.PVCNamespace+"/"+v.PVCName))
	}
	return tags
}

// LogicalVolumeOptions is what the LVM rows differ in. The linear, VDO, and
// striped plans use one lvmLogicalVolume layer with different contents here,
// which is why striping and deduplication are parameters and not each a plan of
// their own.
type LogicalVolumeOptions struct {
	// Definition is what the logical volume is to be. It decides the arguments
	// lvcreate is given, and with them the geometry the layer reports upward.
	Definition lvm.LogicalVolumeDefinition

	// PoolName is lvcreate's <vg>/<pool> target, for a type that creates its
	// volume inside a pool. It is empty for a linear or striped volume, which has
	// no pool.
	PoolName string

	// Capability is what a node must carry for this volume's type to run there,
	// and is empty when any node will do. A VDO volume is the case that has one,
	// since a node without the kernel module cannot stage it at all.
	Capability volstack.Capability
}

// RawBlock is `fabric`, and nothing above it. Raw block mode is the plain plan
// with its top layer absent rather than a flag inside a stage function, which is
// what keeps a block volume from sharing a code path with a formatting one.
func (n *Node) RawBlock(connection lvol.Connection) volstack.Plan {
	return volstack.Plan{n.fabric(connection)}
}

// Plain is `fabric` → `filesystem`, the plan a single-namespace volume with a
// filesystem is staged from.
func (n *Node) Plain(connection lvol.Connection, volume Volume) volstack.Plan {
	return volstack.Plan{n.fabric(connection), n.filesystem(volume)}
}

// IndirectRawBlock is `fabric` → `dmLinear`: a raw block volume behind the
// device-mapper indirection, so the device the pod holds survives a move of
// the volume's namespace to another subsystem (the indirection's Heal re-points
// it at the namespace the fabric brought up).
func (n *Node) IndirectRawBlock(connection lvol.Connection, volume Volume) volstack.Plan {
	return volstack.Plan{n.fabric(connection), n.dmLinear(volume)}
}

// IndirectPlain is `fabric` → `dmLinear` → `filesystem`: Plain with the
// indirection under the filesystem, so a namespace move does not unmount it.
func (n *Node) IndirectPlain(connection lvol.Connection, volume Volume) volstack.Plan {
	return volstack.Plan{n.fabric(connection), n.dmLinear(volume), n.filesystem(volume)}
}

// LVM is `fabric` → `lvmPhysicalVolume` → `lvmVolumeGroup` → `lvmLogicalVolume`
// → `filesystem`, the shape a volume with client-side deduplication or
// compression takes. What the logical volume is to be lives in options, so this
// row and the striped one differ in that and in their bottom layer alone.
func (n *Node) LVM(
	connection lvol.Connection, volume Volume, options LogicalVolumeOptions,
) volstack.Plan {
	return append(volstack.Plan{n.fabric(connection)}, n.lvmStack(volume, options)...)
}

// LVMRawBlock is `fabric` → `lvmPhysicalVolume` → `lvmVolumeGroup` →
// `lvmLogicalVolume`, the LVM row for a volume the pod opens as a block device.
// Deduplication and compression are a property of the logical volume rather than
// of the filesystem above it, so a raw block volume gets them the same way a
// formatted one does, and the plan is the formatted row with its top layer
// absent.
func (n *Node) LVMRawBlock(
	connection lvol.Connection, volume Volume, options LogicalVolumeOptions,
) volstack.Plan {
	return append(volstack.Plan{n.fabric(connection)}, n.lvmStackRaw(volume, options)...)
}

// IndirectLVM is `fabric` → `dmLinear` → `lvmPhysicalVolume` → `lvmVolumeGroup`
// → `lvmLogicalVolume` → `filesystem`: the LVM row with the indirection under
// its physical volume. The label is written through the mapping, so LVM knows
// the physical volume as /dev/mapper/sb-<lvol> and never the namespace device,
// and a move of the namespace to another subsystem re-points the mapping below
// LVM while the volume group, the VDO pool, and the filesystem stay as they are.
func (n *Node) IndirectLVM(
	connection lvol.Connection, volume Volume, options LogicalVolumeOptions,
) volstack.Plan {
	return append(volstack.Plan{n.fabric(connection), n.dmLinear(volume)}, n.lvmStack(volume, options)...)
}

// IndirectLVMRawBlock is IndirectLVM without the filesystem, for a VDO volume
// the pod opens as a block device.
func (n *Node) IndirectLVMRawBlock(
	connection lvol.Connection, volume Volume, options LogicalVolumeOptions,
) volstack.Plan {
	return append(volstack.Plan{n.fabric(connection), n.dmLinear(volume)}, n.lvmStackRaw(volume, options)...)
}

// Striped is `members(n)` → `lvmPhysicalVolume` → `lvmVolumeGroup` →
// `lvmLogicalVolume` → `filesystem`: several namespaces where every other plan
// has one. It is the only plan whose bottom is not a single layer, which is the
// whole reason the composite exists, and the order of the connections is
// contract rather than convenience, since a stripe assembled over the same
// members in another order is a different device.
func (n *Node) Striped(
	connections []lvol.Connection, volume Volume, options LogicalVolumeOptions,
) volstack.Plan {
	return append(volstack.Plan{n.members(connections)}, n.lvmStack(volume, options)...)
}

// StripedRawBlock is `members(n)` → `lvmPhysicalVolume` → `lvmVolumeGroup` →
// `lvmLogicalVolume`: the striped row for a volume the pod opens as a block
// device. It is Striped with the filesystem absent, for the reason LVMRawBlock
// is LVM with the filesystem absent.
func (n *Node) StripedRawBlock(
	connections []lvol.Connection, volume Volume, options LogicalVolumeOptions,
) volstack.Plan {
	return append(volstack.Plan{n.members(connections)}, n.lvmStackRaw(volume, options)...)
}

// members is one fabric layer per connection under a composite, in the order
// the connections are given.
func (n *Node) members(connections []lvol.Connection) volstack.Layer {
	members := make(volstack.Plan, 0, len(connections))
	for _, connection := range connections {
		members = append(members, n.fabric(connection))
	}
	return layers.NewMembers(members)
}

// lvmStack is the four layers the LVM rows share above their bottom one. The
// group is a layer between the physical volumes and the logical one, rather than
// part of either, because a striped volume gains capacity by taking on members
// rather than by growing the ones it has.
func (n *Node) lvmStack(volume Volume, options LogicalVolumeOptions) volstack.Plan {
	return append(n.lvmStackRaw(volume, options), n.filesystem(volume))
}

// lvmStackRaw is the same three LVM layers without the filesystem on top, which
// is what a volume the pod opens as a block device is. It is separate from
// lvmStack rather than a flag inside it for the reason RawBlock is separate from
// Plain: a volume that is never formatted must not share a code path with one
// that is.
func (n *Node) lvmStackRaw(volume Volume, options LogicalVolumeOptions) volstack.Plan {
	return volstack.Plan{
		n.physicalVolume(volume, options),
		n.volumeGroup(volume, options),
		n.logicalVolume(volume, options),
	}
}
