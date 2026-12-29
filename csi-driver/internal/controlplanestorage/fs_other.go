// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The driver serves Linux nodes only. Elsewhere the package builds, so its
// tests and the module do, and the filesystem cannot be read.

//go:build !linux

package controlplanestorage

import "errors"

// HostFS reads the filesystem the driver runs on.
type HostFS struct{}

// Usage reports that the filesystem cannot be read off Linux.
func (HostFS) Usage(string) (int64, int64, error) {
	return 0, 0, errors.New("the control-plane storage driver runs on Linux only")
}

// Inodes reports that the filesystem cannot be read off Linux.
func (HostFS) Inodes(string) (int64, int64, error) {
	return 0, 0, errors.New("the control-plane storage driver runs on Linux only")
}

// Allocated reports that the filesystem cannot be read off Linux.
func (HostFS) Allocated(string) (int64, error) {
	return 0, errors.New("the control-plane storage driver runs on Linux only")
}
