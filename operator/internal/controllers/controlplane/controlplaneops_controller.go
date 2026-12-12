// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The ControlPlaneOps reconciler: the lock, the three actions, and the finalizer
// that releases the lock even when the operation is deleted while holding it.
//
// One operation per control plane is the strongest form of the limit in this
// group, because a control-plane operation interrupts every controller rather
// than one cluster or one node. A second operation is admitted, sits at Pending,
// and runs when the lock frees.
//
// Every action requires a managed control plane, since each acts on something
// the operator installed. The webhook refuses one naming a managed control
// plane at creation; this reconciler repeats the check, because an object may
// have been created while the webhook was not serving.
//
// design-controlplane.md §6 and §7 are the specification.

package controlplane

import (
	"context"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

const (
	// FinalizerControlPlaneOps is what guarantees the lock is released even when
	// the operation is deleted while it holds one, so that the control plane is
	// never left locked by an object that no longer exists.
	FinalizerControlPlaneOps = "storage.simplyblock.io/controlplaneops-finalizer"

	// opsRetry is how long an operation waits before looking again at something
	// it cannot hurry: a lock another operation holds, or work in flight it is
	// draining behind.
	opsRetry = 15 * time.Second

	// opsAdvance is how long a pass that moved the machine forward waits.
	opsAdvance = time.Second

	// restartedAtAnnotation is what restarts a workload. Writing a new value
	// into the pod template is what a rolling restart is: the Deployment
	// controller sees a changed template and rolls it, which is the same
	// mechanism `kubectl rollout restart` uses.
	restartedAtAnnotation = "storage.simplyblock.io/restartedAt"
)

// ControlPlaneOpsReconciler reconciles a ControlPlaneOps.
type ControlPlaneOpsReconciler struct {
	// Images resolves the image an Upgrade moves to when the operation names
	// none (images.yaml).
	Images *images.Resolver
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Prober is what Verifying re-reads the version with. It is the same
	// interface the entity's reconciler uses, for the same reason.
	Prober Prober
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplaneops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplaneops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplaneops/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusterops;storagenodeops;storagepoolops,verbs=get;list;watch

// Reconcile advances one operation by at most one step.
func (r *ControlPlaneOpsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ops simplyblockv1alpha2.ControlPlaneOps
	if err := r.Get(ctx, req.NamespacedName, &ops); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ops.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, &ops)
	}

	// A terminal operation is a record rather than a task. Re-reconciling one
	// does nothing at all, including nothing to its target: an operation that
	// finished has already released the lock, and taking it again to release it
	// again is how an unrelated operation loses one it legitimately holds.
	if terminalOps(ops.Status.Phase) {
		return ctrl.Result{}, r.ensureFinalizer(ctx, &ops)
	}
	if err := r.ensureFinalizer(ctx, &ops); err != nil {
		return ctrl.Result{}, err
	}

	target := &simplyblockv1alpha2.ControlPlane{}
	key := client.ObjectKey{Namespace: ops.Namespace, Name: ops.Spec.ControlPlaneRef}
	switch err := r.Get(ctx, key, target); {
	case apierrors.IsNotFound(err):
		return r.finish(ctx, &ops, nil, simplyblockv1alpha2.ControlPlaneOpsPhaseFailed,
			fmt.Sprintf("no ControlPlane %q in namespace %s", ops.Spec.ControlPlaneRef, ops.Namespace))
	case err != nil:
		return ctrl.Result{}, err
	}

	// The webhook refuses this at creation. It is repeated here because an
	// object may carry a source the webhook was not serving to check, and
	// because spec.source is immutable so the answer cannot have changed since.
	if !isLocal(target) {
		return r.failAndRelease(ctx, &ops, target,
			fmt.Sprintf("ControlPlane %q names a control plane this cluster does not host, "+
				"and every action of this kind acts on something the operator installed",
				target.Name))
	}

	if ops.Status.Phase != simplyblockv1alpha2.ControlPlaneOpsPhaseRunning {
		if locksFromTheStart(ops.Spec.Action) {
			acquired, result, err := r.acquireLock(ctx, &ops, target)
			if err != nil || !acquired {
				return result, err
			}
		} else if err := r.start(ctx, &ops, target); err != nil {
			// A HostMaintenance window starts without the lock: Holding is a
			// budget the window owns, and it takes the lock on the way into the
			// first step that touches the database (graphs.go, opsLockedSteps).
			return ctrl.Result{}, err
		}
	}

	return r.advance(ctx, &ops, target)
}

// acquireLock takes the target's status.activeOpsRef, which is the mutual
// exclusion every Ops kind in this group uses. An operation that finds the lock
// held by another stays Pending and asks again: the other operation finishes,
// and the wait is what keeps the outcome independent of the order two objects
// were applied in.
func (r *ControlPlaneOpsReconciler) acquireLock(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, ctrl.Result, error) {
	if !r.takeLock(ctx, ops, target) {
		held := target.Status.ActiveOpsRef
		if ops.Status.Phase != simplyblockv1alpha2.ControlPlaneOpsPhasePending {
			if err := r.setPhase(ctx, ops, simplyblockv1alpha2.ControlPlaneOpsPhasePending,
				fmt.Sprintf("waiting for operation %q to release the control plane", held)); err != nil {
				return false, ctrl.Result{}, err
			}
		}
		r.emit(ops, corev1.EventTypeNormal, OperationQueued,
			fmt.Sprintf("control plane %q is held by operation %q", target.Name, held))
		return false, ctrl.Result{RequeueAfter: opsRetry}, nil
	}
	if err := r.start(ctx, ops, target); err != nil {
		return false, ctrl.Result{}, err
	}
	return true, ctrl.Result{Requeue: true}, nil
}

