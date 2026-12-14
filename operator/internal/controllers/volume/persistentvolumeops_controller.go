// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The PersistentVolumeOps reconciler: it drives one migration of one volume to
// a terminal phase and leaves the object behind as the audit record.
//
// Two machines run, not one. The outer phase — Pending, Running, and the three
// terminal values — is identical for every action, so folding it into the
// action's graph would copy that spine once per action and a later fix would
// land in one copy (design-crd-model.md §3.1). The inner one is the action's
// steps, declared in graphs.go.
//
// Nothing here blocks. One reconcile advances at most one step: it asks whether
// the current step has finished, and either requeues or writes the next step
// down and enters it. A step that has not finished is waiting on something
// outside this process — a data copy, a Job on another node — and waiting for
// it inline would hold a worker for as long as the copy takes.
//
// The registered VolumeMigration reconciler runs beside this one. The two never
// act on the same object: they reconcile different kinds, and nothing creates
// one of each for a volume. What they do share is the volume, and this one
// alone takes a lock on it, which is the cost of the coexistence and the reason
// in-flight migrations are drained on the old kind rather than converted.
//
// design-persistentvolumeops.md is the specification.

package volume

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/driver"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/stepclaim"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	vmigration "github.com/simplyblock/simplyblock-operator/internal/volumemigration"
)

const (
	// opsFinalizer is what stops an operation deleted mid-flight from leaving
	// the volume locked and its validation Jobs running with nothing left to
	// account for them. The admission guard refuses a delete from the one step
	// where the work cannot be taken back; what reaches the finalizer is an
	// operation whose product this can unwind.
	opsFinalizer = "storage.simplyblock.io/persistentvolumeops-finalizer"

	// opsRetry is how long an operation waits before looking again at
	// something it cannot hurry: a lock another operation holds, a control
	// plane that is not accepting migrations, or a Job still running.
	opsRetry = 15 * time.Second

	// opsAdvance is how long a pass that moved the operation forward waits
	// before the next one. It is short because there is nothing to wait for:
	// the status write this pass made is itself a change the controller
	// watches, so this is the backstop for the event rather than the path the
	// next step normally arrives on.
	opsAdvance = time.Second

	// claimLease is how long a step's claimed call is trusted to be in flight
	// before another pass may make it again. The pass that made the call
	// records its result straight afterward, so the lease only runs out when
	// that pass crashed or its write failed. It covers a creation that outlives
	// the client's timeout, and stays well inside validatingDeadline so that a
	// crashed claim is retried before the step times out.
	claimLease = 2 * time.Minute

	// CSIDriverName is the driver whose volumes this operator can move. A
	// deployment that renamed its driver is matched against that name instead;
	// this is the default and the answer when no SimplyblockDriver exists.
	CSIDriverName = driver.DefaultDriverName

	// PersistentVolumeNameField indexes operations by the volume they act on.
	// Releasing a lock has to wake whatever was waiting on it, and the index is
	// what makes that a lookup rather than a listing of every operation in the
	// cluster on every release.
	PersistentVolumeNameField = ".spec.persistentVolumeName"
)

// MigrationClient is the control-plane surface a migration needs.
//
// It is an interface so that a test can drive the whole graph without an HTTP
// server, and it is declared here rather than in atlas-lib because what a
// migration needs is the operator's question rather than the client's.
type MigrationClient interface {
	// Volume resolves the subsystem the migration is addressed by: the control
	// plane migrates a subsystem rather than one volume inside it.
	Volume(ctx context.Context, handle lvol.VolumeHandle) (lvol.Volume, error)

	// SubsystemVolumes is how the sibling volumes are found. Each of them has
	// a consuming host that must reach the target before the cutover, because
	// at cutover every member moves at once.
	SubsystemVolumes(ctx context.Context, clusterID, nqn string) ([]lvol.Volume, error)

	CreateMigration(ctx context.Context, clusterID, nqn, targetNodeID string) (controlplane.Migration, error)
	ContinueMigration(ctx context.Context, clusterID, nqn, migrationID string) error
	GetMigration(ctx context.Context, clusterID, nqn, migrationID string) (controlplane.Migration, error)
	CancelMigration(ctx context.Context, clusterID, nqn, migrationID string) error

	RelocationClient
}

