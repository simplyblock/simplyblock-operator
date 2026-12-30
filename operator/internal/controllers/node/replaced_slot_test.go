// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node that replaces a removed one, where the removed node's object and
// the worker's other nodes are still there.
//
// A removed node keeps its object, with the failure domain it had and the
// worker it ran on. Ranking the workers that wait for a node-add slot read the
// domain of a worker off every node naming it, the removed one included, and a
// worker added again under another domain was ranked under the old one. And a
// replacement on a worker whose other socket still runs a node asks for an add
// of its own, which counts against the cluster's cap like any other.

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// Regression: review of simplyblock-operator#1327. Worker w1 ran a node in
// domain "old" that was removed, and is being added again in domain "new"
// beside another host. Worker w3 waits in domain "old" with no host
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
	sibling.Name = secondOnW1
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

// A replacement beside a running node of its worker takes a node-add slot
// before its add is asked for.
//
// Regression: review of simplyblock-operator#1327. The running node's UUID was
// read as a claim on the worker, so the replacement went to Resolving and from
// there to Posting, and no slot was ever taken for its add.
func TestAReplacementBesideARunningNodeTakesASlot(t *testing.T) {
	r, node, cluster, _ := besideARunningNode(t)

	next, done, err := r.awaitSlot(context.Background(), node, cluster)
	if err != nil || !done || next != stepPosting {
		t.Fatalf("awaitSlot: %s, %v, %v, want %s: a slot is free", next, done, err, stepPosting)
	}
	if held := cluster.Status.ProvisioningSlots; len(held) != 1 || held[0].Node != node.Name {
		t.Errorf("the slots held are %v, want the one of %s", held, node.Name)
	}
}

// With the one slot taken by another worker, whose add has not been posted or
// is not in the mirrored tasks yet, the replacement waits for it.
func TestAReplacementBesideARunningNodeWaitsForTheCap(t *testing.T) {
	r, node, cluster, _ := besideARunningNode(t)
	other := waitingNode("w2")
	if err := r.Create(context.Background(), other); err != nil {
		t.Fatalf("creating the node of the other worker: %v", err)
	}
	heldBy(cluster, other)

	next, done, err := r.awaitSlot(context.Background(), node, cluster)
	if done || next != stepAwaitingSlot || err == nil || !strings.Contains(err.Error(), "w2") {
		t.Fatalf("awaitSlot: %s, %v, %v, want to wait for the slot of w2", next, done, err)
	}
}

// The slot of a worker's add is given back when its first node is through, and
// the add can still be creating the node of the next socket then. No second
// add is asked for beside it: the node waits where it is until the add is over,
// and takes a slot of its own only when it left the node without one.
func TestASocketWhoseWorkersAddIsStillRunningAsksForNoSecondAdd(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, _ := besideARunningNode(t,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: nodeAddTask, Status: "running"})

	if next, done, _ := r.awaitSlot(ctx, node, cluster); done || next != stepAwaitingSlot {
		t.Fatalf("awaitSlot beside an add in flight: %s, %v, want to wait in %s", next, done, stepAwaitingSlot)
	}
	if held := cluster.Status.ProvisioningSlots; len(held) != 0 {
		t.Errorf("the slots held are %v, want none while the add that may cover the node runs", held)
	}

	cluster.Status.Tasks[0].Status = "done"
	if next, done, err := r.awaitSlot(ctx, node, cluster); err != nil || !done || next != stepPosting {
		t.Fatalf("awaitSlot once the add is over: %s, %v, %v, want %s", next, done, err, stepPosting)
	}
}