// takeLock writes this operation into the target's status.activeOpsRef, and
// reports false when another operation holds it or when the write lost a race.
// Both are answered by asking again later, and neither is an error.
func (r *ControlPlaneOpsReconciler) takeLock(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) bool {
	switch held := target.Status.ActiveOpsRef; {
	case held == ops.Name:
		return true
	case held != "":
		return false
	}

	// The optimistic lock is what makes this a lock at all: two reconcilers that
	// both saw a free field patch the same resourceVersion, and one of them gets
	// a 409 and comes back to find the field taken.
	base := target.DeepCopy()
	target.Status.ActiveOpsRef = ops.Name
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Status().Patch(ctx, target, patch); err != nil {
		// A lost race is retried, not failed.
		target.Status.ActiveOpsRef = base.Status.ActiveOpsRef
		return false
	}
	return true
}

// start marks the operation Running and records when it started. For an action
// that locks from its first step this follows the lock; for one that does not,
// it is the whole of starting.
func (r *ControlPlaneOpsReconciler) start(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) error {
	now := metav1.Now()
	opsBase := ops.DeepCopy()
	ops.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseRunning
	ops.Status.StartedAt = &now
	ops.Status.Message = ""
	ops.Status.ObservedGeneration = ops.Generation
	if err := r.Status().Patch(ctx, ops, client.MergeFrom(opsBase)); err != nil {
		return err
	}
	if target.Status.ActiveOpsRef == ops.Name {
		r.emit(ops, corev1.EventTypeNormal, OperationStarted,
			fmt.Sprintf("acquired control plane %q and started %s", target.Name, ops.Spec.Action))
	} else {
		r.emit(ops, corev1.EventTypeNormal, OperationStarted,
			fmt.Sprintf("started %s on control plane %q", ops.Spec.Action, target.Name))
	}
	return nil
}

// advance runs the action's machine forward by at most one step.
func (r *ControlPlaneOpsReconciler) advance(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (ctrl.Result, error) {
	machine, err := opsGraphs().FromSnapshot(ctx, action(ops.Spec.Action),
		statemachine.FromKube[opsStep](ops.Status.Step))
	if err != nil {
		// An unrecognized step or action is a downgrade, a hand-edited object,
		// or a rename that shipped without a conversion, and none of them
		// resolve by reconciling again.
		return r.failAndRelease(ctx, ops, target,
			fmt.Sprintf("the operation cannot be resumed: %v", err))
	}
	defer machine.Close()

	if ops.Status.Step.State == "" {
		return r.enterInitialStep(ctx, ops, machine)
	}

	current := machine.CurrentState()

	// A step declared lock-free never holds the lock. The release after the
	// last locked step is written after that step's successor is recorded, so
	// a pass that finds the lock still held in a lock-free step is the pass
	// after a restart in between, and it finishes the release.
	if !holdsLock(ops.Spec.Action, current) {
		if err := r.releaseLock(ctx, ops, target); err != nil {
			return ctrl.Result{}, err
		}
	}

	if ops.Spec.Abort {
		return r.unwind(ctx, ops, target, machine, current)
	}

	timedOut := machine.TimeoutReached()
	if timedOut && ops.Spec.Action == simplyblockv1alpha2.ControlPlaneOpsActionHostMaintenance &&
		current == stepHolding {
		// A window's Holding deadline runs from the last drain observed in the
		// namespace (hostmaintenance_drain.go), so a pool whose update is
		// progressing never expires a window waiting its turn.
		open, err := r.holdingStillOpen(ctx, ops)
		if err != nil {
			return ctrl.Result{}, err
		}
		timedOut = !open
	}
	if timedOut {
		return r.failAndRelease(ctx, ops, target,
			fmt.Sprintf("step %s outlived its deadline", current))
	}

	done, held, err := r.perform(ctx, ops, target, current)
	switch {
	case err != nil:
		var fatal *terminalStepError
		if errorsAs(err, &fatal) {
			return r.failAndRelease(ctx, ops, target, fatal.Error())
		}
		if apierrors.IsConflict(err) {
			// A status write on a window the cache served stale. The next pass
			// reads the fresh object, and nothing is wrong to log.
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	case !done:
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, held)
	}

	next, ok := nextOpsStep(machine)
	if !ok {
		if err := r.releaseLock(ctx, ops, target); err != nil {
			return ctrl.Result{}, err
		}
		return r.finish(ctx, ops, target, simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded,
			fmt.Sprintf("%s finished", ops.Spec.Action))
	}
	// A step that holds the lock is entered holding it. The window takes the
	// lock here, on the way out of Holding, and a lock another operation holds
	// keeps the window in Holding with its budget up rather than failing it:
	// the other operation is a move, and a move takes seconds.
	if holdsLock(ops.Spec.Action, next) && !holdsLock(ops.Spec.Action, current) {
		if !r.takeLock(ctx, ops, target) {
			message := fmt.Sprintf("waiting for operation %q to release the control plane before %s",
				target.Status.ActiveOpsRef, next)
			r.emit(ops, corev1.EventTypeNormal, MoveQueued, message)
			return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, message)
		}
	}
	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	snapshot := statemachine.ToKube(machine.Snapshot())
	if err := r.recordStep(ctx, ops, next, snapshot.Deadline); err != nil {
		return ctrl.Result{}, err
	}
	// The lock is given back on the way out of the last step that holds it,
	// after the successor is recorded, so that a restart in between finds a
	// lock-free step holding the lock, which the top of this function releases,
	// rather than a locked step without one.
	if holdsLock(ops.Spec.Action, current) && !holdsLock(ops.Spec.Action, next) {
		if err := r.releaseLock(ctx, ops, target); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: opsAdvance}, nil
}

