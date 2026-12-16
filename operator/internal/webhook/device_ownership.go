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
//   - A device is listed by one cluster on a worker. Nodes of two clusters on a
//     worker share the host's devices, and a device on both lists is claimed by
//     both: each formats it as a new device, or restarts on the other's data.
//     The control plane refuses such a device when the second node restarts,
//     which is after the list was written; this refuses the list. The nodes of
//     one cluster on a worker (one or more per socket) list the same devices
//     by design: the worker has one entry in the cluster's per-node
//     configuration, and the host splits its devices among them.
//
// Devices are compared by what they name, not by the string: an address in
// either case, a block device as a bare name or as its path under /dev. Two
// persistent names of one block device (a by-id link and the kernel name) look
// like two devices here, because resolving a link needs the host. The control
// plane resolves them, and refuses those at restart.

package webhook

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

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

// deviceKey is what a device name names, so two spellings of one device compare
// equal: an address in lower case, and a path under /dev for a bare name.
func deviceKey(name string) string {
	if pciAddress.MatchString(name) {
		return strings.ToLower(name)
	}
	if !strings.HasPrefix(name, "/") {
		name = "/dev/" + name
	}
	return path.Clean(name)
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

// deviceClaim is a device that a node of another cluster on the worker lists.
type deviceClaim struct {
	// device is the entry as the request spells it.
	device string
	// owner is the node that lists it.
	owner client.ObjectKey
}

// claimedDevices returns the devices of the list that a node of another cluster
// on worker lists. self is the node the list is for, of cluster (its
// spec.clusterRef, in self's namespace). The nodes of its own cluster on the
// worker share the worker's list and are no claim against it. A remote node is
// the other site's, listed here from the control plane, and the worker it names
// is not a host of this site. A node being deleted is on its way off the
// worker, and holds nothing back.
func claimedDevices(
	ctx context.Context, reader client.Reader, worker string, self client.ObjectKey, cluster string,
	devices []string,
) ([]deviceClaim, error) {
	if worker == "" || len(devices) == 0 {
		return nil, nil
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list the storage nodes: %w", err)
	}

	owners := map[string]client.ObjectKey{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		key := client.ObjectKeyFromObject(node)
		if key == self || node.Spec.WorkerNode != worker || node.IsRemote() ||
			!node.DeletionTimestamp.IsZero() ||
			(node.Namespace == self.Namespace && node.Spec.ClusterRef == cluster) {
			continue
		}
		for _, name := range node.Spec.Config.DeviceNames {
			owners[deviceKey(name)] = key
		}
	}

	var claims []deviceClaim
	seen := map[string]bool{}
	for _, name := range devices {
		key := deviceKey(name)
		owner, claimed := owners[key]
		if !claimed || seen[key] {
			continue
		}
		seen[key] = true
		claims = append(claims, deviceClaim{device: name, owner: owner})
	}
	return claims, nil
}

// describeClaims renders the claims for a refusal: each device and the node that
// lists it.
func describeClaims(claims []deviceClaim) string {
	parts := make([]string, 0, len(claims))
	for _, claim := range claims {
		parts = append(parts, fmt.Sprintf("%s (listed by StorageNode %s)", claim.device, claim.owner))
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}
