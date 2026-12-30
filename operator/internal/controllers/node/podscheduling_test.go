// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a node announces when the pod it runs in cannot be placed.
//
// A storage node that never comes up looks identical from the control plane's
// side whether its worker is wedged, its API is down, or Kubernetes never
// managed to start the pod at all. The last of those is the one the backend
// cannot see, and the scheduler has already written down exactly why.

package node

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// aPendingStoragePod is a storage-node pod the scheduler has looked at and
// refused. It has no spec.nodeName, because being unplaced is the whole point,
// and it names its worker the way the DaemonSet controller does.
func aPendingStoragePod(worker, reason, message string) *corev1.Pod {
	pod := aStoragePod(worker)
	pod.Spec.NodeName = ""
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key:      "metadata.name",
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{worker},
				}},
			}},
		},
	}}
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodPending,
		Conditions: []corev1.PodCondition{{
			Type:    corev1.PodScheduled,
			Status:  corev1.ConditionFalse,
			Reason:  reason,
			Message: message,
		}},
	}
	return pod
}

// aStoragePod is one the scheduler has placed.
func aStoragePod(worker string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "simplyblock-storage-node-" + worker,
			Namespace: "simplyblock",
			Labels: map[string]string{
				kube.LabelApp:                kube.AppStorageNode,
				kube.LabelSimplyblockCluster: "a-cluster",
				kube.LabelStorageNodeSet:     "a-cluster",
			},
		},
		Spec: corev1.PodSpec{NodeName: worker},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodScheduled,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

// aHeldNode is a node whose cluster has no UUID, so the reconcile reaches the
// hold of §4.2 and performs no control-plane call. The scheduling report is not
// part of provisioning, so this is the cheapest pass that carries it.
func aHeldNode() *simplyblockv1alpha2.StorageNode {
	node := &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "a-cluster-worker-1-0",
			Namespace:  "simplyblock",
			Finalizers: []string{NodeFinalizer},
		},
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			ClusterRef: "a-cluster",
			WorkerNode: "worker-1",
		},
	}
	return node
}

func aSchedulingReporter(
	t *testing.T, node *simplyblockv1alpha2.StorageNode, pods ...client.Object,
) *StorageNodeReconciler {
	t.Helper()
	scheme := testsupport.NewScheme(t, corev1.AddToScheme)
	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "a-cluster", Namespace: "simplyblock"},
	}
	objects := append([]client.Object{cluster, node}, pods...)
	apiClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(&simplyblockv1alpha2.StorageNode{}).
		WithIndex(&simplyblockv1alpha2.StorageNode{}, clusterRefField,
			func(o client.Object) []string {
				return []string{o.(*simplyblockv1alpha2.StorageNode).Spec.ClusterRef}
			}).
		Build()

	return &StorageNodeReconciler{
		Client:   apiClient,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(64),
		API:      aControlPlane(),
	}
}

// aCreatedCluster is the cluster of aHeldNode once the control plane has
// created it. An SPDK pod exists only for such a cluster, and carries its UUID:
// in full in its cluster label, and the first six characters in its name.
func aCreatedCluster() *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "a-cluster", Namespace: "simplyblock"},
		Status:     simplyblockv1alpha2.StorageClusterStatus{UUID: aClusterUUID},
	}
}

const aClusterUUID = "b42229c1-7d0e-4c55-9a3f-0e6d5a1f2b3c"

// reportScheduling runs the report as the reconcile of a node of a created
// cluster does. The reconcile itself would go on to a node add.
func reportScheduling(r *StorageNodeReconciler, node *simplyblockv1alpha2.StorageNode) {
	_ = r.reportPodScheduling(context.Background(), node, aCreatedCluster())
}

