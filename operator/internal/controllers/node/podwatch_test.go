// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// When a storage node hears that a pod of its worker was refused, and which
// node an SPDK pod that names its node belongs to.
//
// The report of podscheduling.go ran only when the node was reconciled for some
// other reason (simplyblock-operator#1341), and it told the pods of one worker
// apart by their port and the node's phase, because nothing on the pod named
// its node (sbcli#1965). The pod now carries the node's id, and a change of its
// PodScheduled condition wakes the nodes it can be about.

package node

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aRefusedSpdkPod is the refused SPDK pod of a control plane that does not name
// the pod's node, and aRefusedAgentPod the agent's.
func aRefusedSpdkPod() *corev1.Pod {
	return aPendingSpdkPod(opsWorker, "0/7 nodes are available: 1 Insufficient memory.")
}

func aRefusedAgentPod() *corev1.Pod {
	return aPendingStoragePod(opsWorker, corev1.PodReasonUnschedulable,
		"0/7 nodes are available: 1 Insufficient memory.")
}

// aPendingSpdkPodOf is the refused SPDK pod of the node with this id, as a
// control plane that labels its pods creates it.
func aPendingSpdkPodOf(nodeUUID string) *corev1.Pod {
	pod := aRefusedSpdkPod()
	pod.Labels[spdkPodNodeLabel] = nodeUUID
	return pod
}

func wasTold(r *StorageNodeReconciler, node *simplyblockv1alpha2.StorageNode) bool {
	reportScheduling(r, node)
	return announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed)
}

// The pod's own label decides before its port does. The node below reads a
// port that is not the pod's, which is what a restart onto another port leaves
// until the status catches up.
func TestAPodThatNamesItsNodeIsThatNodesWhateverItsPort(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", 4437, simplyblockv1alpha2.StorageNodePhaseOffline)
	r := aSchedulingReporter(t, node, aStoragePod(opsWorker), aPendingSpdkPodOf(node.Status.UUID))

	if !wasTold(r, node) {
		t.Error("the node was not told of the pod that carries its id")
	}
}

// The reverse: the pod of the node's port, carrying a sibling's id, is the
// sibling's.
func TestAPodThatNamesAnotherNodeIsNotThisNodes(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", 4436, simplyblockv1alpha2.StorageNodePhaseOffline)
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4437, simplyblockv1alpha2.StorageNodePhaseOffline)
	r := aSchedulingReporter(t, node, sibling, aStoragePod(opsWorker),
		aPendingSpdkPodOf(sibling.Status.UUID))

	if wasTold(r, node) {
		t.Error("the node was told of a pod that carries its sibling's id")
	}
	if !wasTold(r, sibling) {
		t.Error("the sibling was not told of the pod that carries its id")
	}
}

// A node being added has no id on its object yet. A pod that names a node the
// operator knows is that node's, also where that node's status has no port to
// hide the pod by.
func TestANodeBeingAddedIsNotToldOfAPodThatNamesAKnownSibling(t *testing.T) {
	node := aHeldNode()
	sibling := aNodeOnPort("a-cluster-worker-1-1", -1, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	r := aSchedulingReporter(t, node, sibling, aStoragePod(opsWorker),
		aPendingSpdkPodOf(sibling.Status.UUID))

	if wasTold(r, node) {
		t.Error("a node being added was told of a pod that names its sibling")
	}
}

// A pod that names a node no object carries yet is the pod of an add under way,
// and the node being added is told, as before the label.
func TestANodeBeingAddedIsToldOfAPodThatNamesNoKnownNode(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod(opsWorker),
		aPendingSpdkPodOf("0d9f6c11-0000-4000-8000-000000000001"))

	if !wasTold(r, node) {
		t.Error("a node being added was not told of the pod of an add under way")
	}
}

// A node that serves waits for no pod of an add, whoever's it is.
func TestAServingNodeIsNotToldOfAPodThatNamesNoKnownNode(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", 4436, simplyblockv1alpha2.StorageNodePhaseOnline)
	r := aSchedulingReporter(t, node, aStoragePod(opsWorker),
		aPendingSpdkPodOf("0d9f6c11-0000-4000-8000-000000000001"))

	if wasTold(r, node) {
		t.Error("an online node was told of a pod that names another node")
	}
}

