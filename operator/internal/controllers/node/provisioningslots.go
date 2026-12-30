// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node-add slot: taking one, releasing it, and reaping the ones nobody will.
//
// A node add reboots its host, so the cluster caps how many may be outstanding at
// once. The cap used to be an election — every waiting node ordered the waiting
// workers and advanced if its own place was within the number free — which needs
// every node to be reading the same set. Reconciles are served from an informer
// cache, and a cache filled moments ago is not that set: a node whose siblings
// have not arrived yet elects itself, and so does every other one.
//
// A slot is therefore taken rather than deduced, and the record of who holds one
// lives in status.provisioningSlots on the StorageCluster. One list on one object
// is what makes the taking atomic: the append is an optimistic-locked patch, so
// exactly one node wins a given resourceVersion and the rest are told to count
// again. The same list on the six node objects could not do it, because six
// resourceVersions are six separate agreements.
//
// The ordering that used to be the cap stays, in awaitSlot, as what it can
// honestly be: a tie-break that keeps the same worker winning across passes so a
// node told to wait is not overtaken. Correctness is the patch.

package node

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// takeSlot records this node's hold on the cluster's node-add concurrency and
// reports whether it got one.
//
// The cluster passed in is the one this reconcile read, and its resourceVersion
// is what the patch is conditioned on. A cluster that moved since the read means
// somebody else took a slot in between, so the patch is refused and the caller
// counts again on the next pass rather than appending to a list it has not seen.
func (r *StorageNodeReconciler) takeSlot(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
	held []simplyblockv1alpha2.ProvisioningSlot,
	limit int32,
) (bool, error) {
	if int32(len(held)) >= limit {
		return false, nil
	}

	taking := append(slices.Clone(held), simplyblockv1alpha2.ProvisioningSlot{
		Worker:  node.Spec.WorkerNode,
		Node:    node.Name,
		TakenAt: metav1.Now(),
	})
	err := r.writeSlots(ctx, cluster, taking)
	if apierrors.IsConflict(err) {
		// Somebody else patched the list between this reconcile reading the
		// cluster and writing to it, which is the race the lock exists for and
		// not a failure. The count this node made is stale, so it makes it again
		// on the next pass rather than appending to a list it never saw.
		return false, nil
	}
	return err == nil, err
}

// releaseSlot gives up the slot this node holds, and only that one.
//
// A release that cleared the list would free whichever add happened to be
// running alongside this one, which is the same discipline the cluster operation
// lock is released under: an owner clears its own entry or nothing.
//
// It is called on every path that ends a node's add — the UUID arriving, the
// deadline running out, the object going away — and it is safe to call when no
// slot is held, because the list is then already what it should be.
func (r *StorageNodeReconciler) releaseSlot(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cluster simplyblockv1alpha2.StorageCluster
		key := types.NamespacedName{Name: node.Spec.ClusterRef, Namespace: node.Namespace}
		if err := r.Get(ctx, key, &cluster); err != nil {
			// A cluster that is gone holds no slots.
			return client.IgnoreNotFound(err)
		}

		kept := slices.DeleteFunc(
			slices.Clone(cluster.Status.ProvisioningSlots),
			func(slot simplyblockv1alpha2.ProvisioningSlot) bool {
				return slot.Node == node.Name
			})
		if len(kept) == len(cluster.Status.ProvisioningSlots) {
			return nil
		}
		return r.writeSlots(ctx, &cluster, kept)
	})
}

// heldSlots is the recorded list with the entries nobody will ever release
// removed.
//
// Three things end a hold without the holder getting to say so: the object is
// deleted, the add it was taken for has already produced a UUID, and the node has
// failed. None of them are reachable from the holder's own reconcile in the case
// that matters — a deleted object has no reconcile left — so the next node to ask
// for a slot is what collects them. A slot nothing reaps is a cap that never
// reopens.
func (r *StorageNodeReconciler) heldSlots(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) ([]simplyblockv1alpha2.ProvisioningSlot, error) {
	held := make([]simplyblockv1alpha2.ProvisioningSlot, 0, len(cluster.Status.ProvisioningSlots))
	for _, slot := range cluster.Status.ProvisioningSlots {
		var holder simplyblockv1alpha2.StorageNode
		key := types.NamespacedName{Name: slot.Node, Namespace: cluster.Namespace}
		if err := r.Get(ctx, key, &holder); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if addFinished(&holder) ||
			holder.Status.Phase == simplyblockv1alpha2.StorageNodePhaseFailed ||
			!holder.DeletionTimestamp.IsZero() {
			continue
		}
		held = append(held, slot)
	}
	return held, nil
}

// writeSlots patches the list under the resourceVersion the cluster was read at,
// which is the whole of the mutual exclusion.
func (r *StorageNodeReconciler) writeSlots(
	ctx context.Context,
	cluster *simplyblockv1alpha2.StorageCluster,
	slots []simplyblockv1alpha2.ProvisioningSlot,
) error {
	patch := client.MergeFromWithOptions(
		cluster.DeepCopy(), client.MergeFromWithOptimisticLock{})
	cluster.Status.ProvisioningSlots = slots
	if err := r.Status().Patch(ctx, cluster, patch); err != nil {
		return fmt.Errorf("record the node-add slots of cluster %s: %w", cluster.Name, err)
	}
	return nil
}

