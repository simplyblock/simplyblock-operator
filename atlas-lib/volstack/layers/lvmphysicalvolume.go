// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The physical-volume layer: a label on a device, and the question of whether the
// device was anybody's before the label went on.
//
// pvcreate destroys what it lands on exactly as mkfs does, so this layer answers
// that question the same way the filesystem layer above it does: from a positive
// reading that the device holds nothing. Asking LVM instead is the shape the VDO
// stack had, and LVM reports "no label here" identically for an empty device and
// for one it could not read.

package layers

import (
	"context"
	"errors"
	"fmt"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/lvm"
	"github.com/simplyblock/atlas/volstack"
)

// lvmMemberType is what a physical-volume label reads as, and it is the one
// reading this layer may act on.
const lvmMemberType = "LVM2_member"

// LVMPhysicalVolumeConfig is what a physical-volume layer is built with.
type LVMPhysicalVolumeConfig struct {
	// VolumeGroup is the group this volume's label belongs to. A label naming
	// anything else is another volume's, which is what StateForeign reports.
	VolumeGroup string

	// LogicalVolume is the name the volume's logical volume carries.
	//
	// It belongs to the layer above, and this layer needs it anyway: resolving a
	// clone renames the volume group but leaves the logical volume inside named
	// after the source, and the layer above looks that volume up by name. Leaving
	// the rename to it would have it find no logical volume of its own, read the
	// group as an interrupted create, and lvcreate a second one beside the
	// clone's data.
	LogicalVolume string

	// PreserveLogicalVolumes are the structural logical volumes a stack creates
	// for itself and names identically in every volume, a VDO pool being the one
	// that exists today. They keep their names through a clone resolution, so
	// that exactly the one carrying the source's name is renamed.
	PreserveLogicalVolumes []string

	// RecognizeStack answers whether a group carrying no ownership tag is a
	// stack of this driver's from before the tag existed, by its names. It is
	// consulted for a clone whose source predates the tag, and nowhere else:
	// a tagged clone is known by its tag, and a group that is neither is
	// somebody's and is refused.
	RecognizeStack lvm.StackRecognizer

	Manager *lvm.Manager
	Content ContentReader
}

// LVMPhysicalVolume puts an LVM physical-volume label on the device below it, and
// is the layer that decides whether that device was free to label.
type LVMPhysicalVolume struct {
	cfg LVMPhysicalVolumeConfig
}

// NewLVMPhysicalVolume returns the physical-volume layer for one volume.
func NewLVMPhysicalVolume(cfg LVMPhysicalVolumeConfig) *LVMPhysicalVolume {
	return &LVMPhysicalVolume{cfg: cfg}
}

// Name is what the record calls this layer.
func (l *LVMPhysicalVolume) Name() string { return "lvmPhysicalVolume" }

// Observe reads the device below and reports what may be done to it.
//
// Every reading that is neither a blank device nor an LVM label is an error
// rather than a state. A filesystem where a label was expected means the plan is
// wrong, and a partition table or another stack's header means the device is
// somebody's: none of them is a thing to converge, and labeling through the doubt
// is what this layer exists to refuse.
func (l *LVMPhysicalVolume) Observe(
	ctx context.Context, below volstack.Artifact,
) (volstack.State, volstack.Artifact, error) {
	if len(below.Devices) == 0 {
		// Total path loss, not an interrupted bring-up: there is no device left
		// to read a label from at all, which is a different question from a
		// probe that failed on a device that is there. Release is
		// unconditionally a no-op for this layer regardless of what Observe
		// reports, so answering Absent here costs nothing, and it is what lets a
		// Down walk continue to the volume-group layer above, whose Release has
		// real work to do and must not be skipped on the strength of an error
		// from this layer.
		return volstack.StateAbsent, volstack.Artifact{}, nil
	}

	surveyed, err := l.survey(ctx, below)
	if err != nil {
		return volstack.StateAbsent, volstack.Artifact{}, err
	}

	absent, ready, foreign := 0, 0, 0
	for _, d := range surveyed {
		switch d.state {
		case volstack.StateAbsent:
			absent++
		case volstack.StateReady:
			ready++
		case volstack.StateForeign:
			foreign++
		case volstack.StatePartial, volstack.StateInactive:
			// A label is written or it is not, so survey reports neither.
		}
	}

	switch {
	case foreign > 0:
		// One member carrying another volume's identity makes the set that
		// volume's until it is re-stamped, whatever the others say.
		return volstack.StateForeign, volstack.Artifact{Devices: below.Devices}, nil
	case absent == len(surveyed):
		// Nothing of this layer exists yet, so it exposes nothing.
		return volstack.StateAbsent, volstack.Artifact{}, nil
	case ready == len(surveyed):
		return volstack.StateReady, volstack.Artifact{Devices: below.Devices}, nil
	default:
		// Some labeled and some not, which is what an interrupted bring-up over
		// several members leaves. Ensure labels the rest rather than starting over.
		return volstack.StatePartial, volstack.Artifact{Devices: below.Devices}, nil
	}
}