// The predicate lets through a pod whose refusal is new, changed, or gone, and
// nothing else of a pod's life: a storage-node pod's status changes for as long
// as it runs.
func TestOnlyAChangeOfTheRefusalWakesANode(t *testing.T) {
	refused := aRefusedSpdkPod()
	refusedOtherwise := aPendingSpdkPod(opsWorker,
		"0/7 nodes are available: 1 Insufficient hugepages-2Mi.")
	placed := aPendingSpdkPod(opsWorker, "")
	placed.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
	}}
	running := placed.DeepCopy()
	running.Status.Phase = corev1.PodRunning
	notOurs := aRefusedSpdkPod()
	notOurs.Labels = map[string]string{"app": "something-else"}

	watched := refusalChanged()
	for name, tc := range map[string]struct {
		old, new *corev1.Pod
		want     bool
	}{
		"created refused":           {nil, refused, true},
		"created not refused":       {nil, placed, false},
		"refused, then placed":      {refused, placed, true},
		"placed, then refused":      {placed, refused, true},
		"refused for another cause": {refused, refusedOtherwise, true},
		"refused, unchanged":        {refused, refused.DeepCopy(), false},
		"placed, then running":      {placed, running, false},
		"another workload's pod":    {nil, notOurs, false},
		"the agent's pod, refused": {nil,
			aRefusedAgentPod(), true},
	} {
		t.Run(name, func(t *testing.T) {
			var got bool
			if tc.old == nil {
				got = watched.Create(event.CreateEvent{Object: tc.new})
			} else {
				got = watched.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new})
			}
			if got != tc.want {
				t.Errorf("woke a node: %v, want %v", got, tc.want)
			}
		})
	}
	if watched.Delete(event.DeleteEvent{Object: refused}) {
		t.Error("a deleted pod woke a node: there is nothing left to announce")
	}
}

func namesOf(requests []reconcile.Request) []string {
	names := make([]string, 0, len(requests))
	for _, request := range requests {
		names = append(names, request.Name)
	}
	slices.Sort(names)
	return names
}

// A pod that names its node wakes that node and no other on the worker.
func TestAPodThatNamesItsNodeWakesThatNode(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", 4436, simplyblockv1alpha2.StorageNodePhaseOffline)
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4437, simplyblockv1alpha2.StorageNodePhaseOnline)
	r := aSchedulingReporter(t, node, sibling)

	got := namesOf(r.nodesOfPod(context.Background(), aPendingSpdkPodOf(sibling.Status.UUID)))
	if !slices.Equal(got, []string{"a-cluster-worker-1-1"}) {
		t.Errorf("woke %v, want the node the pod names", got)
	}
}

// A pod that names no node the operator knows, or no node at all, wakes the
// nodes of its worker, and none of another worker.
func TestAPodOfNoKnownNodeWakesTheNodesOfItsWorker(t *testing.T) {
	node := aHeldNode()
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4437, simplyblockv1alpha2.StorageNodePhaseOnline)
	elsewhere := aNodeOnPort("a-cluster-worker-2-0", 4436, simplyblockv1alpha2.StorageNodePhaseOnline)
	elsewhere.Spec.WorkerNode = opsTarget
	r := aSchedulingReporter(t, node, sibling, elsewhere)

	for name, pod := range map[string]*corev1.Pod{
		"an add under way":     aPendingSpdkPodOf("0d9f6c11-0000-4000-8000-000000000001"),
		"no label":             aRefusedSpdkPod(),
		"the agent's pod":      aRefusedAgentPod(),
		"the agent's, running": aStoragePod(opsWorker),
	} {
		t.Run(name, func(t *testing.T) {
			got := namesOf(r.nodesOfPod(context.Background(), pod))
			if !slices.Equal(got, []string{"a-cluster-worker-1-0", "a-cluster-worker-1-1"}) {
				t.Errorf("woke %v, want both nodes of the worker", got)
			}
		})
	}
}

// The control plane pins the SPDK pod by the hostname label, which is not the
// Node's name on fleets named by FQDN. The pod still wakes the nodes of that
// worker.
func TestAnSpdkPodPinnedByAHostnameLabelWakesTheNodesOfThatWorker(t *testing.T) {
	node := aHeldNode()
	node.Spec.WorkerNode = "worker-1.example.internal"
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-1.example.internal",
		Labels: map[string]string{corev1.LabelHostname: opsWorker},
	}}
	r := aSchedulingReporter(t, node, client.Object(worker))

	got := namesOf(r.nodesOfPod(context.Background(), aRefusedSpdkPod()))
	if !slices.Equal(got, []string{"a-cluster-worker-1-0"}) {
		t.Errorf("woke %v, want the node of the worker the label names", got)
	}
}
