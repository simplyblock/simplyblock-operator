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
