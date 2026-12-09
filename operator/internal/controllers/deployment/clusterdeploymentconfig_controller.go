// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The ClusterDeploymentConfig reconciler: it validates a draft on every pass and
// expands an approved one into a StorageCluster and its StorageNodes.
//
// The document is ephemeral, and everything below follows from that. It owns
// nothing, nothing references it, and nothing reads it after the expansion, so
// there is no finalizer and no cleanup: deleting it deletes a document. It
// specifically does not own the StorageCluster it created, because an owner
// reference would make deleting the document delete the cluster and every volume
// in it.
//
// A draft is validated on every reconcile and expanded on none. Validation writes
// what it found into status.message and nothing else, so a reviewer sees the
// problems before approving rather than after — which is the whole value of the
// gate, and why admission lets a draft naming a missing worker be saved at all.
//
// The expansion is create-only (§6). It creates a cluster or adds nodes to one,
// and it never reconciles a difference: a document that names an existing cluster
// without asking to is a failure with a reason, because the differences that
// matter here are of the form: this node's device list changed, and its only
// correct handling is not to apply it to a node that already has data on those
// devices.
//
// design-clusterdeploymentconfig.md §4 is the specification.

package deployment

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	// readyToDeploy marks an approved document so a selector can find one. The
	// operator writes it and reads it from nowhere: it is an output (§5).
	//
	// It is a label rather than an annotation, and that is the whole point of it.
	// A label selector cannot see an annotation, so the marker would have been
	// invisible to the one thing it exists for.
	readyToDeploy = "storage.simplyblock.io/ready-to-deploy"

	// readyToDeployValue is what the marker carries. An annotation value is a
	// string, and this is the one a selector matches on.
	readyToDeployValue = "true"

	// configRetry is how long a held document waits before looking again at
	// something it cannot hurry: a control plane that is not ready, or a worker
	// somebody has yet to add.
	configRetry = 30 * time.Second

	// configAdvance is how long a pass that moved the machine forward waits. The
	// status write this pass made is itself a change the controller watches, so
	// this is the backstop for the event rather than the path the next step
	// normally arrives on.
	configAdvance = time.Second

	// lateActivationRetry is how often a document that failed waiting for its
	// nodes looks at them again. Nothing is waiting on the answer but the
	// cluster, so it is slower than a step in progress.
	lateActivationRetry = time.Minute

	// lateActivationWindow is how long after its Activating deadline a failed
	// document is still looked at. It bounds the polling, which nothing else
	// ends for a document whose nodes never all come online, and it keeps the
	// operator from activating a cluster long after anybody expected it to: a
	// document that failed days ago, on a cluster somebody has since left
	// inactive on purpose, is left as it is.
	lateActivationWindow = 24 * time.Hour
)

// ClusterDeploymentConfigReconciler reconciles a ClusterDeploymentConfig.
type ClusterDeploymentConfigReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Namespace is where the operator runs, which is where the ControlPlane
	// singleton the expansion waits on lives.
	Namespace string
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=clusterdeploymentconfigs,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=clusterdeploymentconfigs/status,verbs=get;update;patch

// The document owns what the expansion raises from it, and an owner reference
// carrying blockOwnerDeletion needs update on the owner's finalizers wherever
// OwnerReferencesPermissionEnforcement runs — which is every OpenShift cluster,
// and no vanilla one. Without it the activate this controller creates is
// refused outright.
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=clusterdeploymentconfigs/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters/status,verbs=get;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusterops,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplanes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

// SetupWithManager registers the controller.
//
// It watches Kubernetes Nodes as well as its own kind, because a draft held by a
// worker that does not exist becomes valid the moment somebody adds it, and
// waiting out a requeue interval to notice would make the gate feel broken.
func (r *ClusterDeploymentConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.ClusterDeploymentConfig{}).
		Named("clusterdeploymentconfig").
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.everyUnfinishedDocument)).
		Complete(r)
}

