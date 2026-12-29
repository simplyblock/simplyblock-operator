// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Kubernetes-side failure a storage node's own status cannot show.
//
// Every other reason a node is held is one the operator or the control plane
// knows: the cluster has no UUID, the worker's API does not answer, no slot is
// free. A pod the scheduler has refused is none of those. The backend never
// hears of the node, the worker looks healthy, and the operator sits in
// CheckingHost until its deadline with nothing to say beyond that the host is
// unreachable. That is true, and it names the symptom rather than the cause.
//
// The scheduler has already written the cause down, in the message of the pod's
// PodScheduled condition, and it is specific: which nodes it considered and what
// each of them was short of. This file copies that sentence onto the StorageNode,
// where the administrator looking at the stalled worker is already looking.
//
// design-storagenode.md §13.1 is the specification for the event.

package node

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// objectNameField is the field a DaemonSet pod's node affinity is written
// against. k8s.io/api declares no constant for it, and the DaemonSet controller
// writes this literal.
const objectNameField = "metadata.name"

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// reportPodScheduling announces a pod of this node that cannot be placed on its
// worker: the node agent's, or the SPDK pod the control plane creates for it.
//
// It reports rather than decides: a node whose pod is unplaceable is already
// held by whichever step is waiting on the worker, and failing it here would
// turn a condition that resolves when somebody frees capacity into one that
// needs the object recreated.
//
// The SPDK pod is the one a node add waits on. The control plane creates it
// through the agent and then dials the port it is to serve, so a pod the
// scheduler refused reaches the node as a node add that fails on a refused
// connection, attempt after attempt (simplyblock-operator#1315).
//
// An unreadable pod list says nothing, because the alternative is announcing a
// scheduling failure on the strength of not having looked.
func (r *StorageNodeReconciler) reportPodScheduling(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) {
	kinds := []struct {
		name   string
		labels client.MatchingLabels
	}{
		{"storage-node pod", client.MatchingLabels{
			kube.LabelApp:                kube.AppStorageNode,
			kube.LabelSimplyblockCluster: node.Spec.ClusterRef,
		}},
	}
	// An SPDK pod is selected by its role alone, because its cluster label
	// carries the backend's UUID, which a node that is still being added may
	// not be able to name. Nothing on it says which node of a worker it is for
	// either, and a worker can carry several. So only a node that can be
	// waiting for a pod of its own reads it (awaitsItsSpdkPod).
	if awaitsItsSpdkPod(node.Status.Phase) {
		kinds = append(kinds, struct {
			name   string
			labels client.MatchingLabels
		}{"SPDK pod", client.MatchingLabels{utils.LabelRole: utils.LabelSpdkProxyRole}})
	}
	workers := r.workerNames(ctx, node.Spec.WorkerNode)
	for _, kind := range kinds {
		var pods corev1.PodList
		if err := r.List(ctx, &pods, client.InNamespace(node.Namespace), kind.labels); err != nil {
			continue
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			// A pod on its way out keeps the condition it had, and says nothing
			// about the one that replaces it.
			if !pod.DeletionTimestamp.IsZero() || !slices.Contains(workers, podWorker(pod)) {
				continue
			}
			message, refused := podSchedulingRefusal(pod)
			if !refused {
				continue
			}
			r.emit(node, corev1.EventTypeWarning, PodSchedulingFailed,
				"the "+kind.name+" "+pod.Name+" cannot be placed on "+
					node.Spec.WorkerNode+": "+message)
			return
		}
	}
}

// awaitsItsSpdkPod reports whether a node in this phase can be waiting for an
// SPDK pod of its own: before the operator has set a phase, while the node is
// added or restarted (Pending, Provisioning), and Failed, which is also a
// provisioning that does not complete.
//
// The phases are listed rather than the serving ones excluded. Online and
// Degraded both serve I/O, so they have their pod and a refused one on their
// worker is a sibling's; Removing and Removed wait for none. Offline waits for
// none either: it is the reading of suspended, offline, and a shutdown in
// progress (phaseOf), and a restart is read as Provisioning from the moment
// the control plane claims it, which is before it creates the pod. A node that
// was shut down would otherwise carry its sibling's warning for as long as it
// is down (second review of simplyblock-operator#1319). A phase added
// later is silent until it is listed here, which is the safe side: a warning on
// the wrong node sends the administrator to a node that has nothing wrong.
//
// Two nodes of one worker that are both in a listed phase each announce the
// other's pod. Nothing on the StorageNode names the RPC port the pod's name
// carries, so the two cannot be told apart from here.
func awaitsItsSpdkPod(phase simplyblockv1alpha2.StorageNodePhase) bool {
	switch phase {
	case "",
		simplyblockv1alpha2.StorageNodePhasePending,
		simplyblockv1alpha2.StorageNodePhaseProvisioning,
		simplyblockv1alpha2.StorageNodePhaseFailed:
		return true
	default:
		return false
	}
}

// workerNames is what a pod may call the worker: the Node's name, and its
// hostname label where the two differ, as they do on fleets whose nodes are
// named by their FQDN. The SPDK pod is pinned by the label. A Node that cannot
// be read leaves the name alone.
func (r *StorageNodeReconciler) workerNames(ctx context.Context, worker string) []string {
	names := []string{worker}
	var object corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: worker}, &object); err != nil {
		return names
	}
	if hostname := object.Labels[corev1.LabelHostname]; hostname != "" && hostname != worker {
		names = append(names, hostname)
	}
	return names
}

// podWorker is the worker a storage-node pod belongs to.
//
// It is not spec.nodeName, because a pod that has not been placed has no node
// name and being unplaced is the case this file exists for. The DaemonSet
// controller writes the worker into the pod's node affinity as a metadata.name
// match field and leaves the binding to the scheduler, so an unplaced pod names
// its worker there and nowhere else.
//
// The SPDK pod is no DaemonSet's. The control plane pins it with a node selector
// on the hostname label, which the caller compares with the worker's own label
// as well as with its name. The selector is read before the affinity, so the
// agent's pod would go by it too: the agent DaemonSet sets no hostname node
// selector, and one that did would name the same worker.
func podWorker(pod *corev1.Pod) string {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	if hostname := pod.Spec.NodeSelector[corev1.LabelHostname]; hostname != "" {
		return hostname
	}
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil ||
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	terms := affinity.NodeAffinity.
		RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for _, term := range terms {
		for _, field := range term.MatchFields {
			if field.Key != objectNameField ||
				field.Operator != corev1.NodeSelectorOpIn ||
				len(field.Values) != 1 {
				continue
			}
			return field.Values[0]
		}
	}
	return ""
}

// podSchedulingRefusal reports whether the scheduler has refused this pod, and
// what it said.
//
// Only Unschedulable counts. A gated pod carries the same false condition and is
// one the scheduler has not yet been asked about, so announcing it would raise a
// warning for every pod on its way to running rather than for one that is stuck.
func podSchedulingRefusal(pod *corev1.Pod) (string, bool) {
	for _, condition := range pod.Status.Conditions {
		if condition.Type != corev1.PodScheduled ||
			condition.Status != corev1.ConditionFalse ||
			condition.Reason != corev1.PodReasonUnschedulable {
			continue
		}
		return condition.Message, true
	}
	return "", false
}