// The second socket of a worker waits in Resolving on the add the first one
// posted. That add created the first node and failed on the second.
//
// Regression: review of simplyblock-operator#1327. Any node without an add of
// its own beside a node with a UUID was taken for a replacement, and the
// failure was reported as a Normal event. The add asked for next is the node's
// own, so it goes back for a slot.
func TestASocketItsWorkersAddLeftOutWarnsAndQueuesForItsOwn(t *testing.T) {
	r, node, cluster, _ := besideARunningNode(t)

	next, done, err := r.resolve(context.Background(), node, cluster)
	if err != nil || !done || next != stepAwaitingSlot {
		t.Fatalf("resolve: %s, %v, %v, want %s: the node holds no slot", next, done, err, stepAwaitingSlot)
	}
	said := strings.Join(eventsOf(r), "\n")
	if !strings.Contains(said, "Warning "+NodeAddGaveUp) {
		t.Errorf("the events are %q, want a Warning %s", said, NodeAddGaveUp)
	}
	if err := provisioningAllows(stepResolving, stepAwaitingSlot); err != nil {
		t.Errorf("the graph refuses the way back to the queue: %v", err)
	}
}

// While the node that posted the worker's add holds its slot, the add is that
// node's to wait for and to repeat, in the mirrored tasks or not. The wait does
// not run out this node's own deadline.
func TestASocketWaitsWhileItsWorkersAddHoldsTheSlot(t *testing.T) {
	r, node, cluster := aQueueWithABackendNode(t, nil)
	posted := waitingNode("w1")
	posted.Name = secondOnW1
	posted.Spec.Slot = ptr.To(int32(1))
	posted.Status.Step.State = string(stepResolving)
	if err := r.Create(context.Background(), posted); err != nil {
		t.Fatalf("creating the node that posted the add: %v", err)
	}
	heldBy(cluster, posted)
	setHolder(t, r, posted, "", time.Hour)
	soon := metav1.NewTime(time.Now().Add(time.Minute))
	node.Status.Step.Deadline = &soon

	if next, done, err := r.resolve(context.Background(), node, cluster); err != nil || done || next != stepResolving {
		t.Fatalf("resolve: %s, %v, %v, want to wait in %s", next, done, err, stepResolving)
	}
	if said := eventsOf(r); len(said) != 0 {
		t.Errorf("the node said %q while the add of its worker is under way", said)
	}
	if deadline, has := node.Status.Step.KubeDeadline(); !has || time.Until(deadline) < resolvingDeadline/2 {
		t.Errorf("the deadline is %v, want it moved while the other node asks for the add", deadline)
	}
}

// setHolder writes what the node that holds the slot is at: the backend node it
// has, if any, and how long its own step still has.
func setHolder(
	t *testing.T, r *StorageNodeReconciler, holder *simplyblockv1alpha2.StorageNode, uuid string, left time.Duration,
) {
	t.Helper()
	until := metav1.NewTime(time.Now().Add(left))
	holder.Status.Step.Deadline = &until
	if uuid != "" {
		holder.Status.UUID, holder.Status.Status = uuid, simplyblockv1alpha2.StorageNodeStatusInCreation
		holder.Status.Step = statemachine.KubeSnapshot{}
	}
	if err := r.Status().Update(context.Background(), holder); err != nil {
		t.Fatalf("writing the node that holds the slot: %v", err)
	}
}

// The wait on the node that holds the worker's slot ends. A holder whose own
// step has run out moves no deadline, and one that has its backend node asks
// for nothing again: with no add in flight, the node that is still without one
// asks, under the slot that is held for the worker.
//
// Regression: second review of simplyblock-operator#1327. The deadline was moved
// for as long as the slot was held, and a holder left in_creation holds it with
// no step and no deadline of its own, so the node waited for good.
func TestTheWaitForTheHolderOfTheSlotEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		uuid string
		left time.Duration
		want nodeStep
		done bool
	}{
		{"the holder's step has run out", "", -time.Minute, stepResolving, false},
		{"the holder is stuck in creation", "backend-1", time.Hour, stepPosting, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, node, cluster := aQueueWithABackendNode(t, nil)
			posted := waitingNode("w1")
			posted.Name = secondOnW1
			posted.Spec.Slot = ptr.To(int32(1))
			posted.Status.Step.State = string(stepResolving)
			if err := r.Create(context.Background(), posted); err != nil {
				t.Fatalf("creating the node that posted the add: %v", err)
			}
			setHolder(t, r, posted, tc.uuid, tc.left)
			heldBy(cluster, posted)
			soon := metav1.NewTime(time.Now().Add(time.Minute))
			node.Status.Step.Deadline = &soon

			next, done, err := r.resolve(context.Background(), node, cluster)
			if err != nil || done != tc.done || next != tc.want {
				t.Fatalf("resolve: %s, %v, %v, want %s, %v", next, done, err, tc.want, tc.done)
			}
			if deadline, _ := node.Status.Step.KubeDeadline(); time.Until(deadline) > 2*time.Minute {
				t.Errorf("the deadline was moved to %v, want it left to run out", deadline)
			}
		})
	}
}