func (r *ClusterDeploymentConfigReconciler) Reconcile(
	ctx context.Context, req ctrl.Request,
) (ctrl.Result, error) {
	var config simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A deleted document needs nothing done to it. There is no finalizer, because
	// it owns nothing and nothing reads it (§4.3). Its gauges go, because a phase
	// series keyed on a name outlives the object the name belonged to.
	if !config.DeletionTimestamp.IsZero() {
		forgetConfig(&config)
		return ctrl.Result{}, nil
	}

	// Expanded and Failed are where the expansion ends. A document is the
	// record of one deployment action, so re-running it is writing another
	// document rather than editing this one. The one way out of Failed is not a
	// re-run: a document that failed in its last step, waiting for nodes it had
	// already created, still asks for the activation it owes if they come
	// online within lateActivationWindow, and ends Expanded (activateLate).
	if terminalConfig(config.Status.Phase) {
		if config.Status.Phase == simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
			return ctrl.Result{}, r.carryStretchedRole(ctx, &config)
		}
		if failedAwaitingNodes(&config, time.Now()) {
			return r.activateLate(ctx, &config)
		}
		return ctrl.Result{}, nil
	}

	findings, err := r.validate(ctx, &config)
	if err != nil {
		return ctrl.Result{RequeueAfter: configRetry}, err
	}

	if !config.Spec.Approved {
		return r.holdAsDraft(ctx, &config, findings)
	}

	// An approved document that does not validate is a failure rather than a
	// hold. Approval is what makes it immutable, so a problem found after it can
	// no longer be edited away, and holding forever would say less than failing.
	if len(findings) > 0 {
		r.emitFindings(&config, findings)
		// Counted unconditionally: this path is terminal, so it happens once.
		countValidationFailures(config.Namespace, findings)
		return r.fail(ctx, &config, findings[0].message)
	}

	if err := r.markReadyToDeploy(ctx, &config); err != nil {
		return ctrl.Result{}, err
	}

	if ready, reason := r.controlPlaneReady(ctx); !ready {
		// Expanding rather than Draft. The document is approved, and Draft is
		// what the API calls one that is not: reporting it would tell every
		// status consumer the deployment is still editable and has not started.
		r.emit(&config, corev1.EventTypeWarning, ControlPlaneNotReady, reason)
		return ctrl.Result{RequeueAfter: configRetry}, r.note(ctx, &config,
			simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding, reason)
	}

	return r.expand(ctx, &config)
}

