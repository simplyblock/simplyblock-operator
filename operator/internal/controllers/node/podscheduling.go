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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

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
// What cannot be read says nothing, because the alternative is announcing a
// scheduling failure on the strength of not having looked. The error is for the
// caller to come back: the pod stays as it is, so nothing else would ask again.
func (r *StorageNodeReconciler) reportPodScheduling(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) error {
	// The agent's pod is a DaemonSet's, which names its worker by the Node's
	// name and by nothing else.
	agents := client.MatchingLabels{
		kube.LabelApp:                kube.AppStorageNode,
		kube.LabelSimplyblockCluster: node.Spec.ClusterRef,
	}
	announced, agentErr := r.announceRefusedPod(ctx, node, "storage-node pod", agents,
		[]string{node.Spec.WorkerNode}, nil)
	if announced {
		return nil
	}

	// An SPDK pod exists only for a cluster the control plane has created: the
	// operator posts a node add with the cluster's UUID, and the control plane
	// labels the pod with it. Until there is one, no SPDK pod is this cluster's.
	if cluster == nil || cluster.Status.UUID == "" {
		return agentErr
	}
	_, spdkErr := r.announceRefusedPod(ctx, node, "SPDK pod",
		client.MatchingLabels{utils.LabelRole: utils.LabelSpdkProxyRole},
		r.workerNames(ctx, node.Spec.WorkerNode),
		func(pod *corev1.Pod) (bool, error) { return r.isSpdkPodOf(ctx, pod, node, cluster) })
	return errors.Join(agentErr, spdkErr)
}

// announceRefusedPod announces the first pod of the selection that is pinned to
// one of the worker's names, has been refused by the scheduler, and passes mine
// where one is given. It reports whether it announced one, and where it did not,
// what kept it from telling.
func (r *StorageNodeReconciler) announceRefusedPod(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	kind string,
	labels client.MatchingLabels,
	workers []string,
	mine func(*corev1.Pod) (bool, error),
) (bool, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(node.Namespace), labels); err != nil {
		return false, fmt.Errorf("list the pods to look for a refused %s: %w", kind, err)
	}
	var unread error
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
		if mine != nil {
			own, err := mine(pod)
			if err != nil {
				unread = fmt.Errorf("tell whose pod %s is: %w", pod.Name, err)
			}
			if !own {
				continue
			}
		}
		r.emit(node, corev1.EventTypeWarning, PodSchedulingFailed,
			"the "+kind+" "+pod.Name+" cannot be placed on "+
				node.Spec.WorkerNode+": "+message)
		return true, nil
	}
	return false, unread
}

