// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The StorageNodeOps reconciler: it drives one operation against one StorageNode
// to a terminal phase and leaves the object behind as the record of what was
// done, to which node, with which parameters, and how it ended.
//
// Two machines run, not one. The outer phase — Pending, Running, and the three
// terminal values — is identical for every action, so folding it into each
// action's graph would copy that spine seven times and a later fix would land in
// one copy (design-crd-model.md §3.1). The inner one is the action's steps,
// declared in graphs.go.
//
// Nothing here blocks. One reconcile advances at most one step: it asks whether
// the current step has finished, and either requeues or writes the next step down
// and enters it. A step that has not finished is waiting on something outside this
// process, and waiting for it inline would hold a worker for as long as a drain
// takes.
//
// The persisted position is the write-ahead record, and no flag sits beside it
// (§7.2). A step is written before the side effect that step performs, so a
// process dying between the two restarts into a state saying the call may already
// have landed. That is safe rather than merely tolerated: every step's completion
// condition is a predicate over current state, and every call is skipped when its
// target is already at or past the state that call would produce, so a node
// already suspended receives no second suspend.
//
// design-storagenode.md §7 is the specification.

package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/stepclaim"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	vmigration "github.com/simplyblock/simplyblock-operator/internal/volumemigration"
)

const (
	// OpsFinalizer is what guarantees the node's lock is released even when the
	// object is deleted mid-flight. Without it a `kubectl delete` on a running
	// drain would leave the node locked by an object that no longer exists, and
	// nothing would ever unlock it (§11).
	OpsFinalizer = "storage.simplyblock.io/storagenodeops-finalizer"

	// opsRetry is how long an operation waits before looking again at something
	// it cannot hurry: a lock another operation holds, a cluster that is not
	// ready, or a step waiting on the control plane. A queued operation is
	// normally woken by its node rather than by this, and this is the backstop
	// for when that event is missed.
	opsRetry = 15 * time.Second

	// opsAdvance is how long a pass that moved the operation forward waits
	// before the next one. It is short because there is nothing to wait for: the
	// status write this pass made is itself a change the controller watches, so
	// this is the backstop for the event rather than the path the next step
	// normally arrives on.
	opsAdvance = time.Second

	// claimLease is how long a step's claimed call is trusted to be in flight
	// before another pass may make it again. Most node steps wait in place for
	// the node to move after their call, and the node stream reports the move
	// some seconds later, so the lease covers that report as well as a pass
	// that crashed after the call. A call the control plane accepted and then
	// dropped is made again once it runs out.
	claimLease = time.Minute

	// nodeRefField is the index a node event is mapped back through. It is what
	// makes a released lock wake the queue immediately rather than after a
	// requeue interval.
	nodeRefField = "spec.nodeRef"
)

// StorageNodeOpsReconciler reconciles a StorageNodeOps.
type StorageNodeOpsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	API      ControlPlane

	// The two stream caches every completion condition in this package is
	// evaluated against (§4.4). Each is optional: a deployment without the
	// control-plane informer, and every unit test that does not script one, falls
	// back to reading the control plane directly.
	//
	// They are the same caches the StorageNode reconciler reads, and that is the
	// point of a cache rather than a second stream: the node's status and the
	// operation's completion condition are one reading, so two controllers asking
	// the same question get the same answer.
	Nodes    NodeCache
	Clusters ClusterCache

	// Mover raises a drain's fan-out as whichever kind this deployment runs. A
	// drain decides which volumes move where and has no business knowing which
	// kind carries them; unset means the kind this API group documents.
	Mover vmigration.Mover

	// Workload is the storage-plane side of a node: the worker labels, the
	// storage-node pod, its published DNS name, and the eviction budget a
	// maintenance window holds. Three of the seven actions touch it, and the
	// objects behind it belong to the StorageCluster (§5.1).
	Workload *Workload

	// admitted are the maintenance windows this process let out of Holding and
	// has not yet read past it (hostmaintenance.go).
	admitted admissions
}

// NodeCache is the part of the storage-node subscription this package reads.
type NodeCache interface {
	// Triggers is the reconcile-trigger stream; each event names a StorageNode.
	// Reading the cache without it makes the subscription a cache rather than a
	// push: a node's status is read from the stream instead of the control plane
	// and still waits out the requeue interval to be noticed.
	Triggers() <-chan event.GenericEvent

	// Lookup returns one node by its backend id, which is what every completion
	// condition in this package is a predicate over. The scope it comes back with
	// is the cluster the node was streamed under, which this package already knows
	// and does not read.
	Lookup(nodeID string) (cpinformer.Scope, subscriptions.NodeDTO, bool)

	// List returns every node of a cluster, which adoption matches against and
	// which the parallel-add and peer-selection predicates walk.
	List(scope cpinformer.Scope) []subscriptions.NodeDTO

	// Synced reports whether the cluster's initial snapshot has been applied. An
	// empty unsynced cache and a cluster with no nodes look identical, and
	// reading the first as the second would report a drain complete before it
	// started.
	Synced(scope cpinformer.Scope) bool
}

