// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The filesystem layer: the one that formats, and therefore the one that owes
// the most care about when it must not.
//
// StateAbsent is the only state that permits a mkfs, and what establishes it is
// a positive reading that the device holds nothing. A tool reporting that it
// recognized nothing is not that, which is what reformatted a data-bearing
// volume on 2026-09-03.

package layers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/volstack"
)

// FilesystemOps is the mounting and formatting this layer needs.
//
// It is an interface because atlas has no business depending on a Kubernetes
// mount library, and because the consumer that does already has one: the CSI
// driver passes its own, and a test passes one that records rather than acts.
type FilesystemOps interface {
	// Format writes a new filesystem. It is called only for a device the
	// content reading found blank.
	Format(ctx context.Context, device, fsType string, options []string) error

	// Mount attaches the filesystem at target.
	Mount(ctx context.Context, source, target, fsType string, options []string) error

	// Unmount detaches it, and is a no-op when nothing is mounted there.
	Unmount(ctx context.Context, target string) error

	// ForceUnmount detaches a mount that will not come down the ordinary way,
	// which is what total path loss leaves behind: the backing device is gone,
	// the mount answers ENOTCONN or EIO, and a plain unmount hangs or refuses.
	// It is the layer's force path, and a layer without one strands the stack it
	// sits on.
	ForceUnmount(ctx context.Context, target string) error

	// IsMountPoint reports whether anything is mounted at path.
	IsMountPoint(ctx context.Context, path string) (bool, error)

	// OtherMounts lists every mount point other than path that holds the
	// filesystem mounted at path: a bind mount into a pod shares its
	// superblock, so unmounting path alone does not let the filesystem go.
	OtherMounts(ctx context.Context, path string) ([]string, error)

	// Grow runs the filesystem's own resize tool, which the filesystem chose and
	// pointed at whatever it resizes. It is a command rather than a device and a
	// size because the tools disagree about both: ext resizes a device, XFS
	// resizes a mount, and neither is told how far to go, since both take the
	// whole of what is now underneath them.
	Grow(ctx context.Context, command []string) error
}

// ContentReader is the reading a format decision rests on, which
// blockdev.Prober implements.
type ContentReader interface {
	Read(ctx context.Context, dev blockdev.Device) (blockdev.Reading, error)
}

// ZeroReader is the wider read a recorded volume that reads blank is checked
// with, which blockdev.Prober implements. A ContentReader without it leaves such
// a volume to its record: mounted, never formatted.
type ZeroReader interface {
	FirstNonZero(ctx context.Context, dev blockdev.Device, n int64) (int64, bool, error)
}

var _ ZeroReader = (*blockdev.Prober)(nil)

// RecordedBlankSpan is how much of a recorded volume's head has to read as
// zeros before the layer formats it over the record.
//
// A content reading calls a device blank on its first block, which every
// filesystem this layer creates writes to: XFS at offset 0, ext4 at 1024. Both
// also write metadata beyond the first block within this span (the XFS
// allocation btree roots, the ext4 group descriptor table at 4096), so two
// megabytes of zeros on a recorded volume means it was never written and its
// record was copied from another volume's claim.
const RecordedBlankSpan = 2 << 20

