// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The reconciler for OperatorOps, which today means one action: a discovery run
// that writes a ClusterDeploymentConfig.
//
// The run is three steps and each one persists what it concluded before moving
// on, because every one of them would otherwise be re-decided on the next
// reconcile against a cluster that had changed underneath it. Inspecting settles
// which workers the run is about, so a node joining mid-run does not silently
// join the draft. Probing creates one Job per worker and reads their reports.
// Writing turns the reports into a document and stops.
//
// Nothing here blocks. A step that is not finished requeues, and the step it is
// on is in the status, so a controller restart resumes rather than restarts.
//
// The run creates nothing in the cluster it does not own: it reads nodes,
// creates probe Jobs and reads the ConfigMaps they write, and creates one
// ClusterDeploymentConfig in Draft. Whether that document becomes a cluster is
// the reviewer's decision and a different controller's job.
//
// It does change the workers. A probe hands back every NVMe controller a dead
// deployment left on a userspace driver, because a controller SPDK took
// presents no block device and a run that only looked would report machine
// after machine with no storage on it. The controller stays on the kernel
// driver afterward, so that the disk the draft names still exists when the
// node is added, and each probe reports what it took in its report's Reclaimed
// list. What a running deployment is driving is never touched.
//
// It also deletes nothing, and holds no verb to. The Jobs and the reports both
// carry an owner reference to the run, so deleting the run collects them and a
// finished Job's own time to live collects it sooner. A delete verb with no
// call path is blast radius a compromised controller would spend on somebody
// else's ConfigMaps.

package deployment

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/simplyblock/atlas/inventory"
	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/atlas/statemachine"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"

	discoverypkg "github.com/simplyblock/simplyblock-operator/internal/discovery"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

const (
	// operatorOpsFinalizer holds a run in Terminating until it reaches a
	// terminal phase, so that a delete arriving mid-Probing cannot leave probe
	// Jobs running with nothing recording them.
	operatorOpsFinalizer = "storage.simplyblock.io/operatorops-finalizer"

	// probingRequeue is how often Probing looks again while Jobs are running.
	probingRequeue = 10 * time.Second

	// probingDeadline bounds the whole Probing step. A fleet's probes are
	// seconds of work each and run in parallel, so a step still waiting after
	// this has a Job that will not finish.
	probingDeadline = 15 * time.Minute

	// discoveryNodeSetSuffix and clusterNameSuffix name what a run produces
	// when the caller named nothing.
	configNamePrefix  = "discovered-"
	clusterNameSuffix = "-cluster"

	// clusterNameLimit is the longest name a StorageCluster (and so the
	// backend cluster it registers under) can carry. Restated here because
	// draftFor enforces it directly rather than relying on the apiserver to
	// refuse an over-length name later, which is what CreatingCluster would do
	// with no way to say why.
	clusterNameLimit = 63

	// disambiguatorLength is how much of the kube-system Namespace's UID
	// clusterDisambiguator keeps. Long enough that two Kubernetes clusters
	// collide by chance only astronomically rarely, short enough that it
	// barely touches clusterNameLimit.
	disambiguatorLength = 8
)

// The reasons a discovery run emits. They are constants rather than literals at
// the call site because a reason is an API: it is what somebody greps a cluster's
// events for and what an alert matches on, and a literal typed twice is two
// reasons nobody can tell apart from the outside.
const (
	// The run's own lifecycle.
	OperationStarted   = "OperationStarted"
	OperationSucceeded = "OperationSucceeded"
	OperationAborted   = "OperationAborted"
	OperationFailed    = "OperationFailed"

	// What Inspecting concluded about a worker, and about the cluster.
	WorkerDeclined            = "WorkerDeclined"
	ControlPlaneNodeIncluded  = "ControlPlaneNodeIncluded"
	EnvironmentPartiallyRead  = "EnvironmentPartiallyRead"
	DiscoveryStepDeadlineGone = "StepDeadlineExceeded"

	// What Probing found.
	DeviceInspectionFailed = "DeviceInspectionFailed"
	ReportUnreadable       = "ReportUnreadable"

	// What Writing produced, and what it left out.
	ConfigWritten  = "ConfigWritten"
	ConfigExists   = "ConfigExists"
	DeviceDeclined = "DeviceDeclined"
	// NewClusterBesideExisting is a draft of a new cluster written in a
	// namespace that already holds one. The draft is valid, and it is also what
	// a growth run that left out spec.discover.clusterRef produces, so the run
	// names the clusters that are there and the field that grows one.
	NewClusterBesideExisting = "NewClusterBesideExisting"

	// ConfigRefused is a fleet the run inspected and could not draft a document
	// for. It is not a device or a worker being declined, which leaves a smaller
	// draft: it is the whole document, and the run fails.
	//
	// It carries the reason because a run that produced nothing is otherwise a
	// phase and a message, and the message is one line: the event is where the
	// worker, the shape of its disks, and the field that would change the answer
	// fit.
	ConfigRefused = "ConfigRefused"
)

// OperatorOpsReconciler runs operations against the operator itself.
type OperatorOpsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Discovery lists the API groups the server registers, which is the
	// strongest evidence of which distribution installed the kubelet. It is
	// optional: a run without it concludes the environment from the nodes
	// alone.
	Discovery discovery.DiscoveryInterface

	// ProbeImage is the image the probe Jobs run, which is the operator's own:
	// the probe binary ships in it beside the manager, so a Job cannot be a
	// version out of step with the operator that created it.
	ProbeImage string
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=operatorops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=operatorops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=operatorops/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=clusterdeploymentconfigs,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=clusterdeploymentconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile advances one operator operation by one step.
func (r *OperatorOpsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var ops simplyblockv1alpha2.OperatorOps
	if err := r.Get(ctx, req.NamespacedName, &ops); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ops.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &ops)
	}
	if !slices.Contains(ops.Finalizers, operatorOpsFinalizer) {
		// A patch, not an Update: a typed Update re-serializes the spec through
		// omitempty, and an explicitly empty discover block would then read as
		// a new discovery to the immutability rule.
		base := client.MergeFromWithOptions(ops.DeepCopy(), client.MergeFromWithOptimisticLock{})
		ops.Finalizers = append(ops.Finalizers, operatorOpsFinalizer)
		return ctrl.Result{}, r.Patch(ctx, &ops, base)
	}

	// Terminal and staying that way: the run is the audit record now.
	switch ops.Status.Phase {
	case simplyblockv1alpha2.OperatorOpsPhaseSucceeded,
		simplyblockv1alpha2.OperatorOpsPhaseFailed,
		simplyblockv1alpha2.OperatorOpsPhaseAborted:
		return ctrl.Result{}, nil
	}

	if ops.Spec.Abort {
		return r.abort(ctx, &ops)
	}

	if ops.Spec.Action != simplyblockv1alpha2.OperatorOpsActionDiscover {
		// The enum admits nothing else, so this is the schema having been
		// bypassed rather than a case to handle.
		return r.fail(ctx, &ops, fmt.Sprintf("action %q is not one this operator runs", ops.Spec.Action))
	}

	if r.ProbeImage == "" {
		// Checked here rather than at startup, because an operator with no
		// probe image is fine until somebody asks it to discover, and failing
		// the run says so where a failed startup would not.
		return r.fail(ctx, &ops, NodeProbeImageError().Error())
	}

	log.Info("advancing discovery", "step", ops.Status.Step.State, "phase", ops.Status.Phase)
	return r.advance(ctx, &ops)
}