// ClusterCache is the part of the cluster subscription this package reads. The
// gate of §7.1 is the only thing that asks: whether the node's cluster is active
// and not mid-rebalance.
type ClusterCache interface {
	Lookup(clusterID string) (subscriptions.ClusterDTO, bool)
	SyncedRoot() bool
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=persistentvolumeops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// patch on pods is the maintenance window's, and it is the narrowest verb that
// does the job: the window writes one label onto the pods its budget selects and
// takes it off again, because a PodDisruptionBudget can only select by label and
// the pods it has to cover are created by the control plane rather than here. The
// pre-rework drain coordinator carried the same grant, and the manifest lost it
// while the code that needs it did not.
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// SetupWithManager registers the controller and maps an event on a StorageNode
// back to every operation targeting it.
//
// That mapping is what makes the queue move. An operation waiting on a lock has
// nothing of its own to react to, so a controller watching only its own kind
// would leave every queued operation waiting out a requeue interval after the
// lock frees (design-crd-model.md §3.2).
func (r *StorageNodeOpsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := mgr.GetFieldIndexer().IndexField(context.Background(),
		&simplyblockv1alpha2.StorageNodeOps{}, nodeRefField,
		func(object client.Object) []string {
			ops, ok := object.(*simplyblockv1alpha2.StorageNodeOps)
			if !ok {
				return nil
			}
			return []string{ops.Spec.NodeRef}
		})
	if err != nil {
		return fmt.Errorf("index node operations by their target: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.StorageNodeOps{}).
		Named("storagenodeops").
		Watches(&simplyblockv1alpha2.StorageNode{},
			handler.EnqueueRequestsFromMapFunc(r.operationsOn)).
		// One worker, whatever --max-concurrent-reconciles says. The
		// HostMaintenance gate (maintenanceHold) counts the windows in flight
		// and then admits one, guarded only by this process's admissions
		// memory, which assumes the passes run one at a time. Two workers
		// could admit two windows past a fault tolerance of one.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

// operationsOn enqueues every operation naming this node that has not finished.
// A terminal one has nothing to react to.
func (r *StorageNodeOpsReconciler) operationsOn(
	ctx context.Context, node client.Object,
) []reconcile.Request {
	var operations simplyblockv1alpha2.StorageNodeOpsList
	err := r.List(ctx, &operations,
		client.InNamespace(node.GetNamespace()),
		client.MatchingFields{nodeRefField: node.GetName()})
	if err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range operations.Items {
		if terminalOps(operations.Items[i].Status.Phase) {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&operations.Items[i]),
		})
	}
	return requests
}

func (r *StorageNodeOpsReconciler) Reconcile(
	ctx context.Context, req ctrl.Request,
) (ctrl.Result, error) {
	var ops simplyblockv1alpha2.StorageNodeOps
	if err := r.Get(ctx, req.NamespacedName, &ops); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ops.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, &ops)
	}

	if !controllerutil.ContainsFinalizer(&ops, OpsFinalizer) {
		controllerutil.AddFinalizer(&ops, OpsFinalizer)
		return ctrl.Result{}, r.Update(ctx, &ops)
	}

	// A terminal operation is a record, and a record does nothing. Releasing the
	// lock here as well as on the transition is what covers the pass that crashed
	// between persisting the phase and clearing activeOpsRef, which would
	// otherwise leave the node locked by a finished operation forever.
	if terminalOps(ops.Status.Phase) {
		return ctrl.Result{}, r.releaseLock(ctx, &ops)
	}

	// A maintenance window guards its worker before either gate can hold it,
	// because the drain that raised it does not wait for admission
	// (guardWaitingWindow).
	if err := r.guardWaitingWindow(ctx, &ops); err != nil {
		return ctrl.Result{}, err
	}

	// The cluster gate is the admission check of §7.1, and it is not the same as
	// the lock. An operation that moves data into a cluster that is mid-rebalance
	// or not active is either rejected by the control plane or succeeds into an
	// inconsistent layout, so it holds in Pending, without the node's lock, and
	// is admitted when the cluster is ready.
	//
	// It is asked once, before the lock, and never of an admitted operation. An
	// admitted operation changes the cluster's own reading: a relocation restarts
	// the node and a maintenance window shuts it down, and either makes the
	// cluster degraded until the node is back. Asking again on every pass held
	// each of them on the consequence of its own action, which is how a shutdown
	// held its node's lock for hours on 2026-09-28. The steps a running operation
	// performs are guarded by their own preconditions and by their deadlines.
	//
	// Admission is the lock rather than the phase. The lock is patched onto the
	// node and the phase is written afterward, and a crash between the two
	// restores an operation that holds its lock at Pending. Asking the gate of
	// that one would hold a lock it already owns for as long as the cluster
	// stays unready, which is exactly the queue behind it waiting on a wait.
	//
	// A node that does not exist is left to the lock, which fails the operation
	// with the reason, rather than held here with a read error forever.
	// An abort is never held by the gate. The gate keeps work off a cluster that
	// cannot take it, and an operation being called off is not going to do any:
	// holding it would leave an aborted window alive for as long as the cluster
	// stayed unready, which on a worker whose cordon has already been undone is
	// a window nothing will ever clear.
	if !running(&ops) && !skipsClusterGate(&ops) && !ops.Spec.Abort {
		node, err := r.node(ctx, &ops)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return ctrl.Result{}, err
		case node.Status.ActiveOpsRef == ops.Name:
		default:
			ready, reason, err := r.clusterReady(ctx, &ops, node)
			if err != nil {
				return ctrl.Result{RequeueAfter: opsRetry}, r.hold(ctx, &ops, err.Error())
			}
			if !ready {
				r.emit(ctx, &ops, corev1.EventTypeWarning, ClusterNotReady, reason)
				return ctrl.Result{RequeueAfter: opsRetry}, r.hold(ctx, &ops, reason)
			}
		}
	}

	// An operation called off before it was admitted ends where it waits
	// (abortQueued). One that took the lock and crashed before writing its
	// phase has its lock released there too, which checks ownership.
	if ops.Spec.Abort && !running(&ops) && ops.Status.Step.State == "" {
		return r.abortQueued(ctx, &ops)
	}

	acquired, err := r.acquireLock(ctx, &ops)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !acquired {
		return ctrl.Result{RequeueAfter: opsRetry}, nil
	}

	return r.advance(ctx, &ops)
}

// advance runs the action's machine forward by at most one step.
func (r *StorageNodeOpsReconciler) advance(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (ctrl.Result, error) {
	// Every control-plane call this step and everything downstream of it
	// makes authenticates as this operation's target node's cluster when its
	// secret is known, rather than as this operator's own Kubernetes
	// identity -- the only way to reach a control plane a different
	// Kubernetes cluster runs (a ControlPlane.spec.source.managed one),
	// since a Kubernetes TokenReview can never cross a cluster boundary.
	secret, secretErr := clusterSecretForNode(ctx, r.Client, ops.Namespace, ops.Spec.NodeRef)
	ctx = authenticatedContext(ctx, secret, secretErr)

	machine, err := graphs().FromSnapshot(ctx, action(ops.Spec.Action),
		statemachine.FromKube[step](ops.Status.Step))
	if err != nil {
		// An unrecognized step or action is a downgrade, a hand-edited object, or
		// a rename that shipped without a conversion, and none of them resolve by
		// reconciling again. The operation is terminal with the reason in
		// status.message, which leaves a record saying so (§6.3).
		return r.finish(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseFailed,
			fmt.Sprintf("the operation cannot be resumed: %v", err))
	}
	defer machine.Close()

	// A machine is born already in its initial state, so that state's entry hook
	// never runs and no deadline is set for it. Setting one on the first pass is
	// what stops the first step being the one step that cannot time out.
	if ops.Status.Step.State == "" {
		return r.enterInitialStep(ctx, ops, machine)
	}

	current := machine.CurrentState()

	// The machine is asked rather than a table beside it, and it is asked rather
	// than the graphs, because it was built for this operation's action: a step
	// two actions share can be abortable in one of them.
	if ops.Spec.Abort {
		if machine.CanAbort() {
			return r.abort(ctx, ops, machine)
		}
		stopped, err := r.relocationStopped(ctx, ops, current)
		if err != nil {
			return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, err.Error())
		}
		if stopped {
			return r.unwind(ctx, ops, current)
		}
		r.refuseAbort(ctx, ops, current)
	}

	// The deadline is read before the step is, on every pass, so that no step can
	// be waited on past its budget. Nothing else stands between the abort and
	// this check: the cluster gate is asked at admission in Reconcile and never
	// of a running operation, because a gate in front of the deadline is a
	// deadline a held operation can never reach (§7.1).
	if machine.TimeoutReached() {
		operationStepDeadlineExceededTotal.
			WithLabelValues(r.clusterLabel(ctx, ops), string(ops.Spec.Action), string(current)).Inc()
		r.emit(ctx, ops, corev1.EventTypeWarning, StepDeadlineExceeded,
			fmt.Sprintf("Step %s outlived its deadline", current))
		// The last pass's message is kept: it is the reason the step was held on.
		// What it told the reader to do while the step waited is not, because the
		// step no longer waits. What the operation leaves running is added.
		message := fmt.Sprintf("step %s outlived its deadline", current)
		if last := withoutWhatIsNext(ops.Status.Message); last != "" {
			message += "; last: " + last
		}
		if left := leftToTheControlPlane(ops, current); left != "" {
			r.emit(ctx, ops, corev1.EventTypeWarning, ActionLeftRunning, capitalized(left))
			message += "; " + left
		}
		return r.fail(ctx, ops, message)
	}

	done, err := r.perform(ctx, ops, machine)
	if err != nil {
		var fatal *terminalStepError
		if errors.As(err, &fatal) {
			return r.fail(ctx, ops, fatal.Error())
		}
		var blocked *blockedStepError
		if errors.As(err, &blocked) {
			// A blocked step is correct behavior waiting on a human or on
			// another node coming back, and the event is what distinguishes it
			// from a stalled controller (§13.1). It is not a failure, so the
			// deadline keeps running and the operation keeps looking.
			r.emit(ctx, ops, corev1.EventTypeWarning, blocked.reason, blocked.message)
			return r.waitOn(machine), r.note(ctx, ops, blocked.message)
		}
		logf.FromContext(ctx).Error(err, "the step could not be advanced",
			"operation", ops.Name, "step", current)
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, err.Error())
	}
	if !done {
		return r.waitOn(machine), r.wait(ctx, ops, machine, r.waitingMessage(ops, current))
	}

	r.observeStep(ctx, ops, current)

	if machine.IsTerminal() {
		return r.finish(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded,
			r.successMessage(ops))
	}

	next, err := r.nextStep(machine)
	if err != nil {
		return r.fail(ctx, ops, err.Error())
	}
	return r.enterStep(ctx, ops, machine, next)
}

