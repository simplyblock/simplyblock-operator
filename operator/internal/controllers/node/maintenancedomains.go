// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a maintenance window counts as one unit of unavailability.
//
// The concurrency gate of a maintenance window counts workers, because a worker
// is what a drain takes away. On a cluster in failure-domain mode that is too
// small a unit. The control plane places the chunks of a stripe in different
// failure domains, and with at least as many domains as a stripe has chunks a
// domain holds one chunk of any stripe at most. Every worker of one domain
// being down then costs a stripe exactly what one worker being down costs it,
// and its workers can go into maintenance together the way the sockets of one
// host do.
//
// The control plane also refuses a planned shutdown that leaves fewer failure
// domains with an online node than its failure-domain floor, the data chunks
// plus one. A failure domain is therefore the unit only when the failure
// domains that remain keep that floor: domains - tolerance >= ndcs + 1, where
// tolerance is the number of units the storage can afford down at once
// (status.maxFaultTolerance, read as 1 when unknown), on a cluster with at
// least as many domains as a stripe has chunks (utils.FailureDomainIsTheUnit).
// Otherwise, the unit stays the worker. 1+1 on three failure domains at a
// tolerance of 1 is counted by domain, 2+1 on three by worker, and 2+2 at a
// tolerance of 2 takes five.
//
// The control plane applies its rule to every shutdown, and refuses the one
// that breaks it; this file is why the operator does not ask for it.
//
// design-storagenode.md §10.

package node

import (
	"context"
	"fmt"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// maintenanceLayout is the cluster's nodes as the maintenance gates read them.
type maintenanceLayout struct {
	// nodes are the cluster's own nodes that have not been removed. A remote
	// node is the peer site's, and its maintenance is the peer site's too.
	nodes []simplyblockv1alpha2.StorageNode

	// byDomain says a whole failure domain is one unit of unavailability.
	byDomain bool
}

// maintenanceLayout reads the cluster's nodes and decides what the unit is.
func (r *StorageNodeOpsReconciler) maintenanceLayout(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) (maintenanceLayout, error) {
	var list simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &list, client.InNamespace(cluster.Namespace)); err != nil {
		return maintenanceLayout{}, fmt.Errorf("list the nodes of cluster %s: %w", cluster.Name, err)
	}

	var layout maintenanceLayout
	for i := range list.Items {
		node := &list.Items[i]
		if node.Spec.ClusterRef != cluster.Name || node.IsRemote() ||
			node.Status.Status == utils.NodeStatusRemoved {
			continue
		}
		layout.nodes = append(layout.nodes, *node)
	}
	chunks, parity := r.stripeOf(cluster)
	layout.byDomain = ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) &&
		domainIsTheUnit(chunks, parity, int(r.affordableUnits(cluster)), joined(layout.nodes))
	return layout, nil
}

// liveLayout is the control plane's own reading of the cluster, where it has
// delivered one that states a stripe.
//
// The rolling restart sizes its batches from this reading. The StorageCluster's
// status is written from it and can be behind it, or empty on a cluster that
// has not been read yet, and a maintenance window that went by the status
// could count a cluster by another unit than the rolling restart does.
func (r *StorageNodeOpsReconciler) liveLayout(
	cluster *simplyblockv1alpha2.StorageCluster,
) (subscriptions.ClusterDTO, bool) {
	if r.Clusters == nil || !r.Clusters.SyncedRoot() || cluster.Status.UUID == "" {
		return subscriptions.ClusterDTO{}, false
	}
	reading, ok := r.Clusters.Lookup(cluster.Status.UUID)
	return reading, ok && reading.NDCS > 0
}

// affordableUnits is how many units the storage can afford down at once, which
// is the fault tolerance the control plane reports: in its own reading of the
// cluster where there is one, and in the StorageCluster's status otherwise.
//
// A cluster whose fault tolerance is unknown is read as one that can afford
// one unit down, which is the safe reading.
func (r *StorageNodeOpsReconciler) affordableUnits(cluster *simplyblockv1alpha2.StorageCluster) int32 {
	if reading, ok := r.liveLayout(cluster); ok && reading.MaxFaultTolerance > 0 {
		return int32(reading.MaxFaultTolerance) //nolint:gosec // a fault tolerance is a handful
	}
	if tolerance := cluster.Status.MaxFaultTolerance; tolerance != nil && *tolerance > 0 {
		return *tolerance
	}
	return 1
}

