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

// besideARunningNode is a node waiting for a slot on a worker whose other
// socket already runs a node, with the given tasks on the cluster.
func besideARunningNode(t *testing.T, tasks ...simplyblockv1alpha2.ClusterTask) (
	*StorageNodeReconciler, *simplyblockv1alpha2.StorageNode, *simplyblockv1alpha2.StorageCluster,
	*simplyblockv1alpha2.StorageNode,
) {
	t.Helper()
	r, node, cluster := aQueueWithABackendNode(t, nil)
	cluster.Status.Tasks = tasks
	sibling := addedNode("w1", "")
	sibling.Name = "c-w1-1"
	sibling.Spec.Slot = ptr.To(int32(1))
	sibling.Status.Phase = simplyblockv1alpha2.StorageNodePhaseOnline
	if err := r.Create(context.Background(), sibling); err != nil {
		t.Fatalf("creating the other node of the worker: %v", err)
	}
	return r, node, cluster, sibling
}

// eventsOf drains what the reconciler has emitted.
func eventsOf(r *StorageNodeReconciler) []string {
	var emitted []string
	recorder := r.Recorder.(*events.FakeRecorder)
	for {
		select {
		case event := <-recorder.Events:
			emitted = append(emitted, event)
		default:
			return emitted
		}
	}
}

// A replacement beside a running node of its worker is sent to wait on that
// node's add, which is over and produced nothing for it. When it then asks for
// its own add it says why, naming the other node, and does not report an add
// that gave up: no add of its own ever ran.
func TestAReplacementBesideARunningNodeOfItsWorkerSaysWhatItWaitsFor(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, sibling := besideARunningNode(t)

	next, done, err := r.awaitSlot(ctx, node, cluster)
	if err != nil {
		t.Fatalf("awaitSlot: %v", err)
	}
	if !done || next != stepResolving {
		t.Fatalf("the node was sent to %s, want %s as before", next, stepResolving)
	}
	next, done, err = r.resolve(ctx, node, cluster)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !done || next != stepPosting {
		t.Fatalf("the node was sent to %s, want %s: no add is in flight", next, stepPosting)
	}

	said := strings.Join(eventsOf(r), "\n")
	if strings.Count(said, WorkerAlreadyAdded) != 1 || !strings.Contains(said, sibling.Name) {
		t.Errorf("the events are %q, want one %s naming %s", said, WorkerAlreadyAdded, sibling.Name)
	}
	if strings.Contains(said, NodeAddGaveUp) {
		t.Errorf("the events are %q: the node reports an add that gave up, and it had none", said)
	}
}

// The add of another worker is in flight while the replacement waits. It says
// nothing while it waits, and says why it asks once that add is over. Decided
// when the wait began, by whether any add of the cluster was in flight, the
// replacement said nothing at all and then reported an add that gave up.
func TestAReplacementWaitingBehindAnotherWorkersAddStillSaysWhy(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, sibling := besideARunningNode(t,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: nodeAddTask, Status: "running"})

	if next, done, err := r.awaitSlot(ctx, node, cluster); err != nil || !done || next != stepResolving {
		t.Fatalf("awaitSlot: %s, %v, %v, want %s", next, done, err, stepResolving)
	}
	if next, done, err := r.resolve(ctx, node, cluster); err != nil || done || next != stepResolving {
		t.Fatalf("resolve beside an add in flight: %s, %v, %v, want to wait in %s", next, done, err, stepResolving)
	}
	if said := eventsOf(r); len(said) != 0 {
		t.Errorf("the node said %q while an add was in flight, which is every socket of an ordinary add", said)
	}

	cluster.Status.Tasks[0].Status = "done"
	if next, done, err := r.resolve(ctx, node, cluster); err != nil || !done || next != stepPosting {
		t.Fatalf("resolve once the add is over: %s, %v, %v, want %s", next, done, err, stepPosting)
	}
	said := strings.Join(eventsOf(r), "\n")
	if strings.Count(said, WorkerAlreadyAdded) != 1 || !strings.Contains(said, sibling.Name) {
		t.Errorf("the events are %q, want one %s naming %s", said, WorkerAlreadyAdded, sibling.Name)
	}
	if strings.Contains(said, NodeAddGaveUp) {
		t.Errorf("the events are %q: the node reports an add that gave up, and it had none", said)
	}
}

// finishedTaskBackend answers every task read with a task that is done.
type finishedTaskBackend struct{ ControlPlane }

func (finishedTaskBackend) Task(context.Context, string, string) (TaskReading, error) {
	return TaskReading{Status: "done"}, nil
}

// A node that posted its own add and got no node from it reports the add that
// gave up, whatever runs beside it on the worker.
func TestANodeWhoseOwnAddGaveUpStillSaysSoBesideARunningNode(t *testing.T) {
	r, node, cluster, _ := besideARunningNode(t)
	node.Status.NodeAddTaskID = "task-9"
	r.API = finishedTaskBackend{r.API}

	if next, done, err := r.resolve(context.Background(), node, cluster); err != nil || !done || next != stepPosting {
		t.Fatalf("resolve: %s, %v, %v, want %s", next, done, err, stepPosting)
	}
	said := strings.Join(eventsOf(r), "\n")
	if !strings.Contains(said, NodeAddGaveUp) || strings.Contains(said, WorkerAlreadyAdded) {
		t.Errorf("the events are %q, want %s alone", said, NodeAddGaveUp)
	}
}
