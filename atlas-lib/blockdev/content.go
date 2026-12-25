// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a block device carries, read from its own bytes.
//
// This is the evidence an irreversible write rests on. Asking a tool what it
// recognized cannot answer it: blkid reports "no filesystem here" and "this
// device could not be read" with the same exit code, and it reports nothing at
// all for signatures it does not know, so an absence of recognition ends up read
// as an absence of data. That is what formatted a data-bearing volume on
// 2026-09-03.
//
// Specified by operator/docs/designs/design-device-content-detection.md.

package blockdev

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/simplyblock/atlas/errs/deferrers"
)

// Content is what a device was found to carry. The zero value permits nothing,
// so a Reading that was never populated cannot authorize a format.
type Content int

const (
	// ContentUnknown is the zero value and is never returned by Read. A Reading
	// a caller constructed, defaulted, or failed to populate is the one case
	// where a wrong answer is silent, so the zero value is the reading that
	// authorizes nothing.
	ContentUnknown Content = iota

	// ContentBlank means every byte of the head region was read successfully and
	// was zero, and no detector matched anywhere. It is the only reading that
	// permits a format.
	//
	// The tail is read and is offered to every detector, but it does not decide
	// this: zeroing the head is how a device is released for reuse, so a head
	// that is zero and a catalog that matches nothing mean the device is free,
	// whatever lies behind it.
	ContentBlank

	// ContentFilesystem means the device carries a filesystem this driver
	// mounts. Reading.Type names it.
	ContentFilesystem

	// ContentStackLayer means the device carries a layer that owns it without
	// being mountable, which today is an LVM physical-volume label.
	ContentStackLayer

	// ContentForeign means the device carries something else: a recognized
	// format this driver does not create, or bytes that match nothing known.
	ContentForeign

	// ContentReleased means the device carries a format the catalog knows and
	// the signature naming it has been erased where that format keeps it.
	//
	// It is a reading about intent rather than about bytes, and it is the only
	// one here that is. Erasing the signature is what wipefs does and the whole
	// of what it does: root, one device named on the command line, a few bytes
	// gone and everything else left. A device in that state was given up on
	// purpose, and refusing it afterward overrules a decision somebody made
	// deliberately, with no way in this API to overrule back.
	//
	// It is separate from ContentBlank because the device is not blank. What is
	// on it is still on it, and a caller that formats this is destroying data
	// that the reading says was abandoned rather than data nobody claimed.
	ContentReleased

	// ContentSimplyblock means the device carries this product's own storage
	// superblock, written by a storage node rather than by any formatting tool.
	//
	// It is separate from ContentForeign because the two answer different
	// questions for a caller deciding what to offer. Foreign content belongs to
	// somebody else and the answer is always no. This content belongs to a
	// simplyblock deployment, so the question becomes which one: a device a
	// storage node is driving is bound to a userspace driver and is not a block
	// device at all, so one that is readable here is a device no node currently
	// holds.
	ContentSimplyblock
)

// String names the content for a log line, an event, and a test failure.
func (c Content) String() string {
	switch c {
	case ContentBlank:
		return "Blank"
	case ContentFilesystem:
		return "Filesystem"
	case ContentStackLayer:
		return "StackLayer"
	case ContentForeign:
		return "Foreign"
	case ContentReleased:
		return "Released"
	case ContentSimplyblock:
		return "Simplyblock"
	case ContentUnknown:
		return "Unknown"
	default:
		return "Content(" + itoa(int(c)) + ")"
	}
}

// Reading is what one probe of a device found.
type Reading struct {
	Content Content

	// Type names the format found, in the spelling the consuming tool uses: a
	// mount type for a filesystem, the label name for a stack layer, and the
	// format's own name for anything foreign. It is empty for ContentBlank.
	Type string

	// Detail is the human-readable finding for an event, a log line, and the
	// error text of a refusal. It says where each signature was found, so a
	// refusal can be checked by hand.
	Detail string
}