// advance runs the graph of the run's action forward by at most one step.
//
// The graph decides the order and the deadlines, and this decides nothing: the
// step to perform is where the machine is, the step that follows is the edge out
// of it, and a step that is not finished requeues against the same position.
// That is the whole of what replacing the switch bought — the ordering is
// declared in one place rather than spread across the returns of three methods.
func (r *OperatorOpsReconciler) advance(
	ctx context.Context, ops *simplyblockv1alpha2.OperatorOps,
) (ctrl.Result, error) {
	graph, declared := operatorOpsGraphs()[statemachine.Action(ops.Spec.Action)]
	if !declared {
		// Admission's enum refuses an unknown action, so reaching here means an
		// older CRD served the object or the schema was bypassed.
		return r.fail(ctx, ops, fmt.Sprintf("action %q declares no state graph", ops.Spec.Action))
	}

	machine, err := statemachine.NewFromSnapshot(ctx, graph,
		statemachine.FromKube[discoveryStep](ops.Status.Step))
	if err != nil {
		// An unrecognized step is a downgrade, a hand-edited object, or a rename
		// that shipped without a conversion, and none of them resolve by
		// reconciling again.
		return r.fail(ctx, ops, fmt.Sprintf("the run cannot be resumed: %v", err))
	}
	defer machine.Close()

	// A machine is born already in its initial state, so that state's entry hook
	// never runs and no deadline is set for it. Recording the birth here is what
	// stops the first step being the one step that cannot time out, and it is
	// also the run's own start: a crash between this write and the work is
	// visible as a run that started rather than as one that never did.
	if ops.Status.Step.State == "" {
		return r.begin(ctx, ops, machine.CurrentState())
	}

	current := machine.CurrentState()
	if machine.TimeoutReached() {
		expired := discoveryTimeoutMessage(current)
		r.event(ops, corev1.EventTypeWarning, DiscoveryStepDeadlineGone, expired)
		return r.fail(ctx, ops, expired)
	}

	done, err := r.performStep(ctx, ops, current)
	if err != nil {
		var refusal *refusedError
		if errors.As(err, &refusal) {
			r.event(ops, corev1.EventTypeWarning, refusal.reason, refusal.Error())
			return r.fail(ctx, ops, refusal.Error())
		}
		return ctrl.Result{}, err
	}
	if !done {
		// The step wrote whatever it concluded and is waiting on something
		// outside this reconcile. Probing is the only one that does.
		return ctrl.Result{RequeueAfter: probingRequeue}, nil
	}

	if machine.IsTerminal() {
		return ctrl.Result{}, r.succeed(ctx, ops)
	}

	next, ok := nextDiscoveryStep(machine)
	if !ok {
		return r.fail(ctx, ops, fmt.Sprintf("step %s declares no successor and is not terminal", current))
	}
	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	return r.enter(ctx, ops, next, statemachine.ToKube(machine.Snapshot()).Deadline)
}

// performStep runs one step and reports whether it has finished.
func (r *OperatorOpsReconciler) performStep(
	ctx context.Context, ops *simplyblockv1alpha2.OperatorOps, current discoveryStep,
) (bool, error) {
	switch current {
	case stepInspecting:
		return r.inspect(ctx, ops)
	case stepProbing:
		return r.probe(ctx, ops)
	case stepWriting:
		return r.write(ctx, ops)
	default:
		return false, fmt.Errorf("step %s belongs to no run this operator performs", current)
	}
}

// begin records that the run has started, in the step the graph begins at and
// with that step's budget.
//
// It writes before anything is done, so a crash between the two is visible as a
// run that started rather than as one that never did.
func (r *OperatorOpsReconciler) begin(
	ctx context.Context, ops *simplyblockv1alpha2.OperatorOps, initial discoveryStep,
) (ctrl.Result, error) {
	now := metav1.Now()
	deadline := metav1.NewTime(now.Add(initialDiscoveryDeadline))
	ops.Status.Phase = simplyblockv1alpha2.OperatorOpsPhaseRunning
	ops.Status.StartedAt = &now
	ops.Status.Step.State = string(initial)
	ops.Status.Step.Deadline = &deadline
	ops.Status.Message = "reading the cluster's workers"
	r.event(ops, corev1.EventTypeNormal, OperationStarted, "discovery started")

	return ctrl.Result{Requeue: true}, r.status(ctx, ops)
}

// enter records the step the machine has moved into, with the deadline its
// entry hook set.
func (r *OperatorOpsReconciler) enter(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
	next discoveryStep,
	deadline *metav1.Time,
) (ctrl.Result, error) {
	ops.Status.Step.State = string(next)
	ops.Status.Step.Deadline = deadline
	return ctrl.Result{Requeue: true}, r.status(ctx, ops)
}

// succeed ends a run that reached the end of its graph.
func (r *OperatorOpsReconciler) succeed(
	ctx context.Context, ops *simplyblockv1alpha2.OperatorOps,
) error {
	now := metav1.Now()
	ops.Status.Phase = simplyblockv1alpha2.OperatorOpsPhaseSucceeded
	ops.Status.CompletedAt = &now
	ops.Status.Step.Deadline = nil
	r.event(ops, corev1.EventTypeNormal, OperationSucceeded, ops.Status.Message)
	// After the event, which names the step that finished the run.
	ops.Status.Step = statemachine.KubeSnapshot{State: string(simplyblockv1alpha2.OperatorOpsStepCompleted)}
	observeRun(ops, ops.Status.Phase)
	return r.status(ctx, ops)
}

