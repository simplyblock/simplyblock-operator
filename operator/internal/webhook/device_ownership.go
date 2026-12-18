// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which devices a storage node may list: the checks the StorageNode guard runs
// on a node's spec.config.deviceNames and the StorageNodeOps guard runs on the
// devices a migration brings onto its target worker or a restart adds.
//
// Three rules, each a property of more than the request:
//
//   - The spelling of an entry is its cluster's device class: a PCI address on
//     an NVMe cluster, a device path on a logical block one.
//   - A device a restart or a migration adds on a logical block cluster has a
//     persistent name, not a kernel name. The control plane refuses a kernel
//     name, and the operator writes the device into the node's list.
//   - A device is claimed by one cluster on a worker (package deviceclaim).
//     The control plane refuses a doubly claimed device when the second node
//     restarts, which is after the list was written; this refuses the list.

package webhook

import (
	"fmt"
	"path"
	"strings"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// clusterDeviceClass is the cluster's device class. An unstated class is NVMe,
// which is what the CRD defaults it to and what describes every cluster that
// predates the field.
func clusterDeviceClass(cluster *simplyblockv1alpha2.StorageCluster) simplyblockv1alpha2.StorageClusterDeviceClass {
	if cluster.Spec.DeviceClass == "" {
		return simplyblockv1alpha2.StorageClusterDeviceClassNVMe
	}
	return cluster.Spec.DeviceClass
}

// deviceSpellingDenial reports why the devices field lists are not of the
// cluster's class, or the empty string when they are.
//
// A cluster is built out of one class of backend storage, because an
// erasure-coding stripe placed across both is written and rebuilt at the slower
// one's rate (design-storagenode.md §3.1). So a list holding both spellings is
// rejected, and so is a list of the class the cluster is not.
func deviceSpellingDenial(
	field string, devices []string, cluster *simplyblockv1alpha2.StorageCluster,
) string {
	var addresses, paths []string
	for _, name := range devices {
		if pciAddress.MatchString(name) {
			addresses = append(addresses, name)
			continue
		}
		paths = append(paths, name)
	}

	if len(addresses) > 0 && len(paths) > 0 {
		return fmt.Sprintf(
			"%s mixes PCI addresses (%s) with device paths (%s); "+
				"a cluster is built out of one class of backend storage",
			field, strings.Join(addresses, ", "), strings.Join(paths, ", "))
	}

	switch clusterDeviceClass(cluster) {
	case simplyblockv1alpha2.StorageClusterDeviceClassNVMe:
		if len(paths) > 0 {
			return fmt.Sprintf(
				"%s holds device paths (%s) and cluster %q has "+
					"deviceClass NVMe, whose devices are named by PCI address",
				field, strings.Join(paths, ", "), cluster.Name)
		}

	case simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock:
		if len(addresses) > 0 {
			return fmt.Sprintf(
				"%s holds PCI addresses (%s) and cluster %q has "+
					"deviceClass LogicalBlock, whose devices are named by path",
				field, strings.Join(addresses, ", "), cluster.Name)
		}
	}
	return ""
}

// kernelNameDenial reports the entries of field that are kernel names (sdb,
// /dev/sdb, /dev/nvme0n1): a name the kernel gives a device in the order it
// finds it at boot, which names another disk after a boot that probes the
// controllers in another order. The control plane refuses one, so a restart
// adding it never comes back, and a migration listing it binds whatever disk
// has the name next time. Anything under a directory of /dev (by-id, by-path,
// a device-mapper name) is persistent. It returns the empty string when there
// is none.
func kernelNameDenial(field string, devices []string) string {
	var kernel []string
	for _, name := range devices {
		if pciAddress.MatchString(name) {
			continue
		}
		if !strings.HasPrefix(name, "/") || path.Dir(path.Clean(name)) == "/dev" {
			kernel = append(kernel, name)
		}
	}
	if len(kernel) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"%s holds kernel names (%s); a kernel name is a position in one boot's "+
			"enumeration order and names another disk after a reboot. Name the device "+
			"by a link under /dev/disk/ (ls -l /dev/disk/by-id on the worker)",
		field, strings.Join(kernel, ", "))
}