// FilesystemConfig is what a filesystem layer is built with.
type FilesystemConfig struct {
	// FsType is the filesystem this volume is. It decides what a blank device is
	// formatted as, and it is also the only filesystem the layer will mount: a
	// device carrying another is refused, because neither reformatting it nor
	// serving what is on it is safe.
	//
	// Empty, the plan expresses no opinion: a device carrying a filesystem is
	// mounted as what it carries, and a blank one is formatted as DefaultFsType.
	// That is what a PersistentVolume without fsType means -- a static PV that
	// adopts an existing volume (a test fail-over's clone, 2026-10-03), or one
	// Ramen restored without the field -- and turning it into "ext4" before the
	// device was looked at made the layer refuse every such XFS volume.
	FsType string

	// DefaultFsType is what a blank device is formatted as when FsType names
	// nothing. Empty means XFS, the only filesystem the layer creates.
	DefaultFsType string

	// StagingPath is where the filesystem is mounted.
	StagingPath string

	// MountFlags are the flags the volume asked for, before the ones this layer
	// derives from the filesystem itself.
	MountFlags []string

	// FormatOptions are passed to Format ahead of anything derived from the
	// geometry below.
	FormatOptions []string

	// PriorFormat answers what this volume is recorded as carrying, from a record
	// kept away from the device, and which volume the record was written for. It
	// is consulted only when the device reads blank, and a consumer that keeps no
	// such record leaves it nil.
	PriorFormat func(ctx context.Context) (PriorRecord, error)

	// Encrypted says the bytes on this device do not mean what they read as.
	//
	// The control plane stacks an AES-XTS crypto bdev under the namespace it
	// exports, so a never-written block arrives decrypted from zeros, which is
	// pseudo-random plaintext. An empty encrypted volume therefore reads as
	// content with no known signature, exactly like somebody else's data, and no
	// read the host can make tells the two apart. What separates them is the
	// record PriorFormat consults, so on such a volume an unrecognized reading is
	// referred there rather than refused. A volume with no crypto bdev under it
	// leaves this false and keeps the stricter guard, which is the one case where
	// the reading is evidence.
	Encrypted bool

	Ops     FilesystemOps
	Content ContentReader
}

// Filesystem formats a blank device, mounts one already carrying the filesystem
// the volume is, and refuses every other device.
type Filesystem struct {
	cfg FilesystemConfig
	// detected is the filesystem found on the device when the plan named none.
	detected string
	// formattedOver is the record the last observation decided to format
	// over: one naming no volume or another, on a device zero through
	// RecordedBlankSpan. Nil otherwise.
	formattedOver *PriorRecord
}

// effective is the filesystem this layer acts with: the one the plan named,
// else the one the device carries, else the default for a blank device.
func (f *Filesystem) effective(reading blockdev.Reading) string {
	if f.cfg.FsType != "" {
		return f.cfg.FsType
	}
	if reading.Content == blockdev.ContentFilesystem && reading.Type != "" {
		f.detected = reading.Type
		return reading.Type
	}
	if f.detected != "" {
		return f.detected
	}
	return f.defaultFsType()
}

// known is the filesystem this layer stands for once it has acted: named,
// detected, or the default it formats with.
func (f *Filesystem) known() string {
	if f.cfg.FsType != "" {
		return f.cfg.FsType
	}
	if f.detected != "" {
		return f.detected
	}
	return f.defaultFsType()
}

func (f *Filesystem) defaultFsType() string {
	if f.cfg.DefaultFsType != "" {
		return f.cfg.DefaultFsType
	}
	return fsTypeXFS
}

// NewFilesystem returns the filesystem layer for one volume.
func NewFilesystem(cfg FilesystemConfig) *Filesystem { return &Filesystem{cfg: cfg} }

// Name is what the record calls this layer.
func (f *Filesystem) Name() string { return "filesystem" }

// Observe reads the device below and reports what may be done to it.
//
// Every reading that is neither a blank device nor a filesystem is an error
// rather than a state. A physical-volume label where a filesystem was expected
// means the plan is wrong, and content this driver did not write means the
// device is somebody's: neither is a thing to converge, and formatting through
// the doubt is what this layer exists to refuse.
func (f *Filesystem) Observe(ctx context.Context, below volstack.Artifact) (volstack.State, volstack.Artifact, error) {
	state, _, own, err := f.observe(ctx, below)
	return state, own, err
}

