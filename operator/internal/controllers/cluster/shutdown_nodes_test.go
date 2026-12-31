// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A cluster shutdown is finished when its nodes are down, not when the
// cluster's status has moved (SFAM-2922).
//
// The control plane answers the shutdown at once and stops the nodes one after
// another behind it. The cluster reads degraded after the first node, and
// suspended well before the last, so each test here drives a sweep that takes
// one node down per pass and checks what the operation said while nodes were
// still running.

package cluster

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// shutdownSweep is a control plane's cluster_grace_shutdown: once asked, it
// takes the next node offline on every step(), passing by the nodes a removal
// has already stopped, and the cluster's status follows the nodes the way the
// control plane's does: active with every node up, degraded with one down,
// suspended from half down, while the rest are still running.
type shutdownSweep struct {
	ids      []string
	status   map[string]string
	sweeping bool
}

func newShutdownSweep(statuses ...string) *shutdownSweep {
	s := &shutdownSweep{status: map[string]string{}}
	for i, status := range statuses {
		id := string(rune('a'+i)) + "-node"
		s.ids = append(s.ids, id)
		s.status[id] = status
	}
	return s
}

// member reports whether the sweep stops the node: a removal owns the rest.
func (s *shutdownSweep) member(id string) bool {
	status := s.status[id]
	return !utils.NodeIsLeaving(status) || status == utils.NodeStatusPendingRemoval
}

func (s *shutdownSweep) step() {
	if !s.sweeping {
		return
	}
	for _, id := range s.ids {
		if s.member(id) && s.status[id] != utils.NodeStatusOffline {
			s.status[id] = utils.NodeStatusOffline
			return
		}
	}
}

// up is how many nodes the sweep has yet to stop.
func (s *shutdownSweep) up() int {
	n := 0
	for _, id := range s.ids {
		if s.member(id) && s.status[id] != utils.NodeStatusOffline {
			n++
		}
	}
	return n
}

func (s *shutdownSweep) clusterStatus() string {
	members, down := 0, 0
	for _, id := range s.ids {
		if s.member(id) {
			members++
			if s.status[id] == utils.NodeStatusOffline {
				down++
			}
		}
	}
	switch {
	case down == 0:
		return utils.ClusterStatusActive
	case down*2 < members:
		return utils.ClusterStatusDegraded
	default:
		return utils.ClusterStatusSuspended
	}
}

func (s *shutdownSweep) controlPlane() *fakeControlPlane {
	return &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) {
			reading := activeCluster()
			reading.Status = s.clusterStatus()
			return reading, nil
		},
		storageNodes: func(string) ([]utils.NodeStatusResponse, error) {
			nodes := make([]utils.NodeStatusResponse, 0, len(s.ids))
			for _, id := range s.ids {
				nodes = append(nodes, utils.NodeStatusResponse{UUID: id, Status: s.status[id]})
			}
			return nodes, nil
		},
		shutdown: func(string) error { s.sweeping = true; return nil },
	}
}

// drive reconciles one pass at a time, letting the sweep take one node down
// after each, and calls check after every pass with the operation as it stood.
func drive(
	t *testing.T, r *StorageClusterOpsReconciler, s *shutdownSweep, passes int,
	check func(*simplyblockv1alpha2.StorageClusterOps),
) *simplyblockv1alpha2.StorageClusterOps {
	t.Helper()
	var ops *simplyblockv1alpha2.StorageClusterOps
	for i := 0; i < passes; i++ {
		ops, _ = reconcileOps(t, r, 1)
		check(ops)
		if ops.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded ||
			ops.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhaseFailed {
			return ops
		}
		s.step()
	}
	return ops
}

func TestAShutdownSucceedsOnlyOnceEveryNodeIsOffline(t *testing.T) {
	// Four nodes and one a removal already stopped, which the sweep never
	// reaches and which must not hold the operation.
	sweep := newShutdownSweep(
		utils.NodeStatusOnline, utils.NodeStatusOnline,
		utils.NodeStatusOnline, utils.NodeStatusOnline, utils.NodeStatusRemoved)
	api := sweep.controlPlane()
	r := newOpsReconciler(t, api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionShutdown))

	ops := drive(t, r, sweep, 20, func(ops *simplyblockv1alpha2.StorageClusterOps) {
		if ops.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded && sweep.up() > 0 {
			t.Fatalf("the shutdown succeeded with %d nodes still up and the cluster %s",
				sweep.up(), sweep.clusterStatus())
		}
	})

	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded once every node is offline (message: %s)",
			ops.Status.Phase, ops.Status.Message)
	}
	if api.shutdownCalls != 1 {
		t.Errorf("the control plane was asked to shut down %d times, want 1", api.shutdownCalls)
	}
}