// PersistentVolumeOpsReconciler reconciles a PersistentVolumeOps.
type PersistentVolumeOpsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	API      MigrationClient

	// Reader is uncached, and the consumer lookup is what it is for: a stale
	// informer cache can miss a pod that is genuinely running, and a volume
	// whose consumer was missed is one whose host never gets the target's
	// paths and loses its volume at cutover.
	Reader client.Reader

	// Join is the control-plane surface of a JoinConsistencyGroup, and Swap
	// reaches the CSI node plugins that hold a moving volume's I/O. A join
	// fails when either is missing rather than running half a swap.
	Join JoinClient
	Swap SwapPeers

	// Clock is the time the suspend window is measured against, so a test can
	// close it. Nil is the wall clock.
	Clock func() time.Time

	// Images resolves the rebalancer image (images.yaml).
	Images *images.Resolver
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=persistentvolumeops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=persistentvolumeops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=persistentvolumeops/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters;storagenodes;storagepools;simplyblockdrivers,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters,verbs=patch
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch

// SetupWithManager registers the controller, the field index the queue reads,
// and the watch that wakes a queued operation when the volume's lock frees.
//
// The mapping is what makes the queue move. An operation waiting on a lock has
// nothing of its own to react to, so a controller watching only its own kind
// would leave every queued operation waiting out a requeue interval after the
// lock frees (design-crd-model.md §3.2).
func (r *PersistentVolumeOpsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&simplyblockv1alpha2.PersistentVolumeOps{},
		PersistentVolumeNameField,
		func(object client.Object) []string {
			ops, ok := object.(*simplyblockv1alpha2.PersistentVolumeOps)
			if !ok {
				return nil
			}
			return []string{ops.Spec.PersistentVolumeName}
		},
	); err != nil {
		return fmt.Errorf("index operations by the volume they act on: %w", err)
	}

	if r.Reader == nil {
		r.Reader = mgr.GetAPIReader()
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.PersistentVolumeOps{}).
		Named("persistentvolumeops").
		Watches(&corev1.PersistentVolume{},
			handler.EnqueueRequestsFromMapFunc(r.operationsOn),
			// A volume's own updates are frequent and mostly about capacity and
			// phase. What this watch is for is the lock changing hands and the
			// volume being deleted, and both are visible in metadata.
			builder.WithPredicates(volumeLockChanged{})).
		// A released migration slot is what lets the next queued operation of
		// the cluster start, and nothing else of the operation's own changes.
		Watches(&simplyblockv1alpha2.StorageCluster{},
			handler.EnqueueRequestsFromMapFunc(r.queuedOperations),
			builder.WithPredicates(slotChanged{})).
		Complete(r)
}

// operationsOn enqueues every operation naming this volume.
func (r *PersistentVolumeOpsReconciler) operationsOn(
	ctx context.Context, pv client.Object,
) []reconcile.Request {
	var operations simplyblockv1alpha2.PersistentVolumeOpsList
	if err := r.List(ctx, &operations,
		client.MatchingFields{PersistentVolumeNameField: pv.GetName()}); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(operations.Items))
	for i := range operations.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&operations.Items[i]),
		})
	}
	return requests
}

// queuedOperations enqueues every operation that has not started, which is
// every operation a freed migration slot can let go.
func (r *PersistentVolumeOpsReconciler) queuedOperations(
	ctx context.Context, _ client.Object,
) []reconcile.Request {
	var operations simplyblockv1alpha2.PersistentVolumeOpsList
	if err := r.List(ctx, &operations); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range operations.Items {
		ops := &operations.Items[i]
		if terminal(ops.Status.Phase) || ops.Status.Step.State != "" {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ops)})
	}
	return requests
}