// Reader is bounded access to a block device's bytes.
//
// The context is on the method rather than captured at construction because a
// bounded read is the whole point: a probe that cannot be abandoned is a probe
// that reports nothing when a path is gone, and reporting nothing is what the
// caller must never read as an absence of data.
type Reader interface {
	// ReadAt fills p from off. A short read is an error, not a partial answer.
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
	Close() error
}

// Opener opens a device for probing. The default opens it O_DIRECT on the local
// host. The integration harness supplies one that reads a device on another
// machine through a node shell.
type Opener func(ctx context.Context, dev Device) (Reader, error)

// DefaultRegionSize is the size of each probed region, chosen so that the head
// covers every signature a known format writes near the start and the tail
// covers those written near the end. See the design's signature catalog.
const DefaultRegionSize = 1 << 20

// DefaultTimeout bounds one region's read. A degraded device is expected to
// exhaust it, and exhausting it is a read failure rather than a blank reading.
const DefaultTimeout = 30 * time.Second

// MinRegionSize is the smallest region that still covers every signature the
// catalog places at a fixed offset, the furthest of which is the Btrfs
// superblock at 65600. A region below it could report a device blank that a
// larger one would have recognized, so it is refused rather than clamped.
//
// The ZFS labels reach further than this and are the one format whose naming
// degrades in a region smaller than the default. Its devices are still refused,
// because the first label is at offset 0 and a non-zero head is refused whatever
// the catalog makes of it.
//
// The VMFS volume header reaches further still, at 1 MiB behind a first MiB of
// zeros, so nothing in a smaller head refuses its volume. It is read by itself
// instead (pinnedBlocks), at every region size.
const MinRegionSize = 128 << 10

// Prober reads what a block device carries.
type Prober struct {
	open       Opener
	regionSize int64
	timeout    time.Duration

	// cfgErr is a configuration the prober will not read with. It is returned
	// by every Read rather than being clamped away, so a misconfigured prober
	// refuses devices instead of reading too little of them and calling the
	// remainder blank.
	cfgErr error
}

// Option configures a Prober.
type Option func(*Prober)

// WithRegionSize sets the size of each probed region.
func WithRegionSize(bytes int64) Option {
	return func(p *Prober) { p.regionSize = bytes }
}

// WithTimeout bounds one region's read.
func WithTimeout(d time.Duration) Option {
	return func(p *Prober) { p.timeout = d }
}

// NewProberWithOpener returns a Prober reading through open.
func NewProberWithOpener(open Opener, opts ...Option) *Prober {
	p := &Prober{open: open, regionSize: DefaultRegionSize, timeout: DefaultTimeout}
	for _, opt := range opts {
		opt(p)
	}
	if p.regionSize < MinRegionSize {
		p.cfgErr = fmt.Errorf(
			"blockdev: a region of %d bytes is below the %d needed to cover every signature the catalog places",
			p.regionSize, MinRegionSize)
	}
	if p.timeout <= 0 {
		p.cfgErr = errors.New("blockdev: a probe needs a positive timeout, so that a stalled read fails rather than hangs")
	}
	return p
}