// enterStep moves the machine into the next step and writes the step and the
// deadline its entry hook armed in one patch.
//
// The two go together because a step with no deadline is a step nothing can ever
// time out: TimeoutReached reads the stored deadline, so a crash between a patch
// carrying the state and a later one carrying the deadline would restore an
// operation that retries on the fallback interval for good and never reports the
// failure its budget exists to produce.
//
// Writing after the transition rather than before it costs nothing, because every
// OnEnter in graphs.go returns a duration and performs nothing. The side effect of
// a step is performed on the pass that follows, against the step this patch
// persisted, which is where the write-ahead record is needed and what it records.
func (r *StorageNodeOpsReconciler) enterStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	machine *statemachine.Machine[step],
	next step,
) (ctrl.Result, error) {
	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	snapshot := statemachine.ToKube(machine.Snapshot())
	return ctrl.Result{RequeueAfter: opsAdvance}, r.recordStep(ctx, ops, next, snapshot.Deadline)
}

// enterInitialStep sets the first step's deadline and moves the operation to
// Running.
func (r *StorageNodeOpsReconciler) enterInitialStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	machine *statemachine.Machine[step],
) (ctrl.Result, error) {
	budget, ok := initialDeadlines[action(ops.Spec.Action)]
	if !ok {
		budget = requestingDeadline
	}
	deadline := metav1.NewTime(time.Now().Add(budget))
	// A pass that read a cached copy from before the start finds, once its
	// write conflicts and it reads the operation again, the first step already
	// entered. It then neither moves that step's deadline nor announces the
	// start a second time: only the pass that entered the step does.
	started := false
	if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		started = status.Step.State == ""
		if !started {
			return
		}
		status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
		status.Step = statemachine.KubeSnapshot{State: string(machine.CurrentState()), Deadline: &deadline}
	}); err != nil {
		return ctrl.Result{}, err
	}
	if started {
		r.emit(ctx, ops, corev1.EventTypeNormal, OperationStarted,
			fmt.Sprintf("The operation acquired the lock on node %s and started", ops.Spec.NodeRef))
	}
	return ctrl.Result{RequeueAfter: opsAdvance}, nil
}

// nextStep is the step that follows the current one. Every graph in this package
// is a line, so the first edge is the only edge.
func (r *StorageNodeOpsReconciler) nextStep(
	machine *statemachine.Machine[step],
) (step, error) {
	current := machine.CurrentState()
	for next := range machine.AllowedTransitions() {
		return next, nil
	}
	return current, fmt.Errorf("step %s declares no successor and is not terminal", current)
}

// refuseAbort answers an abort that arrived at a step with no abort edge, and
// the operation runs on.
//
// The refusal is the point. A step with no abort edge has already asked the
// control plane for something it is part-way through, and stopping there would
// leave nothing driving the node back to a state somebody can reason about.
// Promoting is the clearest case: the promote has re-homed the logical volumes,
// so there is nothing to unwind and the operation is what finishes the relocation
// (§9). Neither does the operation pause: spec.abort stays set, so a refusal that
// returned before the step ran would refuse again on every pass and hold the
// node's lock for good, with the step's deadline never read.
//
// The refusal is an event rather than the status message, because the message
// belongs to the step the operation is still running and two writers would
// alternate it every pass. Repeating the event is what the recorder aggregates.
func (r *StorageNodeOpsReconciler) refuseAbort(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, current step,
) {
	r.emit(ctx, ops, corev1.EventTypeWarning, AbortRefused, fmt.Sprintf(
		"The abort arrived at step %s, which the control plane is part-way through "+
			"and cannot be stopped; the operation is running on", current))
}

// abort ends an operation whose abort the graph allows at the current step.
//
// At Awaiting the action may have landed before the abort was read. The node is
// read once, and a node that reports what the action was for ends the operation
// Succeeded, with what the operation owes on landing done (landed): a Restart
// that added devices lists them. Aborted there, the devices were never listed
// and the record said the restart might still happen.
//
// A listing that fails for good fails the operation. One that fails for now is
// tried again until the step's deadline, and the abort then ends the operation
// Aborted, because the abort is checked before the deadline and would otherwise
// hold the operation for as long as the listing fails.
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) abort(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, machine *statemachine.Machine[step],
) (ctrl.Result, error) {
	current := machine.CurrentState()
	landed, err := r.landedAlready(ctx, ops, current)
	if err != nil {
		var fatal *terminalStepError
		if errors.As(err, &fatal) {
			return r.fail(ctx, ops, fatal.Error())
		}
		if !machine.TimeoutReached() {
			return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, err.Error())
		}
	}
	if landed {
		r.observeStep(ctx, ops, current)
		return r.finish(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded, r.successMessage(ops))
	}
	return r.unwind(ctx, ops, current)
}

// landedAlready reports whether an operation at Awaiting finds the node already
// where its action puts it, and if so does what the operation owes on landing.
// Departing is not read: a Restart's node is online both before and after the
// restart there, so the reading does not say the restart landed. A node that
// cannot be read is no landing: an abort or a delete is the way out of an
// operation, and a control plane that does not answer must not hold it. What
// the operation leaves undone is then said (leftToTheControlPlane).
func (r *StorageNodeOpsReconciler) landedAlready(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, current step,
) (bool, error) {
	wanted, ok := completionStatus[ops.Spec.Action]
	if current != stepAwaiting || !ok {
		return false, nil
	}
	clusterID, nodeID, err := r.target(ctx, ops)
	if err != nil {
		return false, nil
	}
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil || reading.Status != wanted {
		return false, nil
	}
	// A Restart's node online is not one it landed while the control plane's
	// answer says the call was not carried out, or while a restart asked for
	// again may still be on its way (answeredOnline, askedAgainJustNow).
	if answer, open := answeredOnline(ops, reading); open {
		if !strings.HasPrefix(answer, restartAnswerNotNow) {
			return false, restartRefused(ops, answer)
		}
		return false, nil
	}
	if askedAgainJustNow(ops) {
		return false, nil
	}
	if err := r.landed(ctx, ops, reading); err != nil {
		return false, err
	}
	return true, nil
}