// terminalStepError is a step failure nothing recovers from by reconciling
// again: a precondition that cannot become true, or a verification that
// disagreed.
type terminalStepError struct{ message string }

func (e *terminalStepError) Error() string { return e.message }

// perform does what one step is for, and reports whether the step is finished. A
// step that is not finished returns what it is holding on, which lands in
// status.message.
func (r *ControlPlaneOpsReconciler) perform(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
	current opsStep,
) (done bool, held string, err error) {
	switch current {
	case stepPreflight:
		return r.preflight(ctx, ops, target)
	case stepDraining:
		return r.drain(ctx, ops)
	case stepRestarting:
		return r.restart(ctx, ops, target)
	case stepApplying:
		return r.applyUpgrade(ctx, ops, target)
	case stepAwaiting:
		return r.await(ctx, ops, target)
	case stepVerifying:
		return r.verify(ctx, ops, target)
	case stepRequesting:
		return r.requestBackup(ctx, ops, target)
	case stepHolding:
		return r.windowHold(ctx, ops, target)
	case stepEnteringMaintenance:
		return r.windowEnterMaintenance(ctx, ops, target)
	case stepMovingCoordinators:
		return r.windowMoveCoordinators(ctx, ops, target)
	case stepExcludingProcesses:
		return r.windowExcludeProcesses(ctx, ops, target)
	case stepReleasing:
		return r.windowRelease(ctx, ops)
	case stepAwaitingHost:
		return r.windowAwaitHost(ctx, ops)
	case stepIncludingProcesses:
		return r.windowIncludeProcesses(ctx, ops, target)
	case stepLeavingMaintenance:
		return r.windowLeaveMaintenance(ctx, ops, target)
	case stepCleanup:
		return r.windowCleanup(ctx, ops)
	default:
		return false, "", &terminalStepError{message: fmt.Sprintf("unknown step %q", current)}
	}
}

// preflight reads live state, which admission cannot. It holds until the control
// plane is Available, and it fails when the requested image is the one already
// running, because rolling a Deployment to its current image produces no change
// to verify.
func (r *ControlPlaneOpsReconciler) preflight(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	image, err := r.upgradeImage(ctx, ops, target)
	if err != nil {
		return false, "", &terminalStepError{message: err.Error()}
	}
	if target.Status.Phase != simplyblockv1alpha2.ControlPlanePhaseAvailable {
		return false, fmt.Sprintf(
			"the control plane is %s; an upgrade starts from Available so that what it verifies "+
				"afterward is a change rather than a recovery", target.Status.Phase), nil
	}
	if localImage(target) == image {
		return false, "", &terminalStepError{message: fmt.Sprintf(
			"the control plane already runs %s, so there is no rollout to verify", image)}
	}
	// The target is recorded before any later step reads it, so they all move
	// to the image this check passed.
	if ops.Status.UpgradeImage != image {
		base := ops.DeepCopy()
		ops.Status.UpgradeImage = image
		if err := r.Status().Patch(ctx, ops, client.MergeFrom(base)); err != nil {
			return false, "", err
		}
	}
	return true, "", nil
}

// drain holds while any operation in the namespace is still running.
//
// The management API is what every controller in the operator talks to, so
// replacing or restarting it mid-flight fails whatever is in flight. It does not
// cancel them, because an operation canceled to make a restart convenient is a
// worse outcome than a restart that waited.
//
// A scoped restart drains only when it names something depended on: the list is
// empty, or it names a component the phase table marks essential. Restarting an
// exporter interrupts nothing, so a restart of it has nothing to wait for.
func (r *ControlPlaneOpsReconciler) drain(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps,
) (bool, string, error) {
	if !drainsFirst(ops) {
		return true, "", nil
	}

	inFlight, err := r.operationsInFlight(ctx, ops)
	if err != nil {
		return false, "", err
	}
	if len(inFlight) == 0 {
		return true, "", nil
	}

	message := fmt.Sprintf(
		"%d operations are still running in %s, and restarting the management API would fail "+
			"whatever they have in flight: %v", len(inFlight), ops.Namespace, inFlight)
	r.emit(ops, corev1.EventTypeNormal, OperationsInFlight, message)
	return false, message, nil
}

// drainsFirst reports whether this operation has to wait for in-flight work.
func drainsFirst(ops *simplyblockv1alpha2.ControlPlaneOps) bool {
	if ops.Spec.Action != simplyblockv1alpha2.ControlPlaneOpsActionRestart {
		return true
	}
	scope := restartScope(ops)
	if len(scope) == 0 {
		return true
	}
	essential := essentialComponents()
	for _, name := range scope {
		if essential[name] {
			return true
		}
	}
	return false
}

