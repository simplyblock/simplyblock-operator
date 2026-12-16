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

// Inodes implements FS with statfs: f_files and f_ffree.
func (HostFS) Inodes(path string) (int64, int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Files), int64(st.Ffree), nil
}

// Allocated implements FS with stat: st_blocks, in 512-byte units whatever the
// filesystem's block size.
func (HostFS) Allocated(path string) (int64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	return st.Blocks * 512, nil
}