// inspect settles what the run is about: which workers, and which distribution.
//
// It is one step and it persists both, because everything after it has to agree
// with what it decided. A worker that joins the cluster while the probes are
// running is not in this run's draft, and re-listing in Probing would put it
// there with no probe report to describe it.
func (r *OperatorOpsReconciler) inspect(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) (bool, error) {
	spec := ops.Spec.Discover
	if spec == nil {
		spec = &simplyblockv1alpha2.DiscoverSpec{}
	}

	// Refused before a single worker is probed. See refuseUnreadableFilter.
	if err := refuseUnreadableFilter(spec); err != nil {
		return false, err
	}
	// So is a network attachment the namespace does not hold.
	if err := r.refuseMissingAttachments(ctx, ops.Namespace, spec); err != nil {
		return false, err
	}

	// Every node is listed and the selector applied afterward, because whether
	// the cluster is compact is decided on all of its machines, not on the ones
	// the run selected.
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return false, err
	}
	compact := discoverypkg.IsCompactCluster(nodes.Items)
	if len(spec.NodeSelector) > 0 {
		selector := labels.SelectorFromSet(spec.NodeSelector)
		nodes.Items = slices.DeleteFunc(nodes.Items, func(node corev1.Node) bool {
			return !selector.Matches(labels.Set(node.Labels))
		})
	}

	// A named set is filtered here rather than fetched one node at a time, so
	// that everything after this point sees one node list however the run chose
	// its machines. A name matching nothing is announced: the run was told to
	// consider that machine, and a draft quietly missing it is the case the
	// declined events below exist for.
	if len(spec.Workers) > 0 {
		nodes.Items = r.namedWorkers(ops, spec.Workers, nodes.Items)
	}

	taken, err := r.workersAlreadyTaken(ctx, ops.Namespace)
	if err != nil {
		return false, err
	}

	// A worker that looked fine and was not used owes the run a reason. Both
	// exclusions below are silent otherwise, and a draft missing three machines
	// somebody expected is a draft they have no way to ask about.
	// An unset field follows the cluster: a compact cluster has no machine
	// besides its control-plane nodes, so excluding them would leave nothing. An
	// explicit false still wins.
	useControlPlane := ptr.From(spec.EnableControlPlaneNodes, compact)
	includedBecause := "spec.discover.enableControlPlaneNodes is set"
	if spec.EnableControlPlaneNodes == nil {
		includedBecause = "this is a compact cluster, whose workers are its control-plane nodes"
	}
	rules, err := r.workerRulesFor(ctx, ops.Namespace, spec, useControlPlane)
	if err != nil {
		return false, err
	}
	workers := make([]string, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		if _, already := taken[node.Name]; already {
			continue
		}
		// The role is not derivable from the taints. Kubernetes taints its
		// control-plane nodes and OpenShift usually does not taint its
		// infrastructure ones, so an infra node passes every check the run had
		// before this one and its being the storage tier went unnoticed.
		role := discoverypkg.RoleOf(node)
		if reason := rules.declinedBecause(node, role); reason != "" {
			r.event(ops, corev1.EventTypeNormal, WorkerDeclined,
				fmt.Sprintf("%s is not used: %s", node.Name, reason))
			continue
		}
		if !role.HoldsStorageNodes() {
			// The reviewer asked for these, or the cluster left no choice, and
			// still has to see which machines they got, because the draft's
			// control-plane node set is otherwise just another block of hostnames.
			r.event(ops, corev1.EventTypeWarning, ControlPlaneNodeIncluded, fmt.Sprintf(
				"%s is %s and is in the draft because %s",
				node.Name, role.Describe(), includedBecause))
		}
		workers = append(workers, node.Name)
	}
	slices.Sort(workers)

	// The environment is the cluster's, so it is concluded once here from the
	// whole node list rather than by each probe.
	environment, err := inventory.CollectEnvironment(ctx, r.Discovery, nodes.Items)
	if err != nil {
		// Half the evidence still yields a conclusion, and the field is one a
		// reviewer corrects, so this is recorded and not fatal.
		r.event(ops, corev1.EventTypeWarning, EnvironmentPartiallyRead,
			fmt.Sprintf("the API groups could not be listed, so the distribution was concluded from the nodes alone: %v", err))
	}

	if len(workers) == 0 {
		return false, refusef(OperationFailed,
			"no worker is free: every node either carries a StorageNode already, is "+
				"unschedulable, is reserved for the control plane or for infrastructure, "+
				"or does not match the run's selector")
	}

	ops.Status.Workers = workers
	ops.Status.Environment = simplyblockv1alpha2.KubernetesEnvironment(environment.Distribution)
	observeWorkersFound(ops.Namespace, len(workers))
	ops.Status.Message = fmt.Sprintf("probing %d worker(s) of a %s cluster",
		len(workers), orUnknown(string(environment.Distribution)))

	return true, r.status(ctx, ops)
}

// workersAlreadyTaken is the set of workers a StorageNode already runs on.
//
// A run reports only what is unclaimed, which is what makes re-running it
// useful: a run against a deployed fleet finds the machines nobody has taken
// yet, and what it writes is a growth document rather than a description of the
// cluster that exists.
//
// A removed node is not running anywhere. Its object stays and still names the
// worker it ran on, and counting it would keep that worker out of every later
// run, so a cluster could never be grown back onto it.
func (r *OperatorOpsReconciler) workersAlreadyTaken(
	ctx context.Context,
	namespace string,
) (map[string]struct{}, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	taken := make(map[string]struct{}, len(nodes.Items))
	for _, node := range nodes.Items {
		if node.Spec.WorkerNode == "" || node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			continue
		}
		taken[node.Spec.WorkerNode] = struct{}{}
	}
	return taken, nil
}

// probe creates the missing probe Jobs and waits for their reports.
//
// It is idempotent by construction: a Job's name is derived from the run and
// the worker, so a reconcile that has already created one finds it rather than
// creating a second.
func (r *OperatorOpsReconciler) probe(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) (bool, error) {
	log := logf.FromContext(ctx)

	spec := ops.Spec.Discover
	if spec == nil {
		spec = &simplyblockv1alpha2.DiscoverSpec{}
	}

	owner := metav1.NewControllerRef(ops,
		simplyblockv1alpha2.GroupVersion.WithKind("OperatorOps"))

	reports, err := r.reportsFor(ctx, ops)
	if err != nil {
		return false, err
	}

	account, err := r.ensureProbeIdentity(ctx, ops.Namespace, ops.Name, owner)
	if err != nil {
		return false, err
	}

	nodes, err := r.settledNodes(ctx, ops)
	if err != nil {
		return false, err
	}
	settled := make(map[string]corev1.Node, len(nodes))
	for _, node := range nodes {
		settled[node.Name] = node
	}

	waiting, failed := 0, []string{}
	for _, worker := range ops.Status.Workers {
		if _, arrived := reports[worker]; arrived {
			continue
		}

		job, err := nodeprobe.Job(nodeprobe.JobOptions{
			Namespace:          ops.Namespace,
			Run:                ops.Name,
			Node:               worker,
			Image:              r.ProbeImage,
			ServiceAccountName: account,
			Owner:              owner,
			// A probe is pinned with spec.nodeName, which bypasses the
			// scheduler and not every taint: the kubelet refuses or evicts the
			// pod for an untolerated NoExecute taint, so a run against a
			// dedicated storage plane that tolerates nothing inspects nothing.
			Tolerations: probeTolerations(spec.Tolerations, settled[worker]),
		})
		if err != nil {
			return false, refusef(OperationFailed, "a probe Job could not be built: %v", err)
		}

		var existing batchv1.Job
		switch err := r.Get(ctx, client.ObjectKeyFromObject(job), &existing); {
		case apierrors.IsNotFound(err):
			if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
				return false, err
			}
			log.Info("created a probe Job", "worker", worker, "job", job.Name)
			waiting++
		case err != nil:
			return false, err
		case existing.Status.Failed > 0 && jobExhausted(&existing):
			// A Job that has used its retries and written no report is a
			// worker this run cannot describe. It does not fail the run: the
			// rest of the fleet is still worth a draft, and the worker is
			// named so a reader knows what is missing.
			failed = append(failed, worker)
		default:
			waiting++
		}
	}

	if waiting > 0 {
		ops.Status.Message = fmt.Sprintf("%d of %d worker(s) reported; waiting for %d",
			len(reports), len(ops.Status.Workers), waiting)
		return false, r.status(ctx, ops)
	}

	if len(reports) == 0 {
		return false, refusef(OperationFailed,
			"no worker reported: every one of the %d probe Jobs failed", len(ops.Status.Workers))
	}
	for _, worker := range failed {
		r.event(ops, corev1.EventTypeWarning, DeviceInspectionFailed,
			fmt.Sprintf("the probe on %s failed, so it is not in the draft", worker))
	}

	ops.Status.Message = fmt.Sprintf("%d worker(s) reported; writing the draft", len(reports))
	return true, r.status(ctx, ops)
}