// An object for a slot whose node still runs under another object, as when it is
// written by hand while the old node is being removed, waits for that node to
// leave. That holds as well for the one that waited on the add of the other.
//
// Regression: third review of simplyblock-operator#1327. The running node is the
// other object's and is not matched, so the object took a slot and asked for an
// add beside it.
func TestASlotWhoseNodeStillRunsIsNotAddedAgain(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, old := besideARunningNode(t)
	old.Spec.Slot = nil
	if err := r.Update(ctx, old); err != nil {
		t.Fatalf("moving the other node into the slot: %v", err)
	}
	old.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoving
	if err := r.Status().Update(ctx, old); err != nil {
		t.Fatalf("starting the removal of the other node: %v", err)
	}

	next, done, err := r.awaitSlot(ctx, node, cluster)
	if done || next != stepAwaitingSlot || err == nil || !strings.Contains(err.Error(), old.Name) {
		t.Fatalf("awaitSlot: %s, %v, %v, want to wait for %s to leave", next, done, err, old.Name)
	}
	if held := cluster.Status.ProvisioningSlots; len(held) != 0 {
		t.Errorf("the slots held are %v, want none", held)
	}

	old.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	if err := r.Status().Update(ctx, old); err != nil {
		t.Fatalf("ending the removal of the other node: %v", err)
	}
	if next, done, err := r.awaitSlot(ctx, node, cluster); err != nil || !done || next != stepPosting {
		t.Fatalf("awaitSlot once it is removed: %s, %v, %v, want %s", next, done, err, stepPosting)
	}
}

// aNodeWhoseSlotIsFilled is a node at a step whose slot has the backend node of
// another object, with its own add recorded as task and the control plane saying
// status about it. held says whether it holds a node-add slot.
func aNodeWhoseSlotIsFilled(
	t *testing.T, step nodeStep, task, status string, held bool, tasks ...simplyblockv1alpha2.ClusterTask,
) (*StorageNodeReconciler, *simplyblockv1alpha2.StorageNode, *simplyblockv1alpha2.StorageCluster, string) {
	t.Helper()
	ctx := context.Background()
	r, node, cluster, other := besideARunningNode(t, tasks...)
	r.API = taskBackend{ControlPlane: r.API, status: status}
	other.Spec.Slot = nil
	if err := r.Update(ctx, other); err != nil {
		t.Fatalf("moving the other object into the slot: %v", err)
	}
	node.Status.Phase = simplyblockv1alpha2.StorageNodePhaseProvisioning
	node.Status.Step.State, node.Status.NodeAddTaskID = string(step), task
	if err := r.Status().Update(ctx, node); err != nil {
		t.Fatalf("writing the node: %v", err)
	}
	if held {
		heldBy(cluster, node)
	}
	if err := r.Status().Update(ctx, cluster); err != nil {
		t.Fatalf("writing the cluster: %v", err)
	}
	return r, node, cluster, other.Name
}

