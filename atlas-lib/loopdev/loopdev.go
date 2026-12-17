// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package loopdev attaches regular files as Linux loop devices, finds the
// device a file is attached to, detaches devices, and probes whether a node
// provides loop devices at all.
//
// It is a node-level primitive with no Kubernetes shape, which is why it lives
// in atlas-lib: the control-plane storage driver in the CSI driver's module is
// its first consumer, and nothing in it is specific to that driver.
//
// A device is attached with LO_FLAGS_AUTOCLEAR, so the kernel detaches it when
// its last user goes away, and with direct I/O, so the page cache does not hold
// each block twice. Autoclear acts on the last close of the device, so Attach
// returns the device open: the caller mounts it and then closes the Device,
// after which the mount is what keeps it attached. Closing it without mounting
// releases it again.
package loopdev

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/simplyblock/atlas/internal/sysfs"
)

// ErrNoLoopDevices wraps every probe failure: the node cannot hand out a loop
// device, whatever the reason the kernel gave.
var ErrNoLoopDevices = errors.New("no loop devices")

// Paths a Manager reads, relative to its Sys and Dev roots.
const (
	controlDevice = "loop-control"
	blockClass    = "block"
	backingAttr   = "loop/backing_file"
	devicePrefix  = "loop"
)

// attachRetries bounds how often Attach asks for another free index when a
// concurrent attacher took the one it was given.
const attachRetries = 3

// Handle is one open loop device. The Linux implementation issues the loop
// ioctls on its file descriptor.
type Handle interface {
	// SetBacking attaches the file at path (LOOP_SET_FD). A device another
	// attacher took first fails with syscall.EBUSY.
	SetBacking(path string) error
	// SetAutoclear sets LO_FLAGS_AUTOCLEAR (LOOP_SET_STATUS64).
	SetAutoclear() error
	// SetDirectIO switches direct I/O on (LOOP_SET_DIRECT_IO).
	SetDirectIO() error
	// Clear detaches the backing file (LOOP_CLR_FD).
	Clear() error
	// Close closes the device.
	Close() error
}

// Kernel is the ioctl layer: the Linux implementation talks to the kernel, and
// tests replace it with a recording fake.
type Kernel interface {
	// FreeIndex asks the control device for an unused device index
	// (LOOP_CTL_GET_FREE), creating the device if it does not exist yet.
	FreeIndex(control string) (int, error)
	// Open opens a loop device read-write.
	Open(device string) (Handle, error)
}

// Manager attaches and finds loop devices under one sysfs and one /dev root.
type Manager struct {
	// Sys is the sysfs mount point, normally /sys.
	Sys string
	// Dev is the device directory, normally /dev. A containerized caller
	// mounts the host's, because loop devices are created on the host.
	Dev string
	// Kernel issues the ioctls.
	Kernel Kernel
}

// New returns a Manager for the conventional /sys and /dev on this host.
func New() *Manager {
	return &Manager{Sys: sysfs.DefaultMount, Dev: sysfs.DefaultDev, Kernel: hostKernel{}}
}

// Device is a loop device Attach returned, still open. Close it once the
// device is mounted.
type Device struct {
	// Path is the device node, such as /dev/loop3.
	Path   string
	handle Handle
}

// Close releases the open device. With autoclear set, a device nothing else
// holds is detached by the kernel.
func (d *Device) Close() error {
	if d == nil || d.handle == nil {
		return nil
	}
	return d.handle.Close()
}

// Probe reports whether the node can hand out a loop device, by asking the
// control device for a free index. It allocates nothing that outlives it. Every
// failure wraps ErrNoLoopDevices.
func (m *Manager) Probe() error {
	if _, err := m.Kernel.FreeIndex(filepath.Join(m.Dev, controlDevice)); err != nil {
		return fmt.Errorf("%w: %w", ErrNoLoopDevices, err)
	}
	return nil
}

// Find returns the loop device the file at backing is attached to. A file
// attached to no device is not an error: found is false. The comparison is on
// the cleaned path, so a device whose backing file was deleted, which the
// kernel reports with a " (deleted)" suffix on the path, does not match.
func (m *Manager) Find(backing string) (device string, found bool, err error) {
	want := filepath.Clean(backing)
	names, err := sysfs.List(m.Sys, blockClass)
	if err != nil {
		return "", false, fmt.Errorf("list %s: %w", filepath.Join(m.Sys, blockClass), err)
	}
	for _, name := range names {
		if !strings.HasPrefix(name, devicePrefix) {
			continue
		}
		// A device without a backing file has no attribute, which reads as
		// an error and means the device is free.
		got, err := sysfs.ReadAttr(m.Sys, blockClass, name, backingAttr)
		if err != nil {
			continue
		}
		if got == want {
			return filepath.Join(m.Dev, name), true, nil
		}
	}
	return "", false, nil
}

// Attach attaches the file at backing to a free loop device with autoclear
// and direct I/O, and returns the device open. A failure after the backing
// file was attached detaches it again, so no half-configured device is left.
func (m *Manager) Attach(backing string) (*Device, error) {
	var lastErr error
	for range attachRetries {
		index, err := m.Kernel.FreeIndex(filepath.Join(m.Dev, controlDevice))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNoLoopDevices, err)
		}
		device := filepath.Join(m.Dev, fmt.Sprintf("%s%d", devicePrefix, index))
		h, err := m.Kernel.Open(device)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", device, err)
		}
		if err := h.SetBacking(backing); err != nil {
			_ = h.Close()
			if errors.Is(err, syscall.EBUSY) {
				lastErr = err
				continue
			}
			return nil, fmt.Errorf("attach %s to %s: %w", backing, device, err)
		}
		if err := configure(h); err != nil {
			_ = h.Clear()
			_ = h.Close()
			return nil, fmt.Errorf("configure %s for %s: %w", device, backing, err)
		}
		return &Device{Path: device, handle: h}, nil
	}
	return nil, fmt.Errorf("attach %s: every free device was taken: %w", backing, lastErr)
}

// configure sets the two properties every attached device carries.
func configure(h Handle) error {
	if err := h.SetAutoclear(); err != nil {
		return fmt.Errorf("set autoclear: %w", err)
	}
	if err := h.SetDirectIO(); err != nil {
		return fmt.Errorf("enable direct I/O: %w", err)
	}
	return nil
}

// Detach detaches the backing file from device. A device that is mounted
// fails with syscall.EBUSY from the kernel.
func (m *Manager) Detach(device string) error {
	h, err := m.Kernel.Open(device)
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	defer func() { _ = h.Close() }()
	if err := h.Clear(); err != nil {
		return fmt.Errorf("detach %s: %w", device, err)
	}
	return nil
}
