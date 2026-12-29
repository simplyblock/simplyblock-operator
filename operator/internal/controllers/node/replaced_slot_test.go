// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node that replaces a removed one, where the removed node's object and
// the worker's other nodes are still there.
//
// A removed node keeps its object, with the failure domain it had and the
// worker it ran on. Ranking the workers that wait for a node-add slot read the
// domain of a worker off every node naming it, the removed one included, and a
// worker added again under another domain was ranked under the old one. And a
// replacement on a worker whose other socket still runs a node is sent to wait
// for a node the earlier add of that worker is taken to be producing, with
// nothing said about why.

package node

import (
	"context"
	"strings"
	"testing"

	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// Regression: review of simplyblock-operator#1327. Worker w1 ran a node in
// domain "old" that was removed, and is being added again in domain "new",
// which already has a host. Worker w3 waits in domain "old", which has none
// left, and is the one the control plane takes first.
func TestARemovedNodeDoesNotDecideItsWorkersFailureDomain(t *testing.T) {
	replacement := waitingNodeIn("w1", "new")
	removed := addedNode("w1", "old")
	removed.Name = "c-w1-0-before"
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	nodes := []simplyblockv1alpha2.StorageNode{
		*replacement, *removed, *addedNode("w2", "new"), *waitingNodeIn("w3", "old"),
	}

	ranked := rankContenders([]string{"w1", "w3"}, failureDomainCluster(1), nodes, nil)

	if len(ranked) != 2 || ranked[0] != "w3" {
		t.Errorf("the workers were ranked %v, want w3 first: w1 is in domain \"new\" now, which has a host", ranked)
	}
}

// A replacement that is sent to wait on the add of its worker's other node
// says so, and names that node.
func TestAReplacementBesideARunningNodeOfItsWorkerSaysWhatItWaitsFor(t *testing.T) {
	r, node, cluster := aQueueWithABackendNode(t, nil)
	sibling := addedNode("w1", "")
	sibling.Name = "c-w1-1"
	sibling.Spec.Slot = ptr.To(int32(1))
	sibling.Status.Phase = simplyblockv1alpha2.StorageNodePhaseOnline
	if err := r.Create(context.Background(), sibling); err != nil {
		t.Fatalf("creating the other node of the worker: %v", err)
	}

	next, done, err := r.awaitSlot(context.Background(), node, cluster)
	if err != nil {
		t.Fatalf("awaitSlot: %v", err)
	}
	if !done || next != stepResolving {
		t.Fatalf("the node was sent to %s, want %s as before", next, stepResolving)
	}

	select {
	case event := <-r.Recorder.(*events.FakeRecorder).Events:
		if !strings.Contains(event, WorkerAlreadyAdded) || !strings.Contains(event, sibling.Name) {
			t.Errorf("the event is %q, want %s naming %s", event, WorkerAlreadyAdded, sibling.Name)
		}
	default:
		t.Error("nothing says that the node waits on the add of its worker's other node, which is over")
	}
}

// While an add is in flight, a node behind another socket of the worker is the
// ordinary case: the add that gave its sibling a node is still producing this
// one. It is sent to wait as before and says nothing, so that the event stays
// what it is for, the node that waits on an add that is over.
func TestANodeBesideARunningNodeSaysNothingWhileAnAddIsInFlight(t *testing.T) {
	r, node, cluster := aQueueWithABackendNode(t, nil)
	cluster.Status.Tasks = []simplyblockv1alpha2.ClusterTask{
		{ID: "task-1", Type: nodeAddTask, Status: "running"},
	}
	sibling := addedNode("w1", "")
	sibling.Name = "c-w1-1"
	sibling.Spec.Slot = ptr.To(int32(1))
	sibling.Status.Phase = simplyblockv1alpha2.StorageNodePhaseOnline
	if err := r.Create(context.Background(), sibling); err != nil {
		t.Fatalf("creating the other node of the worker: %v", err)
	}

	next, done, err := r.awaitSlot(context.Background(), node, cluster)
	if err != nil {
		t.Fatalf("awaitSlot: %v", err)
	}
	if !done || next != stepResolving {
		t.Fatalf("the node was sent to %s, want %s as before", next, stepResolving)
	}

	select {
	case event := <-r.Recorder.(*events.FakeRecorder).Events:
		if strings.Contains(event, WorkerAlreadyAdded) {
			t.Errorf("a node of an add still in flight announced %q", event)
		}
	default:
	}
}
