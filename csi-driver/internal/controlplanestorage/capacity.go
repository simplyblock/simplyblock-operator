// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The capacity a node offers and the free-space reserve it keeps
// (design-controlplane-storage.md §5.4).

package controlplanestorage

import (
	"fmt"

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
}

// available is what the node can still hand out:
//
//	free − size × reserve-percent / 100 − Σ requested size of Directory volumes
//
// never below zero. A loop file's blocks are allocated when it is created, so
// they are already missing from free. A directory volume's data also reduces
// free and its requested size is still subtracted in full, which makes the
// figure conservative and never optimistic.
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
		if m.Backing == BackingDirectory {
			promised += m.Size
		}
	}
	reserve := size * int64(d.cfg.ReservePercent) / 100
	return max(0, free-reserve-promised), nil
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
