// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which of a multi-socket worker's backend nodes fills which slot.
//
// A slot is a position in the cluster's socketsToUse list, times nodesPerSocket,
// plus the node's position on that socket. The control plane reports the socket
// each node runs on, so the match reads the socket rather than inferring it from
// where the node's RPC port falls among the worker's other nodes.

package node

import (
	"context"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// onSocket is a reading of worker-1's node on one socket.
func onSocket(uuid string, socket int32, rpcPort int32) NodeReading {
	return NodeReading{
		UUID:         uuid,
		Status:       nodeStatusOnline,
		ManagementIP: workerStorageIP,
		SystemUUID:   workerSystemUUID,
		RPCPort:      rpcPort,
		Socket:       ptr.To(socket),
	}
}

// matchAtSlot runs the match for one slot of a cluster whose workers use the
// given sockets.
func matchAtSlot(
	t *testing.T, readings []NodeReading, sockets []string, perSocket int32, slot int32,
) (NodeReading, bool) {
	t.Helper()
	r, node, cluster := aMatcher(t, readings)
	cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{SocketsToUse: sockets}
	if perSocket > 0 {
		cluster.Spec.StorageNodes.NodesPerSocket = ptr.To(perSocket)
	}
	node.Spec.Slot = ptr.To(slot)

	reading, found, err := r.matchBackendNode(context.Background(), node, cluster)
	if err != nil {
		t.Fatalf("matchBackendNode: %v", err)
	}
	return reading, found
}

// A slot whose socket has no node yet is not found, even though another socket's
// node sits where the slot falls in the port-sorted list.
//
// Regression: simplyblock-operator#408 — with socket 0's node missing (an add that
// failed part way, or a node removed) the worker's only node was socket 1's, and
// slot 0 took it, so the operator managed socket 1's node under socket 0's object.
func TestASlotWhoseSocketHasNoNodeIsNotGivenAnotherSocketsNode(t *testing.T) {
	_, found := matchAtSlot(t,
		[]NodeReading{onSocket("socket-1-node", 1, 4423)},
		[]string{"0", "1"}, 0, 0)
	if found {
		t.Error("slot 0 (socket 0) was matched to socket 1's node")
	}
}

// The same slot, read from the control-plane stream's cache rather than the API,
// which is where a running operator reads the node list from once the stream
// has synced.
//
// Regression: simplyblock-operator#408, found live on a two-socket cluster —
// socket 0's node on one worker was removed and deleted, and three seconds
// later the slot-0 object held socket 1's node: the cache dropped the socket,
// so the match fell back to port order with one node left on the worker.
func TestASlotReadFromTheStreamIsNotGivenAnotherSocketsNode(t *testing.T) {
	r, node, cluster := aMatcher(t, nil)
	cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{SocketsToUse: []string{"0", "1"}}
	node.Spec.Slot = ptr.To(int32(0))

	stream := subscriptions.NewNodeSubscription()
	err := stream.Ingest(context.Background(), cpinformer.Event{
		Kind:  cpinformer.EventSnapshot,
		Scope: scopeOf(cluster.Status.UUID),
		Data: []byte(`[{"id":"socket-1-node","status":"online","mgmt_ip":"` +
			workerKubernetesIP + `","rpc_port":4430,"socket":1}]`),
	})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	r.Nodes = stream

	reading, found, err := r.matchBackendNode(context.Background(), node, cluster)
	if err != nil {
		t.Fatalf("matchBackendNode: %v", err)
	}
	if found {
		t.Errorf("slot 0 (socket 0) was matched to %q, socket 1's node", reading.UUID)
	}
}

// A node re-added on a lower port than its neighbor still fills its own slot.
//
// Regression: simplyblock-operator#408 — ports are allocated first-fit, so a node
// removed and added again can take a port below the other socket's node, and
// the port-sorted list then swapped the two slots.
func TestANodeReaddedOnALowerPortKeepsItsSlot(t *testing.T) {
	readings := []NodeReading{
		onSocket("socket-0-node", 0, 4430),
		onSocket("socket-1-node", 1, 4422),
	}
	for slot, want := range []string{"socket-0-node", "socket-1-node"} {
		reading, found := matchAtSlot(t, readings, []string{"0", "1"}, 0, int32(slot))
		if !found || reading.UUID != want {
			t.Errorf("slot %d matched %q (found=%v), want %q", slot, reading.UUID, found, want)
		}
	}
}

// A socket list in descending order puts the first-listed socket in slot 0,
// which is the order the storage node configured them in.
func TestASocketListOutOfOrderMatchesByPosition(t *testing.T) {
	readings := []NodeReading{
		onSocket("socket-1-node", 1, 4422),
		onSocket("socket-0-node", 0, 4423),
	}
	for slot, want := range []string{"socket-1-node", "socket-0-node"} {
		reading, found := matchAtSlot(t, readings, []string{"1", "0"}, 0, int32(slot))
		if !found || reading.UUID != want {
			t.Errorf("slot %d matched %q (found=%v), want %q", slot, reading.UUID, found, want)
		}
	}
}

// With several nodes per socket, a slot takes the node at its position on its own
// socket, whatever is missing on the other sockets.
func TestASlotCountsOnlyTheNodesOfItsOwnSocket(t *testing.T) {
	readings := []NodeReading{
		// Socket 0's second node is missing.
		onSocket("s0-a", 0, 4422),
		onSocket("s1-a", 1, 4424),
		onSocket("s1-b", 1, 4425),
	}
	cases := []struct {
		slot  int32
		want  string
		found bool
	}{
		{slot: 0, want: "s0-a", found: true},
		{slot: 1, found: false},
		{slot: 2, want: "s1-a", found: true},
		{slot: 3, want: "s1-b", found: true},
	}
	for _, c := range cases {
		reading, found := matchAtSlot(t, readings, []string{"0", "1"}, 2, c.slot)
		if found != c.found || (found && reading.UUID != c.want) {
			t.Errorf("slot %d matched %q (found=%v), want %q (found=%v)",
				c.slot, reading.UUID, found, c.want, c.found)
		}
	}
}

// A control plane that does not report the socket is matched by port order, the
// only identity it gives.
func TestAControlPlaneWithoutTheSocketIsMatchedByPortOrder(t *testing.T) {
	older := func(uuid string, port int32) NodeReading {
		reading := onSocket(uuid, 0, port)
		reading.Socket = nil
		return reading
	}
	readings := []NodeReading{older("second", 4423), older("first", 4422)}
	for slot, want := range []string{"first", "second"} {
		reading, found := matchAtSlot(t, readings, []string{"0", "1"}, 0, int32(slot))
		if !found || reading.UUID != want {
			t.Errorf("slot %d matched %q (found=%v), want %q", slot, reading.UUID, found, want)
		}
	}
}

// A cluster that lists no sockets runs on socket 0 alone, which is the storage
// node's default.
func TestNoSocketListMeansSocketZero(t *testing.T) {
	reading, found := matchAtSlot(t,
		[]NodeReading{onSocket("only", 0, 4422)}, nil, 0, 0)
	if !found || reading.UUID != "only" {
		t.Errorf("matched %q (found=%v), want only", reading.UUID, found)
	}
}

// The backend nodes of a worker whose one node was removed and whose other runs.
const (
	removedNodeID = "removed-node"
	runningNodeID = "running-node"
)

// removedOn is a reading of the node of worker-1 that was removed. The control
// plane keeps listing it.
func removedOn(rpcPort int32) NodeReading {
	reading := onSocket(removedNodeID, 0, rpcPort)
	reading.Status = nodeStatusRemoved
	return reading
}

// A removed node is still listed on its worker, and a new object for the worker
// has no node yet: it is to ask for one. Matched to the removed node it was
// Removed within seconds of being created and never asked.
//
// Regression: 2026-12-25, simplyblock-operator#1326.
func TestANewObjectIsNotGivenTheRemovedNodeOfItsWorker(t *testing.T) {
	reading, found := matchAtSlot(t,
		[]NodeReading{removedOn(4420)},
		[]string{"0"}, 0, 0)
	if found {
		t.Errorf("slot 0 was matched to %q, a node that was removed", reading.UUID)
	}
}

// A removed node on a lower port does not push the worker's running node out of
// its slot.
func TestARemovedNodeTakesNoPlaceInThePortOrder(t *testing.T) {
	readings := []NodeReading{
		removedOn(4420),
		onSocket(runningNodeID, 0, 4436),
	}
	readings[0].Socket, readings[1].Socket = nil, nil

	reading, found := matchAtSlot(t, readings, []string{"0"}, 0, 0)
	if !found || reading.UUID != runningNodeID {
		t.Errorf("slot 0 matched %q (found=%v), want the running node", reading.UUID, found)
	}
}

// A node that replaces a removed one is not given the node another object of
// the worker manages, whichever of the two slots was removed, and it is given
// the node its own add produces. The ports are the order the control plane
// hands them out in, so the new node can sit on either side of the other one.
//
// Regression: second review of simplyblock-operator#1327. With the removed node
// left out, the running node moved up to the first place in the port order, and
// the replacement of slot 0 adopted the node of slot 1.
func TestAReplacementIsNotGivenTheNodeOfTheWorkersOtherSlot(t *testing.T) {
	bare := func(reading NodeReading) NodeReading {
		reading.Socket = nil
		return reading
	}
	asReported := func(reading NodeReading) NodeReading { return reading }
	for _, shape := range []struct {
		name      string
		perSocket int32
		reading   func(NodeReading) NodeReading
	}{
		{"two nodes on one socket", 2, asReported},
		{"a control plane that reports no socket", 1, bare},
	} {
		for replaced := range int32(2) {
			for _, port := range []int32{4420, 4440} {
				t.Run(fmt.Sprintf("%s, slot %d, port %d", shape.name, replaced, port), func(t *testing.T) {
					readings := make([]NodeReading, 0, 3)
					readings = append(readings,
						shape.reading(removedOn(4422)),
						shape.reading(onSocket(runningNodeID, 0, 4430)))
					r, node, cluster := aMatcher(t, readings)
					cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{
						NodesPerSocket: ptr.To(shape.perSocket),
					}
					if shape.perSocket == 1 {
						cluster.Spec.StorageNodes.SocketsToUse = []string{"0", "1"}
					}
					node.Spec.Slot = ptr.To(replaced)
					manages(t, r, node, "running", 1-replaced, runningNodeID, simplyblockv1alpha2.StorageNodePhaseOnline)
					manages(t, r, node, "removed", replaced, removedNodeID, simplyblockv1alpha2.StorageNodePhaseRemoved)

					reading, found, err := r.matchBackendNode(context.Background(), node, cluster)
					if err != nil || found {
						t.Fatalf("matched %q (found=%v, err=%v) before its add, want none", reading.UUID, found, err)
					}

					r.API = backendNodes{readings: append(readings, shape.reading(onSocket("new-node", 0, port)))}
					reading, found, err = r.matchBackendNode(context.Background(), node, cluster)
					if err != nil || !found || reading.UUID != "new-node" {
						t.Fatalf("matched %q (found=%v, err=%v) after its add, want new-node", reading.UUID, found, err)
					}
				})
			}
		}
	}
}

// The node that runs in the higher slot is still matched to its object when the
// node of the lower slot was removed and nothing replaces it, also on the pass
// that reads the removal before the removed node's own object says so.
//
// Regression: third review of simplyblock-operator#1327. The object looked for a
// second free node, found none, and went on to ask for an add beside the node
// that ran.
func TestTheHigherSlotIsMatchedWhenTheLowerOneStaysEmpty(t *testing.T) {
	for _, shape := range []struct {
		name      string
		perSocket int32
		reported  bool
	}{
		{"two nodes on one socket", 2, true},
		{"a control plane that reports no socket", 1, false},
	} {
		for _, phase := range []simplyblockv1alpha2.StorageNodePhase{
			simplyblockv1alpha2.StorageNodePhaseRemoved, simplyblockv1alpha2.StorageNodePhaseRemoving,
		} {
			t.Run(fmt.Sprintf("%s, %s", shape.name, phase), func(t *testing.T) {
				readings := []NodeReading{removedOn(4422), onSocket(runningNodeID, 0, 4430)}
				if !shape.reported {
					readings[0].Socket, readings[1].Socket = nil, nil
				}
				r, node, cluster := aMatcher(t, readings)
				cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{
					SocketsToUse: []string{"0", "1"}, NodesPerSocket: ptr.To(shape.perSocket),
				}
				node.Spec.Slot = ptr.To(int32(1))
				node.Status.Step.State = string(stepCheckingHost)
				manages(t, r, node, "removed", 0, removedNodeID, phase)

				reading, found, err := r.matchBackendNode(context.Background(), node, cluster)
				if err != nil || !found || reading.UUID != runningNodeID {
					t.Fatalf("matched %q (found=%v, err=%v), want running-node", reading.UUID, found, err)
				}
			})
		}
	}
}

// The match does not depend on how far the object has come: the node of the
// higher slot is the same one on every step, and after an add of its own.
//
// Regression: fifth review of simplyblock-operator#1327. An object that had asked
// for an add did not find its own running node beside an empty lower slot, and
// the step that adopts read another node than the queue before it.
func TestTheMatchIsTheSameOnEveryStep(t *testing.T) {
	for _, step := range []nodeStep{stepCheckingHost, stepAwaitingSlot, stepPosting, stepResolving, stepAdopting} {
		for _, task := range []string{"", "task-1"} {
			t.Run(fmt.Sprintf("%s, task %q", step, task), func(t *testing.T) {
				r, node, cluster := aMatcher(t,
					[]NodeReading{removedOn(4422), onSocket(runningNodeID, 0, 4430)})
				cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{NodesPerSocket: ptr.To(int32(2))}
				node.Spec.Slot = ptr.To(int32(1))
				node.Status.Step.State, node.Status.NodeAddTaskID = string(step), task
				manages(t, r, node, "removed", 0, removedNodeID, simplyblockv1alpha2.StorageNodePhaseRemoved)

				reading, found, err := r.matchBackendNode(context.Background(), node, cluster)
				if err != nil || !found || reading.UUID != runningNodeID {
					t.Fatalf("matched %q (found=%v, err=%v), want running-node", reading.UUID, found, err)
				}
			})
		}
	}
}

// A worker's node is not given to an object it does not belong to when another
// object's slot is in doubt: one whose own slot is filled already finds nothing,
// and a lower slot whose node the control plane did not list still counts.
//
// Regression: sixth review of simplyblock-operator#1327. The first took the node
// of the next slot, and the second took a missing reading for a removal.
func TestANodeOfAnotherSlotIsNotTaken(t *testing.T) {
	for _, tc := range []struct {
		name      string
		slot      int32
		otherUUID string
		readings  []NodeReading
	}{
		{"its own slot is filled", 0, "first-node",
			[]NodeReading{onSocket("first-node", 0, 4422), onSocket("second-node", 0, 4430)}},
		{"its own slot is filled by a node on another socket", 0, "first-node",
			[]NodeReading{onSocket("first-node", 1, 4422), onSocket("second-node", 0, 4430)}},
		{"the lower slot's node is not listed", 1, "unlisted-node",
			[]NodeReading{onSocket("second-node", 0, 4430)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, node, cluster := aMatcher(t, tc.readings)
			cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{NodesPerSocket: ptr.To(int32(2))}
			node.Spec.Slot = ptr.To(tc.slot)
			manages(t, r, node, "other", 0, tc.otherUUID, simplyblockv1alpha2.StorageNodePhaseOnline)

			reading, found, err := r.matchBackendNode(context.Background(), node, cluster)
			if err != nil || found {
				t.Fatalf("matched %q (found=%v, err=%v), want none", reading.UUID, found, err)
			}
		})
	}
}

// manages creates another object of the node's worker that has a backend node.
func manages(
	t *testing.T, r *StorageNodeReconciler, beside *simplyblockv1alpha2.StorageNode,
	name string, slot int32, uuid string, phase simplyblockv1alpha2.StorageNodePhase,
) {
	t.Helper()
	other := &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: beside.Namespace},
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			ClusterRef: beside.Spec.ClusterRef, WorkerNode: beside.Spec.WorkerNode, Slot: ptr.To(slot),
		},
		Status: simplyblockv1alpha2.StorageNodeStatus{UUID: uuid, Phase: phase},
	}
	if err := r.Create(context.Background(), other); err != nil {
		t.Fatalf("creating node %s: %v", name, err)
	}
}
