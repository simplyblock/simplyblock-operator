// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A node the control plane parked, because a restart of it was refused for
// good, and the operations that run into it (simplyblock-operator#1272, #1273).
//
// k3s lab, 2026-12-20: a Migrate onto a worker with too few vCPUs had its
// relocation restart refused. AwaitingNode made the restart again once a lease
// and was refused each time, for 45 minutes, and the operation could not be
// aborted meanwhile. The peers' device migrations, suspended on the parked
// node, kept the cluster rebalancing, and the Migrate meant to bring the node
// back elsewhere was held on that rebalance.

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const tooFewCPUs = "has 5 vCPU(s); the cluster requires 5 for SPDK plus at least one for the system"

// refused has the control plane report the node offline, parked by a restart
// refused for good at the given time, nil for a control plane that does not
// date its refusals.
func (c *scriptedControlPlane) refused(at *time.Time) *scriptedControlPlane {
	c.reporting(nodeStatusOffline).onTheWorkerItWasOn()
	reading := c.nodes[opsNodeID]
	reading.RestartRefused = tooFewCPUs
	reading.LastRestartRefusal, reading.LastRestartRefusalAt = tooFewCPUs, at
	c.nodes[opsNodeID] = reading
	return c
}

// refusedServing has the control plane report the node online where it was,
// its restart refused at the given time and the node handed back: refused,
// and not parked.
func (c *scriptedControlPlane) refusedServing(at time.Time) *scriptedControlPlane {
	c.reporting(nodeStatusOnline).onTheWorkerItWasOn()
	reading := c.nodes[opsNodeID]
	reading.LastRestartRefusal, reading.LastRestartRefusalAt = tooFewCPUs, &at
	c.nodes[opsNodeID] = reading
	return c
}

// aStartedRelocation is a relocation that began five minutes ago.
func aStartedRelocation() *simplyblockv1alpha2.StorageNodeOps {
	ops := aRelocation()
	started := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	ops.Status.StartedAt = &started
	return ops
}

func at(t time.Time) *time.Time { return &t }

// A refusal of the relocation's own restart ends the operation with the
// control plane's reason, and the restart is not made again.
func TestARelocationRefusedForGoodFailsWithTheReason(t *testing.T) {
	api := aControlPlane().refused(at(time.Now().Add(-time.Minute)))
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aStartedRelocation(), stepAwaitingNode)

	var fatal *terminalStepError
	if done || !errors.As(err, &fatal) {
		t.Fatalf("done = %v, err = %v, want the operation failed", done, err)
	}
	if !strings.Contains(fatal.Error(), tooFewCPUs) {
		t.Errorf("the failure %q does not say why the control plane refused", fatal.Error())
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) after a refusal for good", asked)
	}
}

// A serving node whose relocation restart is refused is handed back online
// and not parked. The refusal ends the relocation all the same, in either
// step, rather than having the restart made again once a lease (k3s lab,
// 2026-12-21: refused every minute for 30 minutes).
func TestARefusedRelocationOfAServingNodeFailsWithTheReason(t *testing.T) {
	for _, at := range []step{stepRelocating, stepAwaitingNode} {
		t.Run(string(at), func(t *testing.T) {
			api := aControlPlane().refusedServing(time.Now().Add(-time.Minute))
			r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

			done, err := performing(t, r, aStartedRelocation(), at)

			var fatal *terminalStepError
			if done || !errors.As(err, &fatal) || !strings.Contains(fatal.Error(), tooFewCPUs) {
				t.Fatalf("done = %v, err = %v, want the operation failed with the reason", done, err)
			}
			if asked := api.asked("RestartNode"); asked != 0 {
				t.Errorf("RestartNode was issued %d time(s) after a refusal for good", asked)
			}
		})
	}
}

// A serving node refused before the operation began has a relocation still to
// make, and Relocating makes it.
func TestAnOlderRefusalOfAServingNodeDoesNotStopItsRelocation(t *testing.T) {
	api := aControlPlane().refusedServing(time.Now().Add(-time.Hour))
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	if _, err := performing(t, r, aStartedRelocation(), stepRelocating); err != nil {
		t.Fatalf("err = %v, want the relocation made", err)
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s), want the relocation made", asked)
	}
}