// unwind ends an operation whose abort the graph allows at the current step.
func (r *StorageNodeOpsReconciler) unwind(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, current step,
) (ctrl.Result, error) {
	r.clearMaintenanceMarkers(ctx, ops)
	r.releasePreparedTarget(ctx, ops)

	message := fmt.Sprintf("aborted at step %s", current)
	r.emit(ctx, ops, corev1.EventTypeNormal, OperationAborted, "The operation was "+message)
	if left := leftToTheControlPlane(ops, current); left != "" {
		r.emit(ctx, ops, corev1.EventTypeWarning, ActionLeftRunning, capitalized(left))
		message += "; " + left
	}
	return r.finish(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseAborted, message)
}

// abortQueued ends an operation aborted before it was admitted. It has done
// nothing and holds nothing but its place in the queue, so it ends where it
// waits instead of taking the lock first and giving it straight back.
//
// The decision was made on the copy this pass read, which a cache can serve
// from before another pass admitted the operation. The terminal write is made
// only on a copy that still has no step, as enterInitialStep's is, and an
// operation admitted meanwhile is aborted at its step on the next pass.
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) abortQueued(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (ctrl.Result, error) {
	const message = "aborted before it started"
	now := metav1.Now()
	queued := false
	if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		queued = status.Step.State == "" && !terminalOps(status.Phase)
		if !queued {
			return
		}
		status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseAborted
		status.Message = message
		status.CompletedAt = &now
	}); err != nil {
		return ctrl.Result{}, err
	}
	if !queued {
		return ctrl.Result{RequeueAfter: opsAdvance}, nil
	}
	r.clearMaintenanceMarkers(ctx, ops)
	r.emit(ctx, ops, corev1.EventTypeNormal, OperationAborted, "The operation was "+message)
	r.observeOperation(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseAborted)
	return ctrl.Result{}, r.releaseLock(ctx, ops)
}

// leftToTheControlPlane says what a Restart or a Shutdown that ends after its
// call, by an abort, a delete, or a deadline, leaves running, and is empty for
// one that made no call and for any other action.
//
// The control plane runs a restart and a shutdown in the background after it
// answers the call, and a suspend and a resume within it. Ending stops the
// watching and not the background run, so the record says that the action may
// still happen, and that an operation queued on the node may meet it under way.
// The call has been made at Departing and Awaiting. At Requesting it may have
// gone out (callMayHaveGoneOut). A Restart that adds devices
// owes one thing more: it lists them on the node once the node is back
// (landed). Ending first skips that, so the record names them.
func leftToTheControlPlane(ops *simplyblockv1alpha2.StorageNodeOps, current step) string {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionRestart &&
		ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionShutdown {
		return ""
	}
	var left string
	switch {
	case current == stepDeparting || current == stepAwaiting:
		left = fmt.Sprintf("the control plane may still carry out the %s it accepted", ops.Spec.Action)
	case current == stepRequesting && callMayHaveGoneOut(ops):
		left = fmt.Sprintf("the control plane may have accepted the %s call and may still carry it out",
			ops.Spec.Action)
	default:
		return ""
	}
	left += fmt.Sprintf(", nothing watches it now, and an operation queued on node %s may meet it under way",
		ops.Spec.NodeRef)
	if ops.Spec.Action == simplyblockv1alpha2.StorageNodeOpsActionRestart {
		if added := addedDevices(ops); len(added) > 0 {
			left += fmt.Sprintf("; if the restart completes, %s are not in node %s's "+
				"spec.config.deviceNames, so its next start does not configure them",
				strings.Join(added, ", "), ops.Spec.NodeRef)
		}
	}
	return left
}

// callMayHaveGoneOut reports whether Requesting may have made a call the
// control plane still carries out: it took the claim it takes right before the
// call, and the step does not hold on an answer that changed nothing
// (deferredCall). A call accepted with its answer unread, by a pass that ended
// before it moved the step on, or one that got no answer, leaves the claim and
// nothing else.
func callMayHaveGoneOut(ops *simplyblockv1alpha2.StorageNodeOps) bool {
	claim := ops.Status.Step.Claim
	return claim != nil && claim.State == string(stepRequesting) &&
		!strings.HasPrefix(ops.Status.Message, deferredCall)
}

// leaveTheAction is a delete's account of an operation it ends at one of the
// single-step actions' waits, as abort is an abort's: an action that landed has
// what it owes done, and one that has not is reported with what it leaves
// running. It is best-effort and holds nothing, because the delete is the way
// out of the operation.
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) leaveTheAction(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) {
	current := step(ops.Status.Step.State)
	left := leftToTheControlPlane(ops, current)
	if left == "" {
		return
	}
	secret, secretErr := clusterSecretForNode(ctx, r.Client, ops.Namespace, ops.Spec.NodeRef)
	ctx = authenticatedContext(ctx, secret, secretErr)
	landed, err := r.landedAlready(ctx, ops, current)
	switch {
	case err != nil:
		// The node is back, and what the operation owes on landing failed.
		left += "; " + err.Error()
	case landed:
		r.emit(ctx, ops, corev1.EventTypeNormal, OperationSucceeded, fmt.Sprintf(
			"The operation was deleted at step %s after node %s was back; %s",
			current, ops.Spec.NodeRef, r.successMessage(ops)))
		return
	}
	r.emit(ctx, ops, corev1.EventTypeWarning, ActionLeftRunning, fmt.Sprintf(
		"The operation was deleted at step %s: %s", current, left))
}

// capitalized is a message fragment written as an event's sentence.
func capitalized(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// fail ends the operation, taking down what a maintenance window holds a worker
// with. Nothing is resumed: a removal's only step before the point of no return
// changes nothing, and every later one leaves the node to the control plane.
func (r *StorageNodeOpsReconciler) fail(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, message string,
) (ctrl.Result, error) {
	r.clearMaintenanceMarkers(ctx, ops)
	r.releasePreparedTarget(ctx, ops)
	return r.finish(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseFailed, message)
}

// waitOn requeues for whatever is left of the current step's deadline, so that a
// step with a long budget is looked at when it expires rather than on a fixed
// interval, and a step with a short one is not left waiting past it.
func (r *StorageNodeOpsReconciler) waitOn(machine *statemachine.Machine[step]) ctrl.Result {
	if remaining, bounded := machine.RequeueAfter(); bounded && remaining < opsRetry {
		return ctrl.Result{RequeueAfter: remaining}
	}
	return ctrl.Result{RequeueAfter: opsRetry}
}

// finish writes a terminal phase, releases the node's lock, and records what the
// operation cost.
func (r *StorageNodeOpsReconciler) finish(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	phase simplyblockv1alpha2.StorageNodeOpsPhase,
	message string,
) (ctrl.Result, error) {
	now := metav1.Now()
	err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		status.Phase = phase
		status.Message = message
		status.CompletedAt = &now
		// A failed or aborted operation keeps the step it stopped in.
		if phase == simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
			status.Step = statemachine.KubeSnapshot{State: string(simplyblockv1alpha2.StorageNodeOpsStepCompleted)}
		}
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	switch phase {
	case simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded:
		r.emit(ctx, ops, corev1.EventTypeNormal, OperationSucceeded, message)
	case simplyblockv1alpha2.StorageNodeOpsPhaseFailed:
		r.emit(ctx, ops, corev1.EventTypeWarning, OperationFailed, message)
	}

	r.observeOperation(ctx, ops, phase)
	return ctrl.Result{}, r.releaseLock(ctx, ops)
}