// observe is Observe plus the reading it decided on. Keeping them in one call is
// what makes a stage read the device once rather than twice, and on a degraded
// device a probe is the expensive thing in the whole path.
func (f *Filesystem) observe(
	ctx context.Context, below volstack.Artifact,
) (volstack.State, blockdev.Reading, volstack.Artifact, error) {
	f.formattedOver = nil
	mounted, err := f.cfg.Ops.IsMountPoint(ctx, f.cfg.StagingPath)
	if err != nil {
		return volstack.StateAbsent, blockdev.Reading{}, volstack.Artifact{},
			fmt.Errorf("filesystem: check %s: %w", f.cfg.StagingPath, err)
	}
	mountedArtifact := volstack.Artifact{Devices: below.Devices, Path: f.cfg.StagingPath}
	if mounted {
		return volstack.StateReady, blockdev.Reading{}, mountedArtifact, nil
	}

	if len(below.Devices) == 0 {
		// Nothing mounted and no device to read: nothing of this layer is on
		// this host, which is a state rather than a failure. It is what a
		// teardown finds, because the release that precedes it detaches the
		// fabric, and a destroy surveying the same plan afterward reaches this
		// layer with the device already gone. Answering with an error there
		// failed the RPC, and kubelet retried it forever against a volume
		// nothing would ever release.
		//
		// The mount is asked about first and not incidentally: total path loss
		// leaves a mount behind after the device is gone, and reporting that as
		// absent would have the teardown skip the release that clears it.
		//
		// Absent is not permission to format. Ensure refuses an empty artifact
		// before it observes anything, so no bring-up reaches a mkfs this way.
		return volstack.StateAbsent, blockdev.Reading{}, volstack.Artifact{}, nil
	}

	reading, err := f.read(ctx, below)
	if err != nil {
		return volstack.StateAbsent, blockdev.Reading{}, volstack.Artifact{}, err
	}
	switch reading.Content {
	case blockdev.ContentBlank:
		return f.blank(ctx, reading, below)
	case blockdev.ContentFilesystem:
		if err := f.agrees(reading); err != nil {
			return volstack.StateAbsent, reading, volstack.Artifact{}, err
		}
		// The filesystem is there and is not mounted. It exposes no path until
		// it is, which is what the layer above waits for.
		return volstack.StateInactive, reading, volstack.Artifact{Devices: below.Devices}, nil
	case blockdev.ContentStackLayer, blockdev.ContentForeign, blockdev.ContentUnknown:
		if f.cfg.Encrypted && reading.Content != blockdev.ContentStackLayer {
			// Unreadable by construction rather than occupied: see Encrypted.
			// A stack layer is still refused, because a physical-volume or RAID
			// label is a signature the probe positively recognized, and finding
			// one under a filesystem plan means the plan is wrong rather than
			// that the bytes were undecipherable.
			return f.blank(ctx, reading, below)
		}
		return volstack.StateAbsent, reading, volstack.Artifact{}, fmt.Errorf(
			"filesystem: refusing to stage %s, which carries %s: %s",
			deviceOf(below), reading.Content, reading.Detail)
	default:
		return volstack.StateAbsent, reading, volstack.Artifact{}, fmt.Errorf(
			"filesystem: refusing to stage %s on an unrecognized reading", deviceOf(below))
	}
}

