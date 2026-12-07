// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The volume-group layer: which members a volume is made of, and whether they
// are mapped on this host.
//
// Separate from the volume inside it because the two stop sharing a lifetime the
// moment a volume grows by gaining members rather than by its members growing.
// A striped export takes capacity that way: the group accepts new physical
// volumes and the logical volume is untouched until it is extended across them,
// which is two changes to two objects, in that order.
//
// It exposes the devices it was given, unchanged, the way the physical-volume
// layer below it does. A group is not a block device; what it does is make one
// possible.

package layers

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/simplyblock/atlas/lvm"
	"github.com/simplyblock/atlas/volstack"
)

// LVMVolumeGroupConfig is what a volume-group layer is built with.
type LVMVolumeGroupConfig struct {
	// VolumeGroup is derived from the volume's identity, so a plan replayed on
	// another host arrives at the same name.
	VolumeGroup string

	// LogicalVolume is the name of the volume inside the group. It belongs to
	// the layer above, and this layer needs it to recognize a group made before
	// ownership tags existed: one that is complete, holding the volume under
	// that name, is adopted and tagged. One that is not is refused.
	LogicalVolume string

	// PreserveLogicalVolumes are the structural volumes a stack makes for itself
	// beside the one above, a VDO pool being the one that exists today. They are
	// the only company the volume may have in a group adoption accepts.
	PreserveLogicalVolumes []string

	// Tags are the informational tags the group carries for whoever reads the
	// node's LVM metadata, rendered by lvm.InformationalTag. They are made to
	// match on every bring-up, because the claim a volume belongs to can change,
	// and they decide nothing: the owner tag alone does.
	Tags []string

	Manager *lvm.Manager
}

// LVMVolumeGroup is one volume group over the members below it.
type LVMVolumeGroup struct {
	cfg LVMVolumeGroupConfig
}

// NewLVMVolumeGroup returns the volume-group layer for one volume.
func NewLVMVolumeGroup(cfg LVMVolumeGroupConfig) *LVMVolumeGroup {
	return &LVMVolumeGroup{cfg: cfg}
}

// Name is what the record calls this layer.
func (l *LVMVolumeGroup) Name() string { return "lvmVolumeGroup" }

// membership is which of the devices below already belong to this volume's
// group, and which do not.
type membership struct {
	joined  []lvm.PhysicalVolume
	unknown []lvm.PhysicalVolume
}

// Observe reports how much of the group is here.
//
// The question is membership rather than activation. A group is made of the
// members that carry its name, and a member that carries none has not joined
// yet: that is what a volume gaining capacity looks like before anything has
// been extended across it, and what an interrupted create looks like too. Which
// of the two it is does not change what Ensure does about it.
func (l *LVMVolumeGroup) Observe(
	ctx context.Context, below volstack.Artifact,
) (volstack.State, volstack.Artifact, error) {
	if len(below.Devices) == 0 {
		// Total path loss, not an interrupted bring-up: every member this group
		// was built on is gone rather than merely unlabeled, and membership
		// cannot be read off a device that is not there to read. That is not
		// evidence the group itself is gone too — content-based identity needs a
		// device and there is none left, but the group may still be mapped as
		// live device-mapper nodes this host has to release. Misreporting Absent
		// here would have Down skip Release and strand exactly that mapping,
		// which is the one case RemoveOrphanedDMNodes's force path exists for, so
		// existence is answered independently of any member instead.
		has, err := l.cfg.Manager.HasOrphanedDMNodes(ctx, l.group())
		if err != nil {
			return volstack.StateAbsent, volstack.Artifact{}, fmt.Errorf(
				"lvmVolumeGroup: check for device-mapper nodes with no member device to read: %w", err)
		}
		if !has {
			return volstack.StateAbsent, volstack.Artifact{}, nil
		}
		return volstack.StateReady, volstack.Artifact{}, nil
	}

	held, err := l.membership(ctx, below)
	if err != nil {
		return volstack.StateAbsent, volstack.Artifact{}, err
	}

	own := volstack.Artifact{Devices: below.Devices, Geometry: below.Geometry}
	switch {
	case len(held.joined) == 0:
		// Nothing of this layer exists yet, so it exposes nothing.
		return volstack.StateAbsent, volstack.Artifact{}, nil
	case len(held.unknown) == 0:
		return volstack.StateReady, own, nil
	default:
		// Some members in and some out, which is either a create that stopped
		// halfway or a volume that has been given more to work with.
		return volstack.StatePartial, own, nil
	}
}

