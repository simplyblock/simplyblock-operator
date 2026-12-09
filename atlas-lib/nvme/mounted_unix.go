// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

//go:build unix

// DeviceNumberAt, the stat half of mounted.go. It reads the device number from
// syscall.Stat_t, which exists only on Unix.

package nvme

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/simplyblock/atlas/bounded"
)

// DeviceNumberAt is the device number a path resolves to, as `major:minor`.
//
// For a block device file it is the device the file represents, and for
// anything else it is the device holding the filesystem the path is on. That
// covers the two shapes a staged volume takes: a directory the filesystem is
// mounted at, and the device file a raw block volume is published as.
//
// The stat runs under bounded.ReadTimeout, since a mount whose device lost every
// path is exactly what this is asked about.
func DeviceNumberAt(path string) (string, error) {
	info, err := bounded.Call("stat "+path, bounded.ReadTimeout, func() (os.FileInfo, error) {
		return os.Stat(path)
	})
	if err != nil {
		return "", fmt.Errorf("nvme: stat %s: %w", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("nvme: %s reports no device number on this platform", path)
	}

	number := uint64(stat.Dev) //nolint:unconvert,gosec // Dev is int32 on darwin
	if info.Mode()&os.ModeDevice != 0 {
		number = uint64(stat.Rdev) //nolint:unconvert,gosec // as above
	}
	return fmt.Sprintf("%d:%d", unix.Major(number), unix.Minor(number)), nil
}