// restartScope is the components a Restart names, or every restartable one when
// it names none.
func restartScope(ops *simplyblockv1alpha2.ControlPlaneOps) []string {
	if ops.Spec.Restart == nil {
		return nil
	}
	return ops.Spec.Restart.Components
}

// operationsInFlight lists the operations in the namespace that are still
// Running. It reads the three kinds whose work a control-plane restart would
// interrupt, which is every Ops kind that reaches the control plane over HTTP.
func (r *ControlPlaneOpsReconciler) operationsInFlight(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps,
) ([]string, error) {
	var running []string
	inNamespace := client.InNamespace(ops.Namespace)

	var clusters simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(ctx, &clusters, inNamespace); err != nil {
		return nil, err
	}
	for _, item := range clusters.Items {
		if item.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhaseRunning {
			running = append(running, "StorageClusterOps/"+item.Name)
		}
	}

	var nodes simplyblockv1alpha2.StorageNodeOpsList
	if err := r.List(ctx, &nodes, inNamespace); err != nil {
		return nil, err
	}
	for _, item := range nodes.Items {
		if item.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
			running = append(running, "StorageNodeOps/"+item.Name)
		}
	}

	var pools simplyblockv1alpha2.StoragePoolOpsList
	if err := r.List(ctx, &pools, inNamespace); err != nil {
		return nil, err
	}
	for _, item := range pools.Items {
		if item.Status.Phase == simplyblockv1alpha2.StoragePoolOpsPhaseRunning {
			running = append(running, "StoragePoolOps/"+item.Name)
		}
	}

	slices.Sort(running)
	return running, nil
}

// restart restarts the workloads the operation named, by writing a new value
// into their pod templates.
//
// A component the table does not know is refused rather than skipped: an
// operation that reported success while restarting nothing is worse than one that
// says the name was wrong.
func (r *ControlPlaneOpsReconciler) restart(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	scope := restartScope(ops)
	for _, name := range scope {
		if !restartable(name) {
			return false, "", &terminalStepError{message: fmt.Sprintf(
				"%q is not a workload this control plane can restart", name)}
		}
	}

	stamp := metav1.Now().UTC().Format(time.RFC3339)
	for _, component := range restartableComponents() {
		if len(scope) > 0 && !slices.Contains(scope, component.name) {
			continue
		}
		if err := r.restartWorkload(ctx, target.Namespace, component, stamp); err != nil {
			return false, "", err
		}
	}
	return true, "", nil
}

// restartWorkload writes the restart stamp onto one workload's pod template.
func (r *ControlPlaneOpsReconciler) restartWorkload(
	ctx context.Context, namespace string, component component, stamp string,
) error {
	key := client.ObjectKey{Namespace: namespace, Name: component.objectName()}

	switch component.kind {
	case kindDeployment:
		var d appsv1.Deployment
		if err := r.Get(ctx, key, &d); err != nil {
			// A workload that is not there is one the entity's next pass
			// re-applies, and restarting it is not this operation's problem.
			return client.IgnoreNotFound(err)
		}
		base := d.DeepCopy()
		stampTemplate(&d.Spec.Template, stamp)
		return r.Patch(ctx, &d, client.MergeFrom(base))

	case kindStatefulSet:
		var s appsv1.StatefulSet
		if err := r.Get(ctx, key, &s); err != nil {
			return client.IgnoreNotFound(err)
		}
		base := s.DeepCopy()
		stampTemplate(&s.Spec.Template, stamp)
		return r.Patch(ctx, &s, client.MergeFrom(base))

	default:
		// The FoundationDBCluster is not restartable this way, and
		// restartableComponents already excluded it.
		return nil
	}
}

func stampTemplate(template *corev1.PodTemplateSpec, stamp string) {
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	template.Annotations[restartedAtAnnotation] = stamp
}

// applyUpgrade writes the new image onto the entity, which is what rolls the
// Deployment: the entity re-applies its workloads on every pass, and the image
// it applies is the one in its own spec.
//
// Writing it to the spec rather than to the Deployment is what keeps the entity
// describing what is running: the entity's next pass re-applies its workloads
// from the spec.
func (r *ControlPlaneOpsReconciler) applyUpgrade(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	image, err := r.upgradeImage(ctx, ops, target)
	if err != nil {
		return false, "", &terminalStepError{message: err.Error()}
	}
	// A spec naming its image keeps describing what runs. A spec naming none
	// stays so, and the control plane keeps following the image list.
	if target.Spec.Source.Local.Image != "" {
		base := target.DeepCopy()
		target.Spec.Source.Local.Image = crdtypes.ImageReference(image)
		if err := r.Patch(ctx, target, client.MergeFrom(base)); err != nil {
			return false, "", err
		}
	}
	base := target.DeepCopy()
	target.Status.Image = image
	if err := r.Status().Patch(ctx, target, client.MergeFrom(base)); err != nil {
		return false, "", err
	}
	return true, "", nil
}

