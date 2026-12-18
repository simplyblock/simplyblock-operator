// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for an Activate on a single-node seed after its first activation.
//
// A seed reads degraded from its activation until its third node joins, and
// stays a seed for good (spec.singleNodeSeed is immutable), so two questions
// that used to be rare come up on every seed: is a second Activate on a cluster
// that is already serving skipped, and can a seed that has grown be
// re-activated once it is suspended.

package cluster

import (
	"testing"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/erasurecoding"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// aSeed is a 1+1 single-node seed whose lock the operation under test holds.
func aSeed(c *simplyblockv1alpha2.StorageCluster) {
	withStripe(1, 1)(c)
	c.Spec.SingleNodeSeed = ptr.To(true)
	c.Status.ActiveOpsRef = testOpsName
}

// A cluster an activation has already brought up is past where an Activate
// would put it. The control plane refuses only an active cluster, and runs the
// whole re-activation on any other, so the operator must not ask: a seed is
// degraded from its activation until its third node joins, and asking again
// re-ran the activation on a serving cluster. The operation completes, since
// the cluster it asked for is there.
//
// Regression: review of #1224, where a second Activate on a degraded one-node
// seed called the control plane once and reported Succeeded.
func TestAnActivateOnAnActivatedSeedIsNotRunAgain(t *testing.T) {
	for _, status := range []string{
		utils.ClusterStatusDegraded,
		utils.ClusterStatusReadOnly,
		utils.ClusterStatusInExpansion,
		utils.ClusterStatusInShrink,
	} {
		t.Run(status, func(t *testing.T) {
			api := clusterReadingAt(status)
			r := newOpsReconciler(t, api, &recorder{},
				newTestCluster(aSeed),
				newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate),
				nodeOfTestCluster("node-1", "worker-1"))

			ops, _ := reconcileOps(t, r, 6)
			if api.activateCalls != 0 {
				t.Errorf("the control plane was asked to activate a %s seed %d times, want 0",
					status, api.activateCalls)
			}
			if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
				t.Errorf("phase = %q, want Succeeded on a %s cluster (message: %s)",
					ops.Status.Phase, status, ops.Status.Message)
			}
		})
	}
}

// A seed that grew to three nodes and was later suspended is re-activated on
// the nodes it has: the exactly-one rule is the control plane's seed
// activation, which is a first activation only, and a re-activation needs the
// seed's floor of one. The same three nodes on a seed never activated are
// still held, because a first activation over more than one node would bring
// the cluster up as a plain cluster with none of the seed's growth.
//
// Regression: review of #1224, where a suspended three-node seed was held with
// "the cluster has 3" until the Requesting deadline failed the operation.
func TestAGrownSeedIsReactivated(t *testing.T) {
	for _, tc := range []struct {
		status        string
		wantActivated int
	}{
		{utils.ClusterStatusSuspended, 1},
		{utils.ClusterStatusUnready, 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			api := clusterReadingAt(tc.status)
			rec := &recorder{}
			r := newOpsReconciler(t, api, rec,
				newTestCluster(aSeed),
				newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate),
				nodeOfTestCluster("node-1", "worker-1"),
				nodeOfTestCluster("node-2", "worker-2"),
				nodeOfTestCluster("node-3", "worker-3"))

			reconcileOps(t, r, 6)
			if api.activateCalls != tc.wantActivated {
				t.Errorf("the control plane was asked to activate a %s three-node seed %d times, want %d",
					tc.status, api.activateCalls, tc.wantActivated)
			}
			if held := rec.has(StripeNodesNotReady); held != (tc.wantActivated == 0) {
				t.Errorf("held on the node count = %v, want %v; events: %+v",
					held, tc.wantActivated == 0, rec.events)
			}
		})
	}
}

// The exactly-one rule of a seed is a first activation's: a re-activation of a
// seed is held only below the seed's floor of one node.
func TestTheSeedNodeRuleIsAFirstActivationsOnly(t *testing.T) {
	seed := erasurecoding.Topology{Seed: true}
	stripe := &simplyblockv1alpha2.StripeSpec{DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1))}
	for _, tc := range []struct {
		name  string
		kind  ActivationKind
		nodes int
		held  bool
	}{
		{"first, 1 node", FirstActivation, 1, false},
		{"first, 2 nodes", FirstActivation, 2, true},
		{"first, 3 nodes", FirstActivation, 3, true},
		{"re-activation, 0 nodes", Reactivation, 0, true},
		{"re-activation, 1 node", Reactivation, 1, false},
		{"re-activation, 2 nodes", Reactivation, 2, false},
		{"re-activation, 5 nodes", Reactivation, 5, false},
	} {
		reason := ActivationNodeCountViolation(stripe, seed, tc.nodes, tc.kind)
		if held := reason != ""; held != tc.held {
			t.Errorf("%s: held = %v, want %v (%s)", tc.name, held, tc.held, reason)
		}
	}
}

// A cluster is taken for one never activated when the control plane says
// unready, or says nothing, which is the side that holds; every status an
// activation leaves behind or starts a re-activation from is a re-activation.
func TestTheActivationKindIsReadOffTheStatus(t *testing.T) {
	for status, want := range map[string]ActivationKind{
		utils.ClusterStatusUnready:   FirstActivation,
		"":                           FirstActivation,
		utils.ClusterStatusSuspended: Reactivation,
		utils.ClusterStatusDegraded:  Reactivation,
		utils.ClusterStatusActive:    Reactivation,
	} {
		if got := ActivationKindOf(status); got != want {
			t.Errorf("ActivationKindOf(%q) = %v, want %v", status, got, want)
		}
	}
}
