// The restart hold: what keeps the pods that drive a storage node's shutdown or
// restart where they are while one is in flight.
//
// The control plane shuts a node down, and restarts it, as one call that a pod
// of the management API or of the task runner drives from start to end. A pod
// replaced in the middle of it leaves the node in_shutdown or in_restart with
// nothing working on it, the other nodes of its failure domain cannot restart
// while it is in that status, and the control plane only notices by a watchdog.
//
// The cluster-file stamp replaces those pods each time the FoundationDB
// coordinators move, and the coordinators move when a worker that hosts
// FoundationDB is rebooted. The storage node of that same worker is restarted
// as soon as the worker is back, so the two meet: a MachineConfig rollout
// rolled the management API seconds into the restart of the node it had just
// rebooted, on every worker hosting FoundationDB (OpenShift, 2026-12-01: twice
// on one worker, twenty minutes of a rollout standing still each time).
//
// While a storage node reports in_shutdown or in_restart, the management API
// and the task runner keep the stamp they carry. The other workloads that
// mount the file drive no restart and are stamped as before.
//
// The same holds while a node's host maintenance is waiting for its host or
// restarting the node. The coordinators move when the worker is back, and so
// does the node's restart, a few seconds later: held on the node's status
// alone, the file changed with the node still offline, the pods were rolled,
// and the restart began under the roll (the same cluster with that hold,
// 19:50:00 and 19:50:05). A node whose maintenance waits for its host is a
// node about to be restarted.
//
// A stamp that is held is a pod on a cluster file whose coordinators may be
// gone, so the hold has a limit: stampHoldLimit after the first pass that held
// a changed file back, the stamp is applied whatever the nodes report. The time
// is kept on the Deployment, which is what bounds the hold without the operator
// keeping anything in memory.

package controlplane

import (
	"context"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	// stampHeldSinceAnnotation is on a Deployment whose cluster-file stamp is
	// being held back for a restart, and says when that began. It is gone as
	// soon as the stamp is applied.
	stampHeldSinceAnnotation = "storage.simplyblock.io/cluster-file-stamp-held-since"

	// stampHoldLimit is how long a changed cluster file is held back. A
	// restart takes a minute or two and the nodes of a failure domain restart
	// together, so this covers a domain several times over. It is short
	// against the task runner's own hold because it holds the management API
	// too, and that is what every other part of the installation talks to.
	stampHoldLimit = 10 * time.Minute
)

// nodeRestartInFlight names a storage node the control plane is shutting down
// or restarting (StorageNode.RestartInFlight), or one whose host maintenance is
// about to restart it (restartsItsNodeNext), as namespace/name, or "" when
// there is none. As for a node add, the nodes of every namespace count.
func (r *ControlPlaneReconciler) nodeRestartInFlight(ctx context.Context) (string, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		return "", err
	}
	for i := range nodes.Items {
		if nodes.Items[i].RestartInFlight() {
			return nodes.Items[i].Namespace + "/" + nodes.Items[i].Name, nil
		}
	}

	var ops simplyblockv1alpha2.StorageNodeOpsList
	if err := r.List(ctx, &ops); err != nil {
		return "", err
	}
	for i := range ops.Items {
		if restartsItsNodeNext(&ops.Items[i]) {
			return ops.Items[i].Namespace + "/" + ops.Items[i].Spec.NodeRef, nil
		}
	}
	return "", nil
}

// restartsItsNodeNext reports whether the operation is a host maintenance that
// is waiting for its host to come back or is restarting the node on it. The
// steps before those shut the node down, which the node's own status reports,
// and the ones after have nothing left to restart. An operation that has ended
// keeps the step it ended in, and restarts nothing.
func restartsItsNodeNext(op *simplyblockv1alpha2.StorageNodeOps) bool {
	if op.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance ||
		op.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning || !op.DeletionTimestamp.IsZero() {
		return false
	}
	switch simplyblockv1alpha2.StorageNodeOpsStep(op.Status.Step.State) {
	case simplyblockv1alpha2.StorageNodeOpsStepAwaitingHost, simplyblockv1alpha2.StorageNodeOpsStepRestarting:
		return true
	}
	return false
}

// drivesNodeRestarts reports whether the Deployment's pods are what a storage
// node's shutdown or restart runs in.
func drivesNodeRestarts(d *appsv1.Deployment) bool {
	return d.Name == ComponentWebAPI || d.Name == ComponentTasks
}

// holdStampForRestart gives the desired Deployment the stamp its live object
// carries, and the time the hold began, when the file has changed under a
// restart in flight and the hold is within its limit. In every other case the
// Deployment is left with the stamp it was handed in with: one that is not
// there yet, one that carries no stamp or the file's own, and one whose hold
// has run out.
func (r *ControlPlaneReconciler) holdStampForRestart(
	ctx context.Context, desired *appsv1.Deployment, hash, node string,
) error {
	var live appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	carried, stamped := live.Spec.Template.Annotations[clusterFileHashAnnotation]
	if !stamped || carried == hash {
		return nil
	}

	now := r.clock()
	since := now
	// An annotation that does not parse is one nobody can have written on
	// purpose, and a hold that began after now is a clock that went back.
	// Starting the hold again from now is the reading that bounds it.
	if began, err := time.Parse(time.RFC3339, live.Annotations[stampHeldSinceAnnotation]); err == nil && !began.After(now) {
		since = began
	}
	if now.Sub(since) >= stampHoldLimit {
		log.FromContext(ctx).Info("cluster-file stamp applied with a storage node restart still in flight",
			"deployment", desired.Name, "node", node, "heldSince", since.UTC().Format(time.RFC3339))
		return nil
	}

	stampPodTemplate(desired, carried)
	annotations := make(map[string]string, len(desired.Annotations)+1)
	for k, v := range desired.Annotations {
		annotations[k] = v
	}
	annotations[stampHeldSinceAnnotation] = since.UTC().Format(time.RFC3339)
	desired.Annotations = annotations
	return nil
}

// nodeHoldChanged passes the StorageNode events that can change either hold: a
// node's add beginning or ending (nodeAddStepChanged), and a node's shutdown or
// restart beginning or ending.
func nodeHoldChanged() predicate.Predicate {
	restarting := func(obj client.Object) bool {
		node, ok := obj.(*simplyblockv1alpha2.StorageNode)
		return ok && node.RestartInFlight()
	}
	return predicate.Or(nodeAddStepChanged(), predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return restarting(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return restarting(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return restarting(e.ObjectOld) != restarting(e.ObjectNew) },
		GenericFunc: func(event.GenericEvent) bool { return false },
	})
}