// stripeOf is how many chunks a stripe of the cluster has, and how many of
// them are parity, from the same two places. A layout that cannot be read is
// no chunks at all, which domainIsTheUnit answers no to.
func (r *StorageNodeOpsReconciler) stripeOf(cluster *simplyblockv1alpha2.StorageCluster) (chunks, parity int) {
	if reading, ok := r.liveLayout(cluster); ok {
		return reading.NDCS + reading.NPCS, reading.NPCS
	}
	scheme := cluster.Status.ErasureCodingScheme
	chunks, err := utils.RequiredNodesFromErasureCodingScheme(scheme)
	if err != nil {
		return 0, 0
	}
	parity, err = utils.ParityChunksFromErasureCodingScheme(scheme)
	if err != nil {
		return 0, 0
	}
	return chunks, parity
}

// joined are the nodes the control plane has registered.
//
// Only they hold chunks, so only their failure domains are domains the stripes
// are spread over. A node still being provisioned is a StorageNode object and
// nothing more: counting its domain made a cluster of two populated racks and
// a third on its way read as three, and a rack holding two chunks of a 2+1
// stripe read as one unit.
func joined(nodes []simplyblockv1alpha2.StorageNode) []simplyblockv1alpha2.StorageNode {
	var registered []simplyblockv1alpha2.StorageNode
	for i := range nodes {
		if nodes[i].Status.UUID != "" {
			registered = append(registered, nodes[i])
		}
	}
	return registered
}

// domainIsTheUnit reports whether the nodes' failure domains are enough for a
// whole one to be down at once: the failure domains that remain keep the
// control plane's floor, domains - tolerance >= ndcs + npcs.
//
// The control plane refuses a planned shutdown that leaves fewer failure
// domains with an online node than a stripe has chunks. With exactly as many
// domains as chunks a domain holds one chunk of a stripe at most, and still
// the shutdown of the last node of a domain is refused while the others of the
// domain are down: the window admitted for it waited on a refusal until it
// failed.
//
// A layout that cannot be read, one with no parity, a cluster with no node in
// it yet, and a node that declares no domain all answer no. Each is a cluster
// whose placement this cannot vouch for, and counting workers is what is safe
// on one of those.
//
// The domains are the ones the nodes were asked to join. A domain that gained
// its first node after stripes were placed holds none of their chunks until
// they are placed again, and this does not see that: the control plane's own
// refusal of a shutdown is what stands behind it.
func domainIsTheUnit(chunks, parity, tolerance int, nodes []simplyblockv1alpha2.StorageNode) bool {
	domains := map[string]struct{}{}
	for i := range nodes {
		// A node on its way out of the cluster is not one of the nodes that
		// stay, and a failure domain that holds no other is not one that is
		// left when another goes down. The rolling restart counts the same way.
		if utils.NodeIsLeaving(nodes[i].Status.Status) {
			continue
		}
		domain := nodes[i].Spec.Config.FailureDomain
		if domain == "" {
			return false
		}
		domains[domain] = struct{}{}
	}
	return utils.FailureDomainIsTheUnit(chunks, parity, tolerance, len(domains))
}

// unitOf names what the node's unavailability is counted as: its failure
// domain where a domain is the unit, and its worker everywhere else.
func (l maintenanceLayout) unitOf(node *simplyblockv1alpha2.StorageNode) string {
	if l.byDomain {
		return node.Spec.Config.FailureDomain
	}
	return node.Spec.WorkerNode
}

