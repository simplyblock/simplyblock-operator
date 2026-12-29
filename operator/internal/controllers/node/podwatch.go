// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What wakes a storage node when a pod of its worker is refused.
//
// podscheduling.go copies the scheduler's refusal onto the StorageNode, and did
// so only when the node was reconciled for another reason: its periodic requeue
// while it is added, or a change of its cluster or worker. The warning could
// trail the refusal by a requeue, and a node that is not requeued, one that was
// shut down and whose restart's pod was refused, waited for something else to
// happen (simplyblock-operator#1341).
//
// A storage-node pod's status changes for as long as the pod lives, so the watch
// lets through one thing only: a change of what the scheduler says about
// placing it.

package node

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// spdkPodNodeLabel is the label an SPDK pod carries the UUID of its storage
// node in (sbcli#1965). A control plane from before the label sets none, and
// such a pod is told from its siblings by its port (spdkPodOfNode).
const spdkPodNodeLabel = "simplyblock.io/storage-node"

// isSpdkPod reports whether the control plane created this pod for a node's
// SPDK process.
func isSpdkPod(pod client.Object) bool {
	return pod.GetLabels()[utils.LabelRole] == utils.LabelSpdkProxyRole
}

// isStorageNodePod reports whether a pod is one reportPodScheduling reads: a
// node's SPDK pod, or the agent's.
func isStorageNodePod(pod client.Object) bool {
	return isSpdkPod(pod) || pod.GetLabels()[kube.LabelApp] == kube.AppStorageNode
}

// refusalOf is what the scheduler says about placing the object, and empty for
// a pod it has not refused.
func refusalOf(object client.Object) (string, bool) {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return "", false
	}
	return podSchedulingRefusal(pod)
}

// refusalChanged passes a storage-node pod whose refusal by the scheduler is
// new, has changed, or has gone.
//
// A pod that is created refused passes, which is also how the pods found at the
// operator's start arrive. A deleted pod does not: the event that was raised
// stays what it was, and nothing is left to announce.
func refusalChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			if !isStorageNodePod(e.Object) {
				return false
			}
			_, refused := refusalOf(e.Object)
			return refused
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !isStorageNodePod(e.ObjectNew) {
				return false
			}
			before, wasRefused := refusalOf(e.ObjectOld)
			after, isRefused := refusalOf(e.ObjectNew)
			return wasRefused != isRefused || before != after
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// nodesOfPod enqueues the storage nodes a pod can be about.
//
// An SPDK pod that names its node wakes that node. Any other pod wakes the
// nodes of its worker, and each of them decides in its own pass whether the pod
// is its own (spdkPodOfNode): a pod that names a node no object carries yet is
// the pod of an add under way, and which of the worker's nodes that add is for
// is not known here.
func (r *StorageNodeReconciler) nodesOfPod(
	ctx context.Context, object client.Object,
) []reconcile.Request {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return nil
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(pod.Namespace)); err != nil {
		return nil
	}
	if named := pod.Labels[spdkPodNodeLabel]; named != "" && isSpdkPod(pod) {
		for i := range nodes.Items {
			if nodes.Items[i].Status.UUID == named {
				return []reconcile.Request{{
					NamespacedName: client.ObjectKeyFromObject(&nodes.Items[i]),
				}}
			}
		}
	}

	workers := r.workersCalled(ctx, pod)
	var requests []reconcile.Request
	for i := range nodes.Items {
		if _, found := workers[nodes.Items[i].Spec.WorkerNode]; !found {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&nodes.Items[i]),
		})
	}
	return requests
}

// workersCalled is the set of Node names the worker a pod names can stand for,
// the reverse of workerNames.
//
// The agent's pod names its worker by the Node's name. The SPDK pod is pinned
// by the hostname label, which is the Node's name on most fleets and is not on
// those that name their nodes by FQDN, so the Nodes carrying that label are
// asked for as well. A list that cannot be read leaves the name as it is.
func (r *StorageNodeReconciler) workersCalled(
	ctx context.Context, pod *corev1.Pod,
) map[string]struct{} {
	worker := podWorker(pod)
	if worker == "" {
		return nil
	}
	workers := map[string]struct{}{worker: {}}
	if !isSpdkPod(pod) {
		return workers
	}
	var labeled corev1.NodeList
	err := r.List(ctx, &labeled, client.MatchingLabels{corev1.LabelHostname: worker})
	if err != nil {
		return workers
	}
	for i := range labeled.Items {
		workers[labeled.Items[i].Name] = struct{}{}
	}
	return workers
}
