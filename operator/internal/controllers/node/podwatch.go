// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What wakes a storage node when a pod of its worker is refused.
//
// podscheduling.go copies the scheduler's refusal onto the StorageNode, and did
// so only when the node was reconciled for another reason, usually its periodic
// requeue. The warning trailed the refusal by up to that long, and a node whose
// provisioning has failed is not requeued at all, so it waited for something
// else to happen (simplyblock-operator#1341).
//
// A storage-node pod's status changes for as long as the pod lives, so the watch
// lets through two moments only: the scheduler begins to refuse the pod, and it
// stops.

package node

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// spdkPodNodeLabel is the label an SPDK pod carries the UUID of its storage
// node in (sbcli#1965). A control plane from before the label sets none, and
// such a pod is told from its siblings by its port (isSpdkPodOf).
const spdkPodNodeLabel = "simplyblock.io/storage-node"

// isSpdkPod reports whether the control plane created this pod for a node's
// SPDK process.
func isSpdkPod(pod client.Object) bool {
	return pod.GetLabels()[utils.LabelRole] == utils.LabelSpdkProxyRole
}

// isRefusedNodePod reports whether the object is a pod reportPodScheduling
// reads, a node's SPDK pod or the agent's, that the scheduler has refused.
func isRefusedNodePod(object client.Object) bool {
	pod, ok := object.(*corev1.Pod)
	if !ok || (!isSpdkPod(pod) && pod.Labels[kube.LabelApp] != kube.AppStorageNode) {
		return false
	}
	_, refused := podSchedulingRefusal(pod)
	return refused
}

// refusalChanged passes a storage-node pod when the scheduler begins to refuse
// it and when the refusal ends, by a placement or with the pod.
//
// A pod that is created refused passes, which is also how the pods found at the
// operator's start arrive. A new message for a pod that stays refused does not:
// it counts the nodes of the whole cluster, so it changes whenever one joins or
// drains, and a pass the node makes anyway announces the current one.
func refusalChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isRefusedNodePod(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isRefusedNodePod(e.ObjectOld) != isRefusedNodePod(e.ObjectNew)
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return isRefusedNodePod(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// nodesOfPod enqueues the storage nodes a pod can be about.
//
// The predicate passes a refusal once, so a list that fails is read again until
// it answers or the operator stops. That holds up only the pods behind this
// one, which need the same lists.
func (r *StorageNodeReconciler) nodesOfPod(
	ctx context.Context, object client.Object,
) []reconcile.Request {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return nil
	}
	var nodes []simplyblockv1alpha2.StorageNode
	// The one error is the end of ctx, and the operator's next start finds the
	// pod again.
	_ = wait.PollUntilContextCancel(ctx, nodeAdvance, true,
		func(ctx context.Context) (bool, error) {
			var err error
			if nodes, err = r.nodesPodIsAbout(ctx, pod); err != nil {
				logf.FromContext(ctx).Error(err,
					"the nodes of a refused pod could not be read; trying again", "pod", pod.Name)
			}
			return err == nil, nil
		})
	return requestsFor(nodes)
}

// nodesPodIsAbout is the nodes of the pod's cluster on the pod's worker, and
// only the one the pod names where one of them carries that UUID.
//
// Each node that is woken decides in its own pass whether the pod is its own
// (isSpdkPodOf): a pod that names a node no object carries can be the pod of an
// add under way, and which of the worker's nodes that add is for is not known
// here. The node that gains the UUID later is woken by that very status write.
func (r *StorageNodeReconciler) nodesPodIsAbout(
	ctx context.Context, pod *corev1.Pod,
) ([]simplyblockv1alpha2.StorageNode, error) {
	clusters, err := r.clustersCalled(ctx, pod)
	if err != nil {
		return nil, err
	}
	workers, err := r.workersCalled(ctx, pod)
	if err != nil {
		return nil, err
	}
	nodes, err := r.nodesOnWorkers(ctx, workers, client.InNamespace(pod.Namespace))
	if err != nil {
		return nil, err
	}
	nodes = slices.DeleteFunc(nodes, func(node simplyblockv1alpha2.StorageNode) bool {
		return !slices.Contains(clusters, node.Spec.ClusterRef)
	})
	if named := pod.Labels[spdkPodNodeLabel]; named != "" {
		for i := range nodes {
			if nodes[i].Status.UUID == named {
				return nodes[i : i+1], nil
			}
		}
	}
	return nodes, nil
}

// clustersCalled is the names of the StorageCluster objects a pod can belong
// to: the one the agent's pod is labeled with, and those whose UUID the SPDK
// pod carries.
func (r *StorageNodeReconciler) clustersCalled(
	ctx context.Context, pod *corev1.Pod,
) ([]string, error) {
	if !isSpdkPod(pod) {
		return []string{pod.Labels[kube.LabelSimplyblockCluster]}, nil
	}
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(ctx, &clusters, client.InNamespace(pod.Namespace)); err != nil {
		return nil, fmt.Errorf("list the clusters of pod %s: %w", pod.Name, err)
	}
	var names []string
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		if cluster.Status.UUID != "" && spdkPodCarriesCluster(pod, cluster) {
			names = append(names, cluster.Name)
		}
	}
	return names, nil
}

// workersCalled is the Node names the worker a pod names can stand for, the
// reverse of workerNames.
//
// The agent's pod names its worker by the Node's name. The SPDK pod is pinned
// by the hostname label, which is the Node's name on most fleets and is not on
// those that name their nodes by FQDN, so the Nodes carrying that label are
// asked for as well.
func (r *StorageNodeReconciler) workersCalled(
	ctx context.Context, pod *corev1.Pod,
) ([]string, error) {
	workers := []string{podWorker(pod)}
	if !isSpdkPod(pod) {
		return workers, nil
	}
	var labeled corev1.NodeList
	err := r.List(ctx, &labeled, client.MatchingLabels{corev1.LabelHostname: workers[0]})
	if err != nil {
		return nil, fmt.Errorf("list the workers called %s: %w", workers[0], err)
	}
	for i := range labeled.Items {
		workers = append(workers, labeled.Items[i].Name)
	}
	return workers, nil
}