// A refusal the node carried from before the operation began is one the
// relocation has not been answered with yet: a new restart does not clear an
// old reason. The restart is made, and the wait says what is on the node.
func TestARefusalFromBeforeTheRelocationDoesNotEndIt(t *testing.T) {
	api := aControlPlane().refused(at(time.Now().Add(-time.Hour)))
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aStartedRelocation(), stepAwaitingNode)

	if done || !blockedOn(err, RelocationNotLanded) {
		t.Fatalf("done = %v, err = %v, want the step waiting on %s", done, err, RelocationNotLanded)
	}
	if !strings.Contains(err.Error(), tooFewCPUs) {
		t.Errorf("the wait %q does not mention the refusal the node carries", err.Error())
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s), want the relocation made", asked)
	}
}

// A `not now` answer (sbcli#1924's StorageNode.RESTART_NOT_NOW_PREFIX) is no
// refusal: the control plane says to call again, for example because the
// node's agent did not answer. Dated after the operation began, it neither
// fails the relocation nor stops the restart being made again, in either
// step, as on a control plane that reports no answers (review of #1274).
func TestANotNowAnswerDoesNotEndTheRelocation(t *testing.T) {
	notNow := restartAnswerNotNow + "another node restarts"
	for _, current := range []step{stepRelocating, stepAwaitingNode} {
		for _, serving := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/serving=%v", current, serving), func(t *testing.T) {
				api := aControlPlane()
				if serving {
					api.refusedServing(time.Now().Add(-time.Minute))
				} else {
					api.refused(at(time.Now().Add(-time.Minute)))
				}
				reading := api.nodes[opsNodeID]
				reading.RestartRefused, reading.LastRestartRefusal = "", notNow
				api.nodes[opsNodeID] = reading
				r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

				_, err := performing(t, r, aStartedRelocation(), current)

				var fatal *terminalStepError
				if errors.As(err, &fatal) {
					t.Fatalf("err = %v, want the relocation carried on after a `not now`", err)
				}
				if asked := api.asked("RestartNode"); asked != 1 {
					t.Errorf("RestartNode was issued %d time(s), want the relocation restart made again", asked)
				}
			})
		}
	}
}

// A control plane that reports the reason and not its time cannot say whose
// refusal it is, and the operation goes on as it did before refusals were
// reported.
func TestAnUndatedRefusalDoesNotEndTheRelocation(t *testing.T) {
	api := aControlPlane().refused(nil)
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aStartedRelocation(), stepAwaitingNode)

	if done || !blockedOn(err, RelocationNotLanded) {
		t.Fatalf("done = %v, err = %v, want the step waiting on %s", done, err, RelocationNotLanded)
	}
}

// awaitingNodeEnteredAgo is a relocation in AwaitingNode, entered the given
// time ago with no restart made since, and asked to stop.
func awaitingNodeEnteredAgo(ago time.Duration) *simplyblockv1alpha2.StorageNodeOps {
	ops := anAdvancingOperation("a-relocation",
		simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepAwaitingNode)
	ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	ops.Spec.Abort = true
	deadline := metav1.NewTime(time.Now().Add(nodeRestartDeadline - ago))
	ops.Status.Step.Deadline = &deadline
	return ops
}

// A node that reads offline a lease after the last relocation restart has no
// restart on its way, and the abort stops the operation rather than leaving
// it to run into its deadline holding the node's lock.
func TestAnAbortStopsARelocationWhoseNodeIsOfflineWithNoRestartOnItsWay(t *testing.T) {
	api := aControlPlane().refused(nil)
	ops := awaitingNodeEnteredAgo(2 * claimLease)
	r, apiClient := anOpsWorld(t, api, ops, aWorker(opsTarget, true))
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Errorf("phase = %q (%s), want the relocation aborted", got.Status.Phase, got.Status.Message)
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) into an aborted relocation", asked)
	}
}