func (r *PersistentVolumeOpsReconciler) Reconcile(
	ctx context.Context, req ctrl.Request,
) (ctrl.Result, error) {
	var ops simplyblockv1alpha2.PersistentVolumeOps
	if err := r.Get(ctx, req.NamespacedName, &ops); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ops.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, &ops)
	}

	// A terminal operation is a record rather than a task. Releasing the lock
	// here as well as on the transition is what covers the pass that crashed
	// between the two.
	if terminal(ops.Status.Phase) {
		return ctrl.Result{}, r.releaseLock(ctx, &ops)
	}

	if !controllerutil.ContainsFinalizer(&ops, opsFinalizer) {
		controllerutil.AddFinalizer(&ops, opsFinalizer)
		return ctrl.Result{}, r.Update(ctx, &ops)
	}

	subject, err := r.resolve(ctx, &ops)
	switch {
	case errors.Is(err, errVolumeGone):
		// The operation follows its volume. A claim deleted under a Delete
		// reclaim policy makes the driver delete the backing logical volume,
		// and moving a volume that is being deleted is work nobody will read.
		// Aborted rather than Failed, because a migration whose volume went
		// away did not go wrong.
		return r.abandon(ctx, &ops, err.Error())
	case err != nil:
		var fatal *terminalStepError
		if errors.As(err, &fatal) {
			r.event(&ops, corev1.EventTypeWarning, ReasonClusterUnresolvable, "%s", fatal.Error())
			return r.finish(ctx, &ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseFailed, fatal.Error())
		}
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, &ops, err.Error())
	}

	if ops.Spec.Action == simplyblockv1alpha2.PersistentVolumeOpsActionJoinConsistencyGroup {
		return r.reconcileJoin(ctx, &ops, subject)
	}

	// The named volume's pin is read before anything else is waited on, so a
	// refused operation says so at once rather than after queuing.
	if ops.Status.Step.State == "" {
		conflict, err := r.pinConflictOf(ctx, &ops, subject.targetUUID,
			[]*corev1.PersistentVolume{subject.pv})
		if err != nil {
			return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, &ops, err.Error())
		}
		if conflict != nil {
			return ctrl.Result{}, r.refuseForPin(ctx, &ops, conflict)
		}
	}

	// The slot serializes the control plane's migrations inside one cluster.
	// A Relocate replicates between clusters and does not take it.
	if ops.Status.Step.State == "" && ops.Spec.Action != simplyblockv1alpha2.PersistentVolumeOpsActionRelocate {
		holder, err := r.acquireSlot(ctx, &ops, subject.cluster)
		switch {
		case errors.Is(err, errSlotContended):
			return ctrl.Result{RequeueAfter: opsAdvance}, nil
		case err != nil:
			return ctrl.Result{}, err
		case holder != "":
			r.event(&ops, corev1.EventTypeNormal, ReasonOperationQueued,
				"Cluster %s is migrating a volume for operation %s; this one is waiting",
				subject.cluster.Name, holder)
			return ctrl.Result{RequeueAfter: opsRetry}, r.hold(ctx, &ops, fmt.Sprintf(
				"waiting for operation %s to finish: cluster %s migrates one volume at a time",
				holder, subject.cluster.Name))
		}
	}

	lock, err := r.acquireLock(ctx, &ops, subject.pv, subject.targetUUID)
	if err != nil {
		return ctrl.Result{}, err
	}
	if lock.pinned != nil {
		return ctrl.Result{}, r.refuseForPin(ctx, &ops, lock.pinned)
	}
	if !lock.acquired {
		if lock.holder == "" {
			// Another writer moved a volume between the read and the patch.
			// Nothing is waited on, so the next pass simply tries again.
			return ctrl.Result{RequeueAfter: opsAdvance}, nil
		}
		if lock.volume == subject.pv.Name {
			r.event(&ops, corev1.EventTypeNormal, ReasonOperationQueued,
				"Volume %s is held by operation %s; this one is waiting", lock.volume, lock.holder)
		} else {
			r.event(&ops, corev1.EventTypeNormal, ReasonOperationQueued,
				"Volume %s, which shares a subsystem with volume %s, is held by operation %s; "+
					"this one is waiting", lock.volume, subject.pv.Name, lock.holder)
		}
		return ctrl.Result{RequeueAfter: opsRetry}, r.hold(ctx, &ops,
			fmt.Sprintf("waiting for operation %s to release volume %s", lock.holder, lock.volume))
	}

	return r.advance(ctx, &ops, subject)
}