// write turns the reports into a ClusterDeploymentConfig in Draft.
func (r *OperatorOpsReconciler) write(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) (bool, error) {
	spec := ops.Spec.Discover
	if spec == nil {
		spec = &simplyblockv1alpha2.DiscoverSpec{}
	}

	// Asked again at the step that applies the filter, so that the guard sits
	// where the value is used and not only where the run was settled.
	if err := refuseUnreadableFilter(spec); err != nil {
		return false, err
	}

	reports, err := r.reportsFor(ctx, ops)
	if err != nil {
		return false, err
	}
	if len(reports) == 0 {
		return false, refusef(OperationFailed,
			"the probe reports are gone, so there is nothing to write")
	}

	collected := make([]nodeprobe.Report, 0, len(reports))
	for _, report := range reports {
		collected = append(collected, report)
	}

	// What Kubernetes says about the same machines. It is read again here
	// rather than carried from Inspecting because it is a description and not a
	// decision: which workers the run is about was settled there and is not
	// re-derived, and a kubelet that has since republished its allocatable
	// memory is reporting something truer than a copy taken minutes ago.
	settled, err := r.settledNodes(ctx, ops)
	if err != nil {
		return false, err
	}

	planner := discoverypkg.Planner{KubeNodes: discoverypkg.KubeNodesOf(settled)}
	if spec.MultiAttach.JournalOnLUN() {
		// The nodes' journals and data are LUNs the control plane creates on
		// the array, so no local device is drafted and a worker with none is
		// kept: what the plan needs of it is its CPUs, memory, and network.
		planner.DeviceRules = []discoverypkg.DeviceRule{discoverypkg.ArrayOnlyRule{}}
		planner.WorkerRules = []discoverypkg.WorkerRule{}
	}
	plan := planner.Plan(collected, spec)
	if spec.MultiAttach.JournalOnLUN() {
		plan.Class = discoverypkg.ClassBlock
	}

	if len(plan.NodeSets) == 0 {
		// The rules worked out why every machine was dropped, and a run that
		// reported only how many were dropped would throw that away: a reviewer
		// reading "78 refusal(s)" cannot tell a fleet with no disks from a fleet
		// whose disks are held by a driver they could reclaim. The refusals go
		// out as events, and the worker-level ones go into the message as well,
		// because the message is what `kubectl get operatorops` shows.
		for _, refusal := range plan.RefusalLines() {
			r.event(ops, corev1.EventTypeNormal, DeviceDeclined, refusal)
		}
		if len(plan.Explain()) == 0 {
			// No machine was refused by name, so the run had no worker to refuse.
			return false, refusef(OperationFailed,
				"no worker has a device this run would use: %s", plan.Summary())
		}
		// Counted rather than listed per worker, because this message is carried
		// by an event and an event is refused past 1024 characters. The
		// per-worker detail is not lost: every device refusal above went out as
		// its own DeviceDeclined event. The environment's own explanation, when
		// it has one, is added within the same budget.
		advice := plan.Advice(ops.Status.Environment)
		budget := maxEventMessage - len(refusalPreamble)
		if advice != "" {
			advice = ". " + advice
			budget -= len(advice)
		}
		return false, refusef(OperationFailed,
			"no worker has a device this run would use: %s%s",
			plan.ExplainWithin(budget), advice)
	}

	config, notes, err := r.draftFor(ctx, ops, spec, &plan)
	if err != nil {
		// A fleet the run read and cannot draft a document for. The reason names
		// the worker and the shape of its disks, and the run's own message is one
		// line, so it goes out as an event as well: a run that produced nothing
		// is otherwise a phase, and a phase is not something anybody can act on.
		r.event(ops, corev1.EventTypeWarning, ConfigRefused, err.Error())
		return false, refusef(OperationFailed, "no document could be drafted: %v", err)
	}
	if config.Spec.Cluster != nil {
		notes = append(notes, controlPlaneTaintNotes(config.Spec.Cluster, &plan, settled)...)
	}
	// Not in draftFor, whose errors refuse the run: a namespace that could not
	// be listed is a pass to repeat, and says nothing against the fleet.
	beside, err := r.findClustersBeside(ctx, ops, spec)
	if err != nil {
		return false, err
	}

	if err := r.Create(ctx, config); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		// The finding is about the draft this run built. The document that
		// stands is usually that draft: the run created it, its status update
		// failed, and this pass is the one after. Then the finding holds, and
		// dropping it left status.message without the warning for good (review
		// of simplyblock-operator#1317). Any other document is another matter:
		// it may be approved, and the cluster it made may be the one the
		// finding would name.
		if beside != nil {
			own, err := r.isOwnNewClusterDraft(ctx, ops, config.Name)
			if err != nil {
				return false, err
			}
			if !own {
				beside = nil
			}
		}
		// A run whose name was reused, or one that crashed after creating the
		// document and before recording it. The document is what matters and
		// it exists, so the run adopts it rather than failing.
		r.event(ops, corev1.EventTypeNormal, ConfigExists,
			fmt.Sprintf("%s already existed and was left as it is", config.Name))
	}

	if beside != nil {
		plan.Findings = append(plan.Findings, beside.finding())
	}

	for _, note := range notes {
		r.event(ops, corev1.EventTypeNormal, ConfigWritten, note)
	}
	r.event(ops, corev1.EventTypeNormal, ConfigWritten,
		fmt.Sprintf("wrote %s in Draft: %s", config.Name, plan.Summary()))
	for _, refusal := range plan.RefusalLines() {
		r.event(ops, corev1.EventTypeNormal, DeviceDeclined, refusal)
	}
	// What the draft leaves for a reviewer to correct, such as topology only
	// some workers carry, under the reason the generator found it under. Each
	// one is logged too: an event expires within the hour, and a finding such
	// as a disk recorded by its slot explains a failure that can arrive months
	// later.
	log := logf.FromContext(ctx)
	for _, found := range plan.Findings {
		r.event(ops, corev1.EventTypeWarning, found.Reason, found.Message)
		log.Info("the draft carries a finding", "reason", found.Reason, "finding", found.Message,
			"config", config.Name)
	}

	ops.Status.ConfigRef = config.Name
	ops.Status.Message = fmt.Sprintf("wrote %s awaiting approval: %s", config.Name, plan.Summary())
	// The one finding the message repeats, because it is about whether this
	// draft should be approved at all, and an event is gone within the hour.
	// In short: the message is one column of `kubectl get operatorops`, and the
	// event and the log carry the whole sentence.
	if beside != nil {
		ops.Status.Message += "; " + beside.brief()
	}
	observeDevicesFound(ops.Namespace, plan.DeviceCount())
	return true, r.status(ctx, ops)
}

// findClustersBeside is the finding of a run that drafts a new cluster in a
// namespace that already holds one, or nil.
//
// A run that names no cluster drafts a new one, and the document it writes is
// valid whatever else the namespace holds. It is also exactly what a run meant
// to grow a cluster writes when spec.discover.clusterRef was left out, and
// approving that one makes a second cluster of the workers that were to join
// the first. Nothing but the run can tell a reviewer which of the two they are
// looking at, so it names the clusters and the field.
//
// It is a finding and not a refusal, because a second cluster is a deployment
// somebody may want. A run that states spec.discover.mode New has said that it
// is, so it carries no finding: the warning is for the run that left the
// intent out.
//
// An approved document of a new cluster that has not made its StorageCluster
// yet counts as well. The cluster is on its way, and a growth run started
// right after the approval is when the field is most likely to be left out.
func (r *OperatorOpsReconciler) findClustersBeside(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
	spec *simplyblockv1alpha2.DiscoverSpec,
) (*clustersBeside, error) {
	if spec.ClusterRef != "" || spec.Mode == simplyblockv1alpha2.DiscoverModeNew || r.Client == nil {
		return nil, nil
	}
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(ctx, &clusters, client.InNamespace(ops.Namespace)); err != nil {
		return nil, fmt.Errorf("list the StorageClusters of namespace %s: %w", ops.Namespace, err)
	}
	held := make([]string, 0, len(clusters.Items))
	for i := range clusters.Items {
		// A cluster being deleted is not one to grow, and a run that follows
		// its removal is the redeployment this finding would argue against.
		if !clusters.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		held = append(held, clusters.Items[i].Name)
	}
	slices.Sort(held)

	var configs simplyblockv1alpha2.ClusterDeploymentConfigList
	if err := r.List(ctx, &configs, client.InNamespace(ops.Namespace)); err != nil {
		return nil, fmt.Errorf("list the ClusterDeploymentConfigs of namespace %s: %w", ops.Namespace, err)
	}
	var pending []string
	for i := range configs.Items {
		config := &configs.Items[i]
		// A document that names a cluster grows it and makes none. One that
		// records a cluster has made it: it is in the list above, or it was
		// deleted since. One that failed before it recorded a cluster makes
		// none, and stays Failed for as long as nobody deletes it.
		if !config.Spec.Approved || config.Spec.ClusterRef != "" || config.Status.ClusterRef != "" ||
			!config.DeletionTimestamp.IsZero() ||
			config.Status.Phase == simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
			continue
		}
		pending = append(pending, "the cluster of approved document "+config.Name)
	}
	slices.Sort(pending)
	held = append(held, pending...)

	if len(held) == 0 {
		return nil, nil
	}
	return &clustersBeside{namespace: ops.Namespace, held: held}, nil
}