// Within a lease of the restart the step made, that restart may still be on
// its way, and the abort is refused as it was.
func TestAnAbortIsRefusedWhileARelocationRestartMayBeOnItsWay(t *testing.T) {
	api := aControlPlane().refused(nil)
	ops := awaitingNodeEnteredAgo(10 * time.Second)
	r, apiClient := anOpsWorld(t, api, ops, aWorker(opsTarget, true))
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Error("the relocation was aborted within a lease of its restart")
	}
	if !announcedReason(r, AbortRefused) {
		t.Error("nothing says why the abort was not honored")
	}
}

// A node in its restart is being moved, and the abort is refused however long
// ago the restart was made.
func TestAnAbortIsRefusedWhileTheNodeRestarts(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusInRestart).onTheWorkerItWasOn()
	ops := awaitingNodeEnteredAgo(10 * time.Minute)
	r, apiClient := anOpsWorld(t, api, ops, aWorker(opsTarget, true))
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if got := operationRead(t, apiClient, "a-relocation"); got.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Error("the relocation was aborted while its node restarts")
	}
}

// nodeReads sets what the StorageNode object says of the node's status.
func nodeReads(t *testing.T, c client.Client, status string) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: opsNodeName, Namespace: opsNamespace}, &node); err != nil {
		t.Fatalf("read the node: %v", err)
	}
	node.Status.Status = status
	if err := c.Status().Update(context.Background(), &node); err != nil {
		t.Fatalf("store the node's status: %v", err)
	}
}

// gatedRelocation is a relocation waiting for admission on a cluster that is
// rebalancing and whose rebalance waits on the given nodes.
func gatedRelocation(t *testing.T, status string, waitsOn ...string) (*StorageNodeOpsReconciler, client.Client) {
	t.Helper()
	ops := aRelocation()
	ops.Finalizers = []string{OpsFinalizer}
	r, apiClient := anOpsWorld(t, aControlPlane().reporting(status), ops, aWorker(opsTarget, true))
	nodeReads(t, apiClient, status)
	r.Clusters = &deliveredCluster{synced: true, reading: subscriptions.ClusterDTO{
		ID: opsClusterID, Status: utils.ClusterStatusActive, Rebalancing: true,
		RebalancingWaitsOn: waitsOn,
	}}
	pass(t, r, "a-relocation")
	return r, apiClient
}

// The rebalance waits on the node a relocation is to bring back, and holding
// the relocation for that rebalance is a wait on itself.
func TestARelocationOfTheNodeTheRebalanceWaitsOnIsAdmitted(t *testing.T) {
	r, apiClient := gatedRelocation(t, nodeStatusOffline, "another-node", opsNodeID)

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
		t.Errorf("phase = %q (%s), want the relocation admitted", got.Status.Phase, got.Status.Message)
	}
	if announcedReason(r, ClusterNotReady) {
		t.Error("the relocation was held on the rebalance that waits on its own node")
	}
}

// The rebalance waits on other nodes, and the relocation would move data it
// has not finished with.
func TestARelocationOfANodeTheRebalanceDoesNotWaitOnIsHeld(t *testing.T) {
	r, apiClient := gatedRelocation(t, nodeStatusOffline, "another-node")

	if got := operationRead(t, apiClient, "a-relocation"); got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhasePending {
		t.Errorf("phase = %q, want the relocation held", got.Status.Phase)
	}
	if !announcedReason(r, ClusterNotReady) {
		t.Error("nothing announced the hold")
	}
}

// A node that serves while the rebalance waits on it waits for a device, and
// relocating it takes a node out from under that rebalance.
func TestARelocationOfAServingNodeIsHeldOnTheRebalance(t *testing.T) {
	_, apiClient := gatedRelocation(t, nodeStatusOnline, opsNodeID)

	if got := operationRead(t, apiClient, "a-relocation"); got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhasePending {
		t.Errorf("phase = %q, want the relocation of a serving node held", got.Status.Phase)
	}
}