// await waits for what the previous step asked for: the restarted pods coming
// back, or the backup reporting a snapshot.
func (r *ControlPlaneOpsReconciler) await(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	if ops.Spec.Action == simplyblockv1alpha2.ControlPlaneOpsActionBackup {
		return r.awaitBackup(ctx, ops, target)
	}

	if ops.Spec.Action == simplyblockv1alpha2.ControlPlaneOpsActionUpgrade {
		// A bad image leaves the old replica serving, so the component counts
		// below would hold for the whole step budget. The Deployment says sooner.
		if _, _, err := r.webAPIRolledTo(ctx, target.Namespace, rolloutImage(ops, target)); err != nil {
			return false, "", err
		}
	}

	scope := restartScope(ops)
	if ops.Spec.Action == simplyblockv1alpha2.ControlPlaneOpsActionRestart {
		// Ready counts alone pass at once: the old pod is still Ready when the
		// restart stamp lands, before any replacement has started.
		if settled, held, err := r.restartedWorkloadsSettled(ctx, target.Namespace, scope); !settled || err != nil {
			return false, held, err
		}
	}

	components, err := observe(ctx, r.Client, target.Namespace)
	if err != nil {
		return false, "", err
	}
	for _, status := range components {
		if len(scope) > 0 && !slices.Contains(scope, status.Name) {
			continue
		}
		if status.Desired > 0 && status.Ready < status.Desired {
			return false, fmt.Sprintf("%s has %d of %d replicas ready",
				status.Name, status.Ready, status.Desired), nil
		}
	}
	return true, "", nil
}

// verify is what makes an upgrade more than an image bump. It holds until the
// management API's Deployment carries the requested image on every replica and
// all of them are ready, then re-probes readiness.
//
// The rollout is read from the Deployment rather than from the control plane's
// own answer. The Deployment is what the operator changed, so its status is the
// authority on whether the change took, and it needs nothing from the image
// being rolled.
func (r *ControlPlaneOpsReconciler) verify(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	if done, held, err := r.webAPIRolledTo(ctx, target.Namespace, rolloutImage(ops, target)); !done || err != nil {
		return false, held, err
	}

	// The published endpoint is the address alone, so the material to verify it
	// with is resolved either way: a TLS control plane reached over a client that
	// trusts only the system store fails the handshake, not the request.
	access, err := localAccess(target)
	if err != nil {
		return false, err.Error(), nil
	}
	endpoint := target.Status.Endpoint
	if endpoint == "" {
		endpoint = access.endpoint
	}

	prober := r.Prober
	if prober == nil {
		prober = &HTTPProber{Client: access.client}
	}
	if ok, reason := prober.Ready(ctx, endpoint); !ok {
		return false, fmt.Sprintf("the control plane is not answering yet: %s", reason), nil
	}
	return true, "", nil
}

// webAPIRolledTo reports whether the management API's Deployment has finished
// rolling to image.
//
// It holds, rather than passes, on a Deployment still carrying another image: the
// entity re-applies its workloads on its own pass after Applying, so the first
// read can be of a Deployment that is fully ready on the old image. A Deployment
// whose Progressing condition says ProgressDeadlineExceeded is a rollout that is
// not going to finish, which fails the operation instead of holding for the rest
// of the step's budget.
func (r *ControlPlaneOpsReconciler) webAPIRolledTo(
	ctx context.Context, namespace, image string,
) (bool, string, error) {
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: namespace, Name: ComponentWebAPI}
	if err := r.Get(ctx, key, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("%s has not been applied yet", ComponentWebAPI), nil
		}
		return false, "", err
	}

	carried := ""
	for _, c := range deploy.Spec.Template.Spec.Containers {
		if c.Name == "webappapi" {
			carried = c.Image
		}
	}
	if carried != image {
		return false, fmt.Sprintf("%s still carries %s rather than %s", ComponentWebAPI, carried, image), nil
	}
	if deploy.Status.ObservedGeneration < deploy.Generation {
		return false, fmt.Sprintf("%s has not observed its latest change yet", ComponentWebAPI), nil
	}
	for _, cond := range deploy.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Reason == "ProgressDeadlineExceeded" {
			return false, "", &terminalStepError{message: fmt.Sprintf(
				"%s did not finish rolling to %s: %s", ComponentWebAPI, image, cond.Message)}
		}
	}

	want := int32(1)
	if deploy.Spec.Replicas != nil {
		want = *deploy.Spec.Replicas
	}
	st := deploy.Status
	if st.UpdatedReplicas < want || st.Replicas > want || st.ReadyReplicas < want {
		return false, fmt.Sprintf("%s has %d of %d replicas updated and %d ready",
			ComponentWebAPI, st.UpdatedReplicas, want, st.ReadyReplicas), nil
	}
	return true, "", nil
}