// expand runs the machine of §4.2 forward by at most one step.
func (r *ClusterDeploymentConfigReconciler) expand(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (ctrl.Result, error) {
	members, err := AddsMembers(ctx, r.Client, config)
	if err != nil {
		return ctrl.Result{RequeueAfter: configRetry}, err
	}
	machine, err := statemachine.NewFromSnapshot(ctx, expansionGraph(clustersBuilt(config, members)),
		statemachine.FromKube[configStep](config.Status.Step))
	if err != nil {
		// An unrecognized step is a downgrade, a hand-edited object, or a rename
		// that shipped without a conversion, and none of them resolve by
		// reconciling again.
		return r.fail(ctx, config, fmt.Sprintf("the expansion cannot be resumed: %v", err))
	}
	defer machine.Close()

	// A machine is born already in its initial state, so that state's entry hook
	// never runs and no deadline is set for it. Setting one on the first pass is
	// what stops the first step being the one step that cannot time out.
	if config.Status.Step.State == "" {
		deadline := metav1.NewTime(time.Now().Add(validatingDeadline))
		return ctrl.Result{RequeueAfter: configAdvance},
			r.beginExpansion(ctx, config, machine.CurrentState(), &deadline)
	}

	current := machine.CurrentState()
	// awaitingNodes is what the document says it is waiting on while a node it
	// created is still being provisioned, and empty otherwise.
	awaitingNodes := ""
	if current == stepActivating {
		waiting, err := r.awaitingPeerSite(ctx, config)
		if err != nil {
			return ctrl.Result{RequeueAfter: configRetry}, r.note(ctx, config,
				simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding, err.Error())
		}
		if waiting {
			// The deadline is moved rather than ignored, so it bounds the step
			// again from the moment the other site's nodes are online.
			if err := r.rearmActivating(ctx, config); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: configRetry}, nil
		}

		// A node that is still being provisioned is the node controller's work,
		// and each of its steps has a deadline of its own. Counting the same
		// wait against this step failed the document while the nodes were on
		// their way, and a failed document is terminal: the nodes came online
		// with nothing left to ask for the activation.
		//
		// Only the deadline is held. The step is still performed: a
		// supercluster's members are activated one by one, each as soon as its
		// own nodes are online, and a member that is ready does not wait for
		// another member's nodes. The step emits AwaitingNodes itself.
		node, err := r.nodeBeingProvisioned(ctx, config)
		if err != nil {
			return ctrl.Result{RequeueAfter: configRetry}, r.note(ctx, config,
				simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding, err.Error())
		}
		if node != "" {
			if err := r.rearmActivating(ctx, config); err != nil {
				return ctrl.Result{}, err
			}
			awaitingNodes = fmt.Sprintf("waiting on %s: %s", current, node)
		}
	}
	// The machine was read before the deadline was moved, so what it says about
	// the deadline is not asked while the step is waiting for its nodes.
	if awaitingNodes == "" && machine.TimeoutReached() {
		r.emit(config, corev1.EventTypeWarning, StepDeadlineExceeded,
			fmt.Sprintf("Step %s outlived its deadline", current))
		return r.fail(ctx, config, fmt.Sprintf("step %s outlived its deadline", current))
	}

	done, err := r.performStep(ctx, config, current)
	if err != nil {
		var refusal *refusedError
		if errors.As(err, &refusal) {
			r.emit(config, corev1.EventTypeWarning, refusal.reason, refusal.Error())
			return r.fail(ctx, config, refusal.Error())
		}
		logf.FromContext(ctx).Error(err, "the expansion step could not be advanced",
			"config", config.Name, "step", current)
		return ctrl.Result{RequeueAfter: configRetry}, r.note(ctx, config,
			simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding, err.Error())
	}
	if !done {
		message := fmt.Sprintf("waiting on %s", current)
		if awaitingNodes != "" {
			message = awaitingNodes
		}
		return ctrl.Result{RequeueAfter: configRetry}, r.note(ctx, config,
			simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding, message)
	}

	if machine.IsTerminal() {
		// The expansion does not wait for the last cluster's nodes to come up. It
		// created the objects and is finished; provisioning them is the node
		// controller's and is bounded by nodeProvisioningBudget, and a document that
		// stayed Expanding until a twenty-node fleet was online would be reporting
		// the fleet's progress rather than its own (§4.2). A supercluster's earlier
		// members are waited for in CreatingNodes, because the next member's nodes
		// are not created until they are online.
		return ctrl.Result{}, r.succeed(ctx, config)
	}

	next, err := nextStep(machine)
	if err != nil {
		return r.fail(ctx, config, err.Error())
	}
	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	snapshot := statemachine.ToKube(machine.Snapshot())
	return ctrl.Result{RequeueAfter: configAdvance},
		r.recordStep(ctx, config, next, snapshot.Deadline)
}

// performStep runs one step and reports whether it has finished.
func (r *ClusterDeploymentConfigReconciler) performStep(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	current configStep,
) (bool, error) {
	switch current {
	case stepValidating:
		// Validation already ran on the way in, and reaching here means it found
		// nothing. The step exists so that the machine's first position is the
		// check rather than a side effect.
		return true, nil
	case stepCreatingCluster:
		return r.createCluster(ctx, config)
	case stepAwaitingCluster:
		return r.awaitCluster(ctx, config)
	case stepCreatingNodes:
		return r.createNodes(ctx, config)
	case stepActivating:
		return r.activateCluster(ctx, config)
	default:
		return false, fmt.Errorf("step %s belongs to no expansion this operator runs", current)
	}
}