// advance runs the action's machine forward by at most one step.
func (r *PersistentVolumeOpsReconciler) advance(
	ctx context.Context, ops *simplyblockv1alpha2.PersistentVolumeOps, subject *subject,
) (ctrl.Result, error) {
	machine, err := graphs(memberCount(ops)).FromSnapshot(ctx,
		statemachine.Action(ops.Spec.Action),
		statemachine.FromKube[step](ops.Status.Step))
	if err != nil {
		// An unrecognized step or action is a downgrade, a hand-edited object,
		// or a rename that shipped without a conversion, and none of them
		// resolve by reconciling again. The operation is terminal with what was
		// found in status.message, which leaves an audit record saying so.
		return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseFailed,
			fmt.Sprintf("the operation cannot be resumed: %v", err))
	}
	defer machine.Close()

	// A machine is born already in its initial state, so that state's entry
	// hook never runs and its deadline is never armed. Arming it on the first
	// pass is what stops the first step being the one step that cannot time
	// out.
	if ops.Status.Step.State == "" {
		return r.enterInitialStep(ctx, ops, machine)
	}

	current := machine.CurrentState()

	// An abort the graph cannot honor is noted and the step still runs, so the
	// operation reaches its end instead of waiting on a pass that never comes.
	if ops.Spec.Abort && machine.CanAbort() {
		return r.unwind(ctx, ops, subject, current)
	}
	// A committed cutover cannot be taken back: the control plane runs it to
	// the end whatever the operation does, so the move carries on and says why
	// the abort was not honored.
	if ops.Spec.Abort && ops.Spec.Action == simplyblockv1alpha2.PersistentVolumeOpsActionRelocate {
		r.event(ops, corev1.EventTypeNormal, ReasonRelocationAbortIgnored,
			"The abort arrived at step %s, after the commit; a committed cutover cannot be taken back", current)
	}

	if machine.TimeoutReached() {
		r.event(ops, corev1.EventTypeWarning, ReasonStepDeadlineExceeded,
			"Step %s outlived its deadline", current)
		stepDeadlinesExceeded.WithLabelValues(
			subject.clusterUUID, string(ops.Spec.Action), string(current)).Inc()
		return r.fail(ctx, ops, subject, fmt.Sprintf("step %s outlived its deadline", current))
	}

	done, err := r.perform(ctx, ops, subject, current)
	var waiting *stepWaiting
	if errors.As(err, &waiting) {
		err = nil
	}
	if errors.Is(err, errAlreadyOnTarget) {
		r.event(ops, corev1.EventTypeNormal, ReasonTargetNodeIsSource,
			"Volume %s is already on node %s with its subsystem; nothing was migrated",
			ops.Spec.PersistentVolumeName, subject.targetNodeName())
		return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseSucceeded,
			fmt.Sprintf("the volume is already on node %s; nothing was migrated", subject.targetNodeName()))
	}
	if err != nil {
		var superseded *errPinSuperseded
		if errors.As(err, &superseded) {
			return r.withdraw(ctx, ops, subject, superseded.Error())
		}
		var fatal *terminalStepError
		if errors.As(err, &fatal) {
			return r.fail(ctx, ops, subject, fatal.Error())
		}
		logf.FromContext(ctx).Error(err, "the step could not be advanced",
			"operation", ops.Name, "step", current)
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, err.Error())
	}
	if !done {
		message := fmt.Sprintf("waiting on %s", current)
		if waiting != nil {
			message += ": " + waiting.message
		}
		if ops.Spec.Abort {
			message += "; the abort arrived after the volume had moved and cannot be honored"
		}
		return r.waitOn(machine), r.note(ctx, ops, message)
	}

	r.observeStep(ops, subject, current)

	if machine.IsTerminal() {
		if ops.Spec.Action == simplyblockv1alpha2.PersistentVolumeOpsActionRelocate {
			r.event(ops, corev1.EventTypeNormal, ReasonOperationSucceeded,
				"Volume %s was moved to member %s", ops.Spec.PersistentVolumeName, ops.Spec.Relocate.TargetClusterRef)
			return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseSucceeded,
				fmt.Sprintf("the volume was moved to member %s", ops.Spec.Relocate.TargetClusterRef))
		}
		r.countTowardRealignment(ctx, subject)
		r.event(ops, corev1.EventTypeNormal, ReasonOperationSucceeded,
			"Volume %s was moved to node %s", ops.Spec.PersistentVolumeName, subject.targetNodeName())
		return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseSucceeded,
			fmt.Sprintf("the volume was moved to node %s", subject.targetNodeName()))
	}

	next := relocateSuccessor(ops, machine)
	// Write-ahead: the step is recorded before it is entered, so a crash
	// between the two leaves a record that the step was attempted rather than a
	// record that it was not.
	if err := r.recordStep(ctx, ops, next, nil); err != nil {
		return ctrl.Result{}, err
	}
	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	snapshot := statemachine.ToKube(machine.Snapshot())
	return ctrl.Result{RequeueAfter: opsAdvance}, r.recordStep(ctx, ops, next, snapshot.Deadline)
}