// observeOperation records the operation's outcome and how long it ran.
func (r *StorageNodeOpsReconciler) observeOperation(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	phase simplyblockv1alpha2.StorageNodeOpsPhase,
) {
	cluster, act, result := r.clusterLabel(ctx, ops), string(ops.Spec.Action), resultOf(phase)
	operationsTotal.WithLabelValues(cluster, act, result).Inc()
	if started := ops.Status.StartedAt; started != nil {
		operationDurationSeconds.WithLabelValues(cluster, act, result).
			Observe(time.Since(started.Time).Seconds())
	}
	drainBlockedVolumesCount.DeleteLabelValues(cluster, blockedPinned)
	drainBlockedVolumesCount.DeleteLabelValues(cluster, blockedUnmanaged)
}

// observeStep records how long one step took. The start is the step's entry,
// which is its deadline minus the budget the graph gives it, so no second
// timestamp has to be persisted for a measurement.
func (r *StorageNodeOpsReconciler) observeStep(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, current step,
) {
	deadline, bounded := ops.Status.Step.KubeDeadline()
	if !bounded {
		return
	}
	budget, ok := stepBudgets[current]
	if !ok {
		return
	}
	elapsed := time.Since(deadline.Add(-budget)).Seconds()
	if elapsed < 0 {
		return
	}
	cluster := r.clusterLabel(ctx, ops)
	operationStepDurationSeconds.
		WithLabelValues(cluster, string(ops.Spec.Action), string(current)).Observe(elapsed)
	if current == stepHolding {
		maintenanceHoldSeconds.WithLabelValues(cluster).Observe(elapsed)
	}
}

// The metric labels a terminal phase is reported under, lowercased because a
// label value is not an API enum. They are this package's own vocabulary rather
// than the control plane's, which is why they are not the device status constants
// beside them that happen to spell one of the words the same way.
const (
	resultSucceeded = "succeeded"
	resultAborted   = "aborted"
	resultFailed    = "failed"
)

// resultOf is the metric label for a terminal phase.
func resultOf(phase simplyblockv1alpha2.StorageNodeOpsPhase) string {
	switch phase {
	case simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded:
		return resultSucceeded
	case simplyblockv1alpha2.StorageNodeOpsPhaseAborted:
		return resultAborted
	default:
		return resultFailed
	}
}

// teardown releases the lock, aborts whatever the operation fanned out, and lets
// the object go.
//
// It is the third release path and the one that matters most, because
// `kubectl delete` on a running operation would otherwise leave the node locked
// by an object that no longer exists. Aborting the fan-out first is what stops a
// deleted drain leaving migrations running behind it (§8.4).
func (r *StorageNodeOpsReconciler) teardown(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ops, OpsFinalizer) {
		return ctrl.Result{}, nil
	}
	if pending, err := r.cascadeMigrations(ctx, ops); err != nil {
		return ctrl.Result{}, err
	} else if pending {
		return ctrl.Result{RequeueAfter: opsRetry}, nil
	}
	// A window deleted before it finished leaves no guard behind. One that never
	// ran used to hold nothing; it now holds its worker from the first pass
	// (guardWaitingWindow), and a budget nobody removes makes the worker
	// undrainable for good.
	//
	// A finished window cleared its markers on the way out (Cleanup, fail,
	// unwind) and is not asked again: clearing takes the manager's own budget
	// down with it, and that budget is namespace-wide. The uncordon deletes a
	// succeeded window at about the moment the next worker's window enters
	// ShuttingDown, which on the manager's own worker is exactly when the
	// manager needs holding.
	if !terminalOps(ops.Status.Phase) {
		r.clearMaintenanceMarkers(ctx, ops)
		r.releasePreparedTarget(ctx, ops)
		r.leaveTheAction(ctx, ops)
	}
	if err := r.releaseLock(ctx, ops); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(ops, OpsFinalizer)
	return ctrl.Result{}, r.Update(ctx, ops)
}

// acquireLock takes the node's status.activeOpsRef, and reports whether this
// operation now holds it.
//
// Acquisition is an optimistic-lock patch rather than a plain one, which is what
// makes the read-then-write safe: two operations can both read an empty field and
// both conclude the lock is free, and the patch succeeds for exactly one of them
// at a given resourceVersion and returns 409 to the rest (§11).
func (r *StorageNodeOpsReconciler) acquireLock(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (bool, error) {
	node, err := r.node(ctx, ops)
	if apierrors.IsNotFound(err) {
		_, err := r.finish(ctx, ops, simplyblockv1alpha2.StorageNodeOpsPhaseFailed,
			fmt.Sprintf("StorageNode %s does not exist", ops.Spec.NodeRef))
		return false, err
	}
	if err != nil {
		return false, err
	}

	if held := node.Status.ActiveOpsRef; held != "" && held != ops.Name {
		r.emit(ctx, ops, corev1.EventTypeNormal, OperationQueued, fmt.Sprintf(
			"Node %s is held by operation %s; this one is waiting", node.Name, held))
		return false, r.hold(ctx, ops, fmt.Sprintf(
			"waiting for operation %s to release node %s", held, node.Name))
	}

	if node.Status.ActiveOpsRef != ops.Name {
		patch := client.MergeFromWithOptions(node.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		node.Status.ActiveOpsRef = ops.Name
		if err := r.Status().Patch(ctx, node, patch); err != nil {
			if apierrors.IsConflict(err) {
				// Somebody else moved the object between the read and the write.
				// Whether that was another operation taking the lock is decided
				// by reading it again rather than guessed at here.
				return false, nil
			}
			return false, fmt.Errorf("acquire the lock on node %s: %w", node.Name, err)
		}
		operationActiveState.WithLabelValues(node.Spec.ClusterRef, node.Name).Set(1)
	}

	if ops.Status.Phase == "" || ops.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhasePending {
		now := metav1.Now()
		// Whether this pass is the one that wrote the start. Set by the last
		// attempt of the write, which is the one that went through: an attempt
		// that conflicted is made again on the object read anew.
		started := false
		// The start is written once. A pass that read a cached copy from
		// before the start still finds the operation Pending here, and the
		// object it is given to change, read again after a conflict, already
		// carries the start: writing it again would move it later, and the
		// start is what orders two relocations preparing for one slot
		// (startedBefore). Neither is the message of an operation that has
		// since said more replaced by the one it began with.
		err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
			started = status.StartedAt == nil
			if !started {
				return
			}
			status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
			status.StartedAt = &now
			status.Message = "The operation holds the node and is running"
		})
		if err != nil {
			return false, err
		}
		// How long the operation waited behind another one's lock. The object's
		// creation is the start, because Pending is where an operation both
		// begins and waits. Recorded by the pass that wrote the start and by no
		// other, so that an operation is one sample: a stale pass would add a
		// second, with a wait that ran on past the start.
		if started {
			operationLockWaitSeconds.WithLabelValues(node.Spec.ClusterRef, string(ops.Spec.Action)).
				Observe(now.Sub(ops.CreationTimestamp.Time).Seconds())
		}
	}
	return true, nil
}