// requestBackup creates or triggers the FoundationDBBackup.
//
// The object outlives the operation and is not owned by it: deleting the record
// of a backup having been taken must not delete the backup's configuration. An
// operation that finds one already configured triggers a snapshot on it rather
// than applying a second beside it.
func (r *ControlPlaneOpsReconciler) requestBackup(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	if ops.Spec.Backup == nil || ops.Spec.Backup.BlobStore == "" {
		return false, "", &terminalStepError{
			message: "action Backup needs spec.backup.blobStore, which names where the backup goes",
		}
	}

	name := ops.Spec.Backup.BackupName
	if name == "" {
		name = ComponentFDBCluster
	}

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(fdbBackupGVK)
	key := client.ObjectKey{Namespace: target.Namespace, Name: name}
	err := r.Get(ctx, key, existing)
	switch {
	case apierrors.IsNotFound(err):
		backup := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{
				"clusterName": ComponentFDBCluster,
				"blobStoreConfiguration": map[string]any{
					"accountName": ops.Spec.Backup.BlobStore,
				},
			},
		}}
		backup.SetGroupVersionKind(fdbBackupGVK)
		backup.SetName(name)
		backup.SetNamespace(target.Namespace)
		if err := r.Create(ctx, backup); err != nil {
			return false, "", err
		}
		r.emit(ops, corev1.EventTypeNormal, BackupRequested,
			fmt.Sprintf("created FoundationDBBackup %s", name))

	case err != nil:
		return false, "", err

	default:
		// Running is what tells the FoundationDB operator to take and keep
		// taking snapshots. An object already in that state needs nothing
		// written to it, and writing anyway would restart a backup mid-flight.
		state, _, _ := unstructured.NestedString(existing.Object, "spec", "backupState")
		if state != "Running" {
			base := existing.DeepCopy()
			if err := unstructured.SetNestedField(existing.Object, "Running", "spec", "backupState"); err != nil {
				return false, "", err
			}
			if err := r.Patch(ctx, existing, client.MergeFrom(base)); err != nil {
				return false, "", err
			}
		}
		r.emit(ops, corev1.EventTypeNormal, BackupTriggered,
			fmt.Sprintf("triggered the FoundationDBBackup %s that was already configured", name))
	}

	return true, "", r.recordBackupRef(ctx, ops, name)
}

// awaitBackup completes when the backup reports that it is running, which is
// what a FoundationDBBackup says when its agents have started and it is taking
// snapshots.
func (r *ControlPlaneOpsReconciler) awaitBackup(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) (bool, string, error) {
	backup := &unstructured.Unstructured{}
	backup.SetGroupVersionKind(fdbBackupGVK)
	key := client.ObjectKey{Namespace: target.Namespace, Name: ops.Status.BackupRef}
	if err := r.Get(ctx, key, backup); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("FoundationDBBackup %s has not appeared yet",
				ops.Status.BackupRef), nil
		}
		return false, "", err
	}

	running, _, _ := unstructured.NestedBool(backup.Object, "status", "running")
	if !running {
		return false, fmt.Sprintf("FoundationDBBackup %s has not started taking snapshots yet",
			ops.Status.BackupRef), nil
	}
	return true, "", nil
}

// unwind honors spec.abort where the graph allows it, and reports an abort that
// arrived too late rather than half-undoing the work.
//
// The refusal is the point. A step past the drain has rolled a Deployment or
// written an image onto the entity, and this operation is what drives that
// rollout to completion.
func (r *ControlPlaneOpsReconciler) unwind(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
	machine *statemachine.Machine[opsStep],
	current opsStep,
) (ctrl.Result, error) {
	// The machine is asked rather than a table beside it, and it is asked rather
	// than the graphs, because it was built for this operation's action: a step
	// two actions share can be abortable in one of them.
	if !machine.CanAbort() {
		// Not a failure of the operation: it carries on. What the user asked for
		// cannot be done, and saying so is the whole of the response.
		return ctrl.Result{RequeueAfter: opsRetry}, r.note(ctx, ops, fmt.Sprintf(
			"the abort arrived at step %s, which has already started a rollout that nothing "+
				"else would finish; the operation is running on", current))
	}

	// Nothing before the drain performs a side effect, so there is nothing to
	// unwind: the abort is the lock being released and a terminal phase. A
	// HostMaintenance window is the exception, and what it has put up by the
	// one step it can be aborted from is its markers, which its teardown takes
	// down.
	r.teardownWindow(ctx, ops)
	if err := r.releaseLock(ctx, ops, target); err != nil {
		return ctrl.Result{}, err
	}
	r.emit(ops, corev1.EventTypeNormal, OperationAborted,
		fmt.Sprintf("aborted at step %s, before anything was changed", current))
	return r.finish(ctx, ops, target, simplyblockv1alpha2.ControlPlaneOpsPhaseAborted,
		fmt.Sprintf("aborted at step %s", current))
}

// enterInitialStep sets the first step's deadline, which a machine born already
// in that step would otherwise never get.
func (r *ControlPlaneOpsReconciler) enterInitialStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	machine *statemachine.Machine[opsStep],
) (ctrl.Result, error) {
	budget, ok := opsInitialDeadlines[action(ops.Spec.Action)]
	if !ok {
		budget = requestingDeadline
	}
	stepDeadline := metav1.NewTime(time.Now().Add(budget))
	return ctrl.Result{RequeueAfter: opsAdvance},
		r.recordStep(ctx, ops, machine.CurrentState(), &stepDeadline)
}

// nextOpsStep is the step that follows the current one. Every graph in this
// package is a line, so the first edge is the only edge.
func nextOpsStep(machine *statemachine.Machine[opsStep]) (opsStep, bool) {
	for next := range machine.AllowedTransitions() {
		return next, true
	}
	return machine.CurrentState(), false
}

