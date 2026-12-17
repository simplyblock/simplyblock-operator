// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The activation gate for a cluster whose storage nodes are too few for its
// erasure-coding scheme.
//
// Unlike the failure-domain rules next door, this one is not mirrored from the
// control plane, because the control plane does not have it. Its own activation
// gate counts devices — ndcs+npcs+1 of them — and never nodes, so a fleet of
// four configured 4+2 passes it: six devices are easy on four nodes, and the
// stripe still has nowhere to place its chunks and nothing to rebuild onto. The
// rule enforced here is the one the product documentation states, which nothing
// in the system enforced until this file.
//
// It gates an activation rather than a cluster create, because that is where the
// layout stops being a proposal: a StorageCluster is created before its nodes
// exist, so a node count at create time is a number about nothing. The
// deployment config's validation and its approval webhook answer the same
// question earlier, against the document; this answers it for the cluster and
// the nodes themselves, however they were written.

package cluster

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/erasurecoding"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// ActivationKind is whether an activation brings a cluster up for the first
// time or brings an activated one back.
type ActivationKind int

const (
	// FirstActivation is a cluster the control plane has never activated. It is
	// the zero value, because it is the stricter of the two.
	FirstActivation ActivationKind = iota
	// Reactivation is a cluster an activation brought up before, such as a
	// suspended one.
	Reactivation
)

func (k ActivationKind) String() string {
	if k == Reactivation {
		return "re-activation"
	}
	return "first activation"
}

// ActivationKindOf reads which activation a cluster's control-plane status asks
// for. Unready is the status the control plane creates a cluster at and keeps
// until its first activation succeeds (cluster_ops: a fresh activation is one
// from unready); every other status is one an activation has left behind. A
// status not reported yet reads as a first activation, the side that holds.
func ActivationKindOf(status string) ActivationKind {
	if status == "" || status == utils.ClusterStatusUnready {
		return FirstActivation
	}
	return Reactivation
}

// ActivationNodeCountViolation reports why a cluster with this many storage
// nodes must not be activated with this stripe, and the empty string when it
// may be.
//
// An unstated stripe is 1+1, which is what the control plane defaults to, so a
// cluster that says nothing about erasure coding is held to the three nodes 1+1
// needs rather than to nothing.
//
// topology is what the cluster declares (spec.clusterMode and
// spec.singleNodeSeed): a single-node cluster activates any scheme on its one
// node, a two-node cluster 1+1 on exactly two, and a single-node seed any
// scheme on exactly one, from which it grows by expansion
// (erasurecoding.Scheme.MinimumNodesFor).
//
// A seed's first activation with more nodes than one is held rather than run
// as a plain cluster's: the control plane's seed activation is the one-node
// case (cluster_ops.is_seed_activation), and every further node is an
// expansion. That rule is the first activation's only. A seed stays a seed
// once it has grown (spec.singleNodeSeed is immutable), and a re-activation
// brings back the nodes the cluster already has, so it is held only below the
// seed's floor of one node; holding it at more than one would leave a grown
// seed that was suspended with no way back through an Activate.
func ActivationNodeCountViolation(
	stripe *simplyblockv1alpha2.StripeSpec, topology erasurecoding.Topology, nodes int,
	kind ActivationKind,
) string {
	scheme := erasurecoding.SchemeOf(stripe)
	if topology.SingleNode {
		switch {
		case nodes < 1:
			return fmt.Sprintf(
				"the cluster is a single-node cluster with stripe %s, which needs its one "+
					"storage node, and the cluster has none", scheme)
		case nodes > 1:
			return fmt.Sprintf(
				"the cluster is a single-node cluster, which runs exactly one storage node, "+
					"and the cluster has %d", nodes)
		}
		return ""
	}
	if topology.Seed {
		switch {
		case nodes < 1:
			return fmt.Sprintf(
				"the cluster is a single-node seed with stripe %s, which activates on its "+
					"first storage node, and the cluster has none", scheme)
		case nodes > 1 && kind == FirstActivation:
			return fmt.Sprintf(
				"the cluster is a single-node seed, which activates on exactly one storage "+
					"node and takes every further node as an expansion, and the cluster has %d",
				nodes)
		}
		return ""
	}

	minimum := scheme.MinimumNodesFor(topology)
	if nodes >= minimum {
		return ""
	}
	if minimum != scheme.MinimumNodes() {
		return fmt.Sprintf(
			"the cluster is a two-node cluster with stripe %s, which needs both of its "+
				"%d storage nodes, and the cluster has %d", scheme, minimum, nodes)
	}

	if scheme.ParityChunks == 0 {
		return fmt.Sprintf(
			"the cluster's stripe is %s, which needs at least %d storage node, and the "+
				"cluster has %d", scheme, minimum, nodes)
	}
	return fmt.Sprintf(
		"the cluster's stripe is %s, which needs at least %d storage nodes (%d to place "+
			"a stripe across and %d to rebuild onto after a failure), and the cluster "+
			"has %d", scheme, minimum, scheme.DataChunks+scheme.ParityChunks,
		scheme.ParityChunks, nodes)
}

// stripeNodesReady gates an activation on the cluster having the storage nodes
// its scheme requires, and reports the hold rather than failing.
//
// It holds rather than fails for the reason the failure-domain gate beside it
// does: a cluster whose nodes are still being created is a cluster that will
// meet the rule shortly, and an operation that failed on a count taken too early
// is one somebody has to notice and re-issue. What it counts is the StorageNode
// objects of the cluster rather than what the control plane reports, because the
// objects are what the deployment states it will have; whether each of them is
// online is the expansion's own gate, one step earlier. kind is which
// activation the cluster's status asks for (ActivationKindOf).
func (r *StorageClusterOpsReconciler) stripeNodesReady(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, kind ActivationKind,
) (bool, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Name: ops.Spec.ClusterRef, Namespace: ops.Namespace}
	if err := r.Get(ctx, key, &cluster); err != nil {
		return false, err
	}

	nodes, err := storageNodeCount(ctx, r.Client, cluster.Namespace, cluster.Name)
	if err != nil {
		return false, err
	}

	topology := erasurecoding.TopologyOf(cluster.Spec.ClusterMode)
	topology.Seed = ptr.BoolFromOrFalse(cluster.Spec.SingleNodeSeed)
	reason := ActivationNodeCountViolation(cluster.Spec.Stripe, topology, nodes, kind)
	if reason == "" {
		return true, nil
	}

	r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning,
		StripeNodesNotReady, StripeNodesNotReady,
		"The activation is waiting on the nodes the erasure coding requires: %s", reason)
	return false, nil
}

// storageNodeCount is how many storage nodes belong to one cluster.
func storageNodeCount(
	ctx context.Context, c client.Client, namespace, clusterName string,
) (int, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := c.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return 0, fmt.Errorf("read the nodes of cluster %s: %w", clusterName, err)
	}
	count := 0
	for i := range nodes.Items {
		if nodes.Items[i].Spec.ClusterRef == clusterName {
			count++
		}
	}
	return count, nil
}
