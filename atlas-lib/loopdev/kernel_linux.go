// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The loop ioctls, issued on Linux. Everything above this file is written
// against the Kernel and Handle interfaces, so it is tested without a loop
// device.

//go:build linux

package loopdev

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// hostKernel issues the loop ioctls against this host's kernel.
type hostKernel struct{}

func (hostKernel) FreeIndex(control string) (int, error) {
	f, err := os.OpenFile(control, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	index, err := unix.IoctlRetInt(int(f.Fd()), unix.LOOP_CTL_GET_FREE)
	if err != nil {
		return 0, fmt.Errorf("LOOP_CTL_GET_FREE: %w", err)
	}
	return index, nil
}

func (hostKernel) Open(device string) (Handle, error) {
	f, err := os.OpenFile(device, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return &hostHandle{f: f}, nil
}

func (hostKernel) Stat(path string) (FileID, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return FileID{}, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return FileID{Device: st.Dev, Inode: st.Ino}, nil
}

// Backing reads the identity the loop driver recorded when the file was
// attached. The kernel encodes lo_device as stat encodes st_dev, so the two
// compare directly.
func (hostKernel) Backing(device string) (FileID, error) {
	f, err := os.OpenFile(device, os.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return FileID{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := unix.IoctlLoopGetStatus64(int(f.Fd()))
	if err != nil {
		return FileID{}, fmt.Errorf("LOOP_GET_STATUS64: %w", err)
	}
	return FileID{Device: info.Device, Inode: info.Inode}, nil
}

// hostHandle is one open loop device.
type hostHandle struct {
	f *os.File
}

func (h *hostHandle) fd() int { return int(h.f.Fd()) }

func (h *hostHandle) SetBacking(path string) error {
	// The loop driver takes its own reference to the file, so the descriptor
	// opened here is closed once the ioctl returns.
	backing, err := os.OpenFile(path, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = backing.Close() }()
	if err := unix.IoctlSetInt(h.fd(), unix.LOOP_SET_FD, int(backing.Fd())); err != nil {
		return fmt.Errorf("LOOP_SET_FD: %w", err)
	}
	return nil
}

func (h *hostHandle) SetAutoclear() error {
	info, err := unix.IoctlLoopGetStatus64(h.fd())
	if err != nil {
		return fmt.Errorf("LOOP_GET_STATUS64: %w", err)
	}
	info.Flags |= unix.LO_FLAGS_AUTOCLEAR
	if err := unix.IoctlLoopSetStatus64(h.fd(), info); err != nil {
		return fmt.Errorf("LOOP_SET_STATUS64: %w", err)
	}
	return nil
}

func (h *hostHandle) SetDirectIO() error {
	if err := unix.IoctlSetInt(h.fd(), unix.LOOP_SET_DIRECT_IO, 1); err != nil {
		return fmt.Errorf("LOOP_SET_DIRECT_IO: %w", err)
	}
	return nil
}

func (h *hostHandle) Clear() error {
	if err := unix.IoctlSetInt(h.fd(), unix.LOOP_CLR_FD, 0); err != nil {
		return fmt.Errorf("LOOP_CLR_FD: %w", err)
	}
	return nil
}

func (h *hostHandle) Close() error { return h.f.Close() }