// holdAsDraft reports what validation found and leaves the document alone.
//
// A draft is expanded on no reconcile, so this is the whole of what happens to one
// until somebody approves it.
func (r *ClusterDeploymentConfigReconciler) holdAsDraft(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	findings []finding,
) (ctrl.Result, error) {
	if len(findings) > 0 {
		summary := summarize(findings)
		r.emitFindings(config, findings)
		// A draft nobody has fixed is validated again every pass, and the counter
		// is about the outcomes a reviewer hits rather than about how long one has
		// stood. The message is what last went out, so a summary that has not
		// changed is the same finding reported again.
		if config.Status.Message != summary {
			countValidationFailures(config.Namespace, findings)
		}
		return ctrl.Result{RequeueAfter: configRetry}, r.note(ctx, config,
			simplyblockv1alpha2.ClusterDeploymentConfigPhaseDraft, summary)
	}

	// AwaitingApproval is emitted on the transition to a validated draft rather
	// than on every reconcile, because a valid draft nobody has approved looks
	// identical to a controller that has not noticed it and the event is what
	// distinguishes them — once.
	message := "the document is valid and is waiting for spec.approved"
	if config.Status.Message != message {
		r.emit(config, corev1.EventTypeNormal, AwaitingApproval, message)
	}
	return ctrl.Result{}, r.note(ctx, config,
		simplyblockv1alpha2.ClusterDeploymentConfigPhaseDraft, message)
}

// markReadyToDeploy writes the output annotation of §5. It is set on an approved
// document so a selector can find one, and read from nowhere.
func (r *ClusterDeploymentConfigReconciler) markReadyToDeploy(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) error {
	if config.Labels[readyToDeploy] == readyToDeployValue {
		return nil
	}
	patch := client.MergeFrom(config.DeepCopy())
	if config.Labels == nil {
		config.Labels = map[string]string{}
	}
	config.Labels[readyToDeploy] = readyToDeployValue
	return r.Patch(ctx, config, patch)
}

// controlPlaneReady reports whether the singleton answers, which is the
// precondition for creating a cluster at all.
//
// Answering is the test rather than being unimpaired. Degraded is a control
// plane that answers -- a management API pod restarting behind a Service, a
// FoundationDB pod restarted without losing quorum, a metrics exporter that is
// not running at all -- and design-controlplane.md §4.3 says nothing holds on
// it. Waiting for Available instead let one non-essential component, whose
// absence loses no work and stops nothing, hold an entire expansion.
//
// Unavailable is the phase worth waiting for, because it is the one that means
// the probe failed or an essential component is at zero, and every call this
// expansion is about to make would fail.
func (r *ClusterDeploymentConfigReconciler) controlPlaneReady(
	ctx context.Context,
) (bool, string) {
	var controlPlane simplyblockv1alpha2.ControlPlane
	key := types.NamespacedName{Namespace: r.Namespace, Name: singletonControlPlane}
	if err := r.Get(ctx, key, &controlPlane); err != nil {
		return false, fmt.Sprintf("ControlPlane %s cannot be read: %v",
			singletonControlPlane, err)
	}

	switch controlPlane.Status.Phase {
	case simplyblockv1alpha2.ControlPlanePhaseAvailable:
		return true, ""
	case simplyblockv1alpha2.ControlPlanePhaseDegraded:
		// Impaired and answering. The message it carries is the administrator's
		// business and not this expansion's.
		return true, ""
	default:
		return false, fmt.Sprintf("ControlPlane %s is %s, so it is not answering yet",
			singletonControlPlane, phaseOrUnset(controlPlane.Status.Phase))
	}
}

// phaseOrUnset names the phase an object carries, or says it has none. A
// ControlPlane the operator has not reconciled yet has an empty phase, and a
// message reporting it as "" reads as a bug in the message.
func phaseOrUnset(phase simplyblockv1alpha2.ControlPlanePhase) string {
	if phase == "" {
		return "not reporting a phase yet"
	}
	return string(phase)
}