// releaseLock clears the node's status.activeOpsRef, but only while it still
// names this operation.
//
// The ownership check is what makes a late release safe. A pass that started
// before the lock changed hands would otherwise clear a lock somebody else now
// holds, which is worse than not releasing at all: two operations would then be
// running against one node with neither of them knowing.
func (r *StorageNodeOpsReconciler) releaseLock(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) error {
	node, err := r.node(ctx, ops)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if node.Status.ActiveOpsRef != ops.Name {
		return nil
	}

	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	node.Status.ActiveOpsRef = ""
	if err := r.Status().Patch(ctx, node, patch); err != nil {
		// A conflict is reported rather than swallowed, and that is the whole
		// point of returning an error here. Somebody else wrote the node's status
		// between the read and the write, so the lock this operation still holds
		// was not cleared; treating that as a release lets the caller reach a
		// terminal phase and the finalizer go, and the node stays locked by an
		// object that no longer exists. Reporting it retries on the next pass.
		return fmt.Errorf("release the lock on node %s: %w", node.Name, err)
	}
	operationActiveState.WithLabelValues(node.Spec.ClusterRef, node.Name).Set(0)
	return nil
}

// node reads the operation's target.
func (r *StorageNodeOpsReconciler) node(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (*simplyblockv1alpha2.StorageNode, error) {
	var node simplyblockv1alpha2.StorageNode
	key := types.NamespacedName{Name: ops.Spec.NodeRef, Namespace: ops.Namespace}
	if err := r.Get(ctx, key, &node); err != nil {
		return nil, err
	}
	return &node, nil
}

// target resolves the operation to the pair every control-plane call takes: the
// cluster's UUID and the backend node's.
func (r *StorageNodeOpsReconciler) target(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (clusterID, nodeID string, err error) {
	node, err := r.node(ctx, ops)
	if err != nil {
		return "", "", err
	}
	if node.Status.UUID == "" {
		return "", "", fatalf("node %s has not been provisioned in the control plane yet",
			ops.Spec.NodeRef)
	}
	var cluster simplyblockv1alpha2.StorageCluster
	key := types.NamespacedName{Name: node.Spec.ClusterRef, Namespace: node.Namespace}
	if err := r.Get(ctx, key, &cluster); err != nil {
		return "", "", err
	}
	if cluster.Status.UUID == "" {
		return "", "", fatalf("cluster %s has not been created in the control plane yet",
			node.Spec.ClusterRef)
	}
	return cluster.Status.UUID, node.Status.UUID, nil
}

// clusterReady is the gate of §7.1: a node operation runs inside a cluster, and
// one whose cluster is not active or is mid-rebalance will either be rejected by
// the control plane or succeed into an inconsistent layout.
//
// It reports a reason rather than an error, because holding is the response and a
// reason is what an event carries. A cluster whose reading cannot be taken at all
// is an error, which the caller retries.
// skipsClusterGate reports the operations that run whatever the cluster says
// about itself.
//
// They are the operations whose effect is the cluster's reading changing, so a
// gate on that reading holds each of them on itself. A node is removed from an
// unready cluster precisely to make the cluster ready; holding the removal until
// the cluster is active closes a loop with no way out, and it is what a node
// whose add never finished does to the cluster it was being added to. A shutdown
// or a suspend is what makes a cluster degraded, and a restart or a resume is
// what makes it active again: a shutdown held on the degraded cluster it
// produced is the loop that held a node's lock for hours on 2026-09-28, and a
// restart held on the same reading is the recovery being unavailable exactly
// when it is needed.
//
// The two actions that move data still wait. The gate exists to keep a
// relocation or a maintenance window off a cluster that cannot take it, and
// those are the two that move data (§7.1).
func skipsClusterGate(ops *simplyblockv1alpha2.StorageNodeOps) bool {
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageNodeOpsActionRemove,
		simplyblockv1alpha2.StorageNodeOpsActionShutdown,
		simplyblockv1alpha2.StorageNodeOpsActionRestart,
		simplyblockv1alpha2.StorageNodeOpsActionSuspend,
		simplyblockv1alpha2.StorageNodeOpsActionResume:
		return true
	default:
		return false
	}
}

// running reports an operation that has been admitted: it holds its node's lock
// and is somewhere in its graph. The cluster gate is asked of every other one.
func running(ops *simplyblockv1alpha2.StorageNodeOps) bool {
	return ops.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseRunning
}

func (r *StorageNodeOpsReconciler) clusterReady(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
) (bool, string, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := types.NamespacedName{Name: node.Spec.ClusterRef, Namespace: node.Namespace}
	if err := r.Get(ctx, key, &cluster); err != nil {
		// A cluster object that does not exist is a cluster the operation cannot
		// run in, which is a reason to hold rather than an error to retry, and
		// not the same thing as a node that does not exist: that one the lock
		// fails the operation on.
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf(
				"StorageCluster %s, which node %s belongs to, does not exist",
				node.Spec.ClusterRef, node.Name), nil
		}
		return false, "", err
	}
	if cluster.Status.UUID == "" {
		return false, fmt.Sprintf(
			"cluster %s has not been created in the control plane yet", cluster.Name), nil
	}

	// The cache is trusted only once the one cluster stream has delivered its
	// snapshot. A cluster missing from an unsynced cache and one the control
	// plane has forgotten look identical, and reading the first as the second
	// would hold every node operation in the deployment.
	if r.Clusters == nil || !r.Clusters.SyncedRoot() {
		return true, "", nil
	}
	reading, ok := r.Clusters.Lookup(cluster.Status.UUID)
	if !ok {
		return false, fmt.Sprintf(
			"the control plane no longer reports cluster %s", cluster.Name), nil
	}
	if reading.Status != utils.ClusterStatusActive {
		admitted, err := r.degradedByOwnDomain(ctx, ops, node, &cluster, reading.Status)
		if err != nil {
			return false, "", err
		}
		if !admitted {
			return false, fmt.Sprintf("cluster %s is %s rather than active",
				cluster.Name, reading.Status), nil
		}
	}
	if reading.Rebalancing && !awaitedByRebalance(ops, node, reading.RebalancingWaitsOn) {
		return false, fmt.Sprintf(
			"cluster %s is rebalancing; the operation resumes when it settles", cluster.Name), nil
	}
	return true, "", nil
}

// awaitedByRebalance reports a relocation of a node that is down and that the
// cluster's data migrations are waiting to see recover.
//
// Such a rebalance does not settle by itself: a migration suspended on an
// unavailable node waits for that node, and the cluster stays rebalancing for
// as long as it waits. A relocation of that node held until the rebalance
// settled waited on the very thing that was waiting on it (k3s lab,
// 2026-12-20: a node parked by a refused restart, its peers' device
// migrations suspended on it, and the Migrate that was to bring it back held
// on the rebalance until a restart by hand broke the circle). A relocation of
// a node that is serving moves data the rebalance has not finished with, and
// is held as before.
func awaitedByRebalance(
	ops *simplyblockv1alpha2.StorageNodeOps, node *simplyblockv1alpha2.StorageNode, waitsOn []string,
) bool {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionMigrate {
		return false
	}
	if node.Status.UUID == "" || node.Status.Status == "" || !accountsForDegraded(node.Status.Status) {
		return false
	}
	return slices.Contains(waitsOn, node.Status.UUID)
}