// statedIntentHolds refuses a run whose spec.discover.mode contradicts its
// clusterRef. Admission refuses the same two shapes when the run is created
// (the rules on DiscoverSpec), so this is reached only by a run that got past
// it, and what it guards is the worse of the two: mode Grow without a cluster
// would otherwise draft the new cluster the run said it did not want.
func statedIntentHolds(spec *simplyblockv1alpha2.DiscoverSpec) error {
	switch {
	case spec.Mode == simplyblockv1alpha2.DiscoverModeGrow && spec.ClusterRef == "":
		return errors.New("spec.discover.mode is Grow and spec.discover.clusterRef names no cluster to grow")
	case spec.Mode == simplyblockv1alpha2.DiscoverModeNew && spec.ClusterRef != "":
		return fmt.Errorf("spec.discover.mode is New and spec.discover.clusterRef names cluster %s to grow",
			spec.ClusterRef)
	}
	return nil
}

// besideNamesShown is how many clusters the finding names before it counts the
// rest. The event is cut at its own bound (boundEventMessage); status.message
// has none, and it is one column of a table.
const besideNamesShown = 5

// clustersBeside is what a namespace already held when a run drafted a new
// cluster in it (findClustersBeside).
type clustersBeside struct {
	namespace string
	held      []string
}

// names is the clusters, cut to the first besideNamesShown.
func (b *clustersBeside) names() string {
	if len(b.held) <= besideNamesShown {
		return strings.Join(b.held, ", ")
	}
	return fmt.Sprintf("%s, and %d more",
		strings.Join(b.held[:besideNamesShown], ", "), len(b.held)-besideNamesShown)
}

// finding is the whole sentence, for the event and the log.
func (b *clustersBeside) finding() discoverypkg.Finding {
	return discoverypkg.Finding{
		Reason: NewClusterBesideExisting,
		Message: fmt.Sprintf(
			"the draft creates a new cluster, and namespace %s already holds %s. "+
				"A run that is to add its workers to one of them names it in spec.discover.clusterRef, "+
				"and this draft is then deleted instead of approved. "+
				"A run that is to make a second cluster says so with spec.discover.mode New",
			b.namespace, b.names()),
	}
}

// brief is the same in the few words status.message has room for.
func (b *clustersBeside) brief() string {
	return fmt.Sprintf(
		"WARNING: namespace %s already holds %s (set spec.discover.clusterRef to grow one, or mode New)",
		b.namespace, b.names())
}

// isOwnNewClusterDraft reports whether the document under name is the draft of
// a new cluster this run wrote and nobody has approved: the document an earlier
// pass of the same run created.
func (r *OperatorOpsReconciler) isOwnNewClusterDraft(
	ctx context.Context, ops *simplyblockv1alpha2.OperatorOps, name string,
) (bool, error) {
	var standing simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(ctx, client.ObjectKey{Namespace: ops.Namespace, Name: name}, &standing); err != nil {
		if apierrors.IsNotFound(err) {
			// The create has just said the document exists, and this read is
			// of the cache, which a pass a few milliseconds after the document
			// was created does not hold yet. That is the retry the finding is
			// kept for, so "not this run's" would drop it for good (second
			// review of simplyblock-operator#1317). The pass is repeated: the
			// cache catches up, or the document was deleted and the create
			// goes through.
			return false, fmt.Errorf(
				"ClusterDeploymentConfig %s exists and cannot be read yet; the pass is repeated", name)
		}
		return false, fmt.Errorf("read ClusterDeploymentConfig %s: %w", name, err)
	}
	return standing.Labels[nodeprobe.LabelRun] == ops.Name &&
		!standing.Spec.Approved && standing.Spec.ClusterRef == "", nil
}

// refuseUnreadableFilter refuses a run whose device filter names a size range
// nothing can read.
//
// An unreadable range builds no size rule, which widens the filter to every
// disk on every worker rather than narrowing it to none, and the refusal has no
// device to attach itself to so it reaches neither the refusal list nor the
// run's explanation. The draft that results is indistinguishable from one a run
// meant to write.
//
// The admission webhook refuses such a run at the request, so reaching this
// means the webhook is not installed or was bypassed. Both steps that read the
// filter ask, because the one that settles the run should not probe a fleet for
// a draft that cannot be right, and the one that applies it should not depend on
// the other having asked.
func refuseUnreadableFilter(spec *simplyblockv1alpha2.DiscoverSpec) error {
	filter := spec.DeviceFilter
	if filter == nil || filter.DriveSizeRange == "" {
		return nil
	}
	if _, _, err := discoverypkg.ParseSizeRange(filter.DriveSizeRange); err != nil {
		return refusef(OperationFailed,
			"spec.discover.deviceFilter.driveSizeRange is %q, which cannot be read: %v. "+
				"A run whose range cannot be read applies no size filter at all, so the draft "+
				"would name every disk on every worker rather than the ones asked for",
			filter.DriveSizeRange, err)
	}
	return nil
}

// clusterDisambiguator is a short, stable-per-Kubernetes-cluster suffix for the
// cluster name a discovery run proposes.
//
// The chart names the initial discovery run the same on every install, which is
// fine for the OperatorOps and the ClusterDeploymentConfig it writes -- both
// live in this Kubernetes cluster's own API server, where the name collides
// with nothing else. The StorageCluster the document proposes does not stay
// local, though: it is registered on the control plane by name
// (StorageClusterReconciler.creationParams), and a second Kubernetes cluster
// pointed at the same one (ControlPlane.spec.source.managed) would otherwise
// propose the identical name. StorageClusterReconciler.postCluster's
// create-conflict fallback exists to resume a retried create of the SAME
// cluster and cannot tell that apart from a name that belongs to an entirely
// different Kubernetes cluster's own -- so it silently adopts the other one.
//
// The kube-system Namespace's UID is the closest thing a Kubernetes cluster has
// to its own fixed identity: present from the moment its API server first
// comes up, and never reissued afterward. An unreadable namespace answers the
// empty string rather than an error -- a cluster this cannot be read from is
// not going to succeed at registering on the control plane a moment later
// either, and the caller falls back to the name exactly as it was before this
// existed.
func (r *OperatorOpsReconciler) clusterDisambiguator(ctx context.Context) string {
	// No client to read kube-system from is the same as an unreadable one: no
	// disambiguator, and the name is left as it was.
	if r.Client == nil {
		return ""
	}
	var ns corev1.Namespace
	key := client.ObjectKey{Name: metav1.NamespaceSystem}
	if err := r.Get(ctx, key, &ns); err != nil || ns.UID == "" {
		return ""
	}
	id := strings.ReplaceAll(string(ns.UID), "-", "")
	if len(id) > disambiguatorLength {
		id = id[:disambiguatorLength]
	}
	return id
}

