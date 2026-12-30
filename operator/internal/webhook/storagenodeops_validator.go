// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The StorageNodeOps guard: a validating webhook on DELETE that refuses to
// withdraw the record of an operation sitting on a step the graph declares no
// abort edge from.
//
// On CREATE it refuses a migration or a restart whose devices are not the
// cluster's class or are listed by another node of the worker they land on
// (admitMigration, admitRestart), a migration of a node naming its disks by
// their identity that names no device for the target, and a migration onto a
// worker where a node of the cluster holds the moved node's slot.
//
// The operation's finalizer is the other half of this, and it is the weaker
// half: it releases the node's lock and aborts the fan-out, but it runs only on
// a graceful delete. A `kubectl delete --force --grace-period=0` skips it
// entirely, and admission is the only thing left in the path.
//
// What that costs on this kind is specific. A migrate at Promoting has already
// activated the target host's devices, failed the origin's, and re-homed the
// logical volumes, so there is nothing to unwind and the operation is what
// finishes the relocation. The record is what carries the topology re-point that
// is still owed, and withdrawing it leaves spec.workerNode and the worker's
// labels describing a host the node no longer runs on, with nothing left that
// knows to correct them.
//
// Deletion is therefore never a way to express something spec.abort could not:
// both channels ask one graph, and this file asks it through
// node.UnabortableSteps rather than restating the answer. What it states here is
// only the prose, because a refusal has to say what the step is waiting for and
// a bool cannot.
//
// design-crd-model.md §3.1 and design-storagenode.md §11 are the specification.

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	nodecontroller "github.com/simplyblock/simplyblock-operator/internal/controllers/node"
	"github.com/simplyblock/simplyblock-operator/internal/deviceclaim"
)

// +kubebuilder:webhook:path=/validate-storage-simplyblock-io-v1alpha2-storagenodeops,mutating=false,failurePolicy=fail,sideEffects=None,groups=storage.simplyblock.io,resources=storagenodeops,verbs=create;delete,versions=v1alpha2,name=vstoragenodeops.simplyblock.io,admissionReviewVersions=v1

// StorageNodeOpsValidator refuses a delete that would strand a node operation
// mid-flight.
//
// failurePolicy=Fail, because the webhook server runs inside the operator pod:
// its availability tracks the operator's, and while the operator is down nothing
// advances an operation anyway.
//
// The DELETE guard reads no client. Everything that decision rests on is in the
// object being deleted, which is what makes the answer the same on every replica
// and immune to a stale cache.
type StorageNodeOpsValidator struct {
	// Client reads the operation's node, its cluster and the worker's nodes on
	// CREATE, for a migration or a restart that adds devices. The DELETE guard
	// never uses it.
	Client client.Reader
}

// undeletableNodeSteps says what each step with no abort edge is in the middle
// of. Which steps those are is node.UnabortableSteps's answer, and a test holds
// the two sets equal in both directions: an entry here for a step the graph can
// abort from refuses a delete the abort channel would have honored, and a
// missing entry admits the withdrawal of a record nothing else accounts for.
//
// Departing and Awaiting are not here. At both the operation watches a call the
// control plane carries out whether or not the record exists. The finalizer
// releases the lock, lists a Restart's added devices when the node is back
// already, and says they are unlisted when it is not. Refusing the delete there
// left a Restart whose restart had failed with no way out but its deadline
// (2026-12-22-restart-cr-wedge).
var undeletableNodeSteps = map[simplyblockv1alpha2.StorageNodeOpsStep]string{
	simplyblockv1alpha2.StorageNodeOpsStepMigratingDevices: "the control plane is rebuilding the " +
		"node's devices onto its peers, and there is no way back from the removal",
	simplyblockv1alpha2.StorageNodeOpsStepMigratingVolumes: "the node is shut down and its " +
		"volumes are moving off it, and there is no way back from the removal",
	simplyblockv1alpha2.StorageNodeOpsStepVerifying: "the node is shut down and being " +
		"emptied, and there is no way back from the removal",
	simplyblockv1alpha2.StorageNodeOpsStepRemoving: "the node is being taken out of the cluster",
	simplyblockv1alpha2.StorageNodeOpsStepAwaitingRemoval: "the control plane is taking the " +
		"node apart, and this operation is the only thing watching the removal finish",
	simplyblockv1alpha2.StorageNodeOpsStepRelocating: "the node is being restarted onto its " +
		"target host",
	simplyblockv1alpha2.StorageNodeOpsStepAwaitingNode: "the node is part-way through that " +
		"restart and this operation is the only thing watching it back",
	simplyblockv1alpha2.StorageNodeOpsStepPromoting: "the promote has activated the target " +
		"host's devices, failed the origin's, and re-homed the logical volumes, so the topology " +
		"re-point is all that is left and this record is what carries it",
	simplyblockv1alpha2.StorageNodeOpsStepShuttingDown: "the node is being taken down, for host " +
		"maintenance or for its removal",
	simplyblockv1alpha2.StorageNodeOpsStepReleasing: "the host is being handed over for " +
		"maintenance",
	simplyblockv1alpha2.StorageNodeOpsStepAwaitingHost: "the host is away, and this operation " +
		"is the only thing that will bring the node back from it",
	simplyblockv1alpha2.StorageNodeOpsStepRestarting: "the node is coming back from the " +
		"maintenance shutdown",
	simplyblockv1alpha2.StorageNodeOpsStepCleanup: "the labels and the disruption budget the " +
		"maintenance put in place are being taken back",
}