// degradedByOwnDomain reports a maintenance window, or the relocation of a node
// that is down, whose cluster is degraded
// only by nodes of the window's own failure domain, on a cluster where a
// failure domain is the unit, or only by the window's own unit, on any cluster
// (maintenancedomains.go).
//
// The second is the host with a device out or with the node that failed, which
// is the host that has to be drained for the repair: held on the degraded
// cluster it made itself, its window waited for as long as the fault lasted.
//
// Such a cluster can take one more node of that domain down: the stripes the
// node holds a chunk of have lost nothing to the nodes already down. That is
// read from the nodes, of which one of the window's own domain has to be down
// and none of another, and from the devices, of which none of another domain
// may be out (maintenancedomains.go). A journal still replicating degrades a
// cluster too and shows in neither; the control plane's refusal of the
// shutdown is what stands behind this for that case. Holding
// the window on it is what made the maintenance of a failure domain one worker
// at a time, because the first worker's shutdown is what degrades the cluster
// the second worker's window is then held on.
//
// A relocation is admitted the same way when its own node is one of the nodes
// that are down. That is the node of a host that died, and the relocation is
// what brings it back: held until the cluster was active, it waited on the
// very thing it was there to repair. A relocation of a node that is still
// serving takes a node out of a cluster that is already degraded, and is held.
//
// No other operation is admitted this way.
func (r *StorageNodeOpsReconciler) degradedByOwnDomain(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
	status string,
) (bool, error) {
	if status != utils.ClusterStatusDegraded {
		return false, nil
	}
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance:
	case simplyblockv1alpha2.StorageNodeOpsActionMigrate:
		if node.Status.Status == "" || !accountsForDegraded(node.Status.Status) {
			return false, nil
		}
	default:
		return false, nil
	}
	layout, err := r.maintenanceLayout(ctx, cluster)
	if err != nil {
		return false, err
	}
	var devices simplyblockv1alpha2.StorageDeviceList
	if err := r.List(ctx, &devices, client.InNamespace(cluster.Namespace)); err != nil {
		return false, fmt.Errorf("list the devices of cluster %s: %w", cluster.Name, err)
	}
	if layout.downOnlyIn(node) {
		_, out := layout.deviceOutElsewhere(node, devices.Items)
		return !out, nil
	}
	return layout.impairedOnlyInOwnUnit(node, devices.Items), nil
}

// clusterLabel is the metric label for the operation's cluster. It is the object
// name rather than the UUID, matching every other series in this package, and it
// is empty for an operation whose node has gone rather than an error: a metric is
// not worth failing a reconcile over.
func (r *StorageNodeOpsReconciler) clusterLabel(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) string {
	node, err := r.node(ctx, ops)
	if err != nil {
		return ""
	}
	return node.Spec.ClusterRef
}

// nodeReading is what the control plane currently says about the node, from the
// stream's cache once it has delivered its snapshot and from the control plane
// until then.
//
// An operation asks this on every pass of every step, so a drain that takes an
// hour is hundreds of reads the informer is already holding. The gate is the
// snapshot rather than a preference, because a node missing from an unsynced
// cache and one the control plane has forgotten look identical, and reading the
// first as the second would report a shutdown complete while the node is still up.
func (r *StorageNodeOpsReconciler) nodeReading(
	ctx context.Context, clusterID, nodeID string,
) (NodeReading, error) {
	if r.Nodes != nil && r.Nodes.Synced(cpinformer.Scope{clusterID}) {
		if _, dto, ok := r.Nodes.Lookup(nodeID); ok {
			return readingFromDTO(dto), nil
		}
		return NodeReading{}, fmt.Errorf("the control plane no longer reports node %s", nodeID)
	}

	reading, ok, err := r.API.StorageNode(ctx, clusterID, nodeID)
	if err != nil {
		return NodeReading{}, fmt.Errorf("read node %s: %w", nodeID, err)
	}
	if !ok {
		return NodeReading{}, fmt.Errorf("the control plane no longer reports node %s", nodeID)
	}
	return reading, nil
}

// readingFromDTO projects a streamed node onto the reading every predicate in
// this package is written against. The stream carries less than the list does —
// no device counts, no memory, and no uptime — so those stay at their zero values
// and no completion condition reads them.
func readingFromDTO(dto subscriptions.NodeDTO) NodeReading {
	return NodeReading{
		UUID:          dto.ID,
		Status:        dto.Status,
		ManagementIP:  dto.ManagementIP,
		Health:        dto.HealthCheck,
		Hostname:      dto.Hostname,
		CPUCount:      dto.CPUCount,
		Volumes:       dto.Volumes,
		RPCPort:       dto.RPCPort,
		LvolPort:      dto.LvolPort,
		NVMeOFPort:    dto.NVMeOFPort,
		FailureDomain: dto.FailureDomain,
		Socket:        dto.Socket,

		SecondaryNodeID: dto.SecondaryNodeID,
		TertiaryNodeID:  dto.TertiaryNodeID,

		SpdkImage:      dto.SpdkImage,
		SpdkProxyImage: dto.SpdkProxyImage,

		LastSpdkTermination: dto.LastSpdkTermination,

		RestartRefused:       dto.RestartRefused,
		LastRestartRefusal:   dto.LastRestartRefusal,
		LastRestartRefusalAt: dto.LastRestartRefusalAt,
		CoreDumps:            dto.CoreDumps,
	}
}

// hold reports an operation that is admitted, holds nothing, and is waiting.
// Pending is both where an operation starts and where it waits, and the
// OperationQueued event is the only thing that separates the two.
func (r *StorageNodeOpsReconciler) hold(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, message string,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		if status.Phase == "" {
			status.Phase = simplyblockv1alpha2.StorageNodeOpsPhasePending
		}
		status.Message = message
	})
}

// note replaces status.message without moving anything else. It is one sentence
// about where the operation is, replaced as it moves, and never a log.
func (r *StorageNodeOpsReconciler) note(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, message string,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		status.Message = message
	})
}

// wait records a pass that left the step unfinished: its message, and the
// machine's position. The position is written from the machine because a step may
// have extended its deadline (Machine.Extend), and the machine is the one place a
// deadline is decided. A pass that changed nothing writes nothing.
func (r *StorageNodeOpsReconciler) wait(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	machine *statemachine.Machine[step],
	message string,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		status.Message = message
		status.Step = snapshotOf(status.Step, machine)
	})
}

// snapshotOf is the machine's position as the operation stores it, keeping the
// claim the stored step carries.
//
// The machine knows its state and deadline and nothing of claims, which are taken
// on the stored step by the calls a pass makes (once). Writing the machine's
// snapshot alone would drop the claim a call of this very pass took, and the
// next pass, finding no claim, would make the call again. A claim taken in
// another state holds nothing in this one, so only a claim on the same state is
// kept.
func snapshotOf(
	stored statemachine.KubeSnapshot, machine *statemachine.Machine[step],
) statemachine.KubeSnapshot {
	snapshot := statemachine.ToKube(machine.Snapshot())
	if claim := stored.Claim; claim != nil && claim.State == snapshot.State {
		kept := *claim
		snapshot.Claim = &kept
	}
	return snapshot
}

// recordStep persists the step the operation is about to be in, with the instant
// it expires. Both travel together, because a step persisted without its deadline
// restores as a step that can never time out.
func (r *StorageNodeOpsReconciler) recordStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	next step,
	deadline *metav1.Time,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
		status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
		status.Step = statemachine.KubeSnapshot{State: string(next), Deadline: deadline}
	})
}