// Ensure formats a blank device, mounts one already carrying this volume's
// filesystem and grows it onto the device, and does nothing at all to one
// already mounted.
func (f *Filesystem) Ensure(ctx context.Context, below volstack.Artifact) (volstack.Artifact, error) {
	dev, ok := below.Device()
	if !ok {
		return volstack.Artifact{}, errors.New(
			"filesystem: the layer below exposes no single device to put a filesystem on")
	}

	// One observation: the device is read once per Ensure rather than once to
	// decide the state and again to act on it. The reading itself is not needed
	// past that, because the filesystem to act on is the one the plan named and
	// observe has already refused every device carrying another.
	state, reading, own, err := f.observe(ctx, below)
	if err != nil {
		return volstack.Artifact{}, err
	}
	if state == volstack.StateReady {
		f.effective(reading)
		return own, nil
	}

	// The filesystem is the one the plan asked for, because observe has already
	// refused every device carrying another. Nothing here has to reconcile a
	// disagreement, which is the point: the only two ways to reconcile one are to
	// reformat, which destroys the volume, and to serve the other filesystem,
	// which hides the misconfiguration until something else acts on it.
	fsType := f.effective(reading)
	if state == volstack.StateAbsent {
		if !f.strategy().Creatable() {
			return volstack.Artifact{}, fmt.Errorf(
				"filesystem: %s carries no filesystem and the volume asks for %s, which is no longer created: "+
					"only %s is; a volume that was never formatted holds no data, so delete its claim and "+
					"create it again from a class with fstype %s",
				dev.Path, fsType, fsTypeXFS, fsTypeXFS)
		}
		if err := f.cfg.Ops.Format(ctx, dev.Path, fsType, f.formatOptions(below)); err != nil {
			return volstack.Artifact{}, fmt.Errorf("filesystem: format %s as %s: %w", dev.Path, fsType, err)
		}
	}

	if err := f.cfg.Ops.Mount(ctx, dev.Path, f.cfg.StagingPath, fsType, f.mountFlags()); err != nil {
		return volstack.Artifact{}, fmt.Errorf("filesystem: mount %s at %s as %s: %w",
			dev.Path, f.cfg.StagingPath, fsType, err)
	}
	if state == volstack.StateInactive {
		if err := f.fillDevice(ctx, dev.Path); err != nil {
			return volstack.Artifact{}, err
		}
	}
	return volstack.Artifact{Devices: below.Devices, Path: f.cfg.StagingPath}, nil
}

// fillDevice grows a filesystem that was just mounted onto the whole of its
// device. A filesystem can be smaller than the device it sits on without any
// expand to come: a volume restored or cloned into a larger claim carries its
// source's filesystem, and a volume expanded while it was not staged has
// missed the expand that would have grown it. Both tools succeed without
// changing anything when the filesystem fills the device already.
//
// A read-only mount is left as it is, since neither tool grows one, and so is a
// filesystem without a grow tool. A failed grow takes the mount down again:
// left mounted, the volume would read as staged and the retry would skip the
// grow.
func (f *Filesystem) fillDevice(ctx context.Context, device string) error {
	if slices.Contains(f.mountFlags(), "ro") {
		return nil
	}
	command := f.strategy().GrowCommand(device, f.cfg.StagingPath)
	if len(command) == 0 {
		return nil
	}
	if err := f.cfg.Ops.Grow(ctx, command); err != nil {
		if cerr := f.clear(ctx); cerr != nil {
			return fmt.Errorf("filesystem: grow %s onto its device: %w; unmount also failed: %v",
				device, err, cerr)
		}
		return fmt.Errorf("filesystem: grow %s onto its device: %w (unmounted)", device, err)
	}
	return nil
}

// Release unmounts and keeps the filesystem. It is the only verb an unstage
// calls, and it is a no-op on a path that is not mounted, because a teardown may
// resume against a stack that is already partly down.
func (f *Filesystem) Release(ctx context.Context, _ volstack.Artifact) error {
	return f.clear(ctx)
}

// clear detaches whatever is mounted at the staging path, and detaches it the
// hard way when it will not come down the ordinary one.
//
// The hard way is not an exceptional path. Total path loss removes the device
// while the mount above it is still there, the mount then answers ENOTCONN or
// EIO, and a plain unmount refuses or hangs. A layer with no force path strands
// the stack it sits on, which is why the design gives every layer one.
//
// A path that is not mounted is not an error: a teardown may resume against a
// stack that is already partly down.
func (f *Filesystem) clear(ctx context.Context) error {
	mounted, err := f.cfg.Ops.IsMountPoint(ctx, f.cfg.StagingPath)
	if err != nil {
		// A mount point that cannot be interrogated is how a dead mount
		// presents, so this is a reason to detach it rather than to stop.
		mounted = true
	}
	if !mounted {
		return nil
	}

	if err := f.cfg.Ops.Unmount(ctx, f.cfg.StagingPath); err == nil {
		return nil
	}
	if err := f.cfg.Ops.ForceUnmount(ctx, f.cfg.StagingPath); err != nil {
		return fmt.Errorf("filesystem: unmount %s, including its force path: %w", f.cfg.StagingPath, err)
	}
	return nil
}