func reconcileNode(t *testing.T, r *StorageNodeReconciler,
	node *simplyblockv1alpha2.StorageNode) {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(node),
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// The event exists so that a node holding for a reason the control plane cannot
// see says which reason it is.
func TestAnUnplaceablePodIsAnnouncedOnItsNode(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aPendingStoragePod("worker-1",
		corev1.PodReasonUnschedulable,
		"0/3 nodes are available: 1 Insufficient hugepages-2Mi."))

	reconcileNode(t, r, node)

	var announcement string
	for _, event := range drainReasons(r.Recorder.(*events.FakeRecorder)) {
		if strings.Contains(event, PodSchedulingFailed) {
			announcement = event
		}
	}
	if announcement == "" {
		t.Fatal("nothing announced PodSchedulingFailed, so the hold names no cause")
	}
	if !strings.Contains(announcement, "Insufficient hugepages-2Mi") {
		t.Errorf("the event says %q, want the scheduler's own reason in it", announcement)
	}
	if !strings.Contains(announcement, "worker-1") {
		t.Errorf("the event says %q, want the worker it could not be placed on", announcement)
	}
}

// A pod that is running is not news, and an event raised every pass for a
// healthy node is an alert nobody can act on.
func TestAPlacedPodIsAnnouncedNowhere(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"))

	reconcileNode(t, r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("a placed pod was announced as a scheduling failure")
	}
}

// The DaemonSet covers every worker of the cluster, so one node's reconcile sees
// every other node's pod. A failure on a different worker is a different node's
// event, and reporting it here would announce it once per node in the cluster.
func TestAnotherWorkersFailureIsNotThisNodes(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
		aPendingStoragePod("worker-2", corev1.PodReasonUnschedulable,
			"0/3 nodes are available: 1 Insufficient cpu."))

	reconcileNode(t, r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("another worker's unplaceable pod was announced on this node")
	}
}

// A gated pod is one the scheduler has not tried to place yet, which is a wait
// rather than a failure. Announcing it would raise a warning for every pod that
// passes through a scheduling gate on its way to running.
func TestAGatedPodIsAWaitRatherThanAFailure(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aPendingStoragePod("worker-1",
		corev1.PodReasonSchedulingGated, "Scheduling is blocked by a gate"))

	reconcileNode(t, r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("a gated pod was announced as a scheduling failure")
	}
}

// aPendingSpdkPod is the pod the control plane creates for a node's SPDK
// process, refused by the scheduler. Nothing owns it and no DaemonSet wrote its
// affinity: it names its worker in a node selector on the hostname label.
func aPendingSpdkPod(worker, message string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "snode-spdk-pod-4436-b42229",
			Namespace: "simplyblock",
			Labels: map[string]string{
				"app":           "spdk-app-4436",
				utils.LabelRole: utils.LabelSpdkProxyRole,
				clusterLabel:    aClusterUUID,
			},
		},
		Spec: corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: worker}},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonUnschedulable,
				Message: message,
			}},
		},
	}
}

// Regression: 2026-12-24, simplyblock-operator#1315. The agent's pod ran, the
// SPDK pod the node add created was refused for want of memory, and the node
// add failed six times over an hour with "Connection refused" on a port nothing
// was ever going to listen on. The node said NodeAddFailing and nothing else.
func TestAnUnplaceableSpdkPodIsAnnouncedOnItsNode(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"), aPendingSpdkPod("worker-1",
		"0/7 nodes are available: 1 Insufficient memory, 6 node(s) didn't match Pod's node affinity/selector."))

	reportScheduling(r, node)

	var announcement string
	for _, event := range drainReasons(r.Recorder.(*events.FakeRecorder)) {
		if strings.Contains(event, PodSchedulingFailed) {
			announcement = event
		}
	}
	if announcement == "" {
		t.Fatal("nothing announced PodSchedulingFailed for the SPDK pod, so the failing node add names no cause")
	}
	for _, want := range []string{"Insufficient memory", "worker-1", "snode-spdk-pod-4436-b42229"} {
		if !strings.Contains(announcement, want) {
			t.Errorf("the event says %q, want %q in it", announcement, want)
		}
	}
}

// Every node's reconcile lists every SPDK pod of the namespace, so the pod of
// another worker is another node's event.
func TestAnotherWorkersSpdkPodIsNotThisNodes(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
		aPendingSpdkPod("worker-2", "0/7 nodes are available: 1 Insufficient memory."))

	reportScheduling(r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("another worker's unplaceable SPDK pod was announced on this node")
	}
}