// enterInitialStep sets the first step's deadline and moves the operation to
// Running.
func (r *PersistentVolumeOpsReconciler) enterInitialStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	machine *statemachine.Machine[step],
) (ctrl.Result, error) {
	now := metav1.Now()
	deadline := metav1.NewTime(now.Add(initialDeadline))
	// A pass that read a cached copy from before the start finds, once its
	// write conflicts and it reads the operation again, the first step already
	// entered. It then neither moves that step's deadline nor announces the
	// start a second time: only the pass that entered the step does.
	started := false
	if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.PersistentVolumeOpsStatus) {
		started = status.Step.State == ""
		if !started {
			return
		}
		status.Phase = simplyblockv1alpha2.PersistentVolumeOpsPhaseRunning
		status.Step = statemachine.KubeSnapshot{
			State:    string(machine.CurrentState()),
			Deadline: &deadline,
		}
		status.Message = runningMessage
		if status.StartedAt == nil {
			status.StartedAt = &now
		}
		status.DeferredSince = nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	if started {
		r.event(ops, corev1.EventTypeNormal, ReasonOperationStarted,
			"The operation acquired the lock on volume %s and started",
			ops.Spec.PersistentVolumeName)
	}
	return ctrl.Result{RequeueAfter: opsAdvance}, nil
}

// unwind honors an abort the graph allows. Verifying has already cut the volume
// over, so an abort there is not honored: it would leave the volume moved and the
// paths its move created untracked.
func (r *PersistentVolumeOpsReconciler) unwind(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	subject *subject,
	current step,
) (ctrl.Result, error) {
	if err := r.discardMigration(ctx, ops, subject); err != nil {
		// Not terminal. The operation stays where it is and the abort is
		// honored on a later pass, because ending it now is what leaks the
		// backend migration and the paths it published.
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops,
			fmt.Sprintf("the abort is waiting on the migration being taken back: %v", err))
	}

	r.event(ops, corev1.EventTypeNormal, ReasonOperationAborted,
		"The operation was aborted at step %s and unwound", current)
	return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseAborted,
		fmt.Sprintf("aborted at step %s", current))
}

// fail ends the operation, having first taken back what it created. A migration
// abandoned with its target paths still connected on every consumer host is the
// defect this package exists around, and a failure is the commonest way to get
// there.
func (r *PersistentVolumeOpsReconciler) fail(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	subject *subject,
	message string,
) (ctrl.Result, error) {
	if err := r.discardMigration(ctx, ops, subject); err != nil {
		logf.FromContext(ctx).Error(err, "the migration could not be taken back",
			"operation", ops.Name)
		message += fmt.Sprintf(" (taking the migration back also failed: %v)", err)
	}
	r.event(ops, corev1.EventTypeWarning, ReasonOperationFailed, "%s", message)
	return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseFailed, message)
}

// withdraw ends an operation whose request was withdrawn while it ran, the pin
// it was raised for having been removed or changed. The migration is taken back
// first, and the operation is Aborted rather than Failed, because nothing went
// wrong.
func (r *PersistentVolumeOpsReconciler) withdraw(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	subject *subject,
	message string,
) (ctrl.Result, error) {
	if err := r.discardMigration(ctx, ops, subject); err != nil {
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops,
			fmt.Sprintf("%s; the migration is being taken back: %v", message, err))
	}
	r.event(ops, corev1.EventTypeNormal, ReasonOperationAborted, "%s", message)
	return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseAborted, message)
}