// Yield unmounts the filesystem so the layer below can heal under it, which a
// heal asks for after the device lost every path while this mount held it. The
// mount then carries what the outage did to it, an aborted ext4 journal or a
// shut-down XFS log, and only a fresh mount replays its way out of that. The
// rest of the heal finds the path unmounted and mounts it again.
//
// It refuses while any other mount holds the same filesystem. A pod's bind
// mount shares the superblock, so unmounting the staging path under one leaves
// the damaged filesystem alive, and the next mount of the device picks it up
// again instead of reading it from the device. The refusal is
// volstack.ErrHeldElsewhere: the publish that asked retries, and the old pod's
// unpublish releases the bind in between.
//
// It unmounts the ordinary way only, and a refusal is the same wait. The lazy
// unmount clear falls back to detaches the path and nothing else, so a
// filesystem something still has open would outlive it, and the next mount of
// the device would pick it up after the heal had re-pointed the mapping and
// with that erased the interruption. The fallback is for a device that is gone,
// and under the indirection this one is not.
func (f *Filesystem) Yield(ctx context.Context, _, _ volstack.Artifact) error {
	mounted, err := f.cfg.Ops.IsMountPoint(ctx, f.cfg.StagingPath)
	if err == nil && !mounted {
		return nil
	}
	others, err := f.cfg.Ops.OtherMounts(ctx, f.cfg.StagingPath)
	if err != nil {
		return fmt.Errorf("filesystem: find what else holds %s: %w", f.cfg.StagingPath, err)
	}
	if len(others) > 0 {
		return fmt.Errorf("filesystem: %s is also mounted at %s: %w",
			f.cfg.StagingPath, strings.Join(others, ", "), volstack.ErrHeldElsewhere)
	}
	if err := f.cfg.Ops.Unmount(ctx, f.cfg.StagingPath); err != nil {
		return fmt.Errorf("filesystem: unmount %s: %w: %w", f.cfg.StagingPath, err, volstack.ErrHeldElsewhere)
	}
	return nil
}

// Destroy does nothing. Removing a filesystem means removing the volume it is
// on, which is the control plane's, and a node reaching for that on a teardown
// is the defect the separation of Release and Destroy exists to prevent.
func (f *Filesystem) Destroy(context.Context, volstack.Artifact) error { return nil }

// Healthy reports whether the mount is still serving.
//
// A dead mount is what total path loss leaves behind, and some filesystems do
// not shut down when their backing device is removed, so a mount that answers
// from cache looks healthy while writing nowhere. The check therefore asks the
// mount whether it is a mount at all and lets the error class speak: an
// ENOTCONN, ESTALE, or EIO-class answer is a mount that is gone.
func (f *Filesystem) Healthy(ctx context.Context, _ volstack.Artifact) (bool, error) {
	mounted, err := f.cfg.Ops.IsMountPoint(ctx, f.cfg.StagingPath)
	if err != nil {
		// A mount point that cannot be interrogated is not a healthy one, and
		// saying so is what makes a heal run rather than an error propagate.
		return false, nil
	}
	return mounted, nil
}