// labeling is one device below and what may be done to it.
type labeling struct {
	pv    lvm.PhysicalVolume
	state volstack.State
}

// survey reads every device below and decides each one's state, which is what
// Ensure acts on without reading any of them a second time. On a degraded device
// the read is the expensive thing in the whole path.
//
// Every device, because a striped volume's plan puts this layer over a fan-in
// and the volume group above is created across all of them. Asking for a single
// device instead is what failed such a plan before it labeled anything.
func (l *LVMPhysicalVolume) survey(ctx context.Context, below volstack.Artifact) ([]labeling, error) {
	if len(below.Devices) == 0 {
		return nil, errors.New("lvmPhysicalVolume: the layer below exposes no device to label")
	}

	surveyed := make([]labeling, 0, len(below.Devices))
	for _, dev := range below.Devices {
		pv := lvm.PhysicalVolume{DevicePath: dev.Path}

		reading, err := l.cfg.Content.Read(ctx, dev)
		if err != nil {
			return nil, fmt.Errorf(
				"lvmPhysicalVolume: cannot read what %s carries, so it is not a device this may label: %w", dev.Path, err)
		}

		switch {
		case reading.Content == blockdev.ContentBlank:
			surveyed = append(surveyed, labeling{pv: pv, state: volstack.StateAbsent})

		case reading.Content == blockdev.ContentStackLayer && reading.Type == lvmMemberType:
			state, err := l.identify(ctx, pv)
			if err != nil {
				return nil, err
			}
			surveyed = append(surveyed, labeling{pv: pv, state: state})

		default:
			return nil, fmt.Errorf(
				"lvmPhysicalVolume: refusing to label %s, which carries %s: %s", dev.Path, reading.Content, reading.Detail)
		}
	}
	return surveyed, nil
}

// identify asks a labeled device whose label it is.
//
// The label is on the device, so the question left is one only LVM can answer,
// and a probe that fails is an error rather than an identity: LVM reports a
// device it could not lock the same way it reports one belonging to nobody.
func (l *LVMPhysicalVolume) identify(ctx context.Context, pv lvm.PhysicalVolume) (volstack.State, error) {
	group, err := l.cfg.Manager.VolumeGroup(ctx, pv)
	if err != nil {
		return volstack.StateAbsent, fmt.Errorf(
			"lvmPhysicalVolume: %s carries a label and its volume group cannot be read: %w", pv.DevicePath, err)
	}

	switch group.Name {
	case "", l.cfg.VolumeGroup:
		// A label belonging to no group at all is this layer's own object,
		// finished: pvcreate is the whole of what it does, and the group above it
		// belongs to the layer above. It is what an Ensure that succeeded and then
		// crashed leaves behind, so reading it as anything else makes the bring-up
		// non-convergent.
		return volstack.StateReady, nil
	default:
		return volstack.StateForeign, nil
	}
}