// membership asks each member which group it belongs to.
//
// Read off the device rather than looked up by name, because a name lookup
// answers "not found" for a device carrying somebody else's group, and a caller
// acting on that runs vgcreate over their data.
func (l *LVMVolumeGroup) membership(ctx context.Context, below volstack.Artifact) (membership, error) {
	if len(below.Devices) == 0 {
		return membership{}, errors.New(
			"lvmVolumeGroup: the layer below exposes no devices to make a volume group of")
	}

	var held membership
	for _, dev := range below.Devices {
		pv := lvm.PhysicalVolume{DevicePath: dev.Path}
		group, err := l.cfg.Manager.VolumeGroup(ctx, pv)
		if err != nil {
			return membership{}, fmt.Errorf(
				"lvmVolumeGroup: read the volume group on %s: %w", pv.DevicePath, err)
		}

		switch group.Name {
		case l.cfg.VolumeGroup:
			held.joined = append(held.joined, pv)
		case "":
			held.unknown = append(held.unknown, pv)
		default:
			// The layer below re-identifies a clone, and by the time a bring-up
			// reaches here it has. Meeting one anyway means the plan is wrong or
			// the walk is a read-only one over a stack that was never brought up,
			// and neither is a thing to converge: an error strands a teardown,
			// where creating over it would destroy the clone.
			return membership{}, fmt.Errorf(
				"lvmVolumeGroup: %s carries volume group %s rather than %s, "+
					"which lvmPhysicalVolume resolves and this layer may not",
				pv.DevicePath, group.Name, l.cfg.VolumeGroup)
		}
	}
	return held, nil
}