// releaseLock clears the target's lock, and only when this operation is the one
// holding it. The guard is the whole of the safety: an operation that never
// acquired the lock, or whose lock was taken over, must not clear somebody
// else's.
func (r *ControlPlaneOpsReconciler) releaseLock(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
) error {
	if target == nil || target.Status.ActiveOpsRef != ops.Name {
		return nil
	}
	base := target.DeepCopy()
	target.Status.ActiveOpsRef = ""
	if err := r.Status().Patch(ctx, target, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("release the lock on control plane %s/%s: %w",
			target.Namespace, target.Name, err)
	}
	return nil
}

func (r *ControlPlaneOpsReconciler) failAndRelease(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
	message string,
) (ctrl.Result, error) {
	r.teardownWindow(ctx, ops)
	if err := r.releaseLock(ctx, ops, target); err != nil {
		return ctrl.Result{}, err
	}
	r.emit(ops, corev1.EventTypeWarning, OperationFailed, message)
	return r.finish(ctx, ops, target, simplyblockv1alpha2.ControlPlaneOpsPhaseFailed, message)
}

// reconcileDeletion releases the lock the operation may still hold, then lets the
// object go. This is the path that matters most: an operation deleted while
// Running has taken a lock that nothing else would ever clear.
func (r *ControlPlaneOpsReconciler) reconcileDeletion(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ops, FinalizerControlPlaneOps) {
		return ctrl.Result{}, nil
	}

	target := &simplyblockv1alpha2.ControlPlane{}
	key := client.ObjectKey{Namespace: ops.Namespace, Name: ops.Spec.ControlPlaneRef}
	switch err := r.Get(ctx, key, target); {
	case apierrors.IsNotFound(err):
		// The control plane went first, so there is no lock left to release.
	case err != nil:
		return ctrl.Result{}, err
	default:
		if err := r.releaseLock(ctx, ops, target); err != nil {
			return ctrl.Result{}, err
		}
	}
	r.teardownWindow(ctx, ops)

	base := ops.DeepCopy()
	controllerutil.RemoveFinalizer(ops, FinalizerControlPlaneOps)
	if err := r.Patch(ctx, ops, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, fmt.Errorf("release the finalizer on operation %s/%s: %w",
			ops.Namespace, ops.Name, err)
	}
	return ctrl.Result{}, nil
}

func (r *ControlPlaneOpsReconciler) ensureFinalizer(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps,
) error {
	if controllerutil.ContainsFinalizer(ops, FinalizerControlPlaneOps) {
		return nil
	}
	base := ops.DeepCopy()
	controllerutil.AddFinalizer(ops, FinalizerControlPlaneOps)
	return r.Patch(ctx, ops, client.MergeFrom(base))
}

// finish writes a terminal phase and the time it was reached, and records the
// operation in the two cumulative series.
func (r *ControlPlaneOpsReconciler) finish(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
	phase simplyblockv1alpha2.ControlPlaneOpsPhase,
	message string,
) (ctrl.Result, error) {
	now := metav1.Now()
	base := ops.DeepCopy()
	ops.Status.Phase = phase
	ops.Status.Message = message
	ops.Status.CompletedAt = &now
	ops.Status.ObservedGeneration = ops.Generation
	// A success reports the terminal step; a failure keeps the step it broke on.
	if phase == simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded {
		ops.Status.Step = statemachine.KubeSnapshot{State: string(simplyblockv1alpha2.ControlPlaneOpsStepCompleted)}
	}
	if err := r.Status().Patch(ctx, ops, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	if phase == simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded {
		r.emit(ops, corev1.EventTypeNormal, OperationSucceeded, message)
	}
	recordOperation(ops, target, phase)
	return ctrl.Result{}, nil
}

// recordOperation adds one terminal operation to the counter, and its duration
// to the histogram when the operation got far enough to have one. An operation
// that never started has no duration to report, and reporting zero would drag
// the distribution toward a value nothing took.
func recordOperation(
	ops *simplyblockv1alpha2.ControlPlaneOps,
	target *simplyblockv1alpha2.ControlPlane,
	phase simplyblockv1alpha2.ControlPlaneOpsPhase,
) {
	namespace := ops.Namespace
	if target != nil {
		namespace = target.Namespace
	}
	act := string(ops.Spec.Action)
	controlPlaneOperationsTotal.WithLabelValues(namespace, act, string(phase)).Inc()
	if ops.Status.StartedAt != nil && ops.Status.CompletedAt != nil {
		seconds := ops.Status.CompletedAt.Sub(ops.Status.StartedAt.Time).Seconds()
		controlPlaneOperationDuration.WithLabelValues(namespace, act).Observe(seconds)
	}
}

// recordStep persists the step and its deadline before the side effect that step
// performs.
func (r *ControlPlaneOpsReconciler) recordStep(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	next opsStep,
	stepDeadline *metav1.Time,
) error {
	base := ops.DeepCopy()
	ops.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseRunning
	ops.Status.Step = statemachine.KubeSnapshot{State: string(next), Deadline: stepDeadline}
	ops.Status.ObservedGeneration = ops.Generation
	return r.Status().Patch(ctx, ops, client.MergeFrom(base))
}

func (r *ControlPlaneOpsReconciler) recordBackupRef(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps, name string,
) error {
	if ops.Status.BackupRef == name {
		return nil
	}
	base := ops.DeepCopy()
	ops.Status.BackupRef = name
	return r.Status().Patch(ctx, ops, client.MergeFrom(base))
}

// note records what the operation is holding on, without moving it. A held step
// is correct behavior waiting on something, and the message is how somebody
// reading the object learns what.
func (r *ControlPlaneOpsReconciler) note(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps, message string,
) error {
	if ops.Status.Message == message {
		return nil
	}
	base := ops.DeepCopy()
	ops.Status.Message = message
	return r.Status().Patch(ctx, ops, client.MergeFrom(base))
}

func (r *ControlPlaneOpsReconciler) setPhase(
	ctx context.Context,
	ops *simplyblockv1alpha2.ControlPlaneOps,
	phase simplyblockv1alpha2.ControlPlaneOpsPhase,
	message string,
) error {
	base := ops.DeepCopy()
	ops.Status.Phase = phase
	ops.Status.Message = message
	ops.Status.ObservedGeneration = ops.Generation
	return r.Status().Patch(ctx, ops, client.MergeFrom(base))
}

func (r *ControlPlaneOpsReconciler) emit(
	object client.Object, eventType, reason, message string,
) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(object, nil, eventType, reason, reason, "%s", message)
}