// everyUnfinishedDocument maps a Node event onto every document that has not
// finished, because a draft held by a worker that does not exist becomes valid the
// moment somebody adds it.
func (r *ClusterDeploymentConfigReconciler) everyUnfinishedDocument(
	ctx context.Context, _ client.Object,
) []reconcile.Request {
	var configs simplyblockv1alpha2.ClusterDeploymentConfigList
	if err := r.List(ctx, &configs); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range configs.Items {
		if terminalConfig(configs.Items[i].Status.Phase) {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&configs.Items[i]),
		})
	}
	return requests
}

// succeed records the expansion's outcome and how long it took.
func (r *ClusterDeploymentConfigReconciler) succeed(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) error {
	observeExpansion(config)
	return r.recordExpanded(ctx, config)
}

// recordExpanded writes the outcome of an expansion that finished. It observes
// no duration: succeed does that for an expansion that ran straight through,
// and a late activation's elapsed time is mostly the time the document spent
// Failed, which is not how long an expansion takes.
func (r *ClusterDeploymentConfigReconciler) recordExpanded(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) error {
	message := fmt.Sprintf("expanded into cluster %s and %d node(s)",
		config.Status.ClusterRef, len(config.Status.NodeRefs))
	r.emit(config, corev1.EventTypeNormal, NodesCreated, message)
	// Success records the terminal step Completed. A failure keeps its step,
	// which says where the expansion stopped.
	return r.writeStatus(ctx, config,
		func(status *simplyblockv1alpha2.ClusterDeploymentConfigStatus) {
			status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded
			status.Message = message
			status.Step = statemachine.KubeSnapshot{
				State: string(simplyblockv1alpha2.ClusterDeploymentConfigStepCompleted),
			}
		})
}

// failedAwaitingNodes reports a document that failed in its last step, with
// everything it was to create already created, no longer ago than
// lateActivationWindow. What it still owes is the activation, and that is not
// re-running the deployment.
//
// A failure keeps its step and the step's deadline, so the deadline is when the
// document failed. One that records none cannot be placed in time and is left
// alone.
func failedAwaitingNodes(config *simplyblockv1alpha2.ClusterDeploymentConfig, now time.Time) bool {
	if config.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed ||
		configStep(config.Status.Step.State) != stepActivating ||
		config.Status.ClusterRef == "" || len(config.Status.NodeRefs) == 0 {
		return false
	}
	deadline, has := config.Status.Step.KubeDeadline()
	return has && now.Before(deadline.Add(lateActivationWindow))
}