func (v *StorageNodeOpsValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Operation {
	case admissionv1.Create:
		return v.admitCreate(ctx, req)
	case admissionv1.Delete:
		return v.admitDelete(req)
	default:
		return admission.Allowed("")
	}
}

// admitCreate checks the devices a migration or a restart brings onto a
// worker. Every other operation is admitted.
func (v *StorageNodeOpsValidator) admitCreate(ctx context.Context, req admission.Request) admission.Response {
	var ops simplyblockv1alpha2.StorageNodeOps
	if err := json.Unmarshal(req.Object.Raw, &ops); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageNodeOpsActionMigrate:
		return v.admitMigration(ctx, &ops)
	case simplyblockv1alpha2.StorageNodeOpsActionRestart:
		return v.admitRestart(ctx, &ops)
	}
	return admission.Allowed("")
}

// admitMigration checks the devices a migration brings onto its target worker:
// what the clone carries there of the node's own list, and the devices the
// migration adds. The devices it adds are spelled in the cluster's class,
// because they join spec.config.deviceNames, and none of the devices it brings
// is one a node of the target lists (device_ownership.go). A node that names
// its disks by their identity has to be told which devices it uses on the
// target, because those disks stay on the worker it leaves
// (nodecontroller.RelocationRefusal), and they are not counted as brought
// (nodecontroller.RelocationClaim).
//
// A target on which a node of the cluster holds the moved node's slot is
// refused too (nodecontroller.SlotRefusal). That is the case the node list
// shows, refused before an operation object exists, and no more: a node that
// is being deleted or removed, or that an operation holds, may be gone by the
// time this migration has its node's lock, and is not refused over. The nodes
// other migrations are bringing there, and the order among migrations created
// together, are read by the operation's controller in Preparing, whose answer
// is the one that counts: an admitted migration is still judged there, and
// refused when the node is still on the target. A migration onto the worker the
// node is on moves nothing and is not asked.
//
// It runs on create because past it there is no refusing: a migration at
// Promoting has no abort edge, and the re-point that writes the merged list is
// the operator's.
func (v *StorageNodeOpsValidator) admitMigration(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) admission.Response {
	params := ops.Spec.MigrateParams()
	node, cluster, response := v.checkNewDevices(ctx, ops, "spec.migrate.newSsdPcie", params.NewSsdPcie)
	if node == nil {
		return response
	}
	if refusal := nodecontroller.RelocationRefusal(node, cluster, params.TargetWorkerNode, params.NewSsdPcie); refusal != "" {
		return admission.Denied(refusal)
	}
	if node.Spec.WorkerNode != params.TargetWorkerNode {
		var nodes simplyblockv1alpha2.StorageNodeList
		if err := v.Client.List(ctx, &nodes, client.InNamespace(node.Namespace)); err != nil {
			return admission.Errored(http.StatusInternalServerError, err)
		}
		if refusal := nodecontroller.SlotRefusal(nodes.Items, node, params.TargetWorkerNode); refusal != "" {
			return admission.Denied(refusal)
		}
	}

	// A node that lists no device takes every eligible device wherever it
	// runs, so it brings all of the target's devices there.
	claim := nodecontroller.RelocationClaim(node, cluster, params.NewSsdPcie)
	conflicts, err := deviceclaim.Conflicts(ctx, v.Client, params.TargetWorkerNode,
		client.ObjectKeyFromObject(node), node.Spec.ClusterRef, claim)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if len(conflicts) > 0 {
		return admission.Denied(fmt.Sprintf(
			"migrating StorageNode %s onto worker %s brings %s there; a device is claimed by one "+
				"cluster on a worker, or both clusters' nodes claim it as theirs. Bind the node's "+
				"devices on a worker no other cluster's node claims, or delete the other cluster's node first",
			client.ObjectKeyFromObject(node), params.TargetWorkerNode, deviceclaim.Describe(conflicts)))
	}
	return admission.Allowed("")
}