// A node that holds a node-add slot and finds its own slot filled by another
// object's node keeps the node-add slot while its own add runs, and fails once
// that add is over. Failed is what frees the node-add slot. Whether the add runs
// is the control plane's answer; without a task on record any add in flight is
// taken for it.
//
// Regression: fourth to seventh review of simplyblock-operator#1327. The node
// asked for its add again without end, or gave the slot back while the add ran,
// or kept it for the add of another worker.
func TestANodeWhoseSlotWasFilledFailsWhenItsAddIsOver(t *testing.T) {
	running := simplyblockv1alpha2.ClusterTask{ID: "task-2", Type: nodeAddTask, Status: "running"}
	for _, step := range []nodeStep{stepAwaitingSlot, stepResolving} {
		for _, tc := range []struct {
			name, task, status string
			tasks              []simplyblockv1alpha2.ClusterTask
			fails              bool
		}{
			{"its add runs and is not mirrored", "task-1", "running", nil, false},
			{"its add is over and another runs", "task-1", "done", []simplyblockv1alpha2.ClusterTask{running}, true},
			{"no task on record and an add runs", "", "", []simplyblockv1alpha2.ClusterTask{running}, false},
			{"no task on record and none runs", "", "", nil, true},
		} {
			t.Run(fmt.Sprintf("%s, %s", step, tc.name), func(t *testing.T) {
				ctx := context.Background()
				r, node, cluster, other := aNodeWhoseSlotIsFilled(t, step, tc.task, tc.status, true, tc.tasks...)

				want, slots := simplyblockv1alpha2.StorageNodePhaseProvisioning, 1
				if tc.fails {
					want, slots = simplyblockv1alpha2.StorageNodePhaseFailed, 0
				}
				// The second pass is the one a later event brings.
				for pass := range 2 {
					if _, err := r.provision(ctx, node, cluster); err != nil {
						t.Fatalf("provision: %v", err)
					}
					if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
						t.Fatalf("reading the cluster: %v", err)
					}
					if node.Status.Phase != want || node.Status.Step.State != string(step) {
						t.Fatalf("pass %d left %s at %s, want %s at %s",
							pass, node.Status.Phase, node.Status.Step.State, want, step)
					}
					if tc.fails && !strings.Contains(node.Status.Message, other) {
						t.Errorf("the message is %q, want it to name %s", node.Status.Message, other)
					}
					if held := cluster.Status.ProvisioningSlots; len(held) != slots {
						t.Errorf("pass %d left the slots %v, want %d", pass, held, slots)
					}
				}
			})
		}
	}
}

// A failed node whose slot is empty again is Provisioning on one pass and takes a
// node-add slot on a later one.
//
// Regression: eighth review of simplyblock-operator#1327. It took the slot while
// still Failed. A slot held by a failed node counts as free, so a second worker
// could be added beside it.
func TestAFailedNodeRecoversBeforeItTakesASlot(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, _ := besideARunningNode(t)
	node.Status.Phase = simplyblockv1alpha2.StorageNodePhaseFailed
	if err := r.Status().Update(ctx, node); err != nil {
		t.Fatalf("writing the node: %v", err)
	}

	for pass, want := range []nodeStep{stepAwaitingSlot, stepPosting} {
		if _, err := r.provision(ctx, node, cluster); err != nil {
			t.Fatalf("provision: %v", err)
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
			t.Fatalf("reading the cluster: %v", err)
		}
		if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseProvisioning ||
			node.Status.Step.State != string(want) || len(cluster.Status.ProvisioningSlots) != pass {
			t.Fatalf("pass %d left %s at %s with the slots %v, want Provisioning at %s with %d",
				pass, node.Status.Phase, node.Status.Step.State, cluster.Status.ProvisioningSlots, want, pass)
		}
	}
}

