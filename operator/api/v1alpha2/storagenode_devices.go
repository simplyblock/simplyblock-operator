// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package v1alpha2

import "slices"

// Devices is the list spec.config.deviceNames states, and nil when the field is
// unset. An empty list and an unset field both return no entries; what an empty
// list means depends on the node's cluster, which SelectsEveryDevice reads.
func (c *StorageNodeConfig) Devices() []string {
	if c.DeviceNames == nil {
		return nil
	}
	return *c.DeviceNames
}

// SetDevices states devices as the node's list. A nil or empty slice states an
// empty list, which names no device on an array-journal cluster
// (EmptyDeviceListNamesNoDevice); leave the field nil to state none.
func (c *StorageNodeConfig) SetDevices(devices []string) {
	listed := slices.Clone(devices)
	if listed == nil {
		listed = []string{}
	}
	c.DeviceNames = &listed
}

// StatesEmptyDeviceList reports whether the node states an empty device list
// and has no deprecated allow list either. What that means is the cluster's to
// say: see EmptyDeviceListNamesNoDevice.
func (c *StorageNodeConfig) StatesEmptyDeviceList() bool {
	return c.DeviceNames != nil && len(*c.DeviceNames) == 0 && len(c.PcieAllowList) == 0
}

// EmptyDeviceListNamesNoDevice reports whether an empty deviceNames, on a node
// of cluster, names no device.
//
// It does only on a multi-attach cluster whose journals are LUNs on the array,
// where a node uses no local device; that is the one place admission takes an
// empty list. Anywhere else an empty list was stored before the field told
// empty from unset: the CRD and the webhook admitted it then, from any YAML
// client, and it rendered as an empty filter, every eligible device of the
// worker. spec.config is operator-only on update, so nobody can rewrite it, and
// reading it as unset is what keeps such a node taking what it has always taken.
// A nil cluster (a node that outlived its cluster) is read the same way, since
// nothing is left that could narrow the old meaning.
func EmptyDeviceListNamesNoDevice(cluster *StorageCluster) bool {
	return cluster != nil && cluster.Spec.MultiAttach.JournalOnLUN()
}

// SelectsEveryDevice reports whether the node, a node of cluster, lists no
// devices at all, so that its configuration takes every eligible device of the
// worker: neither deviceNames nor the deprecated pcieAllowList is set, or
// deviceNames is empty on a cluster other than an array-journal one, where an
// empty list is one stored as unset (EmptyDeviceListNamesNoDevice). The deprecated model, size
// and deny filters narrow what is eligible, but they name no device, so a node
// filtered by them still selects whatever matches.
//
// The cluster is a parameter, not an option: an empty list read without it is
// read wrong on one kind of cluster or the other.
func (c *StorageNodeConfig) SelectsEveryDevice(cluster *StorageCluster) bool {
	if len(c.PcieAllowList) > 0 {
		return false
	}
	return c.DeviceNames == nil || (len(*c.DeviceNames) == 0 && !EmptyDeviceListNamesNoDevice(cluster))
}
