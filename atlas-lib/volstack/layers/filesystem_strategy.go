// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What one filesystem needs that the others do not.
//
// The filesystem layer is one layer whatever is on the device: it decides when a
// format is permitted, refuses a volume the plan did not ask for, mounts, clears
// a mount that will not come down, and heals. None of that differs between ext4
// and XFS. What differs is small, specific, and easy to leave out by accident,
// which is the reason it is gathered here rather than left as conditionals in
// the layer: a filesystem that contributes nothing to a question says so by
// returning nothing, where an `if` naming the other filesystem says it by
// omission and reads the same as never having considered it.

package layers

import (
	"fmt"
	"slices"

	"github.com/simplyblock/atlas/volstack"
)

// FormatParameters is what a format is decided from besides the options the
// volume passed through verbatim.
//
// It is a struct rather than an argument list so that the next property a
// filesystem can be asked for reaches the strategies without every one of them
// changing shape.
type FormatParameters struct {
	// Geometry is the stripe layout underneath, and the zero value when there is
	// none, which is what a virtualized device reports.
	Geometry volstack.Geometry

	// KeepDeviceContents skips mkfs's discard of the whole device, so a format
	// overwrites only the filesystem's own metadata and leaves every other block
	// as it was.
	KeepDeviceContents bool
}

// FilesystemLayerStrategy is the per-filesystem half of the filesystem layer.
//
// Chosen from the filesystem the plan asks for, which is also the only one the
// layer will act on: a device carrying another is refused rather than
// reconciled, so a strategy never has to consider a filesystem that is not its
// own.
type FilesystemLayerStrategy interface {
	// Name is the filesystem this strategy is for, spelled as mkfs and mount
	// spell it.
	Name() string

	// Creatable reports whether the layer may format a blank device with this
	// filesystem. One that is not creatable is still mounted, healed, and grown
	// where a volume already carries it.
	Creatable() bool

	// FormatOptions are the volume's own options plus whatever this filesystem
	// needs, or was asked, to be created with on the device below.
	FormatOptions(options []string, params FormatParameters) []string

	// MountFlags are the flags the volume asked for plus any this filesystem
	// requires in order to mount at all.
	MountFlags(flags []string) []string

	// GrowCommand extends the filesystem onto the device it now sits on, or nil
	// when this filesystem cannot be grown in place.
	//
	// Both the tool and what it is pointed at differ: ext resizes the device and
	// XFS resizes the mount, so a caller cannot compose the command from a name
	// and a path without knowing which filesystem it is talking about. That is
	// why it is asked for rather than assembled.
	//
	// Growing only. XFS cannot shrink at all, ext shrinks only while unmounted,
	// and a volume is never shrunk beneath a running pod.
	GrowCommand(device, mountpoint string) []string
}

// FilesystemStrategyFor is the strategy for a filesystem, and a strategy that
// adds nothing for one this package knows no specifics about.
//
// An unknown filesystem is not refused here. It is never created (Creatable),
// and mount answers soon enough whether a device carrying one can be mounted.
func FilesystemStrategyFor(fsType string) FilesystemLayerStrategy {
	switch fsType {
	case "ext4", "ext3", "ext2":
		return extStrategy{fsType: fsType}
	case fsTypeXFS:
		return xfsStrategy{}
	default:
		return plainStrategy{fsType: fsType}
	}
}

// fsTypeXFS is the filesystem the layer creates volumes with.
const fsTypeXFS = "xfs"

// extStrategy is the ext family. No new volume is created with it. It stays for
// the volumes formatted as ext4 before that, which are mounted and grown.
type extStrategy struct{ fsType string }

func (e extStrategy) Name() string { return e.fsType }

// Creatable is false: ext4 has no block size above the page size, so it cannot
// be made to write whole stripes, and XFS is the one filesystem volumes get.
func (e extStrategy) Creatable() bool { return false }

// FormatOptions adds nothing, since the layer never formats with this strategy.
func (e extStrategy) FormatOptions(options []string, _ FormatParameters) []string { return options }

// GrowCommand resizes the device, which resize2fs does whether the filesystem is
// mounted or not.
func (e extStrategy) GrowCommand(device, _ string) []string {
	return []string{"resize2fs", device}
}

// MountFlags adds nothing: ext mounts a volume and its clone side by side
// without complaint, since it does not refuse a filesystem whose UUID it has
// already seen.
func (e extStrategy) MountFlags(flags []string) []string { return flags }

// xfsStrategy is XFS.
type xfsStrategy struct{}

func (xfsStrategy) Name() string { return fsTypeXFS }

// Creatable is true for XFS alone.
func (xfsStrategy) Creatable() bool { return true }

// FormatOptions align the filesystem to the stripes underneath it, so a write
// that fills one chunk lands on one member rather than across two.
//
// Only when there is a layout to align to. A virtualized device reports none,
// and the hints computed for the backend underneath it describe nothing once its
// blocks are relocated, so passing them there would be misleading rather than
// merely useless.
func (xfsStrategy) FormatOptions(options []string, params FormatParameters) []string {
	if params.KeepDeviceContents && !slices.Contains(options, "-K") {
		options = append(options, "-K")
	}

	geometry := params.Geometry
	if !geometry.Known() {
		return options
	}
	return append(options,
		"-d", fmt.Sprintf("su=%d,sw=%d", geometry.ChunkBytes, geometry.Stripes),
		"-l", fmt.Sprintf("su=%d", geometry.ChunkBytes))
}

// MountFlags add nouuid, because XFS refuses to mount two filesystems carrying
// the same UUID and a volume and its clone or restored snapshot do. Without it
// only one of the two can be mounted on a node.
func (xfsStrategy) MountFlags(flags []string) []string {
	return append(flags, "nouuid")
}

// GrowCommand resizes the mount rather than the device, because XFS grows only
// while mounted and is told which filesystem by the path it is mounted at.
func (xfsStrategy) GrowCommand(_, mountpoint string) []string {
	return []string{"xfs_growfs", mountpoint}
}

// plainStrategy is a filesystem this package knows no specifics about, which
// contributes nothing to either question rather than being turned away.
type plainStrategy struct{ fsType string }

func (p plainStrategy) Name() string { return p.fsType }

// Creatable is false: nothing is formatted with a filesystem nothing is known
// about.
func (p plainStrategy) Creatable() bool { return false }

func (p plainStrategy) FormatOptions(options []string, _ FormatParameters) []string { return options }

func (p plainStrategy) MountFlags(flags []string) []string { return flags }

// GrowCommand is nil. Nothing here knows how to grow a filesystem it knows
// nothing else about, and guessing at a tool name would run something arbitrary
// against a volume holding data.
func (p plainStrategy) GrowCommand(_, _ string) []string { return nil }