// Failed is written before the node-add slot is given back, so no pass in between
// finds a node without a slot that has not failed. When the release does not
// happen, the slot counts as free anyway, and the next pass gives it back.
//
// Regression: eighth review of simplyblock-operator#1327.
func TestANodeIsFailedBeforeItsSlotIsFree(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("refused")
	for _, broken := range []string{"the node's status", "the cluster's slots"} {
		t.Run(broken+" cannot be written", func(t *testing.T) {
			r, node, cluster, _ := aNodeWhoseSlotIsFilled(t, stepResolving, "task-1", "done", true)
			working := r.Client
			r.Client = interceptor.NewClient(working.(client.WithWatch), interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption) error {
					_, isNode := obj.(*simplyblockv1alpha2.StorageNode)
					if isNode == (broken == "the node's status") {
						return refused
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})

			if _, err := r.provision(ctx, node, cluster); !errors.Is(err, refused) {
				t.Fatalf("provision: %v, want the write refused", err)
			}
			var stored simplyblockv1alpha2.StorageNode
			if err := working.Get(ctx, client.ObjectKeyFromObject(node), &stored); err != nil {
				t.Fatalf("reading the node: %v", err)
			}
			if err := working.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
				t.Fatalf("reading the cluster: %v", err)
			}
			if len(cluster.Status.ProvisioningSlots) != 1 {
				t.Errorf("the slots are %v, want the node's still recorded", cluster.Status.ProvisioningSlots)
			}
			if broken == "the node's status" {
				return
			}
			if stored.Status.Phase != simplyblockv1alpha2.StorageNodePhaseFailed {
				t.Errorf("the node is %s, want Failed", stored.Status.Phase)
			}
			if held, err := r.heldSlots(ctx, cluster); err != nil || len(held) != 0 {
				t.Errorf("the slots that count are %v (%v), want none", held, err)
			}

			r.Client = working
			if _, err := r.provision(ctx, &stored, cluster); err != nil {
				t.Fatalf("provision after the crash: %v", err)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
				t.Fatalf("reading the cluster: %v", err)
			}
			if held := cluster.Status.ProvisioningSlots; len(held) != 0 ||
				stored.Status.Phase != simplyblockv1alpha2.StorageNodePhaseFailed {
				t.Errorf("the next pass left %s with the slots %v, want Failed with none", stored.Status.Phase, held)
			}
		})
	}
}

// A pass that began before the node failed does not write its step over Failed.
//
// Regression: eighth review of simplyblock-operator#1327.
func TestAStepChangeDoesNotOverwriteFailed(t *testing.T) {
	ctx := context.Background()
	r, node, _, _ := besideARunningNode(t)
	failed := node.DeepCopy()
	failed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseFailed
	if err := r.Status().Update(ctx, failed); err != nil {
		t.Fatalf("failing the node: %v", err)
	}

	if err := r.recordStep(ctx, node, stepPosting, nil); err != nil {
		t.Fatalf("recordStep: %v", err)
	}
	if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseFailed ||
		node.Status.Step.State != string(stepAwaitingSlot) {
		t.Errorf("the node is %s at %s, want Failed at %s", node.Status.Phase, node.Status.Step.State, stepAwaitingSlot)
	}
}

// The check comes before the waits that hold no slot: a worker that is away does
// not keep the node-add slot of a node whose slot was filled.
func TestAFilledSlotIsSeenWhileTheWorkerIsAway(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, _ := aNodeWhoseSlotIsFilled(t, stepAwaitingSlot, "task-1", "done", true)
	var worker corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: "w1"}, &worker); err != nil {
		t.Fatalf("reading the worker: %v", err)
	}
	worker.Spec.Unschedulable = true
	worker.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := r.Update(ctx, &worker); err != nil {
		t.Fatalf("taking the worker away: %v", err)
	}

	if _, err := r.provision(ctx, node, cluster); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseFailed {
		t.Errorf("the node is %s (%s), want Failed", node.Status.Phase, node.Status.Message)
	}
}