// slotHolderOn names the node that holds the slot taken for a worker, or is
// empty when none is. One add covers every socket of a worker, so a worker has
// one slot at most.
func slotHolderOn(slots []simplyblockv1alpha2.ProvisioningSlot, worker string) string {
	for _, slot := range slots {
		if slot.Worker == worker {
			return slot.Node
		}
	}
	return ""
}

// slotHolders is the workers currently holding a slot, which is what the
// FoundationDB rule and the blocked message are phrased over.
func slotHolders(slots []simplyblockv1alpha2.ProvisioningSlot) []string {
	workers := make([]string, 0, len(slots))
	for _, slot := range slots {
		workers = append(workers, slot.Worker)
	}
	slices.Sort(workers)
	return workers
}

// rankContenders orders the workers waiting for a slot, which is the order they
// take the free ones in.
//
// Without failure domains it is the workers' names. With them, the waiting
// workers are dealt into the domains with the fewest hosts first, so each add
// keeps the per-domain host counts within one of each other. The control plane
// refuses an expansion add that breaks that rule, and it refuses it inside the
// add task, after the POST was accepted: a worker sent from the domain that is
// ahead is retried there while it keeps the slot, and the worker that would have
// restored the balance waits behind it until the refused node's step runs out.
//
// A host is counted once the control plane has its node or an add for it is
// under way, the same hosts the control plane counts. A worker whose domain
// label is empty is ranked after every labeled one, because a cluster with
// failure domains refuses its add anyway.
func rankContenders(
	contenders []string,
	cluster *simplyblockv1alpha2.StorageCluster,
	nodes []simplyblockv1alpha2.StorageNode,
	holders []string,
) []string {
	slices.Sort(contenders)
	contenders = slices.Compact(contenders)
	if !ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) {
		return contenders
	}

	domainOf := make(map[string]string, len(nodes))
	hosts := map[string]map[string]bool{}
	count := func(worker string) {
		domain := domainOf[worker]
		if hosts[domain] == nil {
			hosts[domain] = map[string]bool{}
		}
		hosts[domain][worker] = true
	}
	// A removed node is read in neither loop. It keeps its object, with the
	// domain it had and the worker it ran on, and the control plane takes that
	// worker again under another domain: the node that replaces it says which.
	for i := range nodes {
		if nodes[i].Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			continue
		}
		domainOf[nodes[i].Spec.WorkerNode] = nodes[i].Spec.Config.FailureDomain
	}
	for i := range nodes {
		if nodes[i].Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			continue
		}
		if nodes[i].Status.UUID != "" || claimedWorker(&nodes[i]) {
			count(nodes[i].Spec.WorkerNode)
		}
	}
	for _, worker := range holders {
		count(worker)
	}

	ranked := make([]string, 0, len(contenders))
	remaining := slices.Clone(contenders)
	for len(remaining) > 0 {
		pick := 0
		for i := 1; i < len(remaining); i++ {
			if fewerHosts(domainOf[remaining[i]], domainOf[remaining[pick]], hosts) {
				pick = i
			}
		}
		worker := remaining[pick]
		ranked = append(ranked, worker)
		remaining = slices.Delete(remaining, pick, pick+1)
		count(worker)
	}
	return ranked
}

// fewerHosts reports whether domain a should be dealt a worker before domain b:
// a labeled domain before an unlabeled one, then the one with fewer hosts, then
// the name.
func fewerHosts(a, b string, hosts map[string]map[string]bool) bool {
	if (a == "") != (b == "") {
		return b == ""
	}
	if len(hosts[a]) != len(hosts[b]) {
		return len(hosts[a]) < len(hosts[b])
	}
	return a < b
}

// describeSlots renders the holders for the event that reports a node waiting,
// with how long each has been holding.
//
// The age is the part worth reading: a cap doing its job shows a slot seconds
// old, and a cap that has stuck shows one held for hours, and the two are the
// same event without it.
func describeSlots(slots []simplyblockv1alpha2.ProvisioningSlot) string {
	parts := make([]string, 0, len(slots))
	for _, slot := range slots {
		if slot.TakenAt.IsZero() {
			parts = append(parts, slot.Worker)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s for %s",
			slot.Worker, time.Since(slot.TakenAt.Time).Truncate(time.Second)))
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

// addFinished reports whether the add a slot was taken for is over.
//
// A node with no UUID has not been created at all, and one the control plane
// still reports as in_creation is being created now. Every other status is a
// node the control plane has finished with, whatever it then thinks of it: a
// node that came up and went unreachable has still had its add, and holding the
// cluster's only slot for it would stop the fleet for a node nothing is working
// on.
//
// The reading is StorageNode.AddFinished, which the hold on the task runner
// shares (StorageNode.AddInFlight), so the slot and the hold describe one add.
func addFinished(node *simplyblockv1alpha2.StorageNode) bool {
	return node.AddFinished()
}