// downOnlyIn reports whether nodes of the given node's failure domain are down
// and no node of any other is, on a cluster where a domain is the unit.
//
// It is what tells a cluster degraded by this window's own domain from one
// degraded by another. A node whose status is unknown is not online, and it
// counts against the answer wherever it is: a node this cannot vouch for is
// not one to take a second domain down beside.
//
// A node of the window's own domain has to be down for the answer to be yes.
// With every node online the cluster is degraded by something else, a device
// out or a journal still replicating, and no node ties that to this domain.
// impairedOnlyInOwnUnit is what answers for the device.
//
// Down is a node that held chunks and is not serving them. A node the control
// plane has not registered never held one, so it is neither a reason in the
// window's own domain nor an obstacle in another. A node being removed is
// still serving until its removal takes it down: it is no reason in the
// window's own domain, and in another it counts against the answer like any
// node this cannot vouch for. A node still being added holds no chunk yet and
// is no reason either (accountsForDegraded). A node whose removal failed is
// judged by its devices and not by its status (judgedByItsDevices).
func (l maintenanceLayout) downOnlyIn(node *simplyblockv1alpha2.StorageNode) bool {
	if !l.byDomain {
		return false
	}
	ownDomainDown := false
	for _, other := range joined(l.nodes) {
		if other.Name == node.Name || other.Status.Status == nodeStatusOnline ||
			judgedByItsDevices(other.Status.Status) {
			continue
		}
		if other.Spec.Config.FailureDomain != node.Spec.Config.FailureDomain {
			return false
		}
		if accountsForDegraded(other.Status.Status) {
			ownDomainDown = true
		}
	}
	return ownDomainDown
}

// accountsForDegraded reports a status of a node that is not online and held
// chunks it is no longer serving, which is what degrades a cluster.
//
// A node being removed is still serving until its removal takes it down. A
// node still being added has a record in the control plane and holds no chunk
// yet: read as down, it accounted for a cluster that something else degraded.
func accountsForDegraded(status string) bool {
	return status != nodeStatusOnline && status != nodeStatusInCreation && !utils.NodeIsLeaving(status)
}

// judgedByItsDevices reports the status of a node whose removal the control
// plane gave up on. The record stays removed_failed for good, and what the
// node still costs the cluster is in its devices: one that is out holds a
// window like any device that is out, and with every one of them failed and
// migrated the node costs nothing. Its status alone held every window of the
// other failure domains for as long as the record stayed.
func judgedByItsDevices(status string) bool {
	return status == utils.NodeStatusRemovedFailed
}

// deviceOut reports a device that holds chunks and is not serving them.
//
// It follows what the control plane counts when it decides whether a cluster
// is degraded. A device that is read_only or cannot_allocate takes no new
// writes and still serves the chunks it holds, and the control plane counts it
// as online: a full device stays cannot_allocate for as long as it is full,
// and read as out it held every window of the other units on a cluster the
// control plane calls active. A device whose data the cluster has moved away,
// failed and migrated, holds no chunk any more, and one it has not taken in
// yet never did. A removed device is neither: the host lost it, its chunks are
// missing until it comes back or is failed and migrated, and the control plane
// counts the cluster degraded for it. A status this cannot read counts as out.
func deviceOut(status string) bool {
	switch status {
	case cpDeviceOnline, cpDeviceJournal, cpDeviceReadOnly, cpDeviceCannotAllocate,
		cpDeviceNew, cpDeviceFailedAndMigrated:
		return false
	default:
		return true
	}
}

// deviceOutElsewhere names a device of another failure domain that is out.
//
// A node down in the window's own domain accounts for a degraded cluster and
// says nothing about a device out on an online host of another domain, which
// is a chunk already missing from stripes the window's node holds a chunk of.
func (l maintenanceLayout) deviceOutElsewhere(
	node *simplyblockv1alpha2.StorageNode, devices []simplyblockv1alpha2.StorageDevice,
) (string, bool) {
	domainOf := map[string]string{}
	for i := range l.nodes {
		domainOf[l.nodes[i].Name] = l.nodes[i].Spec.Config.FailureDomain
	}
	for i := range devices {
		device := &devices[i]
		domain, ofThisCluster := domainOf[device.Spec.NodeRef]
		if !ofThisCluster || domain == node.Spec.Config.FailureDomain {
			continue
		}
		if deviceOut(device.Status.DeviceStatus) {
			return device.Name, true
		}
	}
	return "", false
}

