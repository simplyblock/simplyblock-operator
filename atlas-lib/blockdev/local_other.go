// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

// The local device reader on platforms this product does not run on.
//
// Reading a block device the way the probe needs it read is Linux-specific: the
// cache-bypassing open, the block-size ioctls, and the device numbers all are.
// The package still builds and its tests still run elsewhere, because a
// developer's machine is where the readings are exercised against captured
// images, and those need no device at all.

package blockdev

import (
	"context"
	"errors"
	"runtime"
)

// errNotLinux is what the local device paths answer off Linux. It is an error
// rather than a degraded reading, so nothing here can be mistaken for a device
// that was read and found empty.
var errNotLinux = errors.New("blockdev: reading a local block device is supported on Linux only, and this is " + runtime.GOOS)

// NewProber returns a Prober whose reads report that this platform has no local
// block devices to read.
func NewProber(opts ...Option) *Prober { return NewProberWithOpener(OpenLocal, opts...) }

// OpenLocal reports that a local device cannot be opened on this platform.
func OpenLocal(context.Context, Device) (Reader, error) { return nil, errNotLinux }

// ResolveDevice reports that a local device cannot be inspected on this platform.
func ResolveDevice(string) (Device, error) { return Device{}, errNotLinux }

// OpenExclusive reports that the kernel cannot be asked here.
//
// It is deliberately not ErrDeviceBusy. A probe that could not be made says
// nothing about the device, and answering "busy" would put a reason on a
// refusal that this platform never established.
func OpenExclusive(string) error { return errNotLinux }

// blockDeviceNumber reports that an open file cannot be resolved to a device
// here, for the reason OpenExclusive gives: an answer this platform never
// established is not "no device".
func blockDeviceNumber(string) (DeviceNumber, bool, error) { return DeviceNumber{}, false, errNotLinux }