// Ensure labels a blank device and re-identifies a clone, and does nothing at all
// to a device already carrying this volume's label.
// A label is acted on for what each device is, so a bring-up resuming over a
// half-labeled set labels the rest and leaves the already-labeled alone. A
// clone is the exception and is acted on for what the set is (resolveClone).
func (l *LVMPhysicalVolume) Ensure(ctx context.Context, below volstack.Artifact) (volstack.Artifact, error) {
	surveyed, err := l.survey(ctx, below)
	if err != nil {
		return volstack.Artifact{}, err
	}

	if err := l.resolveClone(ctx, surveyed); err != nil {
		return volstack.Artifact{}, err
	}

	for _, d := range surveyed {
		switch d.state {
		case volstack.StateReady, volstack.StateForeign:
			// A foreign member is resolveClone's, which re-stamped the whole set.
			continue

		case volstack.StateAbsent:
			if _, err := l.cfg.Manager.CreatePhysicalVolume(ctx, d.pv); err != nil {
				return volstack.Artifact{}, fmt.Errorf("lvmPhysicalVolume: %w", err)
			}

		case volstack.StatePartial, volstack.StateInactive:
			// A label is written or it is not, so survey reports neither.
			return volstack.Artifact{}, fmt.Errorf(
				"lvmPhysicalVolume: %s reports %s, which a physical-volume label has no meaning for", d.pv.DevicePath, d.state)
		}
	}

	return volstack.Artifact{Devices: below.Devices}, nil
}

// resolveClone re-stamps a set of devices that arrived carrying another volume's
// group, which is what a clone or a snapshot restore is: the data is the clone's
// own, and the only thing wrong with it is whose name is on it, so the identity
// is re-stamped and nothing else is touched.
//
// The set is resolved as one, because the group spans it: a striped volume's
// members are one group, and LVM re-identifies a group only with every one of
// its devices in the same command. So it is all of them or none. A set where
// only some members carry a foreign group, beside members already re-stamped or
// still blank, is what an import that died between two members leaves, or a
// blank device about to be joined to somebody's group. It is refused rather
// than finished one member at a time, since a member imported on its own
// becomes a group of its own.
func (l *LVMPhysicalVolume) resolveClone(ctx context.Context, surveyed []labeling) error {
	var foreign []lvm.PhysicalVolume
	for _, d := range surveyed {
		if d.state == volstack.StateForeign {
			foreign = append(foreign, d.pv)
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	if len(foreign) != len(surveyed) {
		return fmt.Errorf(
			"lvmPhysicalVolume: %d of %d members carry another volume's group, and a set is re-identified whole or not at all: %w",
			len(foreign), len(surveyed), lvm.ErrSplitClone)
	}
	if _, err := l.cfg.Manager.ResolveClonedVolumeGroupSet(ctx, foreign,
		lvm.VolumeGroup{Name: l.cfg.VolumeGroup}, l.cfg.LogicalVolume,
		l.cfg.RecognizeStack, l.cfg.PreserveLogicalVolumes...); err != nil {
		return fmt.Errorf("lvmPhysicalVolume: %w", err)
	}
	return nil
}

// Release does nothing, and that asymmetry is why physical volumes are a layer of
// their own rather than part of the volume group above them. A label is not a
// hold: it is on the device wherever the device is, so there is nothing for this
// host to give up, and an unstage that removed one would be wiping the identity
// off a volume that is merely between pods.
func (l *LVMPhysicalVolume) Release(context.Context, volstack.Artifact) error { return nil }

// Destroy wipes the label, which is what makes the device blank again for
// anything that reads its content. Only a deletion path reaches it, and by then
// the volume group above the label is gone. If it is not, pvremove refuses, and
// that refusal is returned rather than overridden.
// Every device, in the order they were handed over, because a bring-up labels
// every one of them.
func (l *LVMPhysicalVolume) Destroy(ctx context.Context, below volstack.Artifact) error {
	if len(below.Devices) == 0 {
		// Nothing to take a label off, so the label this was asked to remove is
		// already gone with the device that carried it. A removal that finds
		// nothing to remove has done what it was asked, the way every removal in
		// atlas-lib/lvm behind this layer does.
		return nil
	}
	for _, dev := range below.Devices {
		if err := l.cfg.Manager.RemovePhysicalVolume(ctx, lvm.PhysicalVolume{DevicePath: dev.Path}); err != nil {
			return fmt.Errorf("lvmPhysicalVolume: %w", err)
		}
	}
	return nil
}