// Read reports what dev carries. It never writes to the device.
//
// A returned error means the device could not be read, and it is never a
// reading: a caller that treats it as ContentBlank reintroduces the defect this
// package was written to remove.
func (p *Prober) Read(ctx context.Context, dev Device) (Reading, error) {
	if p.cfgErr != nil {
		return Reading{}, p.cfgErr
	}
	regions, err := p.read(ctx, dev)
	if err != nil {
		return Reading{}, err
	}

	if finds := detect(regions); len(finds) > 0 {
		best := choose(finds)
		return Reading{Content: best.content, Type: best.typ, Detail: detailOf(finds)}, nil
	}

	// Nothing the catalog knows is here under its own name. Before deciding
	// anything from the bytes, ask whether one of those names was taken out:
	// a format still legible from its structure, with the word naming it gone
	// from the one offset it lives at, is a device somebody released.
	if f, ok := detectExcised(regions); ok {
		return Reading{Content: f.content, Type: f.typ, Detail: f.detail}, nil
	}

	// Nothing recognized. The zero test runs last and only here, after every
	// detector has been given both regions: a format the catalog knows is named
	// from its signature wherever that signature lives, and md metadata 1.0
	// writes its own at the end of the device and nowhere else. Reaching this
	// point means no detector matched at all.
	//
	// What is left is decided on the head alone. A non-zero head is a positive
	// finding rather than the absence of one, and a zero head is a device that
	// was released: zeroing it is the gesture that gives a device up, so a head
	// of zeros the catalog cannot place is free to take.
	if off, nonZero := firstNonZero(regions); nonZero {
		return Reading{
			Content: ContentForeign,
			Type:    "",
			Detail: fmt.Sprintf(
				"no known signature, and the head region is not empty: first non-zero byte at %d", off),
		}, nil
	}

	// The count is what was examined and not what was read: the whole head is
	// read and every detector sees it, and the blank rule then decides on the
	// first block. This sentence is the evidence an irreversible write rests on,
	// so it states the bytes it rests on and not the bytes that went past.
	return Reading{Content: ContentBlank, Detail: fmt.Sprintf(
		"the first %d bytes are zero, and no signature matched anywhere in the %d bytes read",
		blankSpan(regions), len(regions.head))}, nil
}

// read pulls the two regions off the device. A device smaller than two regions
// is read whole rather than being read twice with an overlap.
func (p *Prober) read(ctx context.Context, dev Device) (regions, error) {
	if dev.SizeBytes == 0 {
		return regions{}, errors.New("blockdev: the device reports no size, so its tail cannot be located")
	}
	size := int64(dev.SizeBytes)

	lbs := int64(dev.LogicalBlockSize)
	if lbs <= 0 {
		lbs = 512
	}

	r, err := p.open(ctx, dev)
	if err != nil {
		return regions{}, fmt.Errorf("blockdev: open %s: %w", dev.Path, err)
	}
	defer deferrers.Close(r)

	out := regions{size: size, lbs: lbs}

	if size <= 2*p.regionSize {
		if out.head, err = p.readAt(ctx, r, 0, size); err != nil {
			return regions{}, err
		}
		out.tailAt = size
		return out, nil
	}

	if out.head, err = p.readAt(ctx, r, 0, p.regionSize); err != nil {
		return regions{}, err
	}
	out.tailAt = size - p.regionSize
	if out.tail, err = p.readAt(ctx, r, out.tailAt, p.regionSize); err != nil {
		return regions{}, err
	}

	// The window past the head, for the page grid of a device whose superblock
	// is gone. It sits past the head on every such device seen so far, close
	// enough that one more region reaches it.
	//
	// A failure here is not a failure of the probe. The window can only name a
	// device as this product's, which is the reading that makes a device
	// available, so a window that could not be read leaves the device refused by
	// the rules that would have refused it anyway. Failing the whole probe on it
	// would instead turn a device that reads fine today into an unreadable one.
	gridAt := p.regionSize
	gridEnd := min(gridAt+p.regionSize, out.tailAt)
	if gridEnd-gridAt >= alcemlPageSize {
		if grid, err := p.readAt(ctx, r, gridAt, gridEnd-gridAt); err == nil {
			out.grid, out.gridAt = grid, gridAt
		}
	} else {
		gridEnd = gridAt
	}

	// The blocks a signature is pinned to that no region above was meant to
	// reach, which is the case below the default region size, where the window
	// ends before 1 MiB. Unlike the window, a failure here fails the probe: what
	// these blocks can name is somebody else's volume, so a block that was not
	// read is a volume that was not looked for, and the device would read as
	// blank without it. A block inside the window is left to the window's own
	// rule rather than read twice.
	for _, at := range pinnedBlocks {
		end := at + pinnedBlockSize
		if end <= int64(len(out.head)) || (at >= gridAt && end <= gridEnd) ||
			at >= out.tailAt || end > size {
			continue
		}
		block, err := p.readAt(ctx, r, at, pinnedBlockSize)
		if err != nil {
			return regions{}, err
		}
		out.pinned = append(out.pinned, pinnedBlock{at, block})
	}
	return out, nil
}

