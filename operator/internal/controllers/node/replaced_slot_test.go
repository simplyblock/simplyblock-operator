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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
	posted.Name = "c-w1-1"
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
			posted.Name = "c-w1-1"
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

// A node whose slot is filled by another object's node gives its node-add slot
// back and asks for nothing again, whoever holds the slot of the worker.
//
// Regression: fourth review of simplyblock-operator#1327. The add of the first
// object made the node, a second object for the same slot was matched to it, and
// the first one saw no node and no add in flight and asked again without end.
func TestANodeWhoseSlotWasFilledDoesNotRepeatItsAdd(t *testing.T) {
	for _, holds := range []string{"itself", "the other object"} {
		t.Run(holds+" holds the slot", func(t *testing.T) {
			ctx := context.Background()
			r, node, cluster, other := besideARunningNode(t)
			other.Spec.Slot = nil
			if err := r.Update(ctx, other); err != nil {
				t.Fatalf("moving the other object into the slot: %v", err)
			}
			holder := node
			if holds != "itself" {
				holder = other
				setHolder(t, r, other, "backend-1", 0)
			}
			hold := func() {
				t.Helper()
				cluster.Status.ProvisioningSlots = nil
				heldBy(cluster, holder)
				if err := r.Status().Update(ctx, cluster); err != nil {
					t.Fatalf("recording the slot: %v", err)
				}
			}
			ownSlots := func() (own int) {
				t.Helper()
				var stored simplyblockv1alpha2.StorageCluster
				if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
					t.Fatalf("reading the cluster: %v", err)
				}
				for _, slot := range stored.Status.ProvisioningSlots {
					if slot.Node == node.Name {
						own++
					}
				}
				return own
			}

			hold()
			if next, done, err := r.resolve(ctx, node, cluster); err != nil || !done || next != stepAwaitingSlot {
				t.Fatalf("resolve: %s, %v, %v, want %s", next, done, err, stepAwaitingSlot)
			}
			if ownSlots() != 0 {
				t.Error("resolve left the node its slot")
			}
			if said := eventsOf(r); len(said) != 0 {
				t.Errorf("the node said %q, want nothing about an add that made its node", said)
			}

			if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
				t.Fatalf("reading the cluster: %v", err)
			}
			hold()
			if next, done, err := r.awaitSlot(ctx, node, cluster); done || next != stepAwaitingSlot || err == nil {
				t.Fatalf("awaitSlot: %s, %v, %v, want it held", next, done, err)
			}
			if ownSlots() != 0 {
				t.Error("awaitSlot left the node its slot")
			}
		})
	}
}

// A node whose slot was filled keeps its node-add slot while its own add runs,
// and gives it back after. Without a task on record, any add can be its own.
//
// Regression: fifth and sixth review of simplyblock-operator#1327. The slot was
// given back at once, and a second worker could be added beside the add still
// running. Then it was kept for the add of any other worker.
func TestAFilledNodeKeepsItsSlotWhileItsAddRuns(t *testing.T) {
	for _, tc := range []struct {
		name, own, running string
		want               int
	}{
		{"its own add runs", "task-1", "task-1", 1},
		{"another add runs", "task-1", "task-2", 0},
		{"no task on record and an add runs", "", "task-2", 1},
		{"no add runs", "task-1", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, node, cluster, other := besideARunningNode(t)
			other.Spec.Slot = nil
			if err := r.Update(ctx, other); err != nil {
				t.Fatalf("moving the other object into the slot: %v", err)
			}
			node.Status.NodeAddTaskID = tc.own
			heldBy(cluster, node)
			if tc.running != "" {
				cluster.Status.Tasks = []simplyblockv1alpha2.ClusterTask{
					{ID: tc.running, Type: nodeAddTask, Status: taskSuspended}}
			}
			if err := r.Status().Update(ctx, cluster); err != nil {
				t.Fatalf("writing the cluster: %v", err)
			}
			if next, done, err := r.awaitSlot(ctx, node, cluster); done || next != stepAwaitingSlot || err == nil {
				t.Fatalf("awaitSlot: %s, %v, %v, want it held", next, done, err)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
				t.Fatalf("reading the cluster: %v", err)
			}
			if held := cluster.Status.ProvisioningSlots; len(held) != tc.want {
				t.Errorf("the slots held are %v, want %d", held, tc.want)
			}
		})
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
	heldBy(cluster, node)
	r.API = finishedTaskBackend{r.API}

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