// abandon ends an operation whose volume went away, which is a stop rather than
// a failure. Cancel first, then let the object go: a logical volume with a
// migration running against it is not one the control plane can cleanly delete.
func (r *PersistentVolumeOpsReconciler) abandon(
	ctx context.Context, ops *simplyblockv1alpha2.PersistentVolumeOps, message string,
) (ctrl.Result, error) {
	if err := r.discardMigration(ctx, ops, nil); err != nil {
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops,
			fmt.Sprintf("the volume is gone and the migration could not be taken back: %v", err))
	}
	r.event(ops, corev1.EventTypeNormal, ReasonOperationAborted, "%s", message)
	return r.finish(ctx, ops, simplyblockv1alpha2.PersistentVolumeOpsPhaseAborted, message)
}

// teardown unwinds what the operation created, releases the volume's lock, and
// lets the object go.
//
// The admission guard refuses a delete from the step where the work cannot be
// taken back, so what reaches here either produced nothing or produced
// something this can discard. A finalizer that cannot finish holds the object
// open rather than dropping the paths, which is the intended outcome: a path
// connected with nothing tracking it blocks every later migration of the
// volume, and has.
func (r *PersistentVolumeOpsReconciler) teardown(
	ctx context.Context, ops *simplyblockv1alpha2.PersistentVolumeOps,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ops, opsFinalizer) {
		return ctrl.Result{}, nil
	}

	if ops.Spec.Action == simplyblockv1alpha2.PersistentVolumeOpsActionJoinConsistencyGroup &&
		!terminal(ops.Status.Phase) {
		return r.teardownJoin(ctx, ops)
	}

	if !terminal(ops.Status.Phase) {
		if err := r.discardMigration(ctx, ops, nil); err != nil {
			r.event(ops, corev1.EventTypeWarning, ReasonCleanupBlocked,
				"The delete is held because the cleanup has not finished: %v", err)
			logf.FromContext(ctx).Error(err, "the migration could not be taken back",
				"operation", ops.Name)
			return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops,
				fmt.Sprintf("the delete is held until the cleanup finishes: %v", err))
		}
	}

	if err := r.releaseLock(ctx, ops); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(ops, opsFinalizer)
	return ctrl.Result{}, r.Update(ctx, ops)
}

// waitOn requeues for whatever is left of the current step's deadline, so that
// a step with a long budget is looked at when it expires rather than on a fixed
// interval, and a step with a short one is not left waiting past it.
func (r *PersistentVolumeOpsReconciler) waitOn(machine *statemachine.Machine[step]) ctrl.Result {
	if remaining, bounded := machine.RequeueAfter(); bounded && remaining < opsRetry {
		return ctrl.Result{RequeueAfter: remaining}
	}
	return ctrl.Result{RequeueAfter: opsRetry}
}

// firstSuccessor is the step that follows the current one. The graph is a line
// rather than a tree, so the first edge is the only edge, and a graph that
// grows a branch will need the choice made here rather than in the caller.
func firstSuccessor(machine *statemachine.Machine[step]) step {
	for next := range machine.AllowedTransitions() {
		return next
	}
	return machine.CurrentState()
}

// finish writes a terminal phase, releases the volume's lock, and records what
// the operation cost.
func (r *PersistentVolumeOpsReconciler) finish(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	phase simplyblockv1alpha2.PersistentVolumeOpsPhase,
	message string,
) (ctrl.Result, error) {
	now := metav1.Now()
	if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.PersistentVolumeOpsStatus) {
		status.Phase = phase
		status.Message = message
		status.CompletedAt = &now
		// A failed or aborted operation keeps the step it broke in; a succeeded one reads Completed.
		if phase == simplyblockv1alpha2.PersistentVolumeOpsPhaseSucceeded {
			status.Step = statemachine.KubeSnapshot{State: string(simplyblockv1alpha2.PersistentVolumeOpsStepCompleted)}
		}
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.observeOperation(ops, phase)
	return ctrl.Result{}, r.releaseLock(ctx, ops)
}