// activateLate asks for the activation of a document that failed while it was
// waiting for its nodes, once they are all online.
//
// The step's deadline says the nodes took longer than the document allows, and
// the document says so by failing. It does not mean they never come: a rolling
// reboot takes the workers away in turn, and a node add that was stuck is
// unstuck by somebody. A cluster left with every node online and nobody to ask
// for its activation serves nothing, and says nothing about why.
//
// Nothing is written while the nodes are not there, so the document keeps the
// failure it recorded. When they are, the activation is asked for as the step
// would have, and the document ends Expanded. An activation asked of a cluster
// that is already active, or being activated, makes no call to the control
// plane (StorageClusterOpsReconciler.request), so a cluster somebody activated
// by hand in the meantime is not activated twice.
//
// The document is looked at once a minute until lateActivationWindow has
// passed, and then no more: failedAwaitingNodes stops reporting it.
func (r *ClusterDeploymentConfigReconciler) activateLate(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (ctrl.Result, error) {
	online, err := r.everyNodeRefOnline(ctx, config)
	if err != nil {
		return ctrl.Result{RequeueAfter: lateActivationRetry}, err
	}
	if !online {
		return ctrl.Result{RequeueAfter: lateActivationRetry}, nil
	}

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		var refusal *refusedError
		if errors.As(err, &refusal) {
			// What refused the step the first time refuses it again, and the
			// document already says so.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: lateActivationRetry}, err
	}
	if !done {
		return ctrl.Result{RequeueAfter: lateActivationRetry}, nil
	}
	r.emit(config, corev1.EventTypeNormal, ActivatedLate, fmt.Sprintf(
		"Every node of cluster %s came online after step %s had outlived its deadline; the activation was asked for",
		config.Status.ClusterRef, stepActivating))
	return ctrl.Result{}, r.recordExpanded(ctx, config)
}

// fail records a terminal refusal.
func (r *ClusterDeploymentConfigReconciler) fail(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig, message string,
) (ctrl.Result, error) {
	return ctrl.Result{}, r.note(ctx, config,
		simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed, message)
}

// note writes the phase and the message, and patches only when something changed.
func (r *ClusterDeploymentConfigReconciler) note(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	phase simplyblockv1alpha2.ClusterDeploymentConfigPhase,
	message string,
) error {
	return r.writeStatus(ctx, config,
		func(status *simplyblockv1alpha2.ClusterDeploymentConfigStatus) {
			status.Phase = phase
			status.Message = message
		})
}

// beginExpansion records the machine's first step together with the instant the
// expansion started, which is this pass: the machine is born on the first
// reconcile after somebody approved the document.
//
// The instant is persisted rather than kept in memory because the expansion
// outlives a single reconcile and can outlive the process, and a duration
// measured from a start the operator forgot is not a measurement.
func (r *ClusterDeploymentConfigReconciler) beginExpansion(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	initial configStep,
	deadline *metav1.Time,
) error {
	started := metav1.Now()
	return r.writeStatus(ctx, config,
		func(status *simplyblockv1alpha2.ClusterDeploymentConfigStatus) {
			status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding
			status.Step = statemachine.KubeSnapshot{
				State: string(initial), Deadline: deadline,
			}
			if status.ExpansionStartedAt == nil {
				status.ExpansionStartedAt = &started
			}
		})
}

// recordStep persists the step the machine is about to be in, with the instant it
// expires. Both travel together, because a step persisted without its deadline
// restores as a step that can never time out.
func (r *ClusterDeploymentConfigReconciler) recordStep(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	next configStep,
	deadline *metav1.Time,
) error {
	return r.writeStatus(ctx, config,
		func(status *simplyblockv1alpha2.ClusterDeploymentConfigStatus) {
			status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding
			status.Step = statemachine.KubeSnapshot{
				State: string(next), Deadline: deadline,
			}
		})
}

// writeStatus applies the mutation and patches only when something changed.
func (r *ClusterDeploymentConfigReconciler) writeStatus(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	mutate func(*simplyblockv1alpha2.ClusterDeploymentConfigStatus),
) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh simplyblockv1alpha2.ClusterDeploymentConfig
		if err := r.Get(ctx, client.ObjectKeyFromObject(config), &fresh); err != nil {
			return err
		}

		desired := *fresh.Status.DeepCopy()
		mutate(&desired)
		desired.ObservedGeneration = fresh.Generation

		if equalConfigStatus(fresh.Status, desired) {
			config.Status = desired
			config.ResourceVersion = fresh.ResourceVersion
			return nil
		}

		patch := client.MergeFromWithOptions(fresh.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		fresh.Status = desired
		if err := r.Status().Patch(ctx, &fresh, patch); err != nil {
			return err
		}
		config.Status = fresh.Status
		config.ResourceVersion = fresh.ResourceVersion
		return nil
	})
	if err != nil {
		return err
	}
	// Published here rather than at each caller, because every phase this
	// document reaches is written through this one function and a gauge that
	// missed one would report the phase before it indefinitely.
	observeConfigPhase(config)
	return nil
}

// emit raises an event on the document, which is what a reviewer has open.
func (r *ClusterDeploymentConfigReconciler) emit(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	eventType, reason, message string,
) {
	r.Recorder.Eventf(config, nil, eventType, reason, reason, "%s", message)
}