// Heal remounts and never reformats: the data exists, which is the whole
// difference between this and a bring-up.
func (f *Filesystem) Heal(ctx context.Context, below, _ volstack.Artifact) error {
	dev, ok := below.Device()
	if !ok {
		return errors.New("filesystem: the layer below exposes no device to remount")
	}
	reading, err := f.read(ctx, below)
	if err != nil {
		return err
	}
	if reading.Content != blockdev.ContentFilesystem {
		return fmt.Errorf(
			"filesystem: refusing to remount %s, which carries %s rather than a filesystem: %s",
			dev.Path, reading.Content, reading.Detail)
	}
	if err := f.agrees(reading); err != nil {
		return err
	}

	// Clear whatever is at the path before mounting onto it. A heal runs against
	// a mount that Healthy just reported unserviceable, and the dead mount total
	// path loss leaves behind is still a mount: mounting over it stacks a second
	// one on the same path, and a teardown that unmounts once then removes the
	// path recursively walks into the filesystem left underneath.
	if err := f.clear(ctx); err != nil {
		return err
	}

	if err := f.cfg.Ops.Mount(ctx, dev.Path, f.cfg.StagingPath, f.effective(reading), f.mountFlags()); err != nil {
		return fmt.Errorf("filesystem: remount %s at %s: %w", dev.Path, f.cfg.StagingPath, err)
	}
	return nil
}

// Grow extends the filesystem over whatever the volume beneath it gained.
//
// Convergent, because kubelet reissues NodeExpandVolume after one that already
// succeeded: both resize tools take the whole of what is now underneath them and
// report success when that is where they already are, so a volume at its target
// costs a command and changes nothing.
//
// It grows the filesystem and never the volume. The layer below has already
// taken the space by the time the runner reaches this one, and a filesystem
// asked to grow past its device fails rather than corrupting anything.
func (f *Filesystem) Grow(ctx context.Context, below volstack.Artifact) (volstack.Artifact, error) {
	dev, ok := below.Device()
	if !ok {
		return volstack.Artifact{}, errors.New(
			"filesystem: the layer below exposes no single device to grow onto")
	}

	// Mounted, because XFS is grown through its mount and because a filesystem
	// this host has not staged is not this host's to resize. An expand arrives
	// against a staged volume, so anything else is a caller out of order rather
	// than a volume that needs work.
	mounted, err := f.cfg.Ops.IsMountPoint(ctx, f.cfg.StagingPath)
	if err != nil {
		return volstack.Artifact{}, fmt.Errorf("filesystem: check %s: %w", f.cfg.StagingPath, err)
	}
	if !mounted {
		return volstack.Artifact{}, fmt.Errorf(
			"filesystem: %s is not mounted at %s, so there is no filesystem here to grow",
			dev.Path, f.cfg.StagingPath)
	}

	command := f.strategy().GrowCommand(dev.Path, f.cfg.StagingPath)
	if len(command) == 0 {
		return volstack.Artifact{}, fmt.Errorf(
			"filesystem: %s cannot be grown in place, and this volume is %s", f.cfg.FsType, f.cfg.FsType)
	}
	if err := f.cfg.Ops.Grow(ctx, command); err != nil {
		return volstack.Artifact{}, fmt.Errorf("filesystem: grow %s at %s: %w",
			dev.Path, f.cfg.StagingPath, err)
	}
	return volstack.Artifact{Devices: below.Devices, Path: f.cfg.StagingPath}, nil
}

// FilesystemParams is what the record carries for this layer.
type FilesystemParams struct {
	FsType string `json:"fsType"`

	// FormattedOverRecord is the record this layer formatted over, when it did:
	// a record naming no volume or another one, on a device zero through
	// RecordedBlankSpan. Nil otherwise. A consumer logs it, because the layer
	// does not.
	FormattedOverRecord *PriorRecord `json:"formattedOverRecord,omitempty"`
}

// Params is what a later process needs to rebuild this layer. The filesystem
// recorded is the one the volume asked for, and a teardown needs no more than
// that: what is actually on the device is read from the device.
func (f *Filesystem) Params() any {
	return FilesystemParams{FsType: f.known(), FormattedOverRecord: f.formattedOver}
}

