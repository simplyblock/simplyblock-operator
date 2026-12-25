// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package deviceclaim answers which devices of a worker a storage node claims,
// and which of them a node of another cluster on the same worker claims as
// well.
//
// A device is one cluster's on a worker. Nodes of two clusters on a worker
// share the host's devices, and a device both claim is formatted by each as a
// new device, or restarted on the other's data. The nodes of one cluster on a
// worker (one or more per socket) claim the same devices by design: the worker
// has one entry in the cluster's per-node configuration, and the host splits
// its devices among them.
//
// A node claims what its configuration hands the backend:
//
//   - the devices of spec.config.deviceNames and of the deprecated
//     spec.config.pcieAllowList, which is merged into the same filter until the
//     controller folds it in;
//   - every device of the worker when it lists neither, because an unset filter
//     takes every eligible device;
//   - nothing when it states an empty deviceNames on a multi-attach cluster
//     whose journals are LUNs on the array, where the list names no device;
//   - every device of the worker when it states an empty deviceNames anywhere
//     else. Such a list was stored before the field told empty from unset, and
//     it meant, and renders as, every device
//     (simplyblockv1alpha2.EmptyDeviceListNamesNoDevice).
//
// So a claim is read against the node's cluster, and Conflicts reads the
// cluster of each other node whose list is empty.
//
// The StorageNode and StorageNodeOps webhooks ask it before a list is written,
// and the StorageNodeOps controller asks again right before it writes, because
// the webhook's answer can be overtaken by a node created in between.
//
// Devices are compared by what they name, not by the string: an address in
// either case, a block device as a bare name or as its path under /dev. Two
// persistent names of one block device (a by-id link and the kernel name) look
// like two devices here, because resolving a link needs the host. The control
// plane resolves them, and refuses those at restart.
package deviceclaim

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// pciAddress is a device named by PCI address, in either case.
var pciAddress = regexp.MustCompile(`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`)

// Claim is what a node claims on its worker: every device, or the ones listed.
type Claim struct {
	// Every is a node that lists no device, and takes every eligible one.
	Every bool
	// Devices are the devices it lists, when Every is false.
	Devices []string
}

// Of is the claim of a node's configuration, on a node of cluster. A nil
// cluster is a node that outlived its cluster.
func Of(config *simplyblockv1alpha2.StorageNodeConfig, cluster *simplyblockv1alpha2.StorageCluster) Claim {
	if config.SelectsEveryDevice(cluster) {
		return Claim{Every: true}
	}
	devices := slices.Clone(config.PcieAllowList) //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	return Claim{Devices: append(devices, config.Devices()...)}
}

// ClusterOf reads the cluster node belongs to, which an empty device list is
// read against. A cluster that is gone is nil and no error: the node outlived
// it, and its list keeps the meaning it had when it was admitted.
func ClusterOf(
	ctx context.Context, reader client.Reader, node *simplyblockv1alpha2.StorageNode,
) (*simplyblockv1alpha2.StorageCluster, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: node.Namespace, Name: node.Spec.ClusterRef}
	if err := reader.Get(ctx, key, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read cluster %s of node %s: %w", key, node.Name, err)
	}
	return &cluster, nil
}

// Listing is the claim of a list of devices.
func Listing(devices []string) Claim {
	return Claim{Devices: slices.Clone(devices)}
}

// With is the claim plus devices.
func (c Claim) With(devices ...string) Claim {
	if c.Every {
		return c
	}
	return Claim{Devices: append(slices.Clone(c.Devices), devices...)}
}

// Empty reports whether the claim holds no device.
func (c Claim) Empty() bool {
	return !c.Every && len(c.Devices) == 0
}

// Conflict is a device two clusters' nodes on a worker both claim.
type Conflict struct {
	// Device is the device as the claim being checked spells it, or as the
	// other node lists it when the claim being checked is every device.
	Device string
	// Owner is the node of the other cluster that claims it.
	Owner client.ObjectKey
	// OwnerTakesEvery is set when the owner lists no device and claims the
	// device as one of every device of the worker.
	OwnerTakesEvery bool
}

// Conflicts returns what claim, made for self (a node of cluster, which is a
// spec.clusterRef in self's namespace) on worker, shares with the nodes of
// other clusters on that worker. A node being deleted is on its way off the
// worker and holds nothing back.
func Conflicts(
	ctx context.Context, reader client.Reader, worker string, self client.ObjectKey, cluster string,
	claim Claim,
) ([]Conflict, error) {
	if worker == "" || claim.Empty() {
		return nil, nil
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list the storage nodes: %w", err)
	}

	var conflicts []Conflict
	seen := map[string]bool{}
	add := func(device string, owner client.ObjectKey, every bool) {
		key := Key(device)
		if seen[key] {
			return
		}
		seen[key] = true
		conflicts = append(conflicts, Conflict{Device: device, Owner: owner, OwnerTakesEvery: every})
	}

	for i := range nodes.Items {
		node := &nodes.Items[i]
		owner := client.ObjectKeyFromObject(node)
		// A removed node holds no device: its object stays, and the worker and
		// its devices are free for the next node.
		if owner == self || node.Spec.WorkerNode != worker || !node.DeletionTimestamp.IsZero() ||
			node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved ||
			(node.Namespace == self.Namespace && node.Spec.ClusterRef == cluster) {
			continue
		}
		// Only an empty list needs the other node's cluster to be read.
		var theirCluster *simplyblockv1alpha2.StorageCluster
		if node.Spec.Config.StatesEmptyDeviceList() {
			var err error
			if theirCluster, err = ClusterOf(ctx, reader, node); err != nil {
				return nil, err
			}
		}
		theirs := Of(&node.Spec.Config, theirCluster)
		switch {
		case theirs.Empty():
			continue
		case claim.Every && theirs.Every:
			add("every device of the worker", owner, true)
		case claim.Every:
			for _, device := range theirs.Devices {
				add(device, owner, false)
			}
		case theirs.Every:
			for _, device := range claim.Devices {
				add(device, owner, true)
			}
		default:
			listed := map[string]bool{}
			for _, device := range theirs.Devices {
				listed[Key(device)] = true
			}
			for _, device := range claim.Devices {
				if listed[Key(device)] {
					add(device, owner, false)
				}
			}
		}
	}
	return conflicts, nil
}

// Describe renders conflicts for a refusal: each device and the node that
// claims it.
func Describe(conflicts []Conflict) string {
	parts := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		if conflict.OwnerTakesEvery {
			parts = append(parts, fmt.Sprintf(
				"%s (claimed by StorageNode %s, which lists no devices and so takes every eligible one)",
				conflict.Device, conflict.Owner))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (listed by StorageNode %s)", conflict.Device, conflict.Owner))
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

// Key is what a device name names, so two spellings of one device compare
// equal: an address in lower case, and a path under /dev for a bare name.
func Key(name string) string {
	if pciAddress.MatchString(name) {
		return strings.ToLower(name)
	}
	if !strings.HasPrefix(name, "/") {
		name = "/dev/" + name
	}
	return path.Clean(name)
}