// emitFindings raises one event per distinct reason validation produced.
func (r *ClusterDeploymentConfigReconciler) emitFindings(
	config *simplyblockv1alpha2.ClusterDeploymentConfig, findings []finding,
) {
	seen := map[string]struct{}{}
	for _, found := range findings {
		if _, already := seen[found.reason]; already {
			continue
		}
		seen[found.reason] = struct{}{}
		r.emit(config, corev1.EventTypeWarning, found.reason, found.message)
	}
}

// carryStretchedRole sets the role of an expanded stretched document on the
// cluster it produced. The expansion runs once, and the role is the one field of
// an approved document that still changes: the hub swaps a stretched cluster's
// roles by re-delivering each site's document with its new role, and this is
// where the site takes it up. Nothing else of the document is carried.
func (r *ClusterDeploymentConfigReconciler) carryStretchedRole(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) error {
	if config.Spec.Cluster == nil || config.Spec.Cluster.Stretched == nil || config.Status.ClusterRef == "" {
		return nil
	}
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: config.Status.ClusterRef}, &cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	role := config.Spec.Cluster.Stretched.Role
	if cluster.Spec.Stretched == nil || cluster.Spec.Stretched.Role == role {
		return nil
	}
	patch := client.MergeFrom(cluster.DeepCopy())
	was := cluster.Spec.Stretched.Role
	cluster.Spec.Stretched.Role = role
	if err := r.Patch(ctx, &cluster, patch); err != nil {
		return fmt.Errorf("carry the stretched role %s onto StorageCluster %s: %w", role, cluster.Name, err)
	}
	r.emit(config, corev1.EventTypeNormal, "StretchedRoleCarried",
		fmt.Sprintf("StorageCluster %s now acts as %s, where it acted as %s", cluster.Name, role, was))
	return nil
}

// terminalConfig reports a phase the expansion ends in. Expanded is never left.
// Failed is left one way only: a document that failed in Activating, waiting for
// nodes it had created, ends Expanded if they come online in time (activateLate).
func terminalConfig(phase simplyblockv1alpha2.ClusterDeploymentConfigPhase) bool {
	switch phase {
	case simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded,
		simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed:
		return true
	default:
		return false
	}
}

// equalConfigStatus compares two statuses for the purpose of deciding whether to
// write. It is spelled out rather than reflect.DeepEqual because the status
// carries a pointer to a timestamp and a slice.
func equalConfigStatus(a, b simplyblockv1alpha2.ClusterDeploymentConfigStatus) bool {
	if a.Phase != b.Phase || a.Message != b.Message ||
		a.ClusterRef != b.ClusterRef ||
		a.ObservedGeneration != b.ObservedGeneration ||
		a.Step.State != b.Step.State ||
		len(a.NodeRefs) != len(b.NodeRefs) ||
		!slices.Equal(a.Members, b.Members) {
		return false
	}
	if (a.Step.Deadline == nil) != (b.Step.Deadline == nil) {
		return false
	}
	if a.Step.Deadline != nil && !a.Step.Deadline.Equal(b.Step.Deadline) {
		return false
	}
	if (a.ExpansionStartedAt == nil) != (b.ExpansionStartedAt == nil) {
		return false
	}
	if a.ExpansionStartedAt != nil && !a.ExpansionStartedAt.Equal(b.ExpansionStartedAt) {
		return false
	}
	for i := range a.NodeRefs {
		if a.NodeRefs[i] != b.NodeRefs[i] {
			return false
		}
	}
	return true
}

// refusedError is an expansion the document asked for and the operator will not
// perform: the cluster already exists, or the one it names does not. It is a
// distinct type because retrying cannot change either answer, and §6 is explicit
// that refusing beats merging.
type refusedError struct {
	reason  string
	message string
}

func (e *refusedError) Error() string { return e.message }

func refusef(reason, format string, args ...any) error {
	return &refusedError{reason: reason, message: fmt.Sprintf(format, args...)}
}

// The ControlPlane the expansion waits on. Which phases let it through is
// controlPlaneReady's, because it is a decision about answering rather than a
// single value to compare against.
const singletonControlPlane = "simplyblock"