// draftFor builds the document, and the notes explaining the numbers in it that
// were not read off the hardware.
func (r *OperatorOpsReconciler) draftFor(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
	spec *simplyblockv1alpha2.DiscoverSpec,
	plan *discoverypkg.Plan,
) (*simplyblockv1alpha2.ClusterDeploymentConfig, []string, error) {
	name := spec.ConfigName
	if name == "" {
		name = configNamePrefix + ops.Name
	}

	config := &simplyblockv1alpha2.ClusterDeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ops.Namespace,
			Labels: map[string]string{
				nodeprobe.LabelComponent: nodeprobe.ComponentNodeProbe,
				nodeprobe.LabelRun:       ops.Name,
			},
		},
		Spec: simplyblockv1alpha2.ClusterDeploymentConfigSpec{
			// Always false, and never anything else, including on a re-run. A
			// second discovery writes a second document rather than editing
			// the first, because the first may have been reviewed and
			// overwriting a reviewer's corrections with a fresh guess is the
			// worst behavior available.
			Approved:    false,
			Environment: ops.Status.Environment,
			NodeSets:    plan.NodeSets,
			Images:      spec.Images.DeepCopy(),
		},
	}

	if err := statedIntentHolds(spec); err != nil {
		return nil, nil, err
	}

	var notes []string

	// What the probes read of the workers' own operating system, stated only
	// when they agree: one document becomes one storage-node DaemonSet, which
	// carries one host OS for every worker it schedules, so a fleet that
	// disagrees has no answer to state and the note says which worker runs
	// what.
	hostOS, hostOSNotes := discoverypkg.HostOSFor(*plan)
	config.Spec.HostOS = hostOS
	notes = append(notes, hostOSNotes...)

	if spec.ClusterRef != "" {
		// A growth document: the cluster's layout is settled, and naming a
		// template beside a reference is what admission refuses.
		config.Spec.ClusterRef = spec.ClusterRef
		notes = append(notes, fmt.Sprintf(
			"the draft grows the existing cluster %s, so it proposes no cluster layout", spec.ClusterRef))
	} else {
		// The cluster's name outlives every other thing this document produces
		// and cannot be changed, so a stated one is taken over the one derived
		// from the draft's own name.
		clusterName := name + clusterNameSuffix
		if disambiguator := r.clusterDisambiguator(ctx); disambiguator != "" {
			base := name
			// Truncated so the disambiguated name still fits, the same way a
			// name too long for the limit already does not: this does not newly
			// break a base name that already did not fit, only keeps this suffix
			// from being the reason a borderline one no longer does.
			room := clusterNameLimit - len(clusterNameSuffix) - len(disambiguator) - 1
			if room > 0 && len(base) > room {
				base = base[:room]
			}
			clusterName = base + "-" + disambiguator + clusterNameSuffix
		}

		template, err := discoverypkg.ClusterTemplateFor(clusterName, *plan,
			discoverypkg.TemplateOptions{
				EnableJournalDevice:  ptr.BoolFromOrFalse(spec.EnableJournalDevice),
				NoJournalDevice:      spec.EnableJournalDevice != nil && !*spec.EnableJournalDevice,
				Network:              spec.Network,
				EnableFailureDomains: spec.EnableFailureDomains,
			})
		if err != nil {
			return nil, notes, err
		}
		config.Spec.Cluster = template.Template
		notes = append(notes, template.Notes...)

		// A run told about the storage array drafts a multi-attach cluster:
		// the array goes into the draft, each node keeps one local device as
		// its journal, and workers without an initiator for the array's
		// protocol become findings.
		notes = append(notes, discoverypkg.ApplyMultiAttach(plan, config.Spec.Cluster, spec.MultiAttach)...)

		// The taints this run was allowed to probe through are the taints the
		// storage nodes have to live with, so the draft states them rather than
		// leaving a reviewer to discover that the DaemonSet schedules nowhere.
		if len(spec.Tolerations) > 0 {
			config.Spec.Cluster.Tolerations = spec.Tolerations
			notes = append(notes, fmt.Sprintf(
				"tolerations are the %d this run probed with, because a worker whose taint "+
					"a probe had to tolerate is one a storage node has to tolerate as well. "+
					"This is the line to correct if the fleet's taints are not the cluster's",
				len(spec.Tolerations)))
		}
	}
	return config, notes, nil
}

// settledNodes reads the Node objects of the workers this run settled on,
// which say what Kubernetes thinks of each machine and which taints it carries.
//
// A node that has gone since Inspecting is skipped rather than failing the run:
// its probe report is still what the machine had, and the draft describes a
// worker somebody will review either way.
func (r *OperatorOpsReconciler) settledNodes(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) ([]corev1.Node, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, err
	}

	wanted := make([]corev1.Node, 0, len(ops.Status.Workers))
	for _, node := range nodes.Items {
		if slices.Contains(ops.Status.Workers, node.Name) {
			wanted = append(wanted, node)
		}
	}
	return wanted, nil
}

// reportsFor reads the reports this run's probes have written, keyed by worker.
//
// A ConfigMap whose report cannot be parsed is skipped with an event rather
// than failing the run: the worker it describes is left out of the draft, which
// is the same outcome as a probe that never finished, and the rest of the fleet
// is still worth a document.
func (r *OperatorOpsReconciler) reportsFor(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) (map[string]nodeprobe.Report, error) {
	var maps corev1.ConfigMapList
	if err := r.List(ctx, &maps,
		client.InNamespace(ops.Namespace),
		client.MatchingLabels(nodeprobe.ReportSelector(ops.Name)),
	); err != nil {
		return nil, err
	}

	reports := make(map[string]nodeprobe.Report, len(maps.Items))
	for i := range maps.Items {
		report, err := nodeprobe.ReportFromConfigMap(&maps.Items[i])
		if err != nil {
			r.event(ops, corev1.EventTypeWarning, ReportUnreadable, err.Error())
			continue
		}
		if !slices.Contains(ops.Status.Workers, report.Node) {
			// A report for a worker this run is not about, which is what a
			// reused run name produces. It is not this run's evidence.
			continue
		}
		reports[report.Node] = report
	}
	return reports, nil
}

// abort stops a run at its next step.
//
// Nothing in the cluster has to be unwound beyond the Jobs it started: a run
// creates one document and creates it last. What an abort cannot take back is
// on the workers, where a probe that already ran has handed idle controllers
// back to the kernel, and the message says so rather than promising a machine
// untouched.
func (r *OperatorOpsReconciler) abort(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) (ctrl.Result, error) {
	now := metav1.Now()
	ops.Status.Phase = simplyblockv1alpha2.OperatorOpsPhaseAborted
	ops.Status.CompletedAt = &now
	ops.Status.Step.Deadline = nil
	ops.Status.Message = "aborted; nothing was created to undo, and a worker whose " +
		"probe already ran keeps the NVMe controllers it handed back to the kernel"
	r.event(ops, corev1.EventTypeNormal, OperationAborted, ops.Status.Message)
	observeRun(ops, ops.Status.Phase)
	return ctrl.Result{}, r.status(ctx, ops)
}

// finalize lets a deleted run go once it is terminal, and aborts it first when
// it is not.
//
// The Jobs and the reports are collected by the garbage collector, because both
// carry an owner reference to the run. What the finalizer is for is the window
// in between: a delete arriving mid-Probing would otherwise leave the Jobs
// running with nothing recording what they found.
func (r *OperatorOpsReconciler) finalize(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) (ctrl.Result, error) {
	terminal := ops.Status.Phase == simplyblockv1alpha2.OperatorOpsPhaseSucceeded ||
		ops.Status.Phase == simplyblockv1alpha2.OperatorOpsPhaseFailed ||
		ops.Status.Phase == simplyblockv1alpha2.OperatorOpsPhaseAborted

	if !terminal && ops.Status.Phase != "" {
		if _, err := r.abort(ctx, ops); err != nil {
			return ctrl.Result{}, err
		}
	}

	base := client.MergeFromWithOptions(ops.DeepCopy(), client.MergeFromWithOptimisticLock{})
	ops.Finalizers = slices.DeleteFunc(ops.Finalizers, func(f string) bool {
		return f == operatorOpsFinalizer
	})
	return ctrl.Result{}, r.Patch(ctx, ops, base)
}