// A node that waited in Resolving on the add of another object and finds its own
// slot filled goes back to the queue, where it waits and holds nothing.
func TestAFilledNodeWithoutASlotGoesBackToTheQueue(t *testing.T) {
	ctx := context.Background()
	running := simplyblockv1alpha2.ClusterTask{ID: "task-2", Type: nodeAddTask, Status: "running"}
	r, node, cluster, _ := aNodeWhoseSlotIsFilled(t, stepResolving, "", "", false, running)

	next, done, err := r.resolve(ctx, node, cluster)
	if err != nil || !done || next != stepAwaitingSlot {
		t.Fatalf("resolve: %s, %v, %v, want %s", next, done, err, stepAwaitingSlot)
	}
	if said := eventsOf(r); len(said) != 0 {
		t.Errorf("the node said %q, want nothing", said)
	}
}

// The task of an earlier add is forgotten when a node goes on to post again: it
// says nothing about the add that follows.
func TestTheTaskOfAnEarlierAddIsForgottenAtPosting(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, _ := besideARunningNode(t)
	node.Status.NodeAddTaskID = "task-1"
	if err := r.Status().Update(ctx, node); err != nil {
		t.Fatalf("writing the node: %v", err)
	}

	if _, err := r.provision(ctx, node, cluster); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if node.Status.Step.State != string(stepPosting) || node.Status.NodeAddTaskID != "" {
		t.Errorf("the node is at %s with task %q, want %s and none",
			node.Status.Step.State, node.Status.NodeAddTaskID, stepPosting)
	}
}

// The wait for an add in flight does not use up the time a node has to get a
// slot: it is not in the queue meanwhile, and could miss every turn.
//
// Regression: third review of simplyblock-operator#1327.
func TestTheHoldForAnAddInFlightDoesNotUseUpTheDeadline(t *testing.T) {
	ctx := context.Background()
	r, node, cluster, _ := besideARunningNode(t,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: nodeAddTask, Status: "running"})
	soon := metav1.NewTime(time.Now().Add(time.Minute))
	node.Status.Step.Deadline = &soon

	if next, done, err := r.awaitSlot(ctx, node, cluster); done || next != stepAwaitingSlot || err == nil {
		t.Fatalf("awaitSlot: %s, %v, %v, want it held", next, done, err)
	}
	moved, has := node.Status.Step.KubeDeadline()
	if !has || time.Until(moved) < awaitingSlotDeadline/2 {
		t.Fatalf("the deadline is %v, want it moved", moved)
	}

	// It is written again only once half of it is gone, so a hold is not a
	// status write on every pass.
	version := node.ResourceVersion
	if _, _, err := r.awaitSlot(ctx, node, cluster); err == nil {
		t.Fatal("the second pass did not hold the node")
	}
	if node.ResourceVersion != version {
		t.Error("the second pass wrote the deadline again")
	}
}

// A node that takes no slot however free one is does not stand ahead of the
// workers that would: one held because an add in flight may be its own, one held
// because another object's node fills its slot, and one that has failed.
//
// Regression: the reviews of simplyblock-operator#1327. The node on w1 waits for
// something else and was still ranked first, so w2 waited behind it with the
// slot free.
func TestANodeThatTakesNoSlotDoesNotKeepTheFreeOne(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tasks  []simplyblockv1alpha2.ClusterTask
		filled bool
		phase  simplyblockv1alpha2.StorageNodePhase
	}{
		{name: "an add is in flight", tasks: []simplyblockv1alpha2.ClusterTask{
			{ID: "task-1", Type: nodeAddTask, Status: taskSuspended}}},
		{name: "its slot is filled", filled: true},
		{name: "it has failed", phase: simplyblockv1alpha2.StorageNodePhaseFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, first, cluster, sibling := besideARunningNode(t, tc.tasks...)
			if tc.filled {
				sibling.Spec.Slot = nil
				if err := r.Update(ctx, sibling); err != nil {
					t.Fatalf("moving the other object into the slot: %v", err)
				}
			}
			first.Status.Phase = tc.phase
			if err := r.Status().Update(ctx, first); err != nil {
				t.Fatalf("writing the node on w1: %v", err)
			}
			other := waitingNode("w2")
			worker := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "w2"},
				Status: corev1.NodeStatus{
					Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.99"}},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				},
			}
			for _, object := range []client.Object{worker, other} {
				if err := r.Create(ctx, object); err != nil {
					t.Fatalf("creating %s: %v", object.GetName(), err)
				}
			}

			next, done, err := r.awaitSlot(ctx, other, cluster)
			if err != nil || !done || next != stepPosting {
				t.Fatalf("awaitSlot of w2: %s, %v, %v, want %s: the slot is free", next, done, err, stepPosting)
			}
		})
	}
}