// admitRestart checks the devices a restart adds to the node, which join the
// spec.config.deviceNames of its cluster's nodes on its worker: spelled in the
// cluster's class, and none of them listed by another cluster's node of the
// worker.
//
// Only the devices it adds are judged. An overlap the node's own list had before
// this guard existed is the control plane's to refuse when the node restarts,
// and refusing every restart over it would leave the node with no way back.
func (v *StorageNodeOpsValidator) admitRestart(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) admission.Response {
	added := ops.Spec.RestartParams().NewSsdPcie
	if len(added) == 0 {
		return admission.Allowed("")
	}
	node, _, response := v.checkNewDevices(ctx, ops, "spec.restart.newSsdPcie", added)
	if node == nil {
		return response
	}

	conflicts, err := deviceclaim.Conflicts(ctx, v.Client, node.Spec.WorkerNode,
		client.ObjectKeyFromObject(node), node.Spec.ClusterRef, deviceclaim.Listing(added))
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if len(conflicts) > 0 {
		return admission.Denied(fmt.Sprintf(
			"restarting StorageNode %s would add %s on worker %s; a device is claimed by one "+
				"cluster on a worker, or both clusters' nodes claim it as theirs. Delete the other "+
				"cluster's node first, or add a device no other cluster's node of the worker claims",
			client.ObjectKeyFromObject(node), deviceclaim.Describe(conflicts), node.Spec.WorkerNode))
	}
	return admission.Allowed("")
}

// checkNewDevices reads the operation's node and its cluster and holds the
// devices the operation adds to the cluster's class, and on a logical block
// cluster to persistent names (kernelNameDenial). It returns the node and its
// cluster when the caller has more to check, and nil with the answer otherwise: a refusal, an
// error, or an admission when the node or its cluster cannot be found, for the
// operation's controller to fail with a reason of its own.
func (v *StorageNodeOpsValidator) checkNewDevices(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, field string, added []string,
) (*simplyblockv1alpha2.StorageNode, *simplyblockv1alpha2.StorageCluster, admission.Response) {
	if v.Client == nil {
		return nil, nil, admission.Allowed("")
	}
	var node simplyblockv1alpha2.StorageNode
	nodeKey := client.ObjectKey{Namespace: ops.Namespace, Name: ops.Spec.NodeRef}
	switch err := v.Client.Get(ctx, nodeKey, &node); {
	case apierrors.IsNotFound(err):
		return nil, nil, admission.Allowed("")
	case err != nil:
		return nil, nil, admission.Errored(http.StatusInternalServerError, err)
	}

	var cluster simplyblockv1alpha2.StorageCluster
	clusterKey := client.ObjectKey{Namespace: node.Namespace, Name: node.Spec.ClusterRef}
	switch err := v.Client.Get(ctx, clusterKey, &cluster); {
	case apierrors.IsNotFound(err):
		return nil, nil, admission.Allowed("")
	case err != nil:
		return nil, nil, admission.Errored(http.StatusInternalServerError, err)
	}
	if denial := deviceSpellingDenial(field, added, &cluster); denial != "" {
		return nil, nil, admission.Denied(denial)
	}
	if clusterDeviceClass(&cluster) == simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock {
		if denial := kernelNameDenial(field, added); denial != "" {
			return nil, nil, admission.Denied(denial)
		}
	}
	return &node, &cluster, admission.Allowed("")
}

// admitDelete reads the object from req.OldObject, which is what the API server
// sends on a DELETE: there is no new object, and the step the operation is on is
// in the status of the one being removed.
func (v *StorageNodeOpsValidator) admitDelete(req admission.Request) admission.Response {
	if len(req.OldObject.Raw) == 0 {
		// Nothing to read means nothing to refuse on. Admitting is the only
		// answer that does not block a delete on the basis of no information.
		return admission.Allowed("")
	}

	var ops simplyblockv1alpha2.StorageNodeOps
	if err := json.Unmarshal(req.OldObject.Raw, &ops); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	// A terminal operation is a record of work that has finished, and
	// withdrawing it stops nothing.
	switch ops.Status.Phase {
	case simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded,
		simplyblockv1alpha2.StorageNodeOpsPhaseFailed,
		simplyblockv1alpha2.StorageNodeOpsPhaseAborted:
		return admission.Allowed("the operation is terminal")
	}

	step := simplyblockv1alpha2.StorageNodeOpsStep(ops.Status.Step.State)
	doing, undeletable := undeletableNodeSteps[step]
	if !undeletable {
		return admission.Allowed("")
	}

	return admission.Denied(fmt.Sprintf(
		"StorageNodeOps %s/%s is at step %s, where %s. Deleting the record would not stop that "+
			"work, it would remove the only thing accounting for it and leave node %s locked by "+
			"an object that no longer exists. Set spec.abort to stop an operation that can still "+
			"be stopped, and delete the record once it is terminal.",
		ops.Namespace, ops.Name, step, doing, ops.Spec.NodeRef))
}
