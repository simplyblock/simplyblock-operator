// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The capacity a node offers and the free-space reserve it keeps
// (design-controlplane-storage.md §5.4).

package controlplanestorage

import (
	"errors"
	"fmt"
	"os"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FS reads the filesystem holding the driver's root.
type FS interface {
	// Usage returns the filesystem's size and the bytes free to an
	// unprivileged user (f_bavail), both in bytes.
	Usage(path string) (size, free int64, err error)
	// Inodes returns the filesystem's inode count and the inodes free.
	Inodes(path string) (total, free int64, err error)
	// Allocated returns the bytes a file occupies on the filesystem, which a
	// hole leaves out.
	Allocated(path string) (int64, error)
}

// available is what the node can still hand out:
//
//	free − size × reserve-percent / 100 − Σ unallocated bytes of LoopFile images
//	     − Σ requested size of Directory volumes
//
// never below zero. A loop file's blocks are allocated when it is created, so
// they are already missing from free. A trim through its mount (fstrim.timer
// trims every mounted filesystem) punches holes in it again, and the volume
// can fill those holes at any time, so they stay promised. A directory
// volume's data also reduces free and its requested size is still subtracted
// in full, which makes the figure conservative and never optimistic.
func (d *Driver) available() (int64, error) {
	size, free, err := d.deps.FS.Usage(d.cfg.Root)
	if err != nil {
		return 0, fmt.Errorf("read the filesystem holding %s: %w", d.cfg.Root, err)
	}
	metas, err := d.listMeta()
	if err != nil {
		return 0, err
	}
	var promised int64
	for _, m := range metas {
		switch m.Backing {
		case BackingDirectory:
			promised += m.Size
		case BackingLoopFile:
			missing, err := d.unallocated(m)
			if err != nil {
				return 0, err
			}
			promised += missing
		}
	}
	reserve := size * int64(d.cfg.ReservePercent) / 100
	return max(0, free-reserve-promised), nil
}

// unallocated is how many bytes of a LoopFile volume's image size (its size,
// plus the header of an encrypted volume) the image does not occupy. An image
// not there, between the metadata and the fallocate, is promised in full.
func (d *Driver) unallocated(m volumeMeta) (int64, error) {
	allocated, err := d.deps.FS.Allocated(d.imagePath(m.Name))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return imageSize(m), nil
	case err != nil:
		return 0, fmt.Errorf("read the allocation of %s: %w", m.Name, err)
	}
	return max(0, imageSize(m)-allocated), nil
}

// admit refuses a request the node cannot fit with ResourceExhausted, which
// makes the provisioner report the claim and the scheduler try another node.
// CreateVolume holds its node-wide lock across admit and the allocation, so
// the space admitted is not admitted twice.
func (d *Driver) admit(size int64) error {
	avail, err := d.available()
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if size > avail {
		return status.Errorf(codes.ResourceExhausted,
			"%d bytes requested and %d available on %s above its %d%% reserve",
			size, avail, d.cfg.NodeID, d.cfg.ReservePercent)
	}
	return nil
}
