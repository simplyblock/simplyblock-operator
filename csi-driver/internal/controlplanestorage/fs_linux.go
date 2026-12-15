// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The host filesystem, read with statfs.

//go:build linux

package controlplanestorage

import "golang.org/x/sys/unix"

// HostFS reads the filesystem the driver runs on.
type HostFS struct{}

// Usage implements FS with statfs: the size is f_blocks and the free space
// f_bavail, both in f_frsize units, so blocks reserved for root do not count
// as free.
func (HostFS) Usage(path string) (int64, int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	unit := int64(st.Frsize)
	return int64(st.Blocks) * unit, int64(st.Bavail) * unit, nil
}