// writeStatus applies the mutation and patches only when something changed.
//
// observedGeneration is written here rather than by each caller, and on this kind
// its second advance is precisely the signal that spec.abort has been observed: a
// user who sets it and sees an unchanged status cannot otherwise tell a controller
// that has not looked from one that looked and declined.
func (r *StorageNodeOpsReconciler) writeStatus(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	mutate func(*simplyblockv1alpha2.StorageNodeOpsStatus),
) error {
	// Retried rather than swallowed on a conflict. A caller that read nil would
	// take the write for done, and finish does: it releases the node's lock
	// straight afterward, so a dropped terminal status would free the node for
	// the next operation while this one still reported Running.
	//
	// The first attempt starts from the caller's object rather than from a
	// read. That object carries every write this pass made, including a claim
	// on the step, which the cache may not have seen yet. Read from the cache,
	// it would patch against the version before the claim and conflict until
	// the cache caught up. Only a conflict means somebody else wrote, and only
	// then does an attempt read the object again, and so does the first one
	// when the caller's object was never read and carries no version to patch
	// against.
	reread := ops.ResourceVersion == ""
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := *ops.DeepCopy()
		if reread {
			if err := r.Get(ctx, client.ObjectKeyFromObject(ops), &fresh); err != nil {
				return err
			}
		}
		reread = true

		desired := *fresh.Status.DeepCopy()
		mutate(&desired)
		desired.ObservedGeneration = fresh.Generation

		if equalOpsStatus(fresh.Status, desired) {
			// Still published to the caller, which reads the object it passed in
			// on the next line of its own logic.
			ops.Status = desired
			ops.ResourceVersion = fresh.ResourceVersion
			return nil
		}

		patch := client.MergeFromWithOptions(fresh.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		fresh.Status = desired
		if err := r.Status().Patch(ctx, &fresh, patch); err != nil {
			return err
		}
		ops.Status = fresh.Status
		ops.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

// emit raises an event on the operation and mirrors it onto the target node.
//
// The mirror is not duplication. An operation's events belong on the object that
// outlives it as its audit record, and the node is where somebody investigating a
// stuck cluster starts: they have the worker's name and not the operation's
// (§13.1).
func (r *StorageNodeOpsReconciler) emit(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	eventType, reason, message string,
) {
	r.Recorder.Eventf(ops, nil, eventType, reason, reason, "%s", message)
	if node, err := r.node(ctx, ops); err == nil {
		r.Recorder.Eventf(node, nil, eventType, reason, reason, "%s", message)
	}
}

// once makes call under a claim on the operation's current step, and reports
// whether this pass made it. A pass that loses the claim made no call: either
// another pass holds a live claim on the step, or this pass read the operation
// at a version a newer write has replaced. Either way it waits, and the next
// pass reads again. also edits status that has to be written before the call,
// and travels in the claim's own patch.
func (r *StorageNodeOpsReconciler) once(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, call func() error,
	also ...func(),
) (bool, error) {
	return statemachine.WithClaim(ctx, ops.Status.Step, claimLease,
		stepclaim.Writer(r.Client, ops, &ops.Status.Step, also...), call)
}

// terminalOps reports a phase the operation can never leave.
func terminalOps(phase simplyblockv1alpha2.StorageNodeOpsPhase) bool {
	switch phase {
	case simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded,
		simplyblockv1alpha2.StorageNodeOpsPhaseFailed,
		simplyblockv1alpha2.StorageNodeOpsPhaseAborted:
		return true
	default:
		return false
	}
}

// terminalStepError is a step failure that retrying cannot fix: an action the
// control plane refused outright, a node with no UUID, a regular expression that
// does not compile. It is a distinct type so that the reconcile loop can tell it
// from a control plane that is briefly unreachable, which is the same shape of
// error and the opposite response.
type terminalStepError struct{ reason string }

func (e *terminalStepError) Error() string { return e.reason }

func fatalf(format string, args ...any) error {
	return &terminalStepError{reason: fmt.Sprintf(format, args...)}
}

// blockedStepError is a step that cannot proceed and has not gone wrong: a drain
// held by a pinned claim, one with no online peer to move to, a maintenance
// window waiting for its concurrency slot.
//
// It is a distinct type because the response is the opposite of a failure's. The
// operation holds, keeps its deadline running, and emits the reason it carries,
// because correct behavior that looks exactly like a stalled controller is what
// the event surface exists for (§13.1).
type blockedStepError struct {
	reason  string
	message string
}

func (e *blockedStepError) Error() string { return e.message }

func blockedf(reason, format string, args ...any) error {
	return &blockedStepError{reason: reason, message: fmt.Sprintf(format, args...)}
}

// equalOpsStatus compares two statuses for the purpose of deciding whether to
// write. It is spelled out rather than reflect.DeepEqual because the status
// carries pointers to timestamps, and two equal instants behind two pointers are
// not deeply equal.
func equalOpsStatus(a, b simplyblockv1alpha2.StorageNodeOpsStatus) bool {
	if a.Phase != b.Phase || a.Message != b.Message ||
		a.ObservedGeneration != b.ObservedGeneration ||
		a.Step.State != b.Step.State ||
		!equalTime(a.Step.Deadline, b.Step.Deadline) ||
		!equalTime(a.StartedAt, b.StartedAt) ||
		!equalTime(a.CompletedAt, b.CompletedAt) {
		return false
	}
	if !equality.Semantic.DeepEqual(a.Removal, b.Removal) ||
		!equality.Semantic.DeepEqual(a.RestartCall, b.RestartCall) {
		return false
	}
	if (a.Drain == nil) != (b.Drain == nil) {
		return false
	}
	if a.Drain == nil {
		return true
	}
	return *a.Drain == *b.Drain
}

func equalTime(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(b)
}

// successMessage is what a finished operation says it did. A drain has its own,
// because how many volumes moved is the only number a reader wants from it.
func (r *StorageNodeOpsReconciler) successMessage(
	ops *simplyblockv1alpha2.StorageNodeOps,
) string {
	if ops.Spec.Action == simplyblockv1alpha2.StorageNodeOpsActionRemove {
		moved := int32(0)
		if d := ops.Status.Drain; d != nil {
			moved = d.VolumesMigrated
		}
		return fmt.Sprintf("node %s removed after moving %d volumes", ops.Spec.NodeRef, moved)
	}
	return fmt.Sprintf("the %s completed on node %s", ops.Spec.Action, ops.Spec.NodeRef)
}

// waitingMessage is what an unfinished step says. A drain's says how far through
// its volumes it is as well as which step, because the step alone does not locate
// a drain that runs for hours.
func (r *StorageNodeOpsReconciler) waitingMessage(
	ops *simplyblockv1alpha2.StorageNodeOps, current step,
) string {
	if d := ops.Status.Drain; d != nil && current == stepMigratingVolumes {
		return fmt.Sprintf("%d of %d volumes migrated", d.VolumesMigrated, d.VolumesTotal)
	}
	if removal := ops.Status.Removal; removal != nil &&
		(current == stepMigratingDevices || current == stepAwaitingRemoval) {
		return removalProgress(removal)
	}
	return fmt.Sprintf("waiting on %s", current)
}