// readAt reads exactly n bytes at off, bounded by the prober's timeout.
//
// A read that does not return in time is a read failure and is reported as one.
// That does not stop the kernel's outstanding I/O, which no caller can, and the
// distinction that matters is not whether the read is stopped: it is that a
// probe which never answered is reported as a probe that never answered rather
// than as an empty result.
func (p *Prober) readAt(ctx context.Context, r Reader, off, n int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	buf := make([]byte, n)
	got, err := r.ReadAt(ctx, buf, off)
	if err != nil {
		return nil, fmt.Errorf("blockdev: read %d bytes at %d: %w", n, off, err)
	}
	if int64(got) != n {
		return nil, fmt.Errorf("blockdev: short read at %d: %d of %d bytes", off, got, n)
	}
	return buf, nil
}

// BlankHeadSize is how much of the head has to be zero for a device nothing in
// the catalog matched to count as released.
//
// It is one block, because one block is what a release costs. Zeroing a 1.5 TB
// disk end to end is hours, so nobody does it; what an administrator does is
// wipefs -a, which erases the signature and nothing else, or dd over the front
// of the disk, and how far that dd reaches is whatever they typed. A rule that
// asks for a megabyte is asking them to have guessed the same megabyte.
//
// Destroying the signature is the gesture. wipefs exists for exactly this and
// says so, and a device it has been run on is a device somebody gave up on
// purpose: root, explicit, one device named on the command line. Refusing it
// afterward overrules that, and there is no way in this API to overrule back.
//
// What it costs is stated rather than hidden. The catalog is now the whole of
// the protection for anything past the first block: a format nobody wrote a
// detector for, whose first block happens to be zero, reads as released. Every
// format captured under testdata/images is covered, and the fixtures are there
// so that adding one is a test rather than an argument.
const BlankHeadSize = 4096

// firstNonZero reports the absolute offset of the first byte that is not zero,
// within the span the blank rule reads.
//
// The tail is deliberately not scanned. It is still read, and every detector
// still sees it, so a signature that lives only there is still found; what it no
// longer does is decide whether an unrecognized device is blank.
//
// A device smaller than two regions is read whole into head, and then every byte
// of it is scanned rather than the first block. Not because such a device is
// expected, since a partition, a mapper node, and a loop device are all refused
// as NotAWholeDisk before anything reads them, but because the bytes are in hand
// and calling a device released while holding the bytes that say otherwise is a
// different mistake from not having looked.
func firstNonZero(r regions) (int64, bool) {
	span := r.head
	if int64(len(span)) < r.size && int64(len(span)) > BlankHeadSize {
		span = span[:BlankHeadSize]
	}
	if i := bytes.IndexFunc(span, nonZero); i >= 0 {
		return int64(i), true
	}
	return 0, false
}

func nonZero(c rune) bool { return c != 0 }

// detailOf names every signature found, not just the one that decided the
// reading, so a refusal shows an operator the whole device in one message.
func detailOf(finds []find) string {
	parts := make([]string, 0, len(finds))
	for _, f := range finds {
		parts = append(parts, f.detail)
	}
	return strings.Join(parts, ", ")
}

// itoa avoids a strconv import for the one place String needs it.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	pos := len(b)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}

// blankSpan is how many bytes the blank rule examined, for the reading to say.
func blankSpan(r regions) int64 {
	if int64(len(r.head)) < r.size {
		return min(BlankHeadSize, int64(len(r.head)))
	}
	return int64(len(r.head))
}
