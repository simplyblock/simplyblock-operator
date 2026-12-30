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
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/statemachine"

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

// A backend node the operator has no object for has a pod too. A node being
// added is told of it only where the control plane's report puts that backend
// node in the slot of this object, which is the node it takes over next.
func TestANodeBeingAddedIsToldOfAReportedNodesPodOnlyInItsOwnSlot(t *testing.T) {
	const reported = "0d9f6c11-0000-4000-8000-000000000002"
	for slot, told := range map[int32]bool{0: true, 1: false} {
		t.Run("slot "+strconv.Itoa(int(slot)), func(t *testing.T) {
			node := aHeldNode()
			node.Spec.Slot = &slot
			r := aSchedulingReporter(t, node, aWorker(opsWorker, true), aStoragePod(opsWorker),
				aPendingSpdkPodOf(reported))
			r.API.(*scriptedControlPlane).nodes = map[string]NodeReading{
				reported: {UUID: reported, Status: nodeStatusOffline, ManagementIP: "10.0.0.1"},
			}

			if got := wasTold(r, node); got != told {
				t.Errorf("told of the pod of the backend node in slot 0: %v, want %v", got, told)
			}
		})
	}
}

// Whose pod it is cannot be said while the control plane does not answer, and a
// warning on the wrong node is the worse mistake.
func TestANodeIsNotToldOfAPodTheControlPlaneCannotAttribute(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod(opsWorker),
		aPendingSpdkPodOf("0d9f6c11-0000-4000-8000-000000000001"))
	r.API = aControlPlane().refusing("StorageNode", errors.New("no answer"))

	if wasTold(r, node) {
		t.Error("the node was told of a pod nobody could attribute")
	}
}

// A node whose provisioning has failed asks for no other pass, and its pod's
// refusal wakes it once. Where that pass cannot tell whose pod it is, it asks
// for another, and once it could tell, for no more.
func TestAFailedNodeAsksAgainUntilItsPodIsAttributed(t *testing.T) {
	node := aHeldNode()
	node.Status.Phase = simplyblockv1alpha2.StorageNodePhaseFailed
	expired := metav1.NewTime(time.Now().Add(-time.Hour))
	node.Status.Step = statemachine.KubeSnapshot{State: string(stepResolving), Deadline: &expired}
	r := aPodWatcher(t, node, aWorker(opsWorker, true), aStoragePod(opsWorker),
		aPendingSpdkPodOf("0d9f6c11-0000-4000-8000-000000000001"))
	api := aControlPlane().refusing("StorageNode", errors.New("no answer"))
	r.API = api

	pass := func() (time.Duration, bool) {
		t.Helper()
		result, err := r.Reconcile(context.Background(),
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)})
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		return result.RequeueAfter, announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed)
	}

	if after, told := pass(); after != nodeRetry || told {
		t.Errorf("while nobody answers: next pass after %v, told %v; want %v and false",
			after, told, nodeRetry)
	}
	delete(api.refuse, "StorageNode")
	if after, told := pass(); after != 0 || !told {
		t.Errorf("once answered: next pass after %v, told %v; want none and true", after, told)
	}
}

// An add that is retried has a new id on the port it had, and its pod can be
// refused before the operator has cleared the old id from the object. The port
// still says it is that sibling's.
func TestANodeBeingAddedIsNotToldOfTheRetriedAddOfASibling(t *testing.T) {
	node := aHeldNode()
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4436, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	r := aSchedulingReporter(t, node, sibling, aStoragePod(opsWorker),
		aPendingSpdkPodOf("0d9f6c11-0000-4000-8000-000000000001"))

	if wasTold(r, node) {
		t.Error("a node being added was told of the pod on its sibling's port")
	}
}

// failingLists makes the first times lists of the given kind fail.
func failingLists(r *StorageNodeReconciler, times int, kind client.ObjectList) {
	failing := reflect.TypeOf(kind)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
			opts ...client.ListOption) error {
			if reflect.TypeOf(list) == failing && times > 0 {
				times--
				return errors.New("the cache is not there")
			}
			return c.List(ctx, list, opts...)
		},
	})
}

// A node that has its id needs nobody else's to recognize a pod that carries
// it, so siblings that cannot be read do not silence it.
func TestANodesOwnPodIsAnnouncedWithoutItsSiblings(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", -1, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	r := aSchedulingReporter(t, node, aStoragePod(opsWorker), aPendingSpdkPodOf(node.Status.UUID))
	failingLists(r, 100, &simplyblockv1alpha2.StorageNodeList{})

	if !wasTold(r, node) {
		t.Error("the node was not told of the pod that carries its id")
	}
}