// countTowardRealignment records that one more volume has moved, which is what
// the rebalancer's periodic loop reads to decide that a control-plane data
// realignment is owed.
//
// It is counted here rather than on every terminal phase, because only a move
// that landed leaves the cluster's data laid out against the placement it had
// before. An aborted or failed operation left the volume where it was.
//
// Best effort: a realignment that is late is not a realignment that is lost,
// since the next move to finish increments again and a realignment is
// idempotent. Failing the operation over it would be reporting a move that
// worked as one that did not.
func (r *PersistentVolumeOpsReconciler) countTowardRealignment(
	ctx context.Context, subject *subject,
) {
	name, err := vmigration.RecordVolumeMoved(
		ctx, r.Client, subject.namespace(), subject.clusterUUID)
	switch {
	case err != nil:
		logf.FromContext(ctx).Error(err, "the volume move could not be counted for the realignment",
			"cluster", subject.clusterUUID)
	case name == "":
		logf.FromContext(ctx).Info("no StorageCluster reports this volume's cluster, "+
			"so the move was not counted for the realignment", "cluster", subject.clusterUUID)
	}
}

// hold reports an operation that is admitted, holds nothing, and is waiting.
// Pending is both where an operation starts and where it waits, and
// status.deferredSince is what says since when — in status rather than in
// memory, because the operator may restart and an observer needs to see it.
func (r *PersistentVolumeOpsReconciler) hold(
	ctx context.Context, ops *simplyblockv1alpha2.PersistentVolumeOps, message string,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.PersistentVolumeOpsStatus) {
		if status.Phase == "" {
			status.Phase = simplyblockv1alpha2.PersistentVolumeOpsPhasePending
		}
		if status.DeferredSince == nil {
			now := metav1.Now()
			status.DeferredSince = &now
		}
		status.Message = message
	})
}

// note replaces status.message without moving anything else. It is one sentence
// about where the operation is, replaced as it moves, and never a log.
func (r *PersistentVolumeOpsReconciler) note(
	ctx context.Context, ops *simplyblockv1alpha2.PersistentVolumeOps, message string,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.PersistentVolumeOpsStatus) {
		status.Message = message
	})
}

// recordStep persists the step the operation is about to be in, with the
// instant it expires. Both travel together, because a step persisted without
// its deadline restores as a step that can never time out.
//
// The message is reset with it: whatever the previous step was waiting on is
// no longer what the operation waits on.
func (r *PersistentVolumeOpsReconciler) recordStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	next step,
	deadline *metav1.Time,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.PersistentVolumeOpsStatus) {
		status.Phase = simplyblockv1alpha2.PersistentVolumeOpsPhaseRunning
		status.Step = statemachine.KubeSnapshot{State: string(next), Deadline: deadline}
		status.Message = runningMessage
	})
}

// runningMessage is status.message while a step runs and has nothing to say
// about what it waits on.
const runningMessage = "the operation holds the volume and is running"

// writeStatus applies the mutation and patches only when something changed.
//
// Retried rather than swallowed on a conflict. A caller that read nil would
// take the write for done, and finish does: it releases the volume's lock
// straight afterward, so a dropped terminal status would free the volume for
// the next migration while this operation still reported Running.
func (r *PersistentVolumeOpsReconciler) writeStatus(
	ctx context.Context,
	ops *simplyblockv1alpha2.PersistentVolumeOps,
	mutate func(*simplyblockv1alpha2.PersistentVolumeOpsStatus),
) error {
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
			if err := r.Get(ctx, types.NamespacedName{Name: ops.Name}, &fresh); err != nil {
				return err
			}
		}
		reread = true

		desired := *fresh.Status.DeepCopy()
		mutate(&desired)
		desired.ObservedGeneration = fresh.Generation

		if reflect.DeepEqual(fresh.Status, desired) {
			// Still published to the caller, which reads the object it passed
			// in on the next line of its own logic.
			ops.Status = desired
			ops.ResourceVersion = fresh.ResourceVersion
			return nil
		}

		patch := client.MergeFromWithOptions(fresh.DeepCopy(), client.MergeFromWithOptimisticLock{})
		fresh.Status = desired
		if err := r.Status().Patch(ctx, &fresh, patch); err != nil {
			return err
		}
		ops.Status = fresh.Status
		ops.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

// once makes call under a claim on the operation's current step, applies also
// in the claim's own patch, and reports whether this pass made the call. A pass
// that loses the claim made no call: either another pass holds a live claim on
// the step, or this pass read the operation at a version a newer write has
// replaced. Either way it waits, and the next pass reads again.
func (r *PersistentVolumeOpsReconciler) once(
	ctx context.Context, ops *simplyblockv1alpha2.PersistentVolumeOps,
	call func() error, also ...func(),
) (bool, error) {
	return statemachine.WithClaim(ctx, ops.Status.Step, claimLease,
		stepclaim.Writer(r.Client, ops, &ops.Status.Step, also...), call)
}

