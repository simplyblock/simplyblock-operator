// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Naming the namespace behind a path on this host.
//
// The lookups beside this one take an identity the caller already has: a UUID,
// a subsystem and namespace id, a device path. This one starts from a path that
// names none of them — a staging directory, or the device file a raw volume was
// published as — and asks the kernel what is under it.
//
// It matches on the device number rather than on the path, because a device has
// as many names as udev gave it. A namespace connected by this driver is
// /dev/nvme0n1, /dev/disk/by-id/nvme-uuid.<uuid>, /dev/disk/by-id/nvme-<model>_
// <serial>_<nsid>, and any by-path link besides, and a caller holding one of
// those has no way to know which. All of them stat to the one number sysfs
// records in the namespace's `dev`, which is why that is what is compared.
//
// The stat itself, DeviceNumberAt, is in mounted_unix.go: the device number is
// a Unix concept, and a stub in mounted_other.go keeps the package building for
// the Windows binaries that import it without calling it.

package nvme

import (
	"context"
	"fmt"

	"github.com/simplyblock/atlas/errs"
)

// ByDeviceNumber returns the namespace the kernel knows by this `major:minor`.
func (r *SysfsDeviceResolver) ByDeviceNumber(ctx context.Context, number string) (Device, error) {
	devices, err := r.List(ctx)
	if err != nil {
		return Device{}, err
	}
	for _, device := range devices {
		if device.Namespace.Dev == number {
			return device, nil
		}
	}
	return Device{}, fmt.Errorf("device number %s: %w", number, errs.ErrNotFound)
}