// An SPDK pod that was placed is a node add on its way.
func TestAPlacedSpdkPodIsAnnouncedNowhere(t *testing.T) {
	node := aHeldNode()
	pod := aPendingSpdkPod("worker-1", "")
	pod.Spec.NodeName = "worker-1"
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
	}}}
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"), pod)

	reportScheduling(r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("a placed SPDK pod was announced as a scheduling failure")
	}
}

// A worker can carry several nodes, and nothing on an SPDK pod says which one
// it is for. A node that serves has its pod, so a refused one on its worker is
// a sibling's, and a warning on the node serving I/O would name the wrong one.
// Degraded serves too. A node being removed, or removed, waits for no pod, and
// neither does one that is shut down: Offline is suspended, offline, and a
// shutdown in progress, and a restart reads as Provisioning from the moment the
// control plane claims it, before it creates the pod.
func TestANodeThatWaitsForNoSpdkPodIsNotToldOfASiblings(t *testing.T) {
	for _, phase := range []simplyblockv1alpha2.StorageNodePhase{
		simplyblockv1alpha2.StorageNodePhaseOnline,
		simplyblockv1alpha2.StorageNodePhaseDegraded,
		simplyblockv1alpha2.StorageNodePhaseOffline,
		simplyblockv1alpha2.StorageNodePhaseRemoving,
		simplyblockv1alpha2.StorageNodePhaseRemoved,
	} {
		t.Run(string(phase), func(t *testing.T) {
			node := aHeldNode()
			node.Status.Phase = phase
			r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
				aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

			reportScheduling(r, node)

			if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
				t.Errorf("a %s node was told of an unplaceable SPDK pod that cannot be its own", phase)
			}
		})
	}
}

// The phases in which a node can be waiting for its own SPDK pod: before the
// operator has set one, while it is added or restarted, and failed, which is
// also a provisioning that does not complete.
func TestANodeThatMayWaitForItsSpdkPodIsToldOfAnUnplaceableOne(t *testing.T) {
	for _, phase := range []simplyblockv1alpha2.StorageNodePhase{
		"",
		simplyblockv1alpha2.StorageNodePhasePending,
		simplyblockv1alpha2.StorageNodePhaseProvisioning,
		simplyblockv1alpha2.StorageNodePhaseFailed,
	} {
		t.Run("phase "+string(phase), func(t *testing.T) {
			node := aHeldNode()
			node.Status.Phase = phase
			r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
				aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

			reportScheduling(r, node)

			if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
				t.Errorf("a node in phase %q was not told of its unplaceable SPDK pod", phase)
			}
		})
	}
}

// The pod of a failed attempt lingers in Terminating with the condition it had,
// while the pod of the next attempt starts.
func TestAnSpdkPodOnItsWayOutIsAnnouncedNowhere(t *testing.T) {
	node := aHeldNode()
	pod := aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory.")
	pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	pod.Finalizers = []string{"test.simplyblock.io/held"}
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"), pod)

	reportScheduling(r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("an SPDK pod that is being deleted was announced as a scheduling failure")
	}
}

// The control plane pins the SPDK pod by the hostname label, and on a fleet
// whose nodes are named by their FQDN the label is the short name.
func TestAnSpdkPodPinnedByAHostnameLabelThatIsNotTheNodeNameIsAnnounced(t *testing.T) {
	node := aHeldNode()
	node.Spec.WorkerNode = "worker-1.example.internal"
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-1.example.internal",
		Labels: map[string]string{corev1.LabelHostname: "worker-1"},
	}}
	r := aSchedulingReporter(t, node, worker,
		aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

	reportScheduling(r, node)

	if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("nothing announced the SPDK pod pinned by the worker's hostname label")
	}
}

// Two clusters can share a namespace, and their SPDK pods share the role label.
// The pod of the other cluster on a worker both use is not this node's.
func TestAnSpdkPodOfAnotherClusterIsNotThisNodes(t *testing.T) {
	node := aHeldNode()
	pod := aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory.")
	pod.Name = "snode-spdk-pod-4436-0c1d2e"
	pod.Labels[clusterLabel] = "0c1d2e3f-1111-4222-8333-444455556666"
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"), pod)

	reportScheduling(r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("another cluster's unplaceable SPDK pod was announced on this node")
	}
}

