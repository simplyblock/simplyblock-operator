// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package v1alpha2

import "slices"

// Devices is the list spec.config.deviceNames states, and nil when the field is
// unset. An empty list and an unset field both return no entries; tell them
// apart with SelectsEveryDevice and SelectsNoDevice.
func (c *StorageNodeConfig) Devices() []string {
	if c.DeviceNames == nil {
		return nil
	}
	return *c.DeviceNames
}

// SetDevices states devices as the node's list. A nil or empty slice states an
// empty list, which names no device; leave the field nil to state none.
func (c *StorageNodeConfig) SetDevices(devices []string) {
	listed := slices.Clone(devices)
	if listed == nil {
		listed = []string{}
	}
	c.DeviceNames = &listed
}

// SelectsEveryDevice reports whether the node lists no devices at all, so that
// its configuration takes every eligible device of the worker: neither
// deviceNames nor the deprecated pcieAllowList is set. The deprecated model,
// size and deny filters narrow what is eligible, but they name no device, so a
// node filtered by them still selects whatever matches.
func (c *StorageNodeConfig) SelectsEveryDevice() bool {
	return c.DeviceNames == nil && len(c.PcieAllowList) == 0
}

// SelectsNoDevice reports whether the node states an empty device list and has
// no deprecated allow list either: it names no device.
func (c *StorageNodeConfig) SelectsNoDevice() bool {
	return c.DeviceNames != nil && len(*c.DeviceNames) == 0 && len(c.PcieAllowList) == 0
}
