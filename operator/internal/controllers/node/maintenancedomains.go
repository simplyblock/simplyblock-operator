// What a maintenance window counts as one unit of unavailability.
//
// The concurrency gate of a maintenance window counts workers, because a worker
// is what a drain takes away. On a cluster in failure-domain mode that is too
// small a unit. The control plane places the chunks of a stripe in different
// failure domains, and with at least as many domains as a stripe has chunks a
// domain holds one chunk of any stripe at most. Every worker of one domain
// being down then costs a stripe exactly what one worker being down costs it,
// so the domain is the unit, and its workers go into maintenance together the
// way the sockets of one host do.
//
// With fewer domains than chunks a domain holds several chunks of a stripe,
// two of its workers down are two chunks lost, and the unit stays the worker.
// The control plane applies the same rule to a shutdown, and refuses the one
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
	layout.byDomain = ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) &&
		oneChunkPerDomain(cluster.Status.ErasureCodingScheme, joined(layout.nodes))
	return layout, nil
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

// oneChunkPerDomain reports whether the nodes' failure domains are enough for
// a domain to hold one chunk of a stripe at most.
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
func oneChunkPerDomain(scheme string, nodes []simplyblockv1alpha2.StorageNode) bool {
	chunks, err := utils.RequiredNodesFromErasureCodingScheme(scheme)
	if err != nil {
		return false
	}
	parity, err := utils.ParityChunksFromErasureCodingScheme(scheme)
	if err != nil || parity < 1 {
		return false
	}

	domains := map[string]struct{}{}
	for i := range nodes {
		domain := nodes[i].Spec.Config.FailureDomain
		if domain == "" {
			return false
		}
		domains[domain] = struct{}{}
	}
	return len(domains) >= chunks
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
// out or a journal still replicating, and nothing ties that to this domain.
//
// Down is a node that held chunks and is not serving them. A node the control
// plane has not registered never held one, so it is neither a reason in the
// window's own domain nor an obstacle in another. A node being removed is
// still serving until its removal takes it down: it is no reason in the
// window's own domain, and in another it counts against the answer like any
// node this cannot vouch for.
func (l maintenanceLayout) downOnlyIn(node *simplyblockv1alpha2.StorageNode) bool {
	if !l.byDomain {
		return false
	}
	ownDomainDown := false
	for _, other := range joined(l.nodes) {
		if other.Name == node.Name || other.Status.Status == nodeStatusOnline {
			continue
		}
		if other.Spec.Config.FailureDomain != node.Spec.Config.FailureDomain {
			return false
		}
		if !utils.NodeIsLeaving(other.Status.Status) {
			ownDomainDown = true
		}
	}
	return ownDomainDown
}

// deviceOutElsewhere names a device of another failure domain that holds
// chunks and is not serving them.
//
// A node down in the window's own domain accounts for a degraded cluster and
// says nothing about a device out on an online host of another domain, which
// is a chunk already missing from stripes the window's node holds a chunk of.
// A device the cluster has given up, removed or failed and migrated, holds no
// chunk any more, and one it has not taken in yet never did. A status this
// cannot read counts as out.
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
		switch device.Status.DeviceStatus {
		case cpDeviceOnline, cpDeviceJournal, cpDeviceNew, cpDeviceRemoved, cpDeviceFailedAndMigrated:
		default:
			return device.Name, true
		}
	}
	return "", false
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
// A node whose status is unknown and a node being removed count as they do for
// downOnlyIn, and a device as it does for deviceOutElsewhere.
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
			other.Status.UUID == "" || other.Status.Status == nodeStatusOnline {
			continue
		}
		units[l.unitOf(other)] = struct{}{}
	}
	for i := range devices {
		unit, ofThisCluster := unitOfNode[devices[i].Spec.NodeRef]
		if !ofThisCluster || unit == own {
			continue
		}
		switch devices[i].Status.DeviceStatus {
		case cpDeviceOnline, cpDeviceJournal, cpDeviceNew, cpDeviceRemoved, cpDeviceFailedAndMigrated:
		default:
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