// A control plane from before the cluster label wrote the cluster only into
// the pod's name, which ends in the first six characters of its UUID.
func TestAnSpdkPodWithoutAClusterLabelGoesByItsName(t *testing.T) {
	for name, announces := range map[string]bool{
		"snode-spdk-pod-4436-b42229": true,
		"snode-spdk-pod-4436-0c1d2e": false,
	} {
		t.Run(name, func(t *testing.T) {
			node := aHeldNode()
			pod := aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory.")
			pod.Name = name
			delete(pod.Labels, clusterLabel)
			r := aSchedulingReporter(t, node, aStoragePod("worker-1"), pod)

			reportScheduling(r, node)

			if got := announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed); got != announces {
				t.Errorf("the unlabeled pod %s was announced: %v, want %v", name, got, announces)
			}
		})
	}
}

// A cluster the control plane has not created has no SPDK pod, so one on the
// worker is another cluster's whatever it is called.
func TestAClusterWithoutAUUIDHasNoSpdkPodToAnnounce(t *testing.T) {
	node := aHeldNode()
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
		aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

	reconcileNode(t, r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("an SPDK pod was announced for a cluster that has no UUID yet")
	}
}

// aNodeOnPort is a second node of worker-1 that the control plane has reported,
// so its status carries the RPC port its SPDK pod is named by.
func aNodeOnPort(name string, port int32,
	phase simplyblockv1alpha2.StorageNodePhase) *simplyblockv1alpha2.StorageNode {
	node := aHeldNode()
	node.Name = name
	node.Status.Phase = phase
	node.Status.UUID = "5f0e7a52-0000-4000-8000-" + name[len(name)-1:] + "00000000000"
	node.Status.Ports = &simplyblockv1alpha2.StorageNodePorts{Rpc: &port}
	return node
}

// A node that knows its RPC port is told of the pod of that port and of no
// other, whatever its phase: a restart's pod is refused while the node reads
// Offline or Provisioning, and a sibling's pod is the sibling's.
func TestANodeThatKnowsItsPortIsToldOfThatPodOnly(t *testing.T) {
	for _, phase := range []simplyblockv1alpha2.StorageNodePhase{
		simplyblockv1alpha2.StorageNodePhaseProvisioning,
		simplyblockv1alpha2.StorageNodePhaseFailed,
		simplyblockv1alpha2.StorageNodePhaseOffline,
		simplyblockv1alpha2.StorageNodePhaseOnline,
	} {
		for port, announces := range map[int32]bool{4436: true, 4437: false} {
			t.Run(string(phase)+"/"+strconv.Itoa(int(port)), func(t *testing.T) {
				node := aNodeOnPort("a-cluster-worker-1-0", port, phase)
				r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
					aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

				reportScheduling(r, node)

				if got := announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed); got != announces {
					t.Errorf("a %s node on port %d was told of the pod of port 4436: %v, want %v",
						phase, port, got, announces)
				}
			})
		}
	}
}

// A node that is added for the first time does not know its port. The pod of a
// sibling on its worker that does know its port is the sibling's.
func TestANodeWithoutAPortIsNotToldOfThePodOfASiblingsPort(t *testing.T) {
	node := aHeldNode()
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4436,
		simplyblockv1alpha2.StorageNodePhaseProvisioning)
	r := aSchedulingReporter(t, node, sibling, aStoragePod("worker-1"),
		aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

	reportScheduling(r, node)
	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("a node without a port was told of the pod of its sibling's port")
	}

	reportScheduling(r, sibling)
	if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("the sibling was not told of the pod of its own port")
	}
}