// isSpdkPodOf reports whether an SPDK pod on this node's worker is this node's
// own. A worker can carry several nodes, so the test has four parts.
//
// The cluster. Two clusters can share a namespace, and every pod carries the
// UUID of its own (spdkPodCarriesCluster).
//
// The node the pod names, where it names one (spdkPodNodeLabel). A node that
// has its UUID compares the two and asks nobody else. One that is still being
// added has none to compare (isPodOfThisAdd).
//
// The port, for a pod that names no node, where the node knows its own: the
// pod of that port is the node's, whatever its phase, and no other pod is. A
// node that is leaving is the exception throughout. Its port is free for the
// node that replaces it, so it announces nothing.
//
// The phase, where neither decides (rpcPortOf): a node being added for the
// first time, or one the control plane no longer reports. It can only be
// waiting for a pod in the phases of awaitsItsSpdkPod, and the pods of siblings
// that do know their port are theirs. That holds for a pod that names a node
// too: a sibling's add that is retried has a new UUID on the port it had, while
// the sibling's object still carries the old one.
//
// What cannot be read is an error and never a yes: a warning on the wrong node
// sends the administrator to a node that has nothing wrong.
func (r *StorageNodeReconciler) isSpdkPodOf(
	ctx context.Context,
	pod *corev1.Pod,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (bool, error) {
	if isLeaving(node.Status.Phase) || !spdkPodCarriesCluster(pod, cluster) {
		return false, nil
	}
	named := pod.Labels[spdkPodNodeLabel]
	if named != "" && node.Status.UUID != "" {
		return named == node.Status.UUID, nil
	}
	if port, known := rpcPortOf(node); known {
		return spdkPodPort(pod) == port, nil
	}
	if !awaitsItsSpdkPod(node.Status.Phase) {
		return false, nil
	}

	siblings, err := r.clusterNodeObjects(ctx, node)
	if err != nil {
		return false, err
	}
	for i := range siblings {
		sibling := &siblings[i]
		if sibling.Name == node.Name {
			continue
		}
		if named != "" && sibling.Status.UUID == named {
			return false, nil
		}
		port, known := rpcPortOf(sibling)
		if known && port == spdkPodPort(pod) &&
			sibling.Spec.WorkerNode == node.Spec.WorkerNode && !isLeaving(sibling.Status.Phase) {
			return false, nil
		}
	}
	if named == "" {
		return true, nil
	}
	return r.isPodOfThisAdd(ctx, named, node, cluster)
}

// isPodOfThisAdd reports whether a pod that names a backend node no object
// carries can be the pod of a node object that has no UUID yet.
//
// One the control plane reports, added by hand or forgotten by its object, is
// this node's where it fills this node's slot, which is what the add takes over.
// One the control plane does not report is an add under way: the control plane
// picks the UUID, starts the pod, and records the node once the pod serves. Two
// nodes of one worker that are both being added for the first time therefore
// each announce the other's pod.
func (r *StorageNodeReconciler) isPodOfThisAdd(
	ctx context.Context,
	named string,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (bool, error) {
	_, reported, err := r.nodeReading(ctx, cluster.Status.UUID, named)
	if err != nil {
		return false, err
	}
	if !reported {
		return true, nil
	}
	inSlot, found, err := r.matchBackendNode(ctx, node, cluster)
	return err == nil && found && inSlot.UUID == named, err
}

// isLeaving reports whether the node is being removed or has been. Such a node
// waits for no pod, and the port it had may already be another node's.
func isLeaving(phase simplyblockv1alpha2.StorageNodePhase) bool {
	return phase == simplyblockv1alpha2.StorageNodePhaseRemoving ||
		phase == simplyblockv1alpha2.StorageNodePhaseRemoved
}

// rpcPortOf is the RPC port of the node the control plane reports for this
// object, as an SPDK pod's app label writes it. A restart and a node that failed
// after it was online both know theirs.
//
// The port counts only while the object names a backend node. An object the
// control plane no longer reports goes back to provisioning without its UUID
// and with the ports it had, and the node added in its place may be given
// another port. The status can also carry a port that is none, 0 or -1.
func rpcPortOf(node *simplyblockv1alpha2.StorageNode) (string, bool) {
	if node.Status.UUID == "" || node.Status.Ports == nil ||
		node.Status.Ports.Rpc == nil || *node.Status.Ports.Rpc <= 0 {
		return "", false
	}
	return strconv.Itoa(int(*node.Status.Ports.Rpc)), true
}

// spdkPodPort is the RPC port an SPDK pod serves, read from its app label, and
// empty for a pod that carries none.
func spdkPodPort(pod *corev1.Pod) string {
	port, _ := strings.CutPrefix(pod.Labels[spdkPodAppLabel], spdkPodAppPrefix)
	return port
}

// spdkPodCarriesCluster reports whether the control plane created this SPDK pod
// for the cluster.
//
// The pod's cluster label carries the full UUID. A control plane from before
// the label wrote the cluster only into the pod's name, so a pod without the
// label goes by its name, as it does where its address is published
// (spdkPodOfCluster).
func spdkPodCarriesCluster(pod *corev1.Pod, cluster *simplyblockv1alpha2.StorageCluster) bool {
	if labeled, found := pod.Labels[clusterLabel]; found {
		return labeled == cluster.Status.UUID
	}
	return spdkPodOfCluster(pod, cluster)
}

// awaitsItsSpdkPod reports whether a node that does not know its RPC port yet
// can be waiting for an SPDK pod of its own: before the operator has set a
// phase, while the node is added (Pending, Provisioning), and Failed, which is
// also a provisioning that does not complete.
//
// The phases are listed rather than the serving ones excluded. A phase added
// later is silent until it is listed here, which is the safe side: a warning on
// the wrong node sends the administrator to a node that has nothing wrong.
// Online and Degraded serve I/O and Offline was shut down, and each of them
// knows its port in practice, so this list is what remains for an object whose
// status has lost it.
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

// workerNames is what an SPDK pod may call the worker: the Node's name, and its
// hostname label where the two differ, as they do on fleets whose nodes are
// named by their FQDN. The control plane pins the SPDK pod by the label. A Node
// that cannot be read leaves the name alone.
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