func (r *PersistentVolumeOpsReconciler) event(
	object client.Object, eventType, reason, format string, args ...any,
) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(object, nil, eventType, reason, reason, format, args...)
}

// terminal reports a phase the operation can never leave.
func terminal(phase simplyblockv1alpha2.PersistentVolumeOpsPhase) bool {
	switch phase {
	case simplyblockv1alpha2.PersistentVolumeOpsPhaseSucceeded,
		simplyblockv1alpha2.PersistentVolumeOpsPhaseFailed,
		simplyblockv1alpha2.PersistentVolumeOpsPhaseAborted:
		return true
	default:
		return false
	}
}

// memberCount is how many volumes the migrated subsystem holds, which is what
// the copy's deadline scales by. It is zero until the migration's creation
// reports one, and the graph turns that into the base bound.
func memberCount(ops *simplyblockv1alpha2.PersistentVolumeOps) int32 {
	if ops.Status.Relocate != nil {
		return int32(len(ops.Status.Relocate.Volumes))
	}
	if ops.Status.Migration == nil || ops.Status.Migration.MemberCount == nil {
		return 0
	}
	return *ops.Status.Migration.MemberCount
}

// terminalStepError is a step failure that retrying cannot fix: a volume this
// operator cannot address, a target node that is not this volume's, a control
// plane that refused the migration outright. It is a distinct type so that the
// reconcile loop can tell it from a control plane that is briefly unreachable,
// which is the same shape of error and the opposite response.
type terminalStepError struct{ reason string }

func (e *terminalStepError) Error() string { return e.reason }

func fatalf(format string, args ...any) error {
	return &terminalStepError{reason: fmt.Sprintf(format, args...)}
}

// stepWaiting is a step that has not finished and says what it waits for, which
// the operation's message carries after the step's name.
type stepWaiting struct{ message string }

func (e *stepWaiting) Error() string { return e.message }

func waitingf(format string, args ...any) error {
	return &stepWaiting{message: fmt.Sprintf(format, args...)}
}

// errVolumeGone is the volume having been deleted or begun deleting, which ends
// the operation without it having gone wrong.
var errVolumeGone = errors.New("the PersistentVolume this operation acts on is gone")

// volumeLockChanged narrows the volume watch to what this controller reacts to:
// the lock changing hands, and the volume being deleted. A PersistentVolume is
// otherwise updated often enough — capacity, phase, claim binding — that
// watching every change would reconcile every operation in the cluster for
// reasons none of them care about.
type volumeLockChanged struct{}

func (volumeLockChanged) Create(event.TypedCreateEvent[client.Object]) bool { return false }

func (volumeLockChanged) Delete(event.TypedDeleteEvent[client.Object]) bool { return true }

func (volumeLockChanged) Generic(event.TypedGenericEvent[client.Object]) bool { return false }

func (volumeLockChanged) Update(e event.TypedUpdateEvent[client.Object]) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	was := e.ObjectOld.GetAnnotations()[simplyblockv1alpha2.PersistentVolumeOpsLock]
	is := e.ObjectNew.GetAnnotations()[simplyblockv1alpha2.PersistentVolumeOpsLock]
	if was != is {
		return true
	}
	return e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
}

// slotChanged narrows the cluster watch to the migration slot changing hands.
type slotChanged struct{}

func (slotChanged) Create(event.TypedCreateEvent[client.Object]) bool { return false }

func (slotChanged) Delete(event.TypedDeleteEvent[client.Object]) bool { return false }

func (slotChanged) Generic(event.TypedGenericEvent[client.Object]) bool { return false }

func (slotChanged) Update(e event.TypedUpdateEvent[client.Object]) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	return e.ObjectOld.GetAnnotations()[simplyblockv1alpha2.StorageClusterMigrationSlot] !=
		e.ObjectNew.GetAnnotations()[simplyblockv1alpha2.StorageClusterMigrationSlot]
}

// ensure the predicates satisfy the interface they are passed as.
var (
	_ predicate.TypedPredicate[client.Object] = volumeLockChanged{}
	_ predicate.TypedPredicate[client.Object] = slotChanged{}
)
