// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for what a Shutdown and a Restart wait on.
//
// Regression: the 2026-12-30 lab run of StorageClusterOps on a six-node
// cluster. The control plane reports `suspended` while it is still shutting
// nodes down one at a time, and takes several minutes over a start. A Shutdown
// was reported Succeeded 30 s in, with nodes online for two more minutes. A
// Restart issued its start into the running shutdown, then posted the start
// again every 90 s (its claim lease); each one made the control plane shut the
// nodes down and begin again, and the operation ran to its 30-minute deadline
// with the cluster cycling.

package cluster

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	atlascp "github.com/simplyblock/atlas/controlplane"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// slowCluster is a control plane that takes its time, as the real one does: a
// shutdown leaves `active` at once and has the nodes offline only when the test
// says so, and a start reports `active` only when the test says so.
type slowCluster struct {
	status string
	nodes  []string
	api    *fakeControlPlane
}

func newSlowCluster() *slowCluster {
	c := &slowCluster{
		status: utils.ClusterStatusActive,
		nodes:  []string{utils.NodeStatusOnline, utils.NodeStatusOnline, utils.NodeStatusOnline},
	}
	c.api = &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) {
			reading := activeCluster()
			reading.Status = c.status
			return reading, nil
		},
		storageNodes: func(string) ([]utils.NodeStatusResponse, error) {
			out := make([]utils.NodeStatusResponse, 0, len(c.nodes))
			for _, status := range c.nodes {
				out = append(out, utils.NodeStatusResponse{Status: status})
			}
			return out, nil
		},
		// The first node is on its way down and the cluster already says
		// suspended: what the lab showed 56 s into a shutdown.
		shutdown: func(string) error {
			c.status = statusSuspended
			c.nodes[0] = utils.NodeStatusInShutdown
			return nil
		},
		start: func(string) error {
			c.nodes[0] = utils.NodeStatusInRestart
			return nil
		},
	}
	return c
}

func (c *slowCluster) allNodes(status string) {
	for i := range c.nodes {
		c.nodes[i] = status
	}
}

// passes reconciles n times, and before each pass expires whatever claim the
// step holds: every pass is one that arrives after the lease ran out.
func passes(t *testing.T, r *StorageClusterOpsReconciler, n int) *simplyblockv1alpha2.StorageClusterOps {
	t.Helper()
	ctx := context.Background()
	key := types.NamespacedName{Namespace: testNamespace, Name: testOpsName}
	var ops simplyblockv1alpha2.StorageClusterOps
	for i := 0; i < n; i++ {
		if err := r.Get(ctx, key, &ops); err != nil {
			t.Fatal(err)
		}
		if ops.Status.Step.Claim != nil {
			ops.Status.Step.Claim.LeaseUntil = metav1.NewTime(time.Now().Add(-time.Minute))
			if err := r.Status().Update(ctx, &ops); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("Reconcile pass %d: %v", i+1, err)
		}
	}
	if err := r.Get(ctx, key, &ops); err != nil {
		t.Fatal(err)
	}
	return &ops
}

// A cluster that says suspended while nodes are still going down is not shut
// down, and the operation does not say it is.
func TestAShutdownWaitsForEveryNodeToBeDown(t *testing.T) {
	c := newSlowCluster()
	r := newOpsReconciler(t, c.api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionShutdown))

	ops := passes(t, r, 6)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseRunning ||
		ops.Status.Step.State != string(stepAwaiting) {
		t.Fatalf("phase %s at step %s with two nodes online, want Running at Awaiting",
			ops.Status.Phase, ops.Status.Step.State)
	}

	c.allNodes(utils.NodeStatusOffline)
	ops = passes(t, r, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Errorf("phase = %s with every node offline, want Succeeded", ops.Status.Phase)
	}
	if c.api.shutdownCalls != 1 {
		t.Errorf("shutdown was asked for %d times, want once", c.api.shutdownCalls)
	}
}

// A node that is unreachable is not serving and never says offline: it does
// not hold a shutdown.
func TestAnUnreachableNodeDoesNotHoldAShutdown(t *testing.T) {
	c := newSlowCluster()
	r := newOpsReconciler(t, c.api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionShutdown))
	passes(t, r, 3)

	c.nodes = []string{utils.NodeStatusOffline, utils.NodeStatusUnreachable, utils.NodeStatusOffline}
	if ops := passes(t, r, 3); ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Errorf("phase = %s, want Succeeded", ops.Status.Phase)
	}
}

// A degraded cluster is not active and is not shut down either: a Shutdown of
// it asks for the shutdown rather than finishing at once.
func TestAShutdownOfADegradedClusterIsStillAskedFor(t *testing.T) {
	c := newSlowCluster()
	c.status = utils.ClusterStatusDegraded
	r := newOpsReconciler(t, c.api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionShutdown))

	ops := passes(t, r, 4)
	if c.api.shutdownCalls != 1 {
		t.Errorf("shutdown was asked for %d times on a degraded cluster, want once", c.api.shutdownCalls)
	}
	if ops.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Errorf("the Shutdown succeeded with nodes online")
	}
}

// The start is asked for once the last node is down, not before, and once
// only, however long the cluster takes to come back and however many times the
// step's claim runs out meanwhile.
func TestARestartStartsOnceAndOnlyAfterTheShutdown(t *testing.T) {
	c := newSlowCluster()
	r := newOpsReconciler(t, c.api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRestart))

	ops := passes(t, r, 6)
	if c.api.startCalls != 0 {
		t.Fatalf("the start was asked for %d times while nodes were still going down", c.api.startCalls)
	}
	if ops.Status.Step.State != string(stepShuttingDown) {
		t.Fatalf("step = %s while nodes are going down, want ShuttingDown", ops.Status.Step.State)
	}
	if c.api.shutdownCalls != 1 {
		t.Errorf("shutdown was asked for %d times, want once", c.api.shutdownCalls)
	}

	c.allNodes(utils.NodeStatusOffline)
	ops = passes(t, r, 10)
	if c.api.startCalls != 1 {
		t.Fatalf("the start was asked for %d times over ten passes of a slow start, want once", c.api.startCalls)
	}
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseRunning ||
		ops.Status.Step.State != string(stepAwaiting) {
		t.Fatalf("phase %s at step %s while the cluster is coming back, want Running at Awaiting",
			ops.Status.Phase, ops.Status.Step.State)
	}

	c.allNodes(utils.NodeStatusOnline)
	c.status = utils.ClusterStatusActive
	if ops = passes(t, r, 2); ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Errorf("phase = %s with the cluster active, want Succeeded", ops.Status.Phase)
	}
}

// A pass that died after the start was accepted and before it was recorded
// finds nodes restarting, and does not ask again.
func TestAStartAlreadyUnderWayIsNotAskedForAgain(t *testing.T) {
	c := newSlowCluster()
	c.status = statusSuspended
	c.nodes = []string{utils.NodeStatusInRestart, utils.NodeStatusOffline, utils.NodeStatusOffline}
	r := newOpsReconciler(t, c.api, &recorder{}, newTestCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRestart, atStep(stepStarting)))

	ops := passes(t, r, 3)
	if c.api.startCalls != 0 {
		t.Errorf("the start was asked for %d times with a node already restarting, want none", c.api.startCalls)
	}
	if ops.Status.Step.State != string(stepAwaiting) {
		t.Errorf("step = %s, want Awaiting", ops.Status.Step.State)
	}
}