// fail ends a run with a reason.
func (r *OperatorOpsReconciler) fail(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
	reason string,
) (ctrl.Result, error) {
	now := metav1.Now()
	ops.Status.Phase = simplyblockv1alpha2.OperatorOpsPhaseFailed
	ops.Status.CompletedAt = &now
	ops.Status.Step.Deadline = nil
	ops.Status.Message = reason
	r.event(ops, corev1.EventTypeWarning, OperationFailed, reason)
	observeRun(ops, ops.Status.Phase)
	return ctrl.Result{}, r.status(ctx, ops)
}

// status writes the run's status, stamping the generation it was computed from
// so that a stale status can be told from a current one.
// status persists what the step concluded, retrying a write that lost a race.
//
// A step does its work and then records it, so a recording that fails leaves the
// step not having happened as far as the next pass is concerned — and the next
// pass does the work again. Writing's work is creating a document and telling a
// reviewer about it. The document survives being created twice, because the
// create is idempotent by name and says so; the events do not, and a run that
// wrote one document reported writing it twice and reported finding it already
// there, which describes to a reviewer a race that nobody had.
//
// So the write is a patch against a fresh read rather than an update of the
// object the reconcile started from, and a conflict is retried here rather than
// paid for by the step. It is the same shape the deployment config's own status
// write uses, for the same reason.
func (r *OperatorOpsReconciler) status(
	ctx context.Context,
	ops *simplyblockv1alpha2.OperatorOps,
) error {
	ops.Status.ObservedGeneration = ops.Generation
	desired := *ops.Status.DeepCopy()

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh simplyblockv1alpha2.OperatorOps
		if err := r.Get(ctx, client.ObjectKeyFromObject(ops), &fresh); err != nil {
			return err
		}

		patch := client.MergeFromWithOptions(fresh.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		fresh.Status = desired
		fresh.Status.ObservedGeneration = fresh.Generation
		if err := r.Status().Patch(ctx, &fresh, patch); err != nil {
			return err
		}

		// The caller goes on using its own object, so it has to carry the
		// version the patch produced or its next write conflicts with itself.
		ops.Status = fresh.Status
		ops.ResourceVersion = fresh.ResourceVersion
		return nil
	})
	if err != nil {
		return fmt.Errorf("record the run's status: %w", err)
	}
	return nil
}

// event records one, when there is a recorder to record it with.
//
// The action is the step the run is on, so that a reader scanning a run's
// events sees which of the three produced each one.
func (r *OperatorOpsReconciler) event(
	ops *simplyblockv1alpha2.OperatorOps,
	eventType, reason, message string,
) {
	if r.Recorder == nil {
		return
	}
	action := ops.Status.Step.State
	if action == "" {
		action = string(ops.Spec.Action)
	}
	r.Recorder.Eventf(ops, nil, eventType, reason, action, "%s", boundEventMessage(message))
}

// workerRules is what decides which machines a discovery run inspects.
type workerRules struct {
	// useControlPlane reports whether the run includes control-plane nodes.
	useControlPlane bool

	// tolerations are the run's own, spec.discover.tolerations.
	tolerations []corev1.Toleration

	// controlPlaneTolerations are added to them on a control-plane node. A run
	// that drafts a new cluster tolerates the control-plane taints there, and
	// the draft states the same toleration for the storage nodes. A growth run
	// adds nodes to a cluster whose storage-node DaemonSet tolerates what that
	// cluster states and nothing the draft says, so it tolerates only what the
	// cluster's spec.storageNodes.tolerations does.
	controlPlaneTolerations []corev1.Toleration

	// growthCluster is the cluster a growth run names, which the event of a
	// control-plane node it declines points at.
	growthCluster string
}

// workerRulesFor settles the rules for a run, reading the cluster a growth run
// names. A named cluster that does not exist tolerates nothing: expanding the
// draft refuses it anyway, and a run cannot judge what that cluster would
// tolerate.
func (r *OperatorOpsReconciler) workerRulesFor(
	ctx context.Context, namespace string, spec *simplyblockv1alpha2.DiscoverSpec, useControlPlane bool,
) (workerRules, error) {
	rules := workerRules{
		useControlPlane:         useControlPlane,
		tolerations:             spec.Tolerations,
		controlPlaneTolerations: discoverypkg.ControlPlaneTolerations(),
	}
	if spec.ClusterRef == "" {
		return rules, nil
	}

	rules.growthCluster = spec.ClusterRef
	rules.controlPlaneTolerations = nil
	var cluster simplyblockv1alpha2.StorageCluster
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: spec.ClusterRef}, &cluster)
	switch {
	case apierrors.IsNotFound(err):
		return rules, nil
	case err != nil:
		return rules, fmt.Errorf("read StorageCluster %s: %w", spec.ClusterRef, err)
	}
	if cluster.Spec.StorageNodes != nil {
		rules.controlPlaneTolerations = cluster.Spec.StorageNodes.Tolerations
	}
	return rules, nil
}

// declinedBecause says why a discovery run does not inspect this machine, so
// the event a reviewer reads names the condition rather than only the outcome.
// Empty means the run inspects it.
//
// A cordoned node is excluded, and so is a node carrying a NoSchedule or
// NoExecute taint the run does not tolerate. A probe Job is pinned with
// spec.nodeName and would run on either, but a worker the cluster is not
// scheduling to is not one to hand to a storage cluster. A taint the run
// tolerates is the opposite case: it is how a fleet dedicates machines to
// storage, and the draft carries the same tolerations to the storage nodes.
//
// The role is asked before the taints. A control-plane node usually carries
// the control-plane taint, and naming that taint sent a reviewer to
// spec.discover.tolerations, after which the next run declined the node for
// its role. Including control-plane nodes tolerates that taint on them, so the
// one setting named here resolves both.
func (w workerRules) declinedBecause(node corev1.Node, role discoverypkg.NodeRole) string {
	if node.Spec.Unschedulable {
		return "it is cordoned"
	}
	if !role.HoldsStorageNodes() && !w.useControlPlane {
		return fmt.Sprintf("it is %s; set spec.discover.enableControlPlaneNodes to include it",
			role.Describe())
	}
	tolerations := w.tolerations
	if role == discoverypkg.NodeRoleControlPlane {
		tolerations = append(slices.Clone(tolerations), w.controlPlaneTolerations...)
	}
	taint := untoleratedTaint(node, tolerations)
	switch {
	case taint == nil:
		return ""
	case taint.Key == simplyblockv1alpha2.TaintOutOfService:
		// Set by an administrator or a fence remediation for a node that is
		// shut down, and it stays until somebody removes it.
		return fmt.Sprintf("it carries the taint %s=%s:%s, which marks a node that is shut down or "+
			"fenced; it is inspected by a run started after the taint is removed",
			taint.Key, taint.Value, taint.Effect)
	case isConditionTaint(*taint):
		// Tolerating it would copy a toleration for a passing condition onto
		// every storage node of the draft, and a probe on a node that is not
		// ready or is short of memory fails or is evicted anyway.
		return fmt.Sprintf("it carries the taint %s=%s:%s, which Kubernetes sets while the node "+
			"reports that condition; run discovery again once it has cleared",
			taint.Key, taint.Value, taint.Effect)
	case w.growthCluster != "" && role == discoverypkg.NodeRoleControlPlane && isControlPlaneTaint(taint):
		return fmt.Sprintf("it carries the taint %s=%s:%s, which the storage nodes of cluster %s do not "+
			"tolerate; add a toleration for it to that cluster's spec.storageNodes.tolerations to include it",
			taint.Key, taint.Value, taint.Effect, w.growthCluster)
	default:
		return fmt.Sprintf("it carries the taint %s=%s:%s, which spec.discover.tolerations does not tolerate",
			taint.Key, taint.Value, taint.Effect)
	}
}