// terminalOps reports whether a phase is one the operation never leaves.
func terminalOps(phase simplyblockv1alpha2.ControlPlaneOpsPhase) bool {
	switch phase {
	case simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded,
		simplyblockv1alpha2.ControlPlaneOpsPhaseFailed,
		simplyblockv1alpha2.ControlPlaneOpsPhaseAborted:
		return true
	default:
		return false
	}
}

// SetupWithManager registers the reconciler.
func (r *ControlPlaneOpsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.ControlPlaneOps{}).
		Named("controlplaneops").
		// The three watches below are the HostMaintenance window's: a pod on
		// a held worker is a drain signal, the cluster file is the move's
		// verification, and a window that observed a drain re-arms the others.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.windowsForPod)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.windowsForClusterFile)).
		Watches(&simplyblockv1alpha2.ControlPlaneOps{}, handler.EnqueueRequestsFromMapFunc(r.holdingWindowsBeside)).
		Complete(r)
}

// restartedWorkloadsSettled reports whether every workload a Restart restarted has
// finished rolling: its controller has observed the restart stamp, and every
// replica is on the new pod template and ready. An empty scope is every
// restartable workload.
func (r *ControlPlaneOpsReconciler) restartedWorkloadsSettled(
	ctx context.Context, namespace string, scope []string,
) (bool, string, error) {
	for _, comp := range restartableComponents() {
		if len(scope) > 0 && !slices.Contains(scope, comp.name) {
			continue
		}
		key := client.ObjectKey{Namespace: namespace, Name: comp.objectName()}

		var generation, observed int64
		var want, total, updated, ready int32
		switch comp.kind {
		case kindDeployment:
			var d appsv1.Deployment
			if err := r.Get(ctx, key, &d); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return false, "", err
			}
			generation, observed = d.Generation, d.Status.ObservedGeneration
			want, total, updated, ready = desiredReplicas(d.Spec.Replicas), d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas
		case kindStatefulSet:
			var s appsv1.StatefulSet
			if err := r.Get(ctx, key, &s); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return false, "", err
			}
			generation, observed = s.Generation, s.Status.ObservedGeneration
			want, total, updated, ready = desiredReplicas(s.Spec.Replicas), s.Status.Replicas, s.Status.UpdatedReplicas, s.Status.ReadyReplicas
		default:
			continue
		}

		if observed < generation {
			return false, fmt.Sprintf("%s has not observed the restart yet", comp.name), nil
		}
		// A replacement counts as updated once it exists and an old pod counts
		// as ready until it is gone, so updated and ready can both reach want
		// while no replacement is ready. total above want means old pods remain.
		if updated < want || ready < want || total > updated {
			return false, fmt.Sprintf("%s has %d of %d replicas replaced, %d ready, and %d pods in all",
				comp.name, updated, want, ready, total), nil
		}
	}
	return true, "", nil
}

// upgradeImage is the image an Upgrade moves the control plane to: the one
// preflight recorded, else the one the operation names, else the image the
// ControlPlane resolves to.
func (r *ControlPlaneOpsReconciler) upgradeImage(
	ctx context.Context, ops *simplyblockv1alpha2.ControlPlaneOps, target *simplyblockv1alpha2.ControlPlane,
) (string, error) {
	if ops.Status.UpgradeImage != "" {
		return ops.Status.UpgradeImage, nil
	}
	if ops.Spec.Upgrade != nil && ops.Spec.Upgrade.Image != "" {
		return string(ops.Spec.Upgrade.Image), nil
	}
	return resolvedControlPlaneImage(ctx, r.Images, target)
}

// rolloutImage is the image an Upgrade's rollout is verified against: the one
// preflight recorded, else the one the operation names, else the one its apply
// step recorded on the ControlPlane.
func rolloutImage(ops *simplyblockv1alpha2.ControlPlaneOps, target *simplyblockv1alpha2.ControlPlane) string {
	if ops.Status.UpgradeImage != "" {
		return ops.Status.UpgradeImage
	}
	if ops.Spec.Upgrade != nil && ops.Spec.Upgrade.Image != "" {
		return string(ops.Spec.Upgrade.Image)
	}
	return localImage(target)
}