// agrees reports whether the filesystem on the device is the one the plan asked
// for, and refuses when it is not.
//
// A volume formatted as one filesystem and asked for as another is somebody
// having changed what a class says about a volume that already exists, and there
// is no safe way to reconcile that here. Reformatting destroys the volume, which
// is the failure this whole design exists to prevent. Mounting the one that is
// there works, and leaves a volume serving something nobody declared, with the
// disagreement recorded in a log line and in nothing else, until whatever notices
// next decides to make the device match the plan again.
//
// So it stops, while the data is intact and while the misconfiguration is still
// the thing in front of whoever is looking.
//
// An empty FsType expresses no opinion, which is what a plan that never named a
// filesystem has, and there is then nothing to disagree with.
func (f *Filesystem) agrees(reading blockdev.Reading) error {
	if f.cfg.FsType == "" || reading.Type == f.cfg.FsType {
		return nil
	}
	return fmt.Errorf(
		"filesystem: the volume carries %s and this plan asks for %s, and neither reformatting it "+
			"nor mounting it as %s is safe; the plan and the volume have to be reconciled first",
		reading.Type, f.cfg.FsType, reading.Type)
}

// blank decides what a device carrying no signature means, which is not always
// that it is empty.
//
// The reading is a positive one, so a device that could not be read never
// arrives here. The record is the second statement, kept away from the device so
// that losing the device does not lose it. It does not travel with the device
// either: the CSI driver keeps it on the volume's claim, and a claim recreated
// from a backup or a manifest carries the record of a volume it no longer has.
// So the record says which volume it was written for. One written for this
// volume is never overruled. One written for another volume, or naming none,
// is checked against the device by a wider read (headIsZero), and only a head
// that is zero throughout overrules it.
func (f *Filesystem) blank(
	ctx context.Context, reading blockdev.Reading, below volstack.Artifact,
) (volstack.State, blockdev.Reading, volstack.Artifact, error) {
	if f.cfg.PriorFormat == nil {
		// Nothing of this layer exists yet, so it exposes nothing.
		return volstack.StateAbsent, reading, volstack.Artifact{}, nil
	}

	record, err := f.cfg.PriorFormat(ctx)
	if err != nil {
		// An unreachable record is not evidence that the volume is empty, and of
		// the two ways to be wrong here only one destroys data.
		return volstack.StateAbsent, reading, volstack.Artifact{}, fmt.Errorf(
			"filesystem: %s reads blank and what it carries cannot be looked up, "+
				"so it is not a device this may format: %w", deviceOf(below), err)
	}

	prior := record.FsType
	if prior == "" {
		return volstack.StateAbsent, reading, volstack.Artifact{}, nil
	}

	// A record written for this volume is the statement that it was formatted,
	// and a blank head on it is a volume that lost its first lvol cluster: no
	// zero span settles anything there, because a lost cluster is wider than
	// any span read. Every other record may have been copied over a new volume,
	// and the wide read decides.
	if reading.Content == blockdev.ContentBlank && record.Owner != RecordOwnerThisVolume {
		zero, err := f.headIsZero(ctx, below)
		if err != nil {
			return volstack.StateAbsent, reading, volstack.Artifact{}, fmt.Errorf(
				"filesystem: refusing to stage %s, which is recorded as carrying %s and reads blank: %w",
				deviceOf(below), prior, err)
		}
		if zero {
			// Nothing was ever written here, so the record describes some other
			// volume, the one its claim was copied from. The plan decides what
			// this one is formatted as, and the record only where the plan
			// names nothing, as the filesystem the volume was meant to have. A
			// record of a filesystem no longer created leaves it to the default.
			if f.cfg.FsType == "" && FilesystemStrategyFor(prior).Creatable() {
				f.detected = prior
			}
			f.formattedOver = &record
			return volstack.StateAbsent, reading, volstack.Artifact{}, nil
		}
	}

	switch {
	case f.cfg.FsType != "" && prior != f.cfg.FsType:
		return volstack.StateAbsent, reading, volstack.Artifact{}, fmt.Errorf(
			"filesystem: refusing to stage %s, which is recorded as carrying %s where the plan "+
				"asks for %s: reformatting would destroy the volume, and mounting it as %s would "+
				"serve a filesystem the plan does not declare",
			deviceOf(below), prior, f.cfg.FsType, prior)
	default:
		if f.cfg.FsType == "" {
			f.detected = prior
		}
		// Recorded as formatted while the device cannot say otherwise: an
		// encrypted volume reading as noise, which it does whether it is new or
		// not, or a reader that cannot read wider. The filesystem is treated as
		// present and unmounted, and a mount that fails says the record and the
		// device disagree, which is still not a reason to format.
		return volstack.StateInactive, reading, volstack.Artifact{Devices: below.Devices}, nil
	}
}