// Ensure makes the group span every member below and maps it on this host.
//
// Both halves are convergent, and the activation runs whatever the state was:
// a group that exists is not necessarily mapped here, since a release leaves it
// on the members and takes it off the host, which is the whole difference
// between the two.
func (l *LVMVolumeGroup) Ensure(ctx context.Context, below volstack.Artifact) (volstack.Artifact, error) {
	held, err := l.membership(ctx, below)
	if err != nil {
		return volstack.Artifact{}, err
	}

	switch {
	case len(held.joined) == 0:
		if _, err := l.cfg.Manager.CreateVolumeGroup(ctx, l.group(), held.unknown...); err != nil {
			return volstack.Artifact{}, fmt.Errorf("lvmVolumeGroup: %w", err)
		}
	default:
		// The group exists. Before anything is done to it, it has to be the
		// driver's, and a group from before the tag says so only by its shape.
		if err := l.ensureOwned(ctx); err != nil {
			return volstack.Artifact{}, err
		}
	}

	switch {
	case len(held.joined) == 0:
		// Made above.
	case len(held.unknown) > 0:
		// Members that have not joined yet. Adding them is what lets a volume grow
		// by gaining capacity rather than by its capacity growing, and it has to
		// happen before anything above tries to spread onto them.
		if err := l.cfg.Manager.ExtendVolumeGroup(ctx, l.group(), held.unknown...); err != nil {
			return volstack.Artifact{}, fmt.Errorf("lvmVolumeGroup: %w", err)
		}
	}

	if err := l.cfg.Manager.ActivateVolumeGroup(ctx, l.group(), physicalVolumes(below)...); err != nil {
		return volstack.Artifact{}, fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	// Last, and on every bring-up: the claim a volume belongs to can change
	// between two stages, and a clone arrives carrying its source's.
	if err := l.cfg.Manager.ReconcileInformationalTags(ctx, l.group(), l.cfg.Tags); err != nil {
		return volstack.Artifact{}, fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	return volstack.Artifact{Devices: below.Devices, Geometry: below.Geometry}, nil
}

// ensureOwned establishes that the existing group is the driver's.
//
// A group carrying the owner tag is. One carrying none was made before the tag
// existed or was made by somebody else, and the two are told apart by the one
// shape nobody makes by accident: our group, holding the volume under our name.
// That group is adopted, which puts the tag on it and on its volumes, and every
// mutation after that finds the tag. Anything else is refused untouched, with
// what was found in the message, since the alternative is a stage retried
// forever with LVM's own words.
func (l *LVMVolumeGroup) ensureOwned(ctx context.Context) error {
	tags, err := l.cfg.Manager.VolumeGroupTags(ctx, l.group())
	if err != nil {
		return fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	if slices.Contains(tags, lvm.OwnerTag) {
		return nil
	}
	volumes, err := l.cfg.Manager.ListLogicalVolumes(ctx, l.group())
	if err != nil {
		return fmt.Errorf("lvmVolumeGroup: list the volumes in %s: %w", l.cfg.VolumeGroup, err)
	}
	// Exactly our volume and the structural names, and nothing else. Adoption
	// tags every volume in the group, so a stranger beside ours is a group
	// nobody can vouch for, not our stack with a passenger.
	names := make([]string, 0, len(volumes))
	ours := false
	strangers := false
	for _, v := range volumes {
		names = append(names, v.Name)
		switch {
		case v.Name == l.cfg.LogicalVolume:
			ours = true
		case !slices.Contains(l.cfg.PreserveLogicalVolumes, v.Name):
			strangers = true
		}
	}
	if !ours || strangers {
		return fmt.Errorf(
			"lvmVolumeGroup: %w: %s carries no %s tag and holds %v rather than %s alone, so it is not a stack of this driver's from before the tag; nothing was changed",
			lvm.ErrNotOwned, l.cfg.VolumeGroup, lvm.OwnerTag, names, l.cfg.LogicalVolume)
	}
	if err := l.cfg.Manager.AdoptVolumeGroup(ctx, l.group()); err != nil {
		return fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	return nil
}

// Release unmaps the group on this host and keeps every byte of it. It is what
// an unstage calls, and an unstage fires whenever no pod on this node needs the
// volume, which includes an ordinary restart.
//
// The force path is not exceptional. When the members are gone, LVM can no
// longer reach the metadata it wants to update and every retry fails, so the
// device-mapper nodes are removed directly. That escaping has to double the
// dashes the way device-mapper does, or it matches nothing.
func (l *LVMVolumeGroup) Release(ctx context.Context, below volstack.Artifact) error {
	err := l.cfg.Manager.DeactivateVolumeGroup(ctx, l.group(), physicalVolumes(below)...)
	if err == nil {
		return nil
	}
	if errors.Is(err, lvm.ErrNotOwned) {
		// Not device loss: LVM answered, and what it said is that the group is
		// not the driver's. The force path unmaps by name, and a name is the
		// one thing this group shares with ours.
		return fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	if err := l.cfg.Manager.RemoveOrphanedDMNodes(ctx, l.group()); err != nil {
		return fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	// The same failure that forced the device-mapper cleanup above is what makes
	// this device's entry in /etc/lvm/devices/system.devices stale: the device is
	// already gone, so nothing will ever clean the entry up on its own. This is
	// hygiene rather than correctness, so a failure here is logged and never
	// fails the release a volume's whole teardown depends on.
	for _, dev := range below.Devices {
		if err := l.cfg.Manager.ForgetDevice(ctx, dev.Path); err != nil {
			volstack.Warnf("lvmVolumeGroup: forget device %s: %v", dev.Path, err)
		}
	}
	return nil
}

// Destroy removes the group and with it the last thing that said those members
// belonged together. Only a deletion path reaches it, and the volume inside has
// already been removed by the layer above.
func (l *LVMVolumeGroup) Destroy(ctx context.Context, _ volstack.Artifact) error {
	if err := l.cfg.Manager.RemoveVolumeGroup(ctx, l.group()); err != nil {
		return fmt.Errorf("lvmVolumeGroup: %w", err)
	}
	return nil
}

// Grow takes whatever the members below now offer.
//
// Two ways, and a volume may be given either. A member that grew is resized in
// place, and a member that is new joins the group. Both leave free space the
// layer above extends onto, and neither changes the volume itself, which is why
// they belong here and the extending does not.
func (l *LVMVolumeGroup) Grow(ctx context.Context, below volstack.Artifact) (volstack.Artifact, error) {
	held, err := l.membership(ctx, below)
	if err != nil {
		return volstack.Artifact{}, err
	}

	for _, pv := range held.joined {
		if err := l.cfg.Manager.ExpandPhysicalVolume(ctx, pv); err != nil {
			return volstack.Artifact{}, fmt.Errorf("lvmVolumeGroup: %w", err)
		}
	}
	if len(held.unknown) > 0 {
		if err := l.cfg.Manager.ExtendVolumeGroup(ctx, l.group(), held.unknown...); err != nil {
			return volstack.Artifact{}, fmt.Errorf("lvmVolumeGroup: %w", err)
		}
	}
	return volstack.Artifact{Devices: below.Devices, Geometry: below.Geometry}, nil
}

func (l *LVMVolumeGroup) group() lvm.VolumeGroup {
	return lvm.VolumeGroup{Name: l.cfg.VolumeGroup}
}

// physicalVolumes is the group's own members, the devices below, which
// activation is scoped to so that a clone of them attached on the same host is
// not considered.
func physicalVolumes(below volstack.Artifact) []lvm.PhysicalVolume {
	pvs := make([]lvm.PhysicalVolume, 0, len(below.Devices))
	for _, d := range below.Devices {
		pvs = append(pvs, lvm.PhysicalVolume{DevicePath: d.Path})
	}
	return pvs
}