// A sibling on another worker, or one that was removed, holds no port of this
// worker: every worker uses the same first port, and a removed node's port is
// free for the node that replaces it.
func TestAPortOfAnotherWorkerOrOfARemovedSiblingIsFree(t *testing.T) {
	elsewhere := aNodeOnPort("a-cluster-worker-2-0", 4436,
		simplyblockv1alpha2.StorageNodePhaseOnline)
	elsewhere.Spec.WorkerNode = opsTarget
	removed := aNodeOnPort("a-cluster-worker-1-1", 4436,
		simplyblockv1alpha2.StorageNodePhaseRemoved)
	for name, sibling := range map[string]*simplyblockv1alpha2.StorageNode{
		"another worker": elsewhere, "removed": removed,
	} {
		t.Run(name, func(t *testing.T) {
			node := aHeldNode()
			r := aSchedulingReporter(t, node, sibling, aStoragePod("worker-1"),
				aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

			reportScheduling(r, node)

			if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
				t.Error("the node was not told of its unplaceable SPDK pod")
			}
		})
	}
}

// A removed node keeps its port in its status, and the node that replaces it on
// the worker may be given the same one.
func TestANodeThatIsLeavingIsNotToldOfThePodOfItsOldPort(t *testing.T) {
	for _, phase := range []simplyblockv1alpha2.StorageNodePhase{
		simplyblockv1alpha2.StorageNodePhaseRemoving,
		simplyblockv1alpha2.StorageNodePhaseRemoved,
	} {
		t.Run(string(phase), func(t *testing.T) {
			node := aNodeOnPort("a-cluster-worker-1-0", 4436, phase)
			r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
				aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

			reportScheduling(r, node)

			if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
				t.Errorf("a %s node was told of the pod of the port it had", phase)
			}
		})
	}
}

// The agent's pod is pinned by the Node's name. A worker whose hostname label
// is another worker's Node name does not take that worker's agent pod for its
// own.
func TestAnAgentPodIsNotMatchedByTheHostnameLabel(t *testing.T) {
	node := aHeldNode()
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-1",
		Labels: map[string]string{corev1.LabelHostname: opsTarget},
	}}
	r := aSchedulingReporter(t, node, worker, aPendingStoragePod(opsTarget,
		corev1.PodReasonUnschedulable, "0/7 nodes are available: 1 Insufficient memory."))

	reconcileNode(t, r, node)

	if announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("another worker's agent pod was announced by way of the hostname label")
	}
}

// A node the control plane no longer reports goes back to provisioning with the
// ports of the node it was still in its status, and the node that is added in
// its place may be given another port. A port without a backend node behind it
// says nothing, so the node goes by its phase.
func TestAPortLeftFromAForgottenNodeIsNotTheNodesPort(t *testing.T) {
	node := aNodeOnPort("a-cluster-worker-1-0", 4437,
		simplyblockv1alpha2.StorageNodePhasePending)
	node.Status.UUID = ""
	r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
		aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

	reportScheduling(r, node)

	if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("a node going by a port left from a forgotten node was not told of its unplaceable SPDK pod")
	}
}

// The same holds for a sibling: the port left in its status is not one it
// holds, so the pod of that port is not known to be the sibling's.
func TestAPortLeftFromAForgottenSiblingHidesNoPod(t *testing.T) {
	node := aHeldNode()
	sibling := aNodeOnPort("a-cluster-worker-1-1", 4436,
		simplyblockv1alpha2.StorageNodePhasePending)
	sibling.Status.UUID = ""
	r := aSchedulingReporter(t, node, sibling, aStoragePod("worker-1"),
		aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

	reportScheduling(r, node)

	if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
		t.Error("a port left from a forgotten sibling hid the node's unplaceable SPDK pod")
	}
}

// The status can carry a port that is none: 0 where the control plane reported
// no port, and -1 where it never has. Neither names a pod.
func TestAPortThatIsNoneIsNotKnown(t *testing.T) {
	for _, port := range []int32{0, -1} {
		t.Run(strconv.Itoa(int(port)), func(t *testing.T) {
			node := aNodeOnPort("a-cluster-worker-1-0", port,
				simplyblockv1alpha2.StorageNodePhaseProvisioning)
			r := aSchedulingReporter(t, node, aStoragePod("worker-1"),
				aPendingSpdkPod("worker-1", "0/7 nodes are available: 1 Insufficient memory."))

			reportScheduling(r, node)

			if !announced(r.Recorder.(*events.FakeRecorder), PodSchedulingFailed) {
				t.Errorf("a node with port %d went by it and was not told of its unplaceable SPDK pod", port)
			}
		})
	}
}
