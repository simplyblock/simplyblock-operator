// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package xfs decides how an XFS filesystem is laid out on an erasure-coded
// volume, and which block sizes a kernel can mount.
//
// A volume's stripe is its data chunk count times the 4 KiB chunk. A write that
// covers part of a stripe costs the storage node a read-modify-write of the
// parity. XFS writes whole blocks, so a filesystem whose block is the stripe
// writes whole stripes through the page cache. Stripe alignment alone (mkfs.xfs
// su and sw) does not: it is a preference of the allocator for large extents,
// and a small file still starts on any block.
//
// The package performs no I/O except in HostKernel and ReadBlockBytes.
package xfs

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	// ChunkBytes is the chunk of an erasure-coded stripe. The control plane
	// creates every cluster with it and reports no other: a cluster deployed
	// with the development flag --distr-chunk-bs is not recognized here.
	ChunkBytes = 4096

	// DefaultBlockBytes is the block size every supported kernel mounts.
	DefaultBlockBytes = 4096

	// LargestStripeBytes is the largest stripe StripeBytes answers, and so the
	// largest block a volume is formatted with.
	LargestStripeBytes = 4 * ChunkBytes

	// maxXFSBlockBytes is XFS_MAX_BLOCKSIZE.
	maxXFSBlockBytes = 65536
)

// StripeBytes is the size of a full stripe with ndcs data chunks, and false for
// a count the control plane does not offer (1, 2, and 4 are).
func StripeBytes(ndcs int) (int64, bool) {
	switch ndcs {
	case 1, 2, 4:
		return int64(ndcs) * ChunkBytes, true
	default:
		return 0, false
	}
}

// Kernel is what decides which block sizes a host can mount.
type Kernel struct {
	Major, Minor int

	// PageBytes is the host's page size.
	PageBytes int64

	// HugePages is whether the kernel is built with CONFIG_TRANSPARENT_HUGEPAGE.
	// Without it the page cache has no folio larger than a page.
	HugePages bool
}

// MaxBlockBytes is the largest XFS block the kernel mounts.
//
// Up to Linux 6.11, xfs_fs_fill_super refuses a block larger than a page with
// ENOSYS. From 6.12 it accepts up to mapping_max_folio_size_supported(), which
// is a page on a kernel without transparent huge pages. A kernel that backports
// the change under an older number is treated as one without it.
func (k Kernel) MaxBlockBytes() int64 {
	if k.HugePages && (k.Major > 6 || k.Major == 6 && k.Minor >= 12) {
		return maxXFSBlockBytes
	}
	return min(max(k.PageBytes, DefaultBlockBytes), maxXFSBlockBytes)
}

// ParseRelease reads the major and minor number of a kernel release as uname -r
// prints it.
func ParseRelease(release string) (major, minor int, err error) {
	first, rest, found := strings.Cut(strings.TrimSpace(release), ".")
	if !found {
		return 0, 0, fmt.Errorf("kernel release %q has no minor version", release)
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if end >= 0 {
		rest = rest[:end]
	}
	maj, err := strconv.ParseUint(first, 10, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("kernel release %q: %w", release, err)
	}
	mnr, err := strconv.ParseUint(rest, 10, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("kernel release %q: %w", release, err)
	}
	return int(maj), int(mnr), nil
}

// HostKernel describes the kernel this process runs on.
func HostKernel() (Kernel, error) {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return Kernel{}, fmt.Errorf("read the kernel release: %w", err)
	}
	major, minor, err := ParseRelease(string(release))
	if err != nil {
		return Kernel{}, err
	}
	// The directory exists exactly when CONFIG_TRANSPARENT_HUGEPAGE is set,
	// whatever the administrator chose for anonymous memory.
	_, err = os.Stat("/sys/kernel/mm/transparent_hugepage")
	return Kernel{Major: major, Minor: minor, PageBytes: int64(os.Getpagesize()), HugePages: err == nil}, nil
}

// BlockBytesFor is the block size a volume with the given stripe is formatted
// with where maxBlockBytes is the largest block that can be mounted: the stripe
// when it can, and DefaultBlockBytes otherwise. A block between the two would
// still leave partial stripes.
func BlockBytesFor(stripeBytes, maxBlockBytes int64) int64 {
	if stripeBytes <= maxBlockBytes {
		return max(stripeBytes, DefaultBlockBytes)
	}
	return DefaultBlockBytes
}

// Layout is how a filesystem is laid out on the volume.
type Layout struct {
	StripeBytes int64
	BlockBytes  int64
}

// FormatOptions are the mkfs.xfs options for the layout. The stripe is one unit
// wide: the erasure-coded volume has no members a write could be spread over.
func (l Layout) FormatOptions() []string {
	return []string{
		"-b", fmt.Sprintf("size=%d", l.BlockBytes),
		"-d", fmt.Sprintf("su=%d,sw=1", l.StripeBytes),
		"-l", fmt.Sprintf("su=%d", l.StripeBytes),
	}
}

// ReadBlockBytes reads the block size out of an XFS superblock, and answers
// false when the device carries no XFS filesystem.
func ReadBlockBytes(device io.ReaderAt) (int64, bool, error) {
	head := make([]byte, 8)
	if _, err := device.ReadAt(head, 0); err != nil {
		return 0, false, fmt.Errorf("read the superblock: %w", err)
	}
	if string(head[:4]) != "XFSB" {
		return 0, false, nil
	}
	return int64(binary.BigEndian.Uint32(head[4:])), true, nil
}
