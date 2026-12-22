// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The erasure-coding schemes simplyblock supports, and how many storage nodes
// each one needs before a cluster may be built with it.
//
// Both facts are mirrored from elsewhere, and neither is enforced where it is
// first written down. The scheme set is simplyblock_core's
// SUPPORTED_ERASURE_CODING_SCHEMES, which the control plane checks on the
// create call — by which point the operator has already written a
// StorageCluster and an administrator has already approved the document that
// produced it. The minimum-node table is the product documentation's, and the
// control plane checks nothing resembling it: its activation gate counts
// devices (ndcs+npcs+1) and never nodes, so a cluster with too few nodes for
// its stripe activates and loses data on the first failure it was configured to
// survive.
//
// The rules live in a package of their own because three unrelated callers ask
// them: the deployment config's validation and its approval webhook, the
// cluster operation's activation gate, and the discovery run that proposes a
// scheme for a fleet it has just inspected. A leaf package with no Kubernetes
// dependencies beyond the API types is what lets all three import it.

package erasurecoding

import (
	"fmt"
	"strings"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// Scheme is one erasure-coding layout: the data chunks a stripe carries and the
// parity chunks protecting them, which the documentation writes as k+m and the
// control plane as distr_ndcs and distr_npcs.
type Scheme struct {
	// DataChunks is ndcs, the k of the notation.
	DataChunks int

	// ParityChunks is npcs, the m of the notation, and therefore how many
	// simultaneous failures the cluster survives.
	ParityChunks int
}

// supported is the control plane's set, in the order the documentation lists
// it: the failure tolerances in turn, and the data widths ascending within
// each. The order is the one a reviewer reading a refusal sees, so it is the
// documentation's rather than sorted.
var supported = []Scheme{
	{DataChunks: 1, ParityChunks: 0},
	{DataChunks: 1, ParityChunks: 1},
	{DataChunks: 2, ParityChunks: 1},
	{DataChunks: 4, ParityChunks: 1},
	{DataChunks: 1, ParityChunks: 2},
	{DataChunks: 2, ParityChunks: 2},
	{DataChunks: 4, ParityChunks: 2},
}

// Supported is every scheme a cluster may be built with.
func Supported() []Scheme {
	out := make([]Scheme, len(supported))
	copy(out, supported)
	return out
}

// IsSupported reports whether the control plane would accept this scheme.
func (s Scheme) IsSupported() bool {
	for _, candidate := range supported {
		if candidate == s {
			return true
		}
	}
	return false
}

// minimumRedundantNodes is the node floor of a redundant scheme outside the
// declared one-node and two-node topologies: the control plane treats a
// cluster of two members as a two-node cluster, which is declared
// (clusterMode Dual) rather than reached by counting.
const minimumRedundantNodes = 3

// MinimumNodes is how many storage nodes a cluster needs before it may be built
// with this scheme: the control plane's activation floor ndcs+1 (sbcli
// floors.cluster_floors), and at least three for a redundant scheme. With one
// parity chunk that is ndcs+npcs already. With two, the cluster tolerates one
// failure only and reports degraded until it is expanded to
// FullFaultToleranceNodes. 1+0 protects nothing and needs its one node.
func (s Scheme) MinimumNodes() int {
	if s.ParityChunks == 0 {
		return s.DataChunks
	}
	return max(s.DataChunks+1, minimumRedundantNodes)
}

// FullFaultToleranceNodes is how many storage nodes give the cluster the full
// fault tolerance of its scheme, ndcs+npcs. Below RebalanceTolerantNodes it
// has it only once the rebalancing after an outage has completed, and the
// control plane reports the cluster degraded until then.
func (s Scheme) FullFaultToleranceNodes() int {
	if s.ParityChunks == 0 {
		return s.DataChunks
	}
	return max(s.DataChunks+s.ParityChunks, minimumRedundantNodes)
}

// RebalanceTolerantNodes is how many storage nodes keep the full fault
// tolerance also while the cluster rebalances after an outage, ndcs+2*npcs:
// one spare node per tolerated failure for the rebuild to land on.
func (s Scheme) RebalanceTolerantNodes() int {
	return s.DataChunks + 2*s.ParityChunks
}

// NodeTiersPhrase accounts for a scheme's node counts in one phrase for a
// refusal to cite: the minimum, and from how many nodes the cluster has its
// full fault tolerance once and while it rebalances after an outage.
func NodeTiersPhrase(s Scheme) string {
	minimum, full, rebalancing := s.MinimumNodes(), s.FullFaultToleranceNodes(), s.RebalanceTolerantNodes()
	if s.ParityChunks == 0 {
		return fmt.Sprintf("%d to place a stripe across", minimum)
	}
	partial := ""
	if minimum < full {
		partial = fmt.Sprintf(", which tolerate %d failure until the cluster is expanded",
			minimum-s.DataChunks)
	}
	return fmt.Sprintf("the data chunks plus one, and at least three%s; full fault tolerance "+
		"from %d once the rebalancing after an outage has completed, and from %d also while it runs",
		partial, full, rebalancing)
}

// Topology is what a cluster declares about its own size: a single-node
// cluster (spec.clusterMode Single) or a two-node cluster (Dual). The zero
// value is a Standard cluster.
type Topology struct {
	SingleNode bool
	TwoNode    bool
	// Seed is a single-node seed (spec.singleNodeSeed): a Standard cluster
	// activated on its first node and grown by expansion.
	Seed bool
}

// MinimumNodesFor is MinimumNodes, except for a declared single-node or
// two-node cluster.
//
// A single-node cluster (StorageCluster spec.clusterMode Single) runs every scheme on
// its one storage node: the control plane activates it non-HA with a single
// journal, puts every chunk of a stripe on a different device of that node
// (anti-affinity labels off), and needs ndcs+npcs devices rather than nodes
// (sbcli cluster_ops.activation_minimum_devices). The parity then protects
// against device failures, not against losing the node.
//
// A two-node cluster (spec.clusterMode Dual) runs 1+1 on exactly its two nodes, one
// copy each, with no spare to rebuild onto. The control plane activates that
// shape (sbcli cluster_ops.cluster_activate: no node floor for HA, device
// minimum ndcs+npcs+1, anti-affinity labels off at two nodes) and the journal
// runs in dual-node mode by membership; a lost node is survived by the peer,
// and the two-node arbiter decides which one continues on a partition.
//
// A single-node seed (spec.singleNodeSeed) activates any scheme on its first
// node too, but in the HA shape: the control plane waives its node floor
// (sbcli cluster_ops.is_seed_activation), and the cluster is grown to the
// scheme's fault tolerance by expansion, one node at a time.
//
// All three are explicit declarations rather than "the cluster has one (two)
// nodes": the activation gate counts StorageNode objects as they appear, so a
// cluster planned for three would otherwise activate on its first one or two
// and become a cluster nobody asked for. Every other case is unchanged, so is
// 1+0 on one node.
func (s Scheme) MinimumNodesFor(topology Topology) int {
	switch {
	case topology.SingleNode, topology.Seed:
		return 1
	case topology.TwoNode && s.DataChunks == 1 && s.ParityChunks == 1:
		return 2
	}
	return s.MinimumNodes()
}

// TopologyOf reads a cluster's declaration: spec.clusterMode of a
// StorageCluster, or the same field of a deployment's cluster template.
func TopologyOf(mode simplyblockv1alpha2.ClusterMode) Topology {
	return Topology{
		SingleNode: mode == simplyblockv1alpha2.ClusterModeSingle,
		TwoNode:    mode == simplyblockv1alpha2.ClusterModeDual,
	}
}

// MinimumDevicesPerNode is how many data devices every storage node of a
// cluster hands over for the scheme, after the device a journal takes.
//
// It is one in every topology: a node without a data device is a node the
// stripe cannot place a chunk on, so it is counted toward the node minimum
// while buying none of what that minimum is for. A declared single-node
// cluster needs more, one device per chunk of a stripe, since every chunk
// lands on a different device of the one node.
func (s Scheme) MinimumDevicesPerNode(topology Topology) int {
	if topology.SingleNode {
		return s.DataChunks + s.ParityChunks
	}
	return 1
}

// MinimumDataDevices is how many data devices a cluster needs across its
// storage nodes before it may be built with this scheme, after the devices
// its journals take.
//
// It is ndcs+npcs devices to place a stripe across, plus one spare device per
// tolerated failure for the rebuild to land on, for the reason MinimumNodes
// adds its spares: a device lost with no device left to reconstruct onto is
// a stripe one failure from unprotected. raidDevices is the cluster's
// declaration that every data device is protected below simplyblock (a
// hardware RAID LUN, md, or dm RAID), so that a disk failure is absorbed under
// the device rather than costing the stripe a chunk. The spares are then not
// needed, and the floor is the stripe's width.
func (s Scheme) MinimumDataDevices(raidDevices bool) int {
	if raidDevices {
		return s.DataChunks + s.ParityChunks
	}
	return s.DataChunks + 2*s.ParityChunks
}

// MinimumDataDevicesFor is MinimumDataDevices, except for a declared
// single-node cluster, which keeps its own rule: one device per chunk of a
// stripe on the one node (MinimumDevicesPerNode), with no spare because the
// control plane activates it with exactly the stripe's width (sbcli
// cluster_ops.activation_minimum_devices). raidDevices lowers nothing there,
// since the floor is already the width.
func (s Scheme) MinimumDataDevicesFor(topology Topology, raidDevices bool) int {
	if topology.SingleNode {
		return s.MinimumDevicesPerNode(topology)
	}
	return s.MinimumDataDevices(raidDevices)
}

// String is the k+m notation the documentation, the control plane's Mod column,
// and StorageCluster.status.erasureCodingScheme all use.
func (s Scheme) String() string {
	return fmt.Sprintf("%d+%d", s.DataChunks, s.ParityChunks)
}

// SchemeOf reads a cluster's stripe, filling in what an unstated one means.
//
// An absent stripe, or one stating only half of itself, is 1+1: that is what
// the control plane's API defaults each field to, and what the operator sends
// for a cluster whose spec says nothing. A document that never mentions erasure
// coding therefore describes a cluster needing three nodes, which is the whole
// reason the default has to be resolved here rather than left unknown.
func SchemeOf(stripe *simplyblockv1alpha2.StripeSpec) Scheme {
	if stripe == nil {
		return Scheme{DataChunks: 1, ParityChunks: 1}
	}
	return Scheme{
		DataChunks:   ptr.IntFrom(stripe.DataChunks, 1),
		ParityChunks: ptr.IntFrom(stripe.ParityChunks, 1),
	}
}

// SupportedNotation renders the supported set as one phrase for a message,
// because a refusal that names the scheme it rejected without naming the
// alternatives leaves the reviewer to go and find them.
func SupportedNotation() string {
	rendered := make([]string, 0, len(supported))
	for _, scheme := range supported {
		rendered = append(rendered, scheme.String())
	}
	last := len(rendered) - 1
	return strings.Join(rendered[:last], ", ") + ", and " + rendered[last]
}