// probeTolerations is what the probe on one worker tolerates: the run's own
// tolerations, and on a control-plane node the control-plane taints as well.
// Inspecting admitted that node only because the run includes control-plane
// nodes and tolerates those taints on them, so a NoExecute one would otherwise
// evict the probe from a node the run chose. No other node is probed while
// carrying such a taint, so the addition changes nothing elsewhere.
func probeTolerations(tolerations []corev1.Toleration, node corev1.Node) []corev1.Toleration {
	if discoverypkg.RoleOf(node) != discoverypkg.NodeRoleControlPlane {
		return tolerations
	}
	return append(slices.Clone(tolerations), discoverypkg.ControlPlaneTolerations()...)
}

// isControlPlaneTaint reports whether the taint is one of those distributions
// put on their control-plane nodes.
func isControlPlaneTaint(taint *corev1.Taint) bool {
	return slices.ContainsFunc(discoverypkg.ControlPlaneTolerations(), func(t corev1.Toleration) bool {
		return t.ToleratesTaint(logr.Discard(), taint, false)
	})
}

// conditionTaintPrefix marks the taints the node lifecycle controller sets
// while a Node reports a condition: not ready, unreachable, under memory, disk,
// or PID pressure, or without its network.
const conditionTaintPrefix = "node.kubernetes.io/"

// isConditionTaint reports whether Kubernetes set the taint for a passing state
// of the node rather than an administrator for a lasting purpose. The cloud
// provider's uninitialized taint is one: it goes once the cloud controller has
// initialized the node. The out-of-service taint shares the prefix and is not:
// it stays until somebody removes it.
func isConditionTaint(taint corev1.Taint) bool {
	if taint.Key == simplyblockv1alpha2.TaintOutOfService {
		return false
	}
	return strings.HasPrefix(taint.Key, conditionTaintPrefix) ||
		taint.Key == "node.cloudprovider.kubernetes.io/uninitialized"
}

// controlPlaneTaintNotes adds to the draft's tolerations the control-plane
// taints of the control-plane nodes it includes that the run's own tolerations
// do not cover, and returns the note saying so.
//
// Inspecting tolerated those taints because the run was told to include
// control-plane nodes. The storage-node DaemonSet the approved draft builds has
// to tolerate them as well, or it schedules nowhere on those nodes and the
// cluster misses the machines the draft promised it.
func controlPlaneTaintNotes(
	cluster *simplyblockv1alpha2.ClusterTemplate, plan *discoverypkg.Plan, nodes []corev1.Node,
) []string {
	drafted := map[string]struct{}{}
	for _, set := range plan.NodeSets {
		for _, group := range set.Groups {
			for _, worker := range group.Workers {
				drafted[worker] = struct{}{}
			}
		}
	}

	var notes []string
	for _, node := range nodes {
		if _, in := drafted[node.Name]; !in || discoverypkg.RoleOf(node) != discoverypkg.NodeRoleControlPlane {
			continue
		}
		for i := range node.Spec.Taints {
			taint := &node.Spec.Taints[i]
			tolerates := func(t corev1.Toleration) bool { return t.ToleratesTaint(logr.Discard(), taint, false) }
			if taint.Effect == corev1.TaintEffectPreferNoSchedule ||
				!slices.ContainsFunc(discoverypkg.ControlPlaneTolerations(), tolerates) ||
				slices.ContainsFunc(cluster.Tolerations, tolerates) {
				continue
			}
			cluster.Tolerations = append(cluster.Tolerations, corev1.Toleration{
				Key: taint.Key, Operator: corev1.TolerationOpExists, Effect: taint.Effect,
			})
			notes = append(notes, fmt.Sprintf(
				"tolerations include %s:%s, because %s is a control-plane node carrying that taint "+
					"and the run was told to include control-plane nodes",
				taint.Key, taint.Effect, node.Name))
		}
	}
	return notes
}

// untoleratedTaint is the node's first NoSchedule or NoExecute taint that none
// of the tolerations tolerates, or nil.
func untoleratedTaint(node corev1.Node, tolerations []corev1.Toleration) *corev1.Taint {
	for i := range node.Spec.Taints {
		taint := &node.Spec.Taints[i]
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		// Nothing here is worth logging, and the Gt and Lt operators are an alpha
		// feature the probe Job does not rely on either.
		tolerates := func(t corev1.Toleration) bool { return t.ToleratesTaint(logr.Discard(), taint, false) }
		if !slices.ContainsFunc(tolerations, tolerates) {
			return taint
		}
	}
	return nil
}

// jobExhausted reports whether a Job has used up its retries.
func jobExhausted(job *batchv1.Job) bool {
	limit := int32(1)
	if job.Spec.BackoffLimit != nil {
		limit = *job.Spec.BackoffLimit
	}
	if job.Status.Failed > limit {
		return true
	}
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue
	})
}

// orUnknown names a distribution for a message, including the one nothing
// concluded.
func orUnknown(distribution string) string {
	if distribution == "" {
		return "Kubernetes"
	}
	return distribution
}

// SetupWithManager registers the reconciler and the objects it owns, so that a
// probe Job finishing wakes the run that created it rather than waiting for the
// next poll.
func (r *OperatorOpsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.OperatorOps{}).
		Owns(&batchv1.Job{}).
		Named("operatorops").
		Complete(r)
}

// refusalPreamble is what every refusal of this kind opens with, and what the
// explanation has to fit inside the event alongside.
const refusalPreamble = "no worker has a device this run would use: "

// maxEventMessage is what the Kubernetes event API takes. A longer message is
// not truncated by the API server, it is refused, and the recorder does not
// retry, so the bound is this side's to keep.
const maxEventMessage = 1024

// boundEventMessage cuts a message to what an event carries.
//
// It is the last guard rather than the design: a message built from a list is
// written to stay within the bound, and this is what keeps the one that was not
// from being dropped in silence. The cut says it happened, because a reader who
// cannot see that the text ends early will read a truncated list as the whole
// list.
func boundEventMessage(message string) string {
	if len(message) <= maxEventMessage {
		return message
	}
	const ellipsis = " […]"
	return message[:maxEventMessage-len(ellipsis)] + ellipsis
}

// namedWorkers keeps the nodes a run named, in the order the API server
// returned them, and announces each name that matched nothing.
//
// The announcement is the point. Being asked to inspect a machine that is not
// there is either a typo or a node that has not joined, and both are worth one
// event: the alternative is a draft short of the machines somebody listed, with
// nothing anywhere saying which or why.
func (r *OperatorOpsReconciler) namedWorkers(
	ops *simplyblockv1alpha2.OperatorOps,
	named []string,
	nodes []corev1.Node,
) []corev1.Node {
	wanted := make(map[string]bool, len(named))
	for _, name := range named {
		wanted[name] = false
	}

	kept := make([]corev1.Node, 0, len(nodes))
	for i := range nodes {
		if _, ok := wanted[nodes[i].Name]; !ok {
			continue
		}
		wanted[nodes[i].Name] = true
		kept = append(kept, nodes[i])
	}

	for _, name := range named {
		if !wanted[name] {
			r.event(ops, corev1.EventTypeWarning, WorkerDeclined,
				fmt.Sprintf("%s is named in spec.discover.workers and there is no node "+
					"by that name", name))
		}
	}
	return kept
}