// The predicate lets through a pod the scheduler has begun or stopped refusing,
// and nothing else of a pod's life: a storage-node pod's status changes for as
// long as it runs, and the scheduler rewrites its message, which counts the
// cluster's nodes, at each retry.
func TestOnlyTheStartAndTheEndOfARefusalWakeANode(t *testing.T) {
	refused := aRefusedSpdkPod()
	reworded := aPendingSpdkPod(opsWorker, "0/8 nodes are available: 1 Insufficient memory.")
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
		"created refused":          {nil, refused, true},
		"created not refused":      {nil, placed, false},
		"refused, then placed":     {refused, placed, true},
		"placed, then refused":     {placed, refused, true},
		"refused, reworded":        {refused, reworded, false},
		"placed, then running":     {placed, running, false},
		"another workload's pod":   {nil, notOurs, false},
		"the agent's pod, refused": {nil, aRefusedAgentPod(), true},
		"deleted refused":          {refused, nil, true},
		"deleted, once placed":     {placed, nil, false},
		"another's pod, deleted":   {notOurs, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			var got bool
			switch {
			case tc.old == nil:
				got = watched.Create(event.CreateEvent{Object: tc.new})
			case tc.new == nil:
				got = watched.Delete(event.DeleteEvent{Object: tc.old})
			default:
				got = watched.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new})
			}
			if got != tc.want {
				t.Errorf("woke a node: %v, want %v", got, tc.want)
			}
		})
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

// aPodWatcher is the reporter over a cluster the control plane has created,
// which is what an SPDK pod is matched to its cluster by.
func aPodWatcher(
	t *testing.T, node *simplyblockv1alpha2.StorageNode, objects ...client.Object,
) *StorageNodeReconciler {
	t.Helper()
	r := aSchedulingReporter(t, node, objects...)
	cluster := aCreatedCluster()
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster); err != nil {
		t.Fatalf("read the cluster: %v", err)
	}
	cluster.Status = aCreatedCluster().Status
	if err := r.Update(context.Background(), cluster); err != nil {
		t.Fatalf("give the cluster its id: %v", err)
	}
	return r
}

// A pod that names its node wakes that node and no other on the worker.
func TestAPodThatNamesItsNodeWakesThatNode(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", 4436, simplyblockv1alpha2.StorageNodePhaseOffline)
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4437, simplyblockv1alpha2.StorageNodePhaseOnline)
	r := aPodWatcher(t, node, sibling)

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
	r := aPodWatcher(t, node, sibling, elsewhere)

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
	r := aPodWatcher(t, node, client.Object(worker))

	got := namesOf(r.nodesOfPod(context.Background(), aRefusedSpdkPod()))
	if !slices.Equal(got, []string{"a-cluster-worker-1-0"}) {
		t.Errorf("woke %v, want the node of the worker the label names", got)
	}
}

// Two clusters can share a namespace and a worker. A pod wakes the nodes of its
// own cluster, which the agent's pod names by the object's name, and the SPDK
// pod by the cluster's id or, without the label, by its own name.
func TestAPodWakesNoNodeOfAnotherCluster(t *testing.T) {
	node := aHeldNode()
	other := aHeldNode()
	other.Name, other.Spec.ClusterRef = "b-cluster-worker-1-0", "b-cluster"
	otherCluster := aCreatedCluster()
	otherCluster.Name = "b-cluster"
	otherCluster.Status.UUID = "0c1d2e3f-1111-4222-8333-444455556666"
	r := aPodWatcher(t, node, other, otherCluster)

	unlabeled := aRefusedSpdkPod()
	delete(unlabeled.Labels, clusterLabel)
	for name, pod := range map[string]*corev1.Pod{
		"by its label":    aRefusedSpdkPod(),
		"by its name":     unlabeled,
		"the agent's pod": aRefusedAgentPod(),
	} {
		t.Run(name, func(t *testing.T) {
			got := namesOf(r.nodesOfPod(context.Background(), pod))
			if !slices.Equal(got, []string{"a-cluster-worker-1-0"}) {
				t.Errorf("woke %v, want the node of the pod's cluster", got)
			}
		})
	}
}

// The predicate passes a refusal once, so a wake that is dropped because a list
// failed would not come again. The worker here is found through the hostname
// label only, so each of the lists is needed.
func TestAWakeOutlivesAListThatFails(t *testing.T) {
	for name, kind := range map[string]client.ObjectList{
		"storage nodes": &simplyblockv1alpha2.StorageNodeList{},
		"workers":       &corev1.NodeList{},
		"clusters":      &simplyblockv1alpha2.StorageClusterList{},
	} {
		t.Run(name, func(t *testing.T) {
			node := aHeldNode()
			node.Spec.WorkerNode = "worker-1.example.internal"
			worker := aWorker(node.Spec.WorkerNode, true)
			worker.Labels = map[string]string{corev1.LabelHostname: opsWorker}
			r := aPodWatcher(t, node, worker)
			failingLists(r, 1, kind)

			got := namesOf(r.nodesOfPod(context.Background(), aRefusedSpdkPod()))
			if !slices.Equal(got, []string{"a-cluster-worker-1-0"}) {
				t.Errorf("woke %v, want the node once the list can be read", got)
			}
		})
	}
}

// The operator's stop ends the wait for a list that never comes.
func TestAWakeThatCannotBeMappedEndsWithTheOperator(t *testing.T) {
	r := aPodWatcher(t, aHeldNode())
	failingLists(r, 1000, &simplyblockv1alpha2.StorageNodeList{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if got := r.nodesOfPod(ctx, aRefusedSpdkPod()); len(got) != 0 {
		t.Errorf("woke %v from a list that failed", got)
	}
}