// headIsZero reads the first RecordedBlankSpan bytes of the device below and
// reports whether all of them are zero. It reports false, with no error, when
// the content reader cannot read wider.
//
// A head that is not zero is an error naming where the data starts, so that the
// refusal it becomes can be checked by hand.
func (f *Filesystem) headIsZero(ctx context.Context, below volstack.Artifact) (bool, error) {
	wide, ok := f.cfg.Content.(ZeroReader)
	if !ok {
		return false, nil
	}
	dev, ok := below.Device()
	if !ok {
		return false, errors.New("the layer below exposes no single device to read")
	}
	at, found, err := wide.FirstNonZero(ctx, dev, RecordedBlankSpan)
	if err != nil {
		return false, fmt.Errorf("its first %d bytes cannot be read: %w", RecordedBlankSpan, err)
	}
	if found {
		return false, fmt.Errorf(
			"its first block is zero but it carries data at offset %d, so it is a volume that lost "+
				"its head rather than a new one, and formatting it would destroy what is left", at)
	}
	return true, nil
}

// read takes the content reading of the device below.
func (f *Filesystem) read(ctx context.Context, below volstack.Artifact) (blockdev.Reading, error) {
	dev, ok := below.Device()
	if !ok {
		return blockdev.Reading{}, errors.New(
			"filesystem: the layer below exposes no single device to read")
	}
	reading, err := f.cfg.Content.Read(ctx, dev)
	if err != nil {
		return blockdev.Reading{}, fmt.Errorf(
			"filesystem: cannot read what %s carries, so it is not a device this may format: %w",
			dev.Path, err)
	}
	return reading, nil
}

// formatOptions are the volume's own, plus whatever the filesystem being created
// asks for on the geometry below it.
func (f *Filesystem) formatOptions(below volstack.Artifact) []string {
	return f.strategy().FormatOptions(append([]string{}, f.cfg.FormatOptions...), FormatParameters{
		Geometry: below.Geometry,
		// A format over a record rests on a zero head, and a volume that lost
		// its first lvol cluster (2 MiB times the data chunk count) has one too:
		// a record naming no volume can be that volume's own. mkfs's discard
		// would then release every block of it. Without the discard, mkfs still
		// writes its metadata across the device (allocation group headers,
		// inode tables, the log or journal), but the blocks in between are left
		// as they were.
		KeepDeviceContents: f.formattedOver != nil,
	})
}

// mountFlags are the volume's own, plus whatever the filesystem requires in
// order to mount at all.
func (f *Filesystem) mountFlags() []string {
	return f.strategy().MountFlags(append([]string{}, f.cfg.MountFlags...))
}

// strategy is the per-filesystem half of this layer, for the filesystem the plan
// asked for. That is also the only one the layer acts on, since a device
// carrying another is refused rather than reconciled.
func (f *Filesystem) strategy() FilesystemLayerStrategy {
	return FilesystemStrategyFor(f.known())
}

// deviceOf names the device below for an error message, without asserting there
// is exactly one.
func deviceOf(below volstack.Artifact) string {
	if dev, ok := below.Device(); ok {
		return dev.Path
	}
	return "the device below"
}