func TestARestartDoesNotStartTheClusterWhileNodesAreStillShuttingDown(t *testing.T) {
	sweep := newShutdownSweep(
		utils.NodeStatusOnline, utils.NodeStatusOnline,
		utils.NodeStatusOnline, utils.NodeStatusOnline)
	api := sweep.controlPlane()
	upAtStart := -1
	api.start = func(string) error {
		upAtStart = sweep.up()
		for _, id := range sweep.ids {
			sweep.status[id] = utils.NodeStatusOnline
		}
		sweep.sweeping = false
		return nil
	}
	r := newOpsReconciler(t, api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRestart))

	ops := drive(t, r, sweep, 20, func(*simplyblockv1alpha2.StorageClusterOps) {})

	if upAtStart != 0 {
		t.Fatalf("the restart sent the start with %d nodes still up, want every node offline",
			upAtStart)
	}
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message: %s)", ops.Status.Phase, ops.Status.Message)
	}
	if api.shutdownCalls != 1 || api.startCalls != 1 {
		t.Errorf("shutdown=%d start=%d, want one of each", api.shutdownCalls, api.startCalls)
	}
}

// A cluster already degraded before the shutdown was asked for has every other
// node still to stop. Its status says only that it is not active, which is no
// reason to skip the call: nothing else would stop them.
func TestAShutdownOfADegradedClusterStillAsksTheControlPlane(t *testing.T) {
	sweep := newShutdownSweep(
		utils.NodeStatusOffline, utils.NodeStatusOnline,
		utils.NodeStatusOnline, utils.NodeStatusOnline)
	api := sweep.controlPlane()
	r := newOpsReconciler(t, api, &recorder{},
		newTestCluster(), newTestOps(simplyblockv1alpha2.StorageClusterOpsActionShutdown))

	ops := drive(t, r, sweep, 20, func(*simplyblockv1alpha2.StorageClusterOps) {})

	if api.shutdownCalls != 1 {
		t.Errorf("the control plane was asked to shut down %d times, want 1", api.shutdownCalls)
	}
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message: %s)", ops.Status.Phase, ops.Status.Message)
	}
}

// The sweep outlasts the claim's lease. A Restart waits in the step that made
// the call, so a pass after the lease runs out, with the sweep part-way, must
// read the cluster having left active as the call having taken, rather than
// start a second sweep beside the first.
func TestARestartPartWayThroughTheSweepDoesNotShutDownAgain(t *testing.T) {
	sweep := newShutdownSweep(
		utils.NodeStatusOffline, utils.NodeStatusOffline,
		utils.NodeStatusInShutdown, utils.NodeStatusOnline)
	sweep.sweeping = true
	api := sweep.controlPlane()
	expired := metav1.NewTime(time.Now().Add(-time.Minute))
	ops := newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRestart,
		atStep(stepShuttingDown),
		func(o *simplyblockv1alpha2.StorageClusterOps) {
			o.Status.Step.Claim = &statemachine.KubeClaim{
				State: string(stepShuttingDown), Attempt: 1, LeaseUntil: expired,
			}
		})
	r := newOpsReconciler(t, api, &recorder{}, newTestCluster(), ops)

	key := types.NamespacedName{Namespace: testNamespace, Name: testOpsName}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if api.shutdownCalls != 0 {
		t.Errorf("the control plane was asked to shut down %d times mid-sweep, want 0",
			api.shutdownCalls)
	}
	if api.startCalls != 0 {
		t.Errorf("the restart sent the start with %d nodes still up", sweep.up())
	}
	got, _ := reconcileOps(t, r, 0)
	if got.Status.Step.State != string(stepShuttingDown) {
		t.Errorf("step = %q, want %s while %d nodes are still up",
			got.Status.Step.State, stepShuttingDown, sweep.up())
	}
}

func TestNodesStillUpPassesByTheNodesARemovalAlreadyStopped(t *testing.T) {
	nodes := []utils.NodeStatusResponse{
		{UUID: "offline", Status: utils.NodeStatusOffline},
		{UUID: "offline-upper", Status: "OFFLINE"},
		{UUID: "removed", Status: utils.NodeStatusRemoved},
		{UUID: "removed-failed", Status: utils.NodeStatusRemovedFailed},
		{UUID: "in-removal", Status: utils.NodeStatusInRemoval},
		{UUID: "migrating-devices", Status: utils.NodeStatusMigratingDevices},
		{UUID: "migrating-lvols", Status: utils.NodeStatusMigratingLvols},
		{UUID: "pending-removal", Status: utils.NodeStatusPendingRemoval},
		{UUID: "online", Status: utils.NodeStatusOnline},
		{UUID: "in-shutdown", Status: utils.NodeStatusInShutdown},
		{UUID: "suspended", Status: utils.NodeStatusSuspended},
		{UUID: "unreachable", Status: utils.NodeStatusUnreachable},
	}
	want := []string{
		"pending-removal (pending_removal)", "online (online)", "in-shutdown (in_shutdown)",
		"suspended (suspended)", "unreachable (unreachable)",
	}
	if got := nodesStillUp(nodes); !slices.Equal(got, want) {
		t.Errorf("nodesStillUp = %v, want %v", got, want)
	}
}
