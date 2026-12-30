// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package twonode

import (
	"context"
	"slices"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// storageNodes returns the cluster's StorageNodes, and apart from them the
// removed ones whose worker is left with a fence nobody withdraws.
//
// A removed node is not one of the cluster's: its object keeps the UUID it had
// and the worker it ran on, and the worker may run the node that replaced it.
// Until a node with a backend node of its own is there, nothing follows the
// fence of the worker, and what this controller put on it is withdrawn by the
// removed node. A node of another arbitrated cluster counts as well: the fence
// may be that cluster's, and it withdraws it itself.
func (r *ArbitrationReconciler) storageNodes(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) (nodes, vacated []simplyblockv1alpha2.StorageNode, err error) {
	var list simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &list); err != nil {
		return nil, nil, err
	}
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(ctx, &clusters); err != nil {
		return nil, nil, err
	}
	own := client.ObjectKeyFromObject(cluster)
	arbitrated := map[client.ObjectKey]bool{own: true}
	for i := range clusters.Items {
		if other := &clusters.Items[i]; arbitrationOn(other) {
			arbitrated[client.ObjectKeyFromObject(other)] = true
		}
	}

	followed := map[string]bool{}
	for _, n := range list.Items {
		of := client.ObjectKey{Namespace: n.Namespace, Name: n.Spec.ClusterRef}
		removed := n.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved
		if !removed && n.Status.UUID != "" && arbitrated[of] {
			followed[n.Spec.WorkerNode] = true
		}
		switch {
		case of != own:
		case removed:
			vacated = append(vacated, n)
		default:
			nodes = append(nodes, n)
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	vacated = slices.DeleteFunc(vacated, func(n simplyblockv1alpha2.StorageNode) bool {
		return followed[n.Spec.WorkerNode]
	})
	return nodes, vacated, nil
}

// arbitrationOn reports whether the two-node arbiter decides for a cluster.
func arbitrationOn(cluster *simplyblockv1alpha2.StorageCluster) bool {
	return cluster.Spec.ClusterMode == simplyblockv1alpha2.ClusterModeDual &&
		ptr.BoolFromOrFalse(cluster.Spec.EnableArbitration)
}

// withdraw takes what this controller put on the nodes' workers off them.
func (r *ArbitrationReconciler) withdraw(ctx context.Context, nodes []simplyblockv1alpha2.StorageNode) error {
	if err := r.applyTaints(ctx, nodes, nil, 0); err != nil {
		return err
	}
	return r.clearStorageFenced(ctx, nodes)
}

// applyTaints puts the storage-fenced taint with the epoch on the fenced
// Kubernetes nodes and removes it from the others among the cluster's nodes.
func (r *ArbitrationReconciler) applyTaints(
	ctx context.Context, nodes []simplyblockv1alpha2.StorageNode, fenced map[string]bool, epoch int64,
) error {
	for _, sn := range nodes {
		name := sn.Spec.WorkerNode
		if name == "" {
			continue
		}
		var node corev1.Node
		if err := r.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		want := fenced[name]
		taints := withoutTaint(node.Spec.Taints, simplyblockv1alpha2.TaintStorageFenced)
		if want {
			taints = append(taints, corev1.Taint{Key: simplyblockv1alpha2.TaintStorageFenced,
				Value: strconv.FormatInt(epoch, 10), Effect: corev1.TaintEffectNoExecute})
		}
		if equality.Semantic.DeepEqual(taints, node.Spec.Taints) {
			continue
		}
		base := node.DeepCopy()
		node.Spec.Taints = taints
		if err := r.Patch(ctx, &node, client.MergeFrom(base)); err != nil {
			return err
		}
	}
	return nil
}

// reportRemediation writes what Kubernetes knows about each node's host onto
// its StorageNode, for the arbiter to read as fencing evidence.
func (r *ArbitrationReconciler) reportRemediation(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, nodes []simplyblockv1alpha2.StorageNode,
) error {
	for i := range nodes {
		sn := &nodes[i]
		if sn.Spec.WorkerNode == "" {
			continue
		}
		var node corev1.Node
		if err := r.Get(ctx, client.ObjectKey{Name: sn.Spec.WorkerNode}, &node); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		rem := &simplyblockv1alpha2.NodeRemediationStatus{NodeNotReady: !nodeReady(&node)}
		if prev := sn.Status.Remediation; prev != nil {
			rem.ReportedHostNQNs = prev.ReportedHostNQNs
		}
		for _, t := range node.Spec.Taints {
			switch t.Key {
			case simplyblockv1alpha2.TaintOutOfService:
				rem.OutOfService = true
			case simplyblockv1alpha2.TaintStorageFenced:
				rem.StorageFencedEpoch, _ = strconv.ParseInt(t.Value, 10, 64)
			}
		}
		// Positive fencing evidence is out-of-service only: NotReady is also what
		// a partition looks like, and the storage-fenced taint is the arbiter's
		// own verdict. So is an out-of-service taint the storage fence
		// remediation set: it follows the arbiter's host fence, and reported as
		// evidence it would make the arbiter treat the healed node as gone again.
		// Reported when it changes; a failed report keeps the last accepted
		// value, so the next reconcile retries.
		evidence := rem.OutOfService &&
			node.Annotations[simplyblockv1alpha2.AnnoOutOfServiceBy] != simplyblockv1alpha2.OutOfServiceByStorageFence
		prev := sn.Status.Remediation
		if prev != nil {
			rem.ReportedFenced = prev.ReportedFenced
		}
		if sn.Status.UUID != "" && (rem.ReportedFenced == nil || *rem.ReportedFenced != evidence) {
			if err := r.API.ReportFencing(ctx, cluster, sn.Status.UUID, evidence); err == nil {
				v := evidence
				rem.ReportedFenced = &v
			}
		}
		if prev != nil && prev.OutOfService == rem.OutOfService && prev.NodeNotReady == rem.NodeNotReady &&
			prev.StorageFencedEpoch == rem.StorageFencedEpoch && boolPtrEq(prev.ReportedFenced, rem.ReportedFenced) {
			continue
		}
		now := metav1.NewTime(r.now())
		rem.ObservedAt = &now
		base := sn.DeepCopy()
		sn.Status.Remediation = rem
		if err := r.Status().Patch(ctx, sn, client.MergeFrom(base)); err != nil {
			return err
		}
	}
	return nil
}

// withMessage is the cluster's arbitration status as it stands, with message
// in place of its last one: for a pass that cannot apply a verdict, whose
// taints, and so whose fenced nodes, are left as they were. The workers of the
// vacated nodes are the exception: their fence was withdrawn on this pass.
func withMessage(
	cluster *simplyblockv1alpha2.StorageCluster, message string, vacated []simplyblockv1alpha2.StorageNode,
) *simplyblockv1alpha2.ArbitrationStatus {
	st := cluster.Status.Arbitration.DeepCopy()
	if st == nil {
		st = &simplyblockv1alpha2.ArbitrationStatus{}
	}
	st.Message = message
	for _, n := range vacated {
		st.FencedNodes = slices.DeleteFunc(st.FencedNodes, func(worker string) bool {
			return worker == n.Spec.WorkerNode
		})
		st.HostFences = slices.DeleteFunc(st.HostFences, func(fence simplyblockv1alpha2.HostFenceStatus) bool {
			return fence.Node == n.Spec.WorkerNode
		})
	}
	return st
}

// setStatus records the arbiter's state on the cluster when it changed.
func (r *ArbitrationReconciler) setStatus(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, st *simplyblockv1alpha2.ArbitrationStatus,
	nodes []simplyblockv1alpha2.StorageNode,
) error {
	prev := cluster.Status.Arbitration
	if st == nil && prev == nil {
		forgetArbitration(cluster.Name)
		return nil
	}
	if st != nil && prev != nil {
		cmp := prev.DeepCopy()
		cmp.ObservedAt = nil
		if equality.Semantic.DeepEqual(cmp, st) {
			// Nothing to write, but a restarted operator's gauges are empty.
			recordArbitration(cluster.Name, st)
			return nil
		}
	}
	if st != nil {
		now := metav1.NewTime(r.now())
		st.ObservedAt = &now
	}
	base := cluster.DeepCopy()
	cluster.Status.Arbitration = st
	if err := r.Status().Patch(ctx, cluster, client.MergeFrom(base)); err != nil {
		return err
	}
	recordArbitration(cluster.Name, st)
	r.announce(cluster, prev, st, nodes)
	return nil
}

func withoutTaint(taints []corev1.Taint, key string) []corev1.Taint {
	out := make([]corev1.Taint, 0, len(taints))
	for _, t := range taints {
		if t.Key != key {
			out = append(out, t)
		}
	}
	return out
}

func boolPtrEq(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
	return out
}