// impairedOnlyInOwnUnit reports whether the given node's own unit is what
// degrades the cluster and nothing of any other unit is: no device out, and no
// node that joined the cluster not online. The own unit is impaired by a
// device of it that is out, or by a node of it that is down, the window's own
// node included.
//
// It is what tells a cluster degraded by the window's own host from one
// degraded by anything else. The host with the device out, or with the node
// that failed, is the one that has to be drained for the repair, and its node
// holds one chunk of a stripe at most, which is the chunk already missing: the
// node going down costs no stripe a second one. That holds where the unit is
// the worker as much as where it is the failure domain, so this asks about the
// unit and not the domain.
//
// A node whose status is unknown counts against the answer in another unit, as
// it does for downOnlyIn, and is no reason in the window's own.
func (l maintenanceLayout) impairedOnlyInOwnUnit(
	node *simplyblockv1alpha2.StorageNode, devices []simplyblockv1alpha2.StorageDevice,
) bool {
	own := l.unitOf(node)
	unitOfNode := map[string]string{}
	ownOut := false
	for i := range l.nodes {
		other := &l.nodes[i]
		unitOfNode[other.Name] = l.unitOf(other)
		status := other.Status.Status
		if other.Status.UUID == "" || status == nodeStatusOnline || judgedByItsDevices(status) {
			continue
		}
		if l.unitOf(other) != own {
			return false
		}
		if status != "" && accountsForDegraded(status) {
			ownOut = true
		}
	}
	for i := range devices {
		unit, ofThisCluster := unitOfNode[devices[i].Spec.NodeRef]
		if !ofThisCluster || !deviceOut(devices[i].Status.DeviceStatus) {
			continue
		}
		if unit != own {
			return false
		}
		ownOut = true
	}
	return ownOut
}

// inTransition names a node of the cluster, other than the given one, that the
// control plane is shutting down or restarting.
//
// The control plane takes one node through a shutdown at a time and refuses a
// second while the first is in flight, whatever domain either is in.
func (l maintenanceLayout) inTransition(node *simplyblockv1alpha2.StorageNode) (string, bool) {
	for i := range l.nodes {
		other := &l.nodes[i]
		if other.Name == node.Name {
			continue
		}
		if other.Status.Status == nodeStatusInShutdown || other.Status.Status == nodeStatusInRestart {
			return other.Name, true
		}
	}
	return "", false
}

// impairedElsewhere names the units, other than the given node's own, that are
// not serving every chunk they hold: one with a node that joined the cluster
// and is not online, or with a device that is out.
//
// It is what a window is counted beside when it leaves Holding. The cluster
// gate asks about the rest of the cluster once, when the window is admitted,
// and a window then waits for hours behind the windows ahead of it: a node of
// another domain that failed during that wait was never looked at again, and
// the window shut its own node down beside it. A unit that is down by itself
// costs the cluster what a unit down for maintenance costs it.
//
// A node whose status is unknown, a node being removed, and a node whose
// removal failed count as they do for downOnlyIn, and a device as it does for
// deviceOutElsewhere.
func (l maintenanceLayout) impairedElsewhere(
	node *simplyblockv1alpha2.StorageNode, devices []simplyblockv1alpha2.StorageDevice,
) []string {
	own := l.unitOf(node)
	units := map[string]struct{}{}
	unitOfNode := map[string]string{}
	for i := range l.nodes {
		other := &l.nodes[i]
		unitOfNode[other.Name] = l.unitOf(other)
		if other.Name == node.Name || l.unitOf(other) == own ||
			other.Status.UUID == "" || other.Status.Status == nodeStatusOnline ||
			judgedByItsDevices(other.Status.Status) {
			continue
		}
		units[l.unitOf(other)] = struct{}{}
	}
	for i := range devices {
		unit, ofThisCluster := unitOfNode[devices[i].Spec.NodeRef]
		if !ofThisCluster || unit == own {
			continue
		}
		if deviceOut(devices[i].Status.DeviceStatus) {
			units[unit] = struct{}{}
		}
	}
	return sortedKeys(units)
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