// provisioningAllows is the graph's answer to one transition.
func provisioningAllows(from, to nodeStep) error {
	machine, err := statemachine.NewFromSnapshot(context.Background(), provisioningGraph(),
		statemachine.Snapshot[nodeStep]{State: from})
	if err != nil {
		return err
	}
	defer machine.Close()
	return machine.TransitionTo(context.Background(), to)
}

// taskBackend answers every task read with one status.
type taskBackend struct {
	ControlPlane
	status string
}

func (b taskBackend) Task(context.Context, string, string) (TaskReading, error) {
	return TaskReading{Status: b.status}, nil
}

// A node that posted its own add and got no node from it reports the add that
// gave up, whatever runs beside it on the worker.
func TestANodeWhoseOwnAddGaveUpStillSaysSoBesideARunningNode(t *testing.T) {
	r, node, cluster, _ := besideARunningNode(t)
	node.Status.NodeAddTaskID = "task-9"
	heldBy(cluster, node)
	r.API = taskBackend{ControlPlane: r.API, status: "done"}

	if next, done, err := r.resolve(context.Background(), node, cluster); err != nil || !done || next != stepPosting {
		t.Fatalf("resolve: %s, %v, %v, want %s", next, done, err, stepPosting)
	}
	said := strings.Join(eventsOf(r), "\n")
	if !strings.Contains(said, NodeAddGaveUp) {
		t.Errorf("the events are %q, want %s", said, NodeAddGaveUp)
	}
}

// The entry of a worker is written by the node that runs there, and by its
// removed node only where there is no other, in whatever order they are listed.
func TestTheWorkersEntryIsWrittenByItsLiveNode(t *testing.T) {
	cluster := aSnapshotCluster()
	live, removed := aClusterNode("n-w1-r1", "w1"), aClusterNode("n-w1", "w1")
	live.Spec.Config.ReservedSystemCPU = "0-1"
	removed.Spec.Config.ReservedSystemCPU = "6-7"
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	alone := aClusterNode("n-w2", "w2")
	alone.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved

	for _, listed := range [][]simplyblockv1alpha2.StorageNode{
		{*live, *removed, *alone}, {*removed, *live, *alone},
	} {
		apiClient := fake.NewClientBuilder().WithScheme(testsupport.NewScheme(t, corev1.AddToScheme)).
			WithObjects(cluster.DeepCopy()).Build()
		if err := (&Workload{Client: apiClient}).ReconcileConfig(context.Background(), cluster, listed); err != nil {
			t.Fatalf("writing the entries: %v", err)
		}
		var config corev1.ConfigMap
		key := client.ObjectKey{Namespace: cluster.Namespace, Name: PerNodeConfigMapName(cluster.Name)}
		if err := apiClient.Get(context.Background(), key, &config); err != nil {
			t.Fatalf("reading the entries: %v", err)
		}
		if got, want := config.Data["w1"], renderNodeConfig(cluster, live); got != want {
			t.Errorf("with %s listed first the entry of w1 is\n%s\nwant the live node's\n%s", listed[0].Name, got, want)
		}
		if config.Data["w2"] == "" {
			t.Error("the worker with only a removed node lost its entry")
		}
	}
}
