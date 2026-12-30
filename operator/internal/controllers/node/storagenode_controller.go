// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The StorageNode reconciler: it owns one backend node's own lifecycle, and
// nothing else. Every imperative operation belongs to StorageNodeOps, and the
// Kubernetes workload the node runs in belongs to the cluster.
//
// Four paths leave this reconcile, and status.uuid is what chooses between them:
// empty means the provisioning machine of §4.2 is running, and non-empty means
// steady-state synchronization against the storage-node stream. Deletion and
// adoption are the other two.
//
// Provisioning is a persisted machine rather than a sequence of nullable fields
// because adding a backend node is not idempotent, and the call adds every socket
// of the worker at once rather than one node. Two StorageNode objects for the same
// worker that both observe an empty status.uuid would add the worker twice. The
// claim is therefore made in Kubernetes before the control plane is touched: the
// transition into Posting is an optimistic-lock patch, which succeeds for exactly
// one reconciler at a given resourceVersion and returns 409 to the rest. That
// replaces both status.postedAt and the List over sibling objects that stood in
// for it.
//
// design-storagenode.md §4 is the specification.

package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/simplyblock/atlas/prometheus"
	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// NodeFinalizer holds the object while its backend node is drained. A node
	// that is online has data on it, and deleting the object must not delete the
	// node underneath without moving that data first (§4.5).
	NodeFinalizer = "storage.simplyblock.io/storagenode-finalizer"

	// nodeRetry is the slow backstop. Steady state arrives on the storage-node
	// stream, so this is what covers a stream nothing has yet noticed is dead,
	// and the interval at which a held provisioning step looks again.
	nodeRetry = 30 * time.Second

	// nodeAdvance is how long a pass that moved the machine forward waits before
	// the next one. The status write this pass made is itself a change the
	// controller watches, so this is the backstop for the event rather than the
	// path the next step normally arrives on.
	nodeAdvance = time.Second

	// clusterRefField indexes nodes by the cluster they belong to, so a cluster
	// event wakes its nodes rather than every node in the deployment.
	clusterRefField = "spec.clusterRef"
)

// StorageNodeReconciler reconciles a StorageNode.
type StorageNodeReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	API      ControlPlane

	// HostCheck asks the CSI node plugins, which run on the host network of
	// their worker, to read a NIC's address and to test a connection to the SPDK
	// listener (design §8.1). Unset, a node on a network waits for it.
	HostCheck HostChecker

	// Nodes is the storage-node stream's cache, which steady state is read from
	// and which adoption matches against. It is optional: a deployment without the
	// control-plane informer falls back to reading the control plane directly.
	Nodes NodeCache

	// Clusters is the cluster stream's cache, read for the cluster-wide state
	// a node's conditions come from: the fence loops keeping its client ports
	// fenced. Optional: without it those conditions are left as they are.
	Clusters ClusterReading

	// Registries are told which Kubernetes object a backend node id belongs to,
	// once this reconcile has resolved one. The control plane knows nothing of
	// object names, so a stream cannot enqueue a reconcile for a node it has never
	// been told about.
	Registries []NodeObjectRegistry

	// DeviceScopes is the device stream's scope set. A device stream is per node
	// rather than per cluster, so a scope is opened when a node resolves its UUID
	// and closed when the node goes: nothing else knows a node exists to stream
	// the devices of.
	DeviceScopes *cpinformer.ScopeSet

	// Capacity is where a node's occupancy is read from. Neither the node list nor
	// the node stream carries how full a node is; the numbers exist only in the
	// metrics the control plane exports (§12).
	Capacity NodeCapacitySource

	// Workload is the storage-plane side: the worker labels, the per-node
	// configuration, and the probe that asks whether a worker's storage-node API
	// answers.
	Workload *Workload
}

// NodeObjectRegistry is told the Kubernetes object behind a backend node id.
type NodeObjectRegistry interface {
	RegisterNode(nodeID string, object types.NamespacedName)
	UnregisterNode(nodeID string)
}

// NodeCapacitySource supplies a node's occupancy, satisfied by atlas-lib's
// prometheus.Provider.
type NodeCapacitySource interface {
	NodeCapacity(ctx context.Context, clusterUUID string) (map[string]prometheus.Capacity, error)
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// SetupWithManager registers the controller.
//
// It watches four things beside its own kind. A StorageCluster event wakes its
// nodes, because the cluster's UUID is what provisioning waits for. A Kubernetes
// Node event is how a cordon is seen, which is what raises a maintenance window
// (§10). A storage-node pod the scheduler refuses, or stops refusing, wakes the
// nodes it can be about, so the refusal is announced when it is made
// (podwatch.go). And the storage-node stream's triggers are how steady state
// arrives at all.
func (r *StorageNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := mgr.GetFieldIndexer().IndexField(context.Background(),
		&simplyblockv1alpha2.StorageNode{}, clusterRefField,
		func(object client.Object) []string {
			node, ok := object.(*simplyblockv1alpha2.StorageNode)
			if !ok {
				return nil
			}
			return []string{node.Spec.ClusterRef}
		})
	if err != nil {
		return fmt.Errorf("index nodes by their cluster: %w", err)
	}

	setup := ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.StorageNode{}).
		Named("storagenode").
		Watches(&simplyblockv1alpha2.StorageCluster{},
			handler.EnqueueRequestsFromMapFunc(r.nodesOf)).
		Watches(&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.nodesOn)).
		Watches(&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.nodesOfPod),
			builder.WithPredicates(refusalChanged()))

	if pushed := r.pushedNodeChanges(); pushed != nil {
		setup = setup.WatchesRawSource(pushed)
	}

	return setup.Complete(r)
}

// pushedNodeChanges is the control-plane stream this controller is woken by, and
// nil for a deployment running without the informer.
//
// A pushed change reconciles the node it named; the events already carry the
// object's own name, so they need no map function.
//
// Without it the subscription is a cache rather than a push. Steady state still
// reads a node's status out of it rather than asking the control plane, so
// nothing looks broken -- and every change still waits out nodeRetry to be
// noticed, which is the whole of what the informer was built to remove. It was
// wired once and went out with the move to v1alpha2 (d3380539), and nothing
// failed to say so.
func (r *StorageNodeReconciler) pushedNodeChanges() source.Source {
	if r.Nodes == nil {
		return nil
	}
	return source.Channel(r.Nodes.Triggers(), &handler.EnqueueRequestForObject{})
}

// nodesOf enqueues every node of a cluster.
func (r *StorageNodeReconciler) nodesOf(
	ctx context.Context, cluster client.Object,
) []reconcile.Request {
	var nodes simplyblockv1alpha2.StorageNodeList
	err := r.List(ctx, &nodes,
		client.InNamespace(cluster.GetNamespace()),
		client.MatchingFields{clusterRefField: cluster.GetName()})
	if err != nil {
		return nil
	}
	return requestsFor(nodes.Items)
}

// nodesOn enqueues every storage node running on one Kubernetes worker, which is
// how a cordon reaches the nodes it is about.
func (r *StorageNodeReconciler) nodesOn(
	ctx context.Context, worker client.Object,
) []reconcile.Request {
	nodes, err := r.nodesOnWorkers(ctx, []string{worker.GetName()})
	if err != nil {
		return nil
	}
	return requestsFor(nodes)
}

// nodesOnWorkers lists the storage nodes that run on any of the workers.
func (r *StorageNodeReconciler) nodesOnWorkers(
	ctx context.Context, workers []string, opts ...client.ListOption,
) ([]simplyblockv1alpha2.StorageNode, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, opts...); err != nil {
		return nil, fmt.Errorf("list the nodes of workers %v: %w", workers, err)
	}
	return slices.DeleteFunc(nodes.Items, func(node simplyblockv1alpha2.StorageNode) bool {
		return !slices.Contains(workers, node.Spec.WorkerNode)
	}), nil
}

// requestsFor asks for a reconcile of each of the nodes.
func requestsFor(nodes []simplyblockv1alpha2.StorageNode) []reconcile.Request {
	requests := make([]reconcile.Request, 0, len(nodes))
	for i := range nodes {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&nodes[i]),
		})
	}
	return requests
}

func (r *StorageNodeReconciler) Reconcile(
	ctx context.Context, req ctrl.Request,
) (ctrl.Result, error) {
	var node simplyblockv1alpha2.StorageNode
	if err := r.Get(ctx, req.NamespacedName, &node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	cluster, err := r.cluster(ctx, &node)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Every control-plane call below authenticates as this node's cluster,
	// using its own recorded secret, rather than as this operator's own
	// Kubernetes identity -- the only way to reach a control plane a
	// different Kubernetes cluster runs (a ControlPlane.spec.source.managed
	// one), since a Kubernetes TokenReview can never cross a cluster
	// boundary. cluster is nil for one the object outlived (§3.4), which
	// leaves ctx unauthenticated the same as before this fix: nothing below
	// reaches the control plane for a node whose cluster is gone.
	if cluster != nil {
		secret, err := clusterSecretByName(ctx, r.Client, cluster.Namespace, cluster.Name)
		ctx = authenticatedContext(ctx, secret, err)
	}

	if !node.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, &node)
	}

	if !controllerutil.ContainsFinalizer(&node, NodeFinalizer) {
		controllerutil.AddFinalizer(&node, NodeFinalizer)
		return ctrl.Result{}, r.Update(ctx, &node)
	}

	// The cluster owns the node, which is what makes a cluster delete cascade to
	// its nodes (§3.1). It is established here rather than by whatever created the
	// object, so a node written by hand joins the spine too.
	if err := r.adopt(ctx, &node, cluster); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.foldAllowList(ctx, &node, cluster); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reportDeprecated(ctx, &node); err != nil {
		return ctrl.Result{}, err
	}

	// A pod the scheduler has refused holds a provisioning node in CheckingHost
	// and takes a running one offline, and neither path can name the cause from
	// what the control plane reports. It is announced before the branch because
	// it is the same answer on both sides of it.
	unread := r.reportPodScheduling(ctx, &node, cluster)

	result, err := r.provisionOrSync(ctx, &node, cluster)
	if unread != nil {
		logf.FromContext(ctx).Error(unread, "a refused pod could not be looked for; trying again",
			"node", node.Name)
		// A node whose provisioning has failed asks for no other pass, and the
		// refusal that woke it does not come twice.
		if err == nil && result.IsZero() {
			result.RequeueAfter = nodeRetry
		}
	}
	return result, err
}

// provisionOrSync runs the path the node's UUID chooses.
func (r *StorageNodeReconciler) provisionOrSync(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (ctrl.Result, error) {
	if node.Status.UUID == "" {
		return r.provision(ctx, node, cluster)
	}

	// A cordoned worker takes its storage-node pod with it, so the node is taken
	// down deliberately rather than killed underneath a running SPDK process. The
	// window is raised before the status sync, because a node whose host is going
	// away should not first be reported healthy.
	if raised, err := r.raiseMaintenance(ctx, node); err != nil || raised {
		return ctrl.Result{RequeueAfter: nodeAdvance}, err
	}

	return r.syncStatus(ctx, node, cluster)
}

// cluster resolves the node's parent. A node whose cluster does not exist is held
// rather than failed: admission refuses such a node on create (§3.4), so one seen
// here is a cluster deleted out from under a node that outlived it.
func (r *StorageNodeReconciler) cluster(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (*simplyblockv1alpha2.StorageCluster, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := types.NamespacedName{Name: node.Spec.ClusterRef, Namespace: node.Namespace}
	if err := r.Get(ctx, key, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &cluster, nil
}

// adopt establishes the cluster as the node's controller owner, which is both the
// ownership spine and what the conversion reads spec.clusterRef back from.
func (r *StorageNodeReconciler) adopt(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) error {
	if cluster == nil || metav1.IsControlledBy(node, cluster) {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	if err := controllerutil.SetControllerReference(cluster, node, r.Scheme); err != nil {
		return fmt.Errorf("own node %s by cluster %s: %w", node.Name, cluster.Name, err)
	}
	return r.Patch(ctx, node, patch)
}

// provision runs the machine of §4.2 forward by at most one step.
func (r *StorageNodeReconciler) provision(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (ctrl.Result, error) {
	if cluster == nil || cluster.Status.UUID == "" {
		r.emit(node, corev1.EventTypeNormal, ClusterNotReady,
			"The cluster has no UUID yet, so there is nothing to add this node to")
		return ctrl.Result{RequeueAfter: nodeRetry}, r.hold(ctx, node,
			"waiting for the cluster to be created in the control plane")
	}

	machine, err := statemachine.NewFromSnapshot(ctx, provisioningGraph(),
		statemachine.FromKube[nodeStep](node.Status.Step))
	if err != nil {
		// An unrecognized step is a downgrade, a hand-edited object, or a rename
		// that shipped without a conversion, and none of them resolve by
		// reconciling again.
		return ctrl.Result{}, r.fail(ctx, node, HostUnreachable,
			fmt.Sprintf("provisioning cannot be resumed: %v", err))
	}
	defer machine.Close()

	if node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseFailed && !machine.TimeoutReached() {
		return r.recoverNode(ctx, node)
	}

	// A machine is born already in its initial state, so that state's entry hook
	// never runs and no deadline is set for it. Setting one on the first pass is
	// what stops the first step being the one step that cannot time out.
	if node.Status.Step.State == "" {
		deadline := metav1.NewTime(time.Now().Add(checkingHostDeadline))
		return ctrl.Result{RequeueAfter: nodeAdvance},
			r.recordStep(ctx, node, machine.CurrentState(), &deadline)
	}

	current := machine.CurrentState()

	// A worker that is not there is checked before the deadline, because a step
	// waiting on it cannot make progress and spending its budget on a machine
	// that is rebooting would fail the node for the reboot.
	//
	// Only the two steps that have claimed the worker divert. The claim is what
	// AwaitingWorker has to carry: it counts as claimed (claimedWorker), so the
	// cluster's node-add cap keeps holding while the machine is away and no
	// second worker is handed a configuration change on top of a reboot already
	// running. A step that had not claimed anything cannot be held the same way,
	// because the node would count as claimed with no add behind it. Those steps
	// wait where they are instead: AwaitingSlot declines to take a slot while the
	// worker is away, and the host check simply does not answer.
	if current == stepPosting || current == stepResolving {
		away, reason, err := r.workerAway(ctx, node.Spec.WorkerNode)
		if err != nil {
			return ctrl.Result{RequeueAfter: nodeRetry}, err
		}
		if away {
			r.emit(node, corev1.EventTypeWarning, WorkerAway, fmt.Sprintf(
				"Worker %s %s, so %s is held until it is back", node.Spec.WorkerNode, reason, current))
			if err := machine.TransitionTo(ctx, stepAwaitingWorker); err != nil {
				return ctrl.Result{}, fmt.Errorf("enter step %s: %w", stepAwaitingWorker, err)
			}
			snapshot := statemachine.ToKube(machine.Snapshot())
			return ctrl.Result{RequeueAfter: nodeRetry},
				r.recordStep(ctx, node, stepAwaitingWorker, snapshot.Deadline)
		}
	}

	if machine.TimeoutReached() {
		return ctrl.Result{}, r.fail(ctx, node, HostUnreachable,
			fmt.Sprintf("step %s outlived its deadline", current))
	}

	next, done, err := r.performNodeStep(ctx, node, cluster, current)
	if err != nil {
		var failed *failedStepError
		if errors.As(err, &failed) {
			return ctrl.Result{}, r.fail(ctx, node, NodeAddGaveUp, failed.message)
		}
		var blocked *blockedStepError
		if errors.As(err, &blocked) {
			r.emit(node, corev1.EventTypeWarning, blocked.reason, blocked.message)
			return ctrl.Result{RequeueAfter: nodeRetry}, r.hold(ctx, node, blocked.message)
		}
		logf.FromContext(ctx).Error(err, "the provisioning step could not be advanced",
			"node", node.Name, "step", current)
		return ctrl.Result{RequeueAfter: nodeRetry}, r.hold(ctx, node, err.Error())
	}
	if !done {
		return ctrl.Result{RequeueAfter: nodeRetry}, r.hold(ctx, node,
			fmt.Sprintf("waiting on %s", current))
	}

	if next == current {
		// Resolving and Adopting both end with a UUID on the object, which the
		// step that reached them has already written, and both report themselves
		// as their own successor. The next pass is steady state.
		//
		// The test is the step rather than machine.IsTerminal, which answers
		// whether the graph gives the state an exit: Resolving has one now, to
		// the step that holds while the worker is away, and a finished Resolving
		// is still the end of the path.
		//
		// The slot is not given back here. Reaching this step means the node has
		// a UUID, and a UUID is the start of the add rather than the end of it:
		// the control plane writes the node object when add_node begins, with
		// status in_creation, and finishes minutes later. Steady state releases
		// it once the control plane says the creation is done.
		return ctrl.Result{RequeueAfter: nodeAdvance}, nil
	}

	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	snapshot := statemachine.ToKube(machine.Snapshot())
	return ctrl.Result{RequeueAfter: nodeAdvance},
		r.recordStep(ctx, node, next, snapshot.Deadline)
}

// performNodeStep runs one step and reports the step that follows it and whether
// this one has finished.
//
// The next step is returned rather than read off the graph's single edge, because
// two of the six branch: CheckingHost and CheckingConfig both divert to Adopting,
// and AwaitingSlot skips Posting when a sibling socket has already claimed the
// worker.
func (r *StorageNodeReconciler) performNodeStep(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
	current nodeStep,
) (nodeStep, bool, error) {
	switch current {
	case stepCheckingHost:
		return r.checkHost(ctx, node, cluster)
	case stepCheckingConfig:
		return r.checkConfig(ctx, node, cluster)
	case stepAwaitingSlot:
		return r.awaitSlot(ctx, node, cluster)
	case stepCheckingNetwork:
		return r.checkNetwork(ctx, node, cluster)
	case stepPosting:
		return stepResolving, true, r.postNode(ctx, node, cluster)
	case stepResolving:
		return r.resolve(ctx, node, cluster)
	case stepAwaitingWorker:
		return r.awaitWorker(ctx, node)
	case stepAdopting:
		done, err := r.resolveUUID(ctx, node, cluster)
		return stepAdopting, done, err
	default:
		return current, false, fmt.Errorf("step %s belongs to no provisioning path", current)
	}
}

// awaitWorker holds while the worker is away and starts the path again when it
// is back.
//
// It returns to CheckingHost rather than to the step it was diverted from,
// because what a reboot interrupts is not resumable in the middle: a Posting
// resumed after the fact would ask for a second node, and the add it was waiting
// on may well have landed. CheckingHost is where a backend node that already
// exists is found, and its Adopting edge is what takes the node over instead of
// adding it twice.
func (r *StorageNodeReconciler) awaitWorker(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (nodeStep, bool, error) {
	away, reason, err := r.workerAway(ctx, node.Spec.WorkerNode)
	if err != nil {
		return stepAwaitingWorker, false, err
	}
	if away {
		return stepAwaitingWorker, false, blockedf(WorkerAway,
			"worker %s %s", node.Spec.WorkerNode, reason)
	}
	r.emit(node, corev1.EventTypeNormal, WorkerReturned, fmt.Sprintf(
		"Worker %s is back, and provisioning starts again from the host check",
		node.Spec.WorkerNode))
	return stepCheckingHost, true, nil
}

// workerAway reports whether the machine is unavailable, and says which of the
// two conditions it is so the event names the cause rather than the outcome.
//
// The cordon counts as well as the readiness, because a drain begins with one:
// catching it there is what stops an add being asked for against a machine that
// is about to go down.
//
// A worker the API server does not have is not reported away. It is a different
// condition with its own handling, and answering it here would make every step
// of this path depend on a Node object that a node being torn down no longer
// has.
func (r *StorageNodeReconciler) workerAway(
	ctx context.Context, worker string,
) (bool, string, error) {
	var object corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: worker}, &object); err != nil {
		return false, "", client.IgnoreNotFound(err)
	}
	switch {
	case !workerReady(&object):
		return true, "is not Ready", nil
	case object.Spec.Unschedulable:
		return true, "is cordoned", nil
	default:
		return false, "", nil
	}
}

// checkHost holds until the worker's storage-node API answers, and diverts to
// adoption when this deployment is being taken over wholesale or when a backend
// node is already at the worker's address.
func (r *StorageNodeReconciler) checkHost(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (nodeStep, bool, error) {
	// An upgrade Secret declares that this deployment is being adopted wholesale,
	// which is the migration route off a Helm deployment. It diverts before the
	// host check, because an adopted node is already running and its API answering
	// is not this operator's precondition to establish.
	if r.upgradeAdoption(ctx, node.Namespace, cluster.Name) {
		return stepAdopting, true, nil
	}

	// A backend node already at the worker's address covers a POST whose response
	// was lost after the control plane committed, as well as a node this operator
	// never added.
	if _, found, err := r.matchBackendNode(ctx, node, cluster); err != nil {
		return stepCheckingHost, false, err
	} else if found {
		return stepAdopting, true, nil
	}

	answers, err := r.Workload.HostAnswers(ctx, node.Namespace, node.Spec.ClusterRef, node.Spec.WorkerNode)
	if err != nil {
		return stepCheckingHost, false, err
	}
	if !answers {
		return stepCheckingHost, false, blockedf(HostUnreachable,
			"the storage-node API on worker %s does not answer yet", node.Spec.WorkerNode)
	}
	return stepCheckingConfig, true, nil
}

// checkConfig is a gate rather than a validation. A cluster with
// enableFailureDomains set requires every node to declare a fault group, and a
// node that does not is held rather than rejected: the value can arrive later, and
// holding is what makes filling it in sufficient (§4.2).
func (r *StorageNodeReconciler) checkConfig(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (nodeStep, bool, error) {
	if _, found, err := r.matchBackendNode(ctx, node, cluster); err != nil {
		return stepCheckingConfig, false, err
	} else if found {
		return stepAdopting, true, nil
	}

	if ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) &&
		node.Spec.Config.FailureDomain == "" {
		return stepCheckingConfig, false, blockedf(FailureDomainMissing,
			"cluster %s requires a fault group and this node declares none; "+
				"set spec.config.failureDomain", cluster.Name)
	}
	if declaresDefinitions(networkOf(cluster)) {
		return stepCheckingNetwork, true, nil
	}
	return stepAwaitingSlot, true, nil
}

// awaitSlot is where two independent serialization rules live, and the last place
// a node that needs no add at all is recognized.
//
// nodeProvisioningBudget caps how many workers may be in flight at once, counted by
// distinct worker rather than by object so that a two-socket host consumes one
// slot. Workers hosting a FoundationDB pod are always sequential regardless of
// that cap, because a node add reboots the host and two simultaneous FoundationDB
// reboots reduce the control plane's own fault tolerance. Both are predicates over
// the current state of the cluster's other nodes, so the step re-evaluates them on
// every pass and holds rather than failing.
//
// The sibling check is the third thing here and it is not a serialization rule: a
// second socket of a worker whose add another object has taken the slot for must
// not post again, and enters Resolving directly.
func (r *StorageNodeReconciler) awaitSlot(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (nodeStep, bool, error) {
	// A backend node the worker already has is the answer to the question this
	// queue exists to ask, so it is asked before the queue rather than only in
	// front of it. The two gates before this one check the same thing and a node
	// passes them once: one that reached the queue before its backend node
	// existed — a previous operator's add, a POST whose response was lost after
	// the control plane committed, a rebuilt object — would otherwise wait for a
	// slot it has no use for, and hold the cap against the rest of the fleet
	// while it did.
	//
	// It is checked before the worker is, for the reason CheckingHost checks it
	// first: an adopted node is already running, and the machine being reachable
	// is not this operator's precondition to establish.
	if _, found, err := r.matchBackendNode(ctx, node, cluster); err != nil {
		return stepAwaitingSlot, false, err
	} else if found {
		return stepAdopting, true, nil
	}

	siblings, err := r.clusterNodeObjects(ctx, node)
	if err != nil {
		return stepAwaitingSlot, false, err
	}
	adding := addInFlight(cluster)
	waitsFor, filled := addWaitsFor(node, siblings, adding)
	if filled {
		return stepAwaitingSlot, false, r.slotFilled(ctx, node, cluster, waitsFor)
	}

	// Adding a node of a multi-attach cluster creates its LUN on the cluster's
	// storage array, so the add waits for the array's registration, and holds
	// no slot meanwhile.
	if !cluster.ArrayReady() {
		reason := "it is not registered yet"
		if st := cluster.Status.Array; st != nil && st.Message != "" {
			reason = st.Message
		}
		return stepAwaitingSlot, false, blockedf(AwaitingArray,
			"waiting for the cluster's storage array, where this node's LUN is created: %s", reason)
	}

	// A slot taken for a machine that is not there is an add posted against a
	// worker that cannot answer it. The wait costs nothing, because the slot is
	// still free when the machine comes back, and taking it would put a second
	// worker's configuration change alongside a reboot already under way.
	away, reason, err := r.workerAway(ctx, node.Spec.WorkerNode)
	if err != nil {
		return stepAwaitingSlot, false, err
	}
	if away {
		return stepAwaitingSlot, false, blockedf(WorkerAway,
			"worker %s %s, so no node-add slot is taken for it", node.Spec.WorkerNode, reason)
	}

	limit := int32(1)
	if spec := cluster.Spec.StorageNodes; spec != nil && spec.NodeProvisioningBudget != nil {
		limit = *spec.NodeProvisioningBudget
	}

	// Who is in flight is read from the cluster's own record rather than counted
	// off the siblings, because the siblings are read from a cache and the record
	// is read from the object this node is about to patch. A cache that has just
	// been filled holds some of the nodes and a cap counted from it is a cap each
	// node applies to a different cluster.
	held, err := r.heldSlots(ctx, cluster)
	if err != nil {
		return stepAwaitingSlot, false, err
	}

	// A slot held for this worker settles this node's answer, whichever object
	// took it. Its own slot means it may post, and a slot its other socket took
	// means the add has been asked for and this object resolves against it
	// instead of asking again.
	//
	// The record is asked and not the sibling's step, because a node that has
	// taken a slot is still recorded at AwaitingSlot until its transition is
	// written, and because a sibling that has its backend node is no add under
	// way: a node that replaces a removed one beside a socket that still runs is
	// owed an add of its own, and it queues for a slot like any other.
	if holder := slotHolderOn(held, node.Spec.WorkerNode); holder != "" {
		if holder == node.Name {
			return stepPosting, true, nil
		}
		return stepResolving, true, nil
	}

	// The node is out of the queue while it waits for the add in flight, so its
	// time in the queue does not run.
	if waitsFor != "" {
		if err := r.moveDeadline(ctx, node, stepAwaitingSlot, awaitingSlotDeadline); err != nil {
			return stepAwaitingSlot, false, err
		}
		return stepAwaitingSlot, false, blockedf(AwaitingSlot,
			"worker %s already has node %s, and the node add in flight may be the one creating this node",
			node.Spec.WorkerNode, waitsFor)
	}

	if int32(len(held)) >= limit {
		return stepAwaitingSlot, false, blockedf(AwaitingSlot,
			"waiting for a node-add slot, %d of %d in flight: %s",
			len(held), limit, describeSlots(held))
	}
	available := limit - int32(len(held))

	// Which of the waiting workers should try for the free slots is decided from
	// the set that is waiting, and it is a tie-break rather than the cap.
	//
	// It settles who goes first among nodes that can see each other, so a node
	// told to wait is not overtaken by one told to wait beside it, and it needs
	// nobody to have written anything: two nodes reading one set reach one
	// answer. What it cannot do is hold the cap, because nodes reading a cold
	// cache read different sets and each is alone in its own. The patch below is
	// what holds the cap.
	holders := slotHolders(held)
	contenders := waitingWorkers(node, siblings, holders, adding)
	contenders = rankContenders(contenders, cluster, slices.Concat(siblings, []simplyblockv1alpha2.StorageNode{*node}), holders)

	if rank := slices.Index(contenders, node.Spec.WorkerNode); int32(rank) >= available {
		return stepAwaitingSlot, false, blockedf(AwaitingSlot,
			"waiting for a node-add slot, %d of %d in flight and %d worker(s) ahead",
			len(held), limit, rank)
	}

	// A FoundationDB worker waits for every other FoundationDB worker, whatever
	// the cap says.
	if r.hostsFoundationDB(ctx, node.Namespace, node.Spec.WorkerNode) {
		for _, worker := range holders {
			if r.hostsFoundationDB(ctx, node.Namespace, worker) {
				return stepAwaitingSlot, false, blockedf(AwaitingSlot,
					"worker %s hosts FoundationDB and worker %s is already being added",
					node.Spec.WorkerNode, worker)
			}
		}
	}

	took, err := r.takeSlot(ctx, node, cluster, held, limit)
	if err != nil {
		return stepAwaitingSlot, false, err
	}
	if !took {
		return stepAwaitingSlot, false, blockedf(AwaitingSlot,
			"another node took the last free node-add slot first")
	}
	return stepPosting, true, nil
}

// waitingWorkers is the worker of a node and those of the siblings that compete
// with it for the free node-add slots. holders are the workers that hold one.
func waitingWorkers(
	node *simplyblockv1alpha2.StorageNode, siblings []simplyblockv1alpha2.StorageNode, holders []string, adding bool,
) []string {
	contenders := []string{node.Spec.WorkerNode}
	for i := range siblings {
		sibling := &siblings[i]
		if sibling.Spec.WorkerNode == node.Spec.WorkerNode || claimedWorker(sibling) {
			continue
		}
		if nodeStep(sibling.Status.Step.State) != stepAwaitingSlot {
			// Not waiting for a slot yet, so not competing for this one.
			continue
		}
		if other, _ := addWaitsFor(sibling, siblings, adding); other != "" ||
			sibling.Status.Phase == simplyblockv1alpha2.StorageNodePhaseFailed {
			// It takes no slot, so it would leave the one it was ranked first
			// for unused.
			continue
		}
		if slices.Contains(holders, sibling.Spec.WorkerNode) {
			// Already holding one, and the free slots are counted net of it, so
			// ranking against it would charge this node for the same add twice.
			// A worker is still at this step for the pass between taking its slot
			// and the transition out being written.
			continue
		}
		contenders = append(contenders, sibling.Spec.WorkerNode)
	}
	return contenders
}

// addWaitsFor names the node of the same worker that a node waits for before it
// starts an add or asks for one again, or is empty when it waits for none.
//
// filled says that the other object's backend node is in this node's slot, as
// when this object is written by hand while that node is being removed. There is
// nothing to add until it has left.
//
// Otherwise, the wait is for the add in flight (adding). The slot is given back
// when the first node of an add is through, and the same add can still be
// creating the worker's next node. The tasks do not say which worker they are
// for, so any add in flight is waited for before a second one is asked for
// beside the first.
func addWaitsFor(
	node *simplyblockv1alpha2.StorageNode, siblings []simplyblockv1alpha2.StorageNode, adding bool,
) (other string, filled bool) {
	for i := range siblings {
		sibling := &siblings[i]
		if sibling.Name == node.Name || sibling.Spec.WorkerNode != node.Spec.WorkerNode || !claimedWorker(sibling) {
			continue
		}
		if sibling.Status.UUID != "" && slotOf(sibling) == slotOf(node) {
			return sibling.Name, true
		}
		if adding {
			other = sibling.Name
		}
	}
	return other, false
}

// slotFilled is the answer to a node whose slot has the backend node of another
// object. It is always an error.
//
// A node that holds no node-add slot waits for that node to leave. One that holds
// a slot asked for an add, and there is no node left for it to get: it waits while
// that add runs, and fails when it is over, which frees the node-add slot.
func (r *StorageNodeReconciler) slotFilled(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
	other string,
) error {
	if holdsNodeAddSlot(node, cluster) {
		running, err := r.ownAddRuns(ctx, node, cluster)
		if err != nil {
			return err
		}
		if !running {
			return noNodeLeft(node, other)
		}
	}
	return blockedf(AwaitingSlot,
		"node %s still runs in slot %d of worker %s", other, slotOf(node), node.Spec.WorkerNode)
}

// failedStepError is a step that cannot succeed anymore, so the node fails with
// its deadline still running.
type failedStepError struct{ message string }

func (e *failedStepError) Error() string { return e.message }

// noNodeLeft is the failure of a node whose slot another object's node fills.
func noNodeLeft(node *simplyblockv1alpha2.StorageNode, other string) *failedStepError {
	return &failedStepError{message: fmt.Sprintf(
		"slot %d of worker %s has the backend node of %s, so there is none for this object",
		slotOf(node), node.Spec.WorkerNode, other)}
}

// recoverNode takes a node that failed with its deadline still running back to
// Provisioning, once its slot is empty. It does nothing else on that pass: the
// node-add slot of a failed node counts as free, so a node takes one only after
// it is recorded as Provisioning.
func (r *StorageNodeReconciler) recoverNode(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (ctrl.Result, error) {
	siblings, err := r.clusterNodeObjects(ctx, node)
	if err != nil {
		return ctrl.Result{}, err
	}
	if other, filled := addWaitsFor(node, siblings, false); filled {
		return ctrl.Result{}, r.fail(ctx, node, NodeAddGaveUp, noNodeLeft(node, other).message)
	}
	// A slot still on record is one the failure did not get to give back.
	if err := r.releaseSlot(ctx, node); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: nodeAdvance},
		r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
			status.Phase = simplyblockv1alpha2.StorageNodePhaseProvisioning
			status.Message = ""
		})
}

// holdsNodeAddSlot reports whether the cluster records a node-add slot for a node.
func holdsNodeAddSlot(node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster) bool {
	return slices.ContainsFunc(cluster.Status.ProvisioningSlots, func(slot simplyblockv1alpha2.ProvisioningSlot) bool {
		return slot.Node == node.Name
	})
}

// ownAddRuns reports whether the add a node asked for is still running, which the
// control plane says of the task on record. Without one, any add in flight can be
// the node's.
func (r *StorageNodeReconciler) ownAddRuns(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
) (bool, error) {
	if node.Status.NodeAddTaskID == "" {
		return addInFlight(cluster), nil
	}
	task, err := r.API.Task(ctx, cluster.Status.UUID, node.Status.NodeAddTaskID)
	return task.Status != utils.TaskStateDone, err
}

// claimedWorker reports whether an object has claimed its worker, which is the
// transition into Posting or anything past it.
func claimedWorker(node *simplyblockv1alpha2.StorageNode) bool {
	// A removed node keeps its UUID and claims nothing: its worker is free for
	// the node that replaces it, which has its own add to post.
	if !node.HoldsWorker() {
		return false
	}
	switch nodeStep(node.Status.Step.State) {
	case stepPosting, stepResolving, stepAdopting, stepAwaitingWorker:
		// AwaitingWorker is only reachable from Posting and Resolving, so a node
		// in it has claimed its worker and its add is still outstanding. Holding
		// the claim across the wait is what keeps the cluster's node-add cap
		// closed while a machine reboots.
		return true
	default:
		return node.Status.UUID != ""
	}
}

// postNode adds the worker's nodes. The claim was made by the transition into
// this step, so the call is made once and the step that follows polls for the UUID
// it produces.
func (r *StorageNodeReconciler) postNode(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) error {
	params := r.addParams(ctx, node, cluster)
	networks, err := r.networkParams(node, cluster)
	if err != nil {
		return fmt.Errorf("add node %s on worker %s: %w", node.Name, node.Spec.WorkerNode, err)
	}
	params.Networks = networks
	params.PodNetwork = onPodNetwork(cluster)
	taskID, err := r.API.AddNode(ctx, cluster.Status.UUID, params)
	if err != nil {
		return fmt.Errorf("add node %s on worker %s: %w",
			node.Name, node.Spec.WorkerNode, err)
	}
	return r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		status.NodeAddTaskID = taskID
	})
}

// nodeAddTask is the control plane's own name for the job Posting starts. It is
// the shared spelling because utils.ClusterRebalancing reads the same task type
// off the cluster's mirrored list.
const nodeAddTask = utils.TaskTypeNodeAdd

// resolve waits for the backend node the add was asked to produce, and asks
// again when nothing is still working on producing one.
//
// The add can fail after it has started — a management interface the control
// plane cannot find an address on is the case this was written for — and what it
// leaves behind is a task that finished and no node. Nothing about that is
// visible from the node list, which is empty either way, so a step that only
// matched the list waited out its deadline against an add that had already given
// up. It held the cluster's one node-add slot while it waited, so every other
// node of the cluster waited behind a node that was never coming.
//
// The task window is the evidence. A node_add still in it is an add worth
// waiting for; no node_add in it at all means the add this step is waiting on is
// over, and an add that is over without a node is one to ask for again. The
// window is capped, so a task that has scrolled out of it has finished too.
//
// Asking again is unbounded here and bounded by the step's own deadline, which
// is what makes a permanently failing add fail the node rather than spin on it
// forever.
func (r *StorageNodeReconciler) resolve(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (nodeStep, bool, error) {
	done, err := r.resolveUUID(ctx, node, cluster)
	if err != nil || done {
		return stepResolving, done, err
	}

	// A restarted, suspended add is failing, not slow, and addInFlight still counts
	// it as work. The task is this node's own: the one its add returned.
	if node.Status.NodeAddTaskID != "" {
		task, err := r.API.Task(ctx, cluster.Status.UUID, node.Status.NodeAddTaskID)
		if err != nil {
			return stepResolving, false, err
		}
		if task.Status == taskSuspended && task.Retry > 0 {
			return stepResolving, false, blockedf(NodeAddFailing, "%s", clip(fmt.Sprintf(
				"%s task %s failed: %s", nodeAddTask, node.Status.NodeAddTaskID, task.Result)))
		}
	}

	siblings, err := r.clusterNodeObjects(ctx, node)
	if err != nil {
		return stepResolving, false, err
	}
	if other, filled := addWaitsFor(node, siblings, false); filled {
		if !holdsNodeAddSlot(node, cluster) {
			// The add it waited on was another object's. The queue is where it
			// waits for its slot to be empty.
			return stepAwaitingSlot, true, nil
		}
		return stepResolving, false, r.slotFilled(ctx, node, cluster, other)
	}

	if addInFlight(cluster) {
		return stepResolving, false, nil
	}

	held, err := r.heldSlots(ctx, cluster)
	if err != nil {
		return stepResolving, false, err
	}
	holder := slotHolderOn(held, node.Spec.WorkerNode)
	if holder != "" && holder != node.Name {
		var other simplyblockv1alpha2.StorageNode
		if err := r.Get(ctx, types.NamespacedName{Name: holder, Namespace: node.Namespace}, &other); err != nil {
			return stepResolving, false, fmt.Errorf("read node %s, which holds the slot of worker %s: %w",
				holder, node.Spec.WorkerNode, err)
		}
		if other.Status.UUID == "" {
			// The add this node waits on is the holder's, which asks again if it
			// gave up. This step's deadline is moved while the holder's own step
			// still has time: a node that ran it out while the other one was
			// asking would stay failed after the add went through.
			if until, bounded := other.Status.Step.KubeDeadline(); !bounded || !until.After(time.Now()) {
				return stepResolving, false, nil
			}
			return stepResolving, false, r.moveDeadline(ctx, node, stepResolving, resolvingDeadline)
		}
		// A holder that has its backend node asks for nothing again, and one the
		// control plane left in_creation keeps the slot with no step to bound
		// it. No add is in flight, so this node asks, under the slot that is
		// held for the worker.
	}

	r.emit(node, corev1.EventTypeWarning, NodeAddGaveUp, fmt.Sprintf(
		"the node_add for worker %s finished without producing a node, so it is being asked for again",
		node.Spec.WorkerNode))
	if holder == "" {
		// The add was another node's and left this one out, so this node has
		// taken no slot, and the add it needs now is one more under the cap.
		return stepAwaitingSlot, true, nil
	}
	return stepPosting, true, nil
}

// addInFlight reports whether the control plane is still working on a node_add
// for this cluster.
//
// It does not ask which node the task is for, because the window does not say
// and because the cap is one add at a time: a node_add in flight is this node's
// add or the add of the node holding the slot ahead of it, and waiting is right
// either way.
func addInFlight(cluster *simplyblockv1alpha2.StorageCluster) bool {
	_, inFlight := utils.UnfinishedTask(cluster, nodeAddTask)
	return inFlight
}

// eventNoteLimit is the most bytes an event note takes.
const eventNoteLimit = 1024

// clip cuts s to at most eventNoteLimit bytes without splitting a character,
// and ends it with an ellipsis when it cut.
func clip(s string) string {
	const mark, limit = "…", eventNoteLimit
	if len(s) <= limit {
		return s
	}
	cut := limit - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

// taskSuspended is the control plane's status for a task it has stopped working
// and will pick up again.
const taskSuspended = "suspended"

func (r *StorageNodeReconciler) resolveUUID(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (bool, error) {
	reading, found, err := r.matchBackendNode(ctx, node, cluster)
	if err != nil || !found {
		return false, err
	}

	err = r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		status.UUID = reading.UUID
		applyReading(status, reading)
		status.Phase = phaseOf(reading)
		status.Step = statemachine.KubeSnapshot{}
		status.Message = ""
	})
	if err != nil {
		return false, err
	}

	r.register(node, cluster.Status.UUID, reading.UUID)
	if nodeStep(node.Status.Step.State) == stepAdopting {
		r.emit(node, corev1.EventTypeNormal, NodeAdopted,
			fmt.Sprintf("Backend node %s was adopted rather than added", reading.UUID))
	}
	provisioningDurationSeconds.WithLabelValues(node.Spec.ClusterRef).
		Observe(time.Since(node.CreationTimestamp.Time).Seconds())
	return true, nil
}

// matchBackendNode finds the backend node filling this object's slot among the
// worker's nodes.
//
// A slot is socketPosition × nodesPerSocket + the node's position on its socket,
// where socketPosition indexes the cluster's socketsToUse. The worker's nodes are
// narrowed to the slot's socket by the socket the control plane reports, and
// sorted by RPC port within it, so a node missing on one socket or re-added on a
// lower port never shifts another socket's slots. A control plane that does not
// report the socket leaves the port order of all the worker's nodes as the only
// identity there is.
//
// A node another object already manages is not in that order, and neither is the
// slot of the object that manages it: what is matched is the nodes nobody has
// against the slots that have none. Port order alone gives a replacement the
// node of the worker's other slot, because the removed node has left the order
// and the other one has moved up. A slot whose node was removed and has no
// replacement is not in the order either. A slot no object names is.
func (r *StorageNodeReconciler) matchBackendNode(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (NodeReading, bool, error) {
	worker, err := r.workerIdentity(ctx, node.Spec.WorkerNode)
	if err != nil || (worker.address == "" && worker.systemUUID == "") {
		return NodeReading{}, false, err
	}

	readings, err := r.clusterNodes(ctx, cluster.Status.UUID)
	if err != nil {
		return NodeReading{}, false, err
	}

	var onWorker []NodeReading
	removed := map[string]bool{}
	for _, reading := range readings {
		if reading.UUID != "" && reading.Status == nodeStatusRemoved {
			removed[reading.UUID] = true
		}
		// A removed node stays in the control plane's list, on the worker it
		// ran on. It fills no slot: an object matched to it would be Removed
		// from its first pass and never ask for the node its worker is owed.
		if reading.UUID != "" && reading.Status != nodeStatusRemoved && worker.owns(reading) {
			onWorker = append(onWorker, reading)
		}
	}
	if len(onWorker) == 0 {
		return NodeReading{}, false, nil
	}
	running := map[string]bool{}
	for _, reading := range onWorker {
		running[reading.UUID] = true
	}

	siblings, err := r.clusterNodeObjects(ctx, node)
	if err != nil {
		return NodeReading{}, false, err
	}

	// firstSlot is the slot the order starts at: the first of the node's socket,
	// or the first of the worker where the socket is not reported.
	slot := int(slotOf(node))
	firstSlot := 0
	if socket, index, ok := slotSocket(cluster, slot); ok && reportsSockets(onWorker) {
		onWorker = slices.DeleteFunc(onWorker, func(reading NodeReading) bool {
			return *reading.Socket != socket
		})
		firstSlot = slot - index
	}
	managed, vacated, waiting := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for i := range siblings {
		sibling := &siblings[i]
		if sibling.Name == node.Name {
			continue
		}
		listed := len(onWorker)
		onWorker = slices.DeleteFunc(onWorker, func(reading NodeReading) bool {
			return reading.UUID == sibling.Status.UUID
		})
		here := sibling.Spec.WorkerNode == node.Spec.WorkerNode
		switch at := int(slotOf(sibling)); {
		case len(onWorker) < listed || here && running[sibling.Status.UUID]:
			managed[at] = true
		case !here:
		case !sibling.HoldsWorker() || removed[sibling.Status.UUID]:
			vacated[at] = true
		default:
			waiting[at] = true
		}
	}
	if managed[slot] {
		return NodeReading{}, false, nil
	}
	position := slot - firstSlot
	for lower := firstSlot; lower < slot; lower++ {
		if managed[lower] || vacated[lower] && !waiting[lower] {
			position--
		}
	}
	slices.SortFunc(onWorker, func(a, b NodeReading) int {
		return int(a.RPCPort) - int(b.RPCPort)
	})

	if position >= len(onWorker) {
		// The slot's node is not online yet. The worker's other nodes may be,
		// which is why this is "not found" rather than an error.
		return NodeReading{}, false, nil
	}
	return onWorker[position], true, nil
}

// slotSocket renders a slot as the NUMA socket it runs on and its position among
// that socket's nodes. It reports false when the socket list names something
// that is not a socket number, which leaves the match to port order.
func slotSocket(cluster *simplyblockv1alpha2.StorageCluster, slot int) (int32, int, bool) {
	sockets := []string{"0"}
	perSocket := 1
	if workload := cluster.Spec.StorageNodes; workload != nil {
		if len(workload.SocketsToUse) > 0 {
			sockets = workload.SocketsToUse
		}
		if workload.NodesPerSocket != nil && *workload.NodesPerSocket > 0 {
			perSocket = int(*workload.NodesPerSocket)
		}
	}
	position := slot / perSocket
	if position >= len(sockets) {
		return 0, 0, false
	}
	socket, err := strconv.ParseInt(strings.TrimSpace(sockets[position]), 10, 32)
	if err != nil {
		return 0, 0, false
	}
	return int32(socket), slot % perSocket, true
}

// reportsSockets reports whether every reading carries its socket.
func reportsSockets(readings []NodeReading) bool {
	return !slices.ContainsFunc(readings, func(reading NodeReading) bool {
		return reading.Socket == nil
	})
}

// syncStatus writes what the control plane reports, and returns without patching
// when nothing has moved.
func (r *StorageNodeReconciler) syncStatus(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) (ctrl.Result, error) {
	if cluster == nil {
		return ctrl.Result{RequeueAfter: nodeRetry}, nil
	}

	reading, found, err := r.nodeReading(ctx, cluster.Status.UUID, node.Status.UUID)
	if err != nil {
		return ctrl.Result{RequeueAfter: nodeRetry}, nil
	}
	if !found && node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
		// A removed node whose record is then deleted is still a removed node.
		// Sent back to provisioning it would match whatever runs in its slot
		// now, which is the node that replaced it, and two objects would manage
		// one node.
		//
		// Its status stays what the control plane said last, the UUID included:
		// it is the record of which node this was, and an object without one is
		// an object to provision. Its streams are closed, because there is
		// nothing left to follow, and nothing is asked again, because removed is
		// final on the control plane.
		r.unregister(node)
		return ctrl.Result{}, nil
	}
	if !found {
		// The stored UUID no longer exists. The cluster may have been reset and
		// its nodes recreated, so the object goes back to provisioning rather than
		// reporting a node that is not there.
		forgotten := node.Status.UUID
		if err := r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
			status.UUID = ""
			status.Status = ""
			status.Health = false
			status.Phase = simplyblockv1alpha2.StorageNodePhasePending
			status.Message = "the control plane no longer reports this node"
		}); err != nil {
			return ctrl.Result{}, err
		}
		r.emitStatus(node, corev1.EventTypeWarning, BackendNodeMissing, fmt.Sprintf(
			"control plane cluster %s no longer reports node %s (worker %s); the object goes back to provisioning",
			cluster.Status.UUID, forgotten, node.Spec.WorkerNode))
		return ctrl.Result{RequeueAfter: nodeAdvance}, nil
	}

	r.register(node, cluster.Status.UUID, node.Status.UUID)

	previous, previousStatus := node.Status.Phase, node.Status.Status
	previousEnd := node.Status.LastTermination.DeepCopy()
	sample, sampled := r.capacitySample(ctx, cluster.Status.UUID, node.Status.UUID)

	outOfDate := false
	now := metav1.Now()
	loops := r.fenceLoops(cluster.Status.UUID)
	var fenceChange, coreDumpsChange problems.Change
	err = r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		applyReading(status, reading)
		outOfDate = applyImages(status, node, cluster, reading)
		status.Phase = phaseOf(reading)
		// The write may be retried on a conflict; the last attempt's change is
		// the one written.
		fenceChange = setFenceLoopProblem(status, node.Generation, loops, node.Status.UUID, now.Time)
		coreDumpsChange = setCoreDumpsProblem(status, node.Generation, reading.CoreDumps, now.Time)
		// A node on a network is not online until the CSI node plugins reach its
		// listener: a volume cannot attach to one they cannot reach.
		if status.Phase == simplyblockv1alpha2.StorageNodePhaseOnline && r.networkGateHolds(node, cluster) {
			status.Phase = simplyblockv1alpha2.StorageNodePhaseProvisioning
		}
		if sampled && worthWriting(status.Resources.Capacity, sample) {
			status.Resources.Capacity = &simplyblockv1alpha2.StorageNodeCapacity{
				TotalBytes: ptr.To(sample.Total),
				UsedBytes:  ptr.To(sample.Used),
				SampledAt:  ptr.To(metav1.NewTime(sample.SampledAt)),
			}
		}
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	// Everything the write just changed is announced here, before anything else
	// can fail the pass: the next pass reads the written status as its previous
	// one, finds nothing changed and announces nothing, so an announcement
	// skipped now is lost for good. The network sync below is the likely failure,
	// and it fails when the SPDK pod is gone, the very moment of an Offline or a
	// Failed.
	problems.Announce(r.Recorder, node, fenceChange)
	problems.Announce(r.Recorder, node, coreDumpsChange)
	observeImages(node)
	if outOfDate {
		r.emit(node, corev1.EventTypeNormal, ImageOutOfDate,
			fmt.Sprintf("Node %s runs %s and %s, and its desired images are %s and %s; its next restart moves it",
				node.Status.UUID, node.Status.SpdkImage, node.Status.SpdkProxyImage,
				node.Status.DesiredSpdkImage, node.Status.DesiredSpdkProxyImage))
	}
	r.announcePhase(node, previous, previousStatus, reading)
	r.observePhase(node)
	r.announceCoreAnalysis(node, previousEnd)

	if err := r.syncNetwork(ctx, node, cluster); err != nil {
		return ctrl.Result{RequeueAfter: nodeRetry}, err
	}

	// The node-add slot goes back here rather than when the UUID arrived. This
	// is the first pass on which the control plane has said the creation is
	// done, which is what the cluster's cap is counting: an add reboots its
	// host, and the reboot is not over when the object appears.
	if addFinished(node) {
		if err := r.releaseSlot(ctx, node); err != nil {
			return ctrl.Result{RequeueAfter: nodeRetry}, err
		}
	}
	return ctrl.Result{RequeueAfter: nodeRetry}, nil
}

// applyReading copies what the control plane says into the status, carrying the
// previous capacity forward: it is measured elsewhere and on its own schedule.
func applyReading(status *simplyblockv1alpha2.StorageNodeStatus, reading NodeReading) {
	previous := (*simplyblockv1alpha2.StorageNodeCapacity)(nil)
	if status.Resources != nil {
		previous = status.Resources.Capacity
	}

	status.Status = reading.Status
	status.Health = reading.Health
	status.Hostname = reading.Hostname
	status.Uptime = reading.Uptime
	status.FailureDomain = fmt.Sprintf("%d", reading.FailureDomain)
	status.Resources = &simplyblockv1alpha2.StorageNodeResources{
		CPU:      ptr.To(reading.CPUCount),
		Volumes:  ptr.To(reading.Volumes),
		Capacity: previous,
	}
	if reading.Memory > 0 {
		status.Resources.Memory = fmt.Sprintf("%d", reading.Memory)
	}
	// The device summary is absent until the control plane has reported, which is
	// what tells a node that has not reported from one that genuinely has no
	// devices. The stream carries neither count, so a streamed reading leaves
	// whatever the last listed one said.
	if reading.DevicesCount > 0 || reading.OnlineDevicesCount > 0 {
		status.Resources.Devices = &simplyblockv1alpha2.StorageNodeDevices{
			Online: reading.OnlineDevicesCount,
			Total:  reading.DevicesCount,
		}
	}
	status.Ports = portsFrom(status.Ports, reading)
	setLastTermination(status, reading.LastSpdkTermination)
}

// portsFrom is what the node listens on, with a reading that states nothing
// leaving what was already recorded.
//
// A port moves: the control plane assigns it when the node starts, so a restart
// can hand back a different one and the status has to follow. What it is not is
// a value a reading may take away. Zero is not a port, so a reading carrying one
// is a reading that did not say rather than a node that stopped listening, and
// writing it over a good port takes away the address the latency probe dials and
// the one the SPDK proxy's endpoints are built from. The device counts above
// carry forward for the same reason.
func portsFrom(
	previous *simplyblockv1alpha2.StorageNodePorts, reading NodeReading,
) *simplyblockv1alpha2.StorageNodePorts {
	ports := &simplyblockv1alpha2.StorageNodePorts{
		Management: reading.ManagementIP,
		NvmeOf:     ptr.To(reading.NVMeOFPort),
		Lvol:       ptr.To(reading.LvolPort),
		Rpc:        ptr.To(reading.RPCPort),
	}
	if previous == nil {
		return ports
	}
	if ports.Management == "" {
		ports.Management = previous.Management
	}
	ports.NvmeOf = keptPort(reading.NVMeOFPort, previous.NvmeOf)
	ports.Lvol = keptPort(reading.LvolPort, previous.Lvol)
	ports.Rpc = keptPort(reading.RPCPort, previous.Rpc)
	return ports
}

// keptPort is the reported port, or the recorded one where the reading carries
// none.
func keptPort(reported int32, previous *int32) *int32 {
	if reported != 0 {
		return ptr.To(reported)
	}
	return previous
}

// announcePhase records the node's phase changing, once: a Warning when the
// node now carries less than before, a Normal when it is back or moving on
// as planned. Each names the node, its worker and what the control plane
// reports, in its own spelling, and where the node was.
func (r *StorageNodeReconciler) announcePhase(
	node *simplyblockv1alpha2.StorageNode, previous simplyblockv1alpha2.StorageNodePhase, previousStatus string,
	reading NodeReading,
) {
	current := node.Status.Phase
	if current == previous {
		return
	}
	subject := fmt.Sprintf("node %s on worker %s", node.Status.UUID, node.Spec.WorkerNode)
	was := previous
	if was == "" {
		was = "new"
	}
	switch current {
	case simplyblockv1alpha2.StorageNodePhaseOnline:
		switch previous {
		case simplyblockv1alpha2.StorageNodePhaseDegraded, simplyblockv1alpha2.StorageNodePhaseOffline,
			simplyblockv1alpha2.StorageNodePhaseFailed:
			r.emitStatus(node, corev1.EventTypeNormal, NodeOnline,
				fmt.Sprintf("%s is online again (was %s)", subject, was))
		case simplyblockv1alpha2.StorageNodePhaseProvisioning:
			// A restart passes through Provisioning, not Offline; what the
			// control plane said last tells it from a node's first start.
			if previousStatus == nodeStatusInRestart {
				r.emitStatus(node, corev1.EventTypeNormal, NodeOnline,
					fmt.Sprintf("%s is online again after a restart", subject))
			} else {
				r.emitStatus(node, corev1.EventTypeNormal, NodeOnline,
					fmt.Sprintf("Node %s is online and carrying its share", node.Status.UUID))
			}
		default:
			r.emitStatus(node, corev1.EventTypeNormal, NodeOnline,
				fmt.Sprintf("Node %s is online and carrying its share", node.Status.UUID))
		}
	case simplyblockv1alpha2.StorageNodePhaseDegraded:
		health := reading.Resources()
		r.emitStatus(node, corev1.EventTypeWarning, NodeDegraded, fmt.Sprintf(
			"%s is degraded: %d of %d devices online (control plane status %q, was %s)",
			subject, health.online, health.total, reading.Status, was))
	case simplyblockv1alpha2.StorageNodePhaseOffline:
		r.emitStatus(node, corev1.EventTypeWarning, NodeOffline, fmt.Sprintf(
			"%s is offline: the control plane reports it %q (was %s)", subject, reading.Status, was))
	case simplyblockv1alpha2.StorageNodePhaseFailed:
		r.emitStatus(node, corev1.EventTypeWarning, NodeFailed, fmt.Sprintf(
			"%s has failed: the control plane reports it %q, so it cannot vouch for it (was %s)",
			subject, reading.Status, was))
	case simplyblockv1alpha2.StorageNodePhaseProvisioning:
		// Provisioning is also a node the network gate holds back; only the
		// control plane's restart is news here.
		if reading.Status == nodeStatusInRestart {
			r.emitStatus(node, corev1.EventTypeNormal, NodeRestarting,
				fmt.Sprintf("%s is restarting (was %s)", subject, was))
		}
	case simplyblockv1alpha2.StorageNodePhaseRemoving:
		r.emitStatus(node, corev1.EventTypeNormal, NodeRemoving, fmt.Sprintf(
			"%s is being removed: the control plane reports it %q", subject, reading.Status))
	case simplyblockv1alpha2.StorageNodePhaseRemoved:
		r.emitStatus(node, corev1.EventTypeNormal, NodeRemoved,
			fmt.Sprintf("%s has been removed from the control plane", subject))
	}
}

// phaseOf is the operator's reading of the lifecycle the control plane reports.
//
// The two are deliberately separate: one says how far the operator has got, and
// the other says what the control plane reports, in its own spelling (§3.3).
func phaseOf(reading NodeReading) simplyblockv1alpha2.StorageNodePhase {
	switch reading.Status {
	case nodeStatusOnline, nodeStatusActive:
		if reading.Resources().degraded() {
			return simplyblockv1alpha2.StorageNodePhaseDegraded
		}
		return simplyblockv1alpha2.StorageNodePhaseOnline
	case nodeStatusSuspended, nodeStatusOffline, nodeStatusInShutdown:
		// A shutdown in progress is read as where it is going, the same way a
		// restart in progress is read as Provisioning.
		return simplyblockv1alpha2.StorageNodePhaseOffline
	case nodeStatusInCreation, nodeStatusInRestart:
		return simplyblockv1alpha2.StorageNodePhaseProvisioning
	case nodeStatusPendingRemoval, nodeStatusMigratingDevices,
		nodeStatusMigratingLvols, nodeStatusInRemoval:
		return simplyblockv1alpha2.StorageNodePhaseRemoving
	case nodeStatusRemoved:
		return simplyblockv1alpha2.StorageNodePhaseRemoved
	default:
		// unreachable and timeout, plus anything the control plane adds later. A
		// value this operator does not know is a node it cannot vouch for.
		return simplyblockv1alpha2.StorageNodePhaseFailed
	}
}

// deviceHealth is the node-level half of what StorageDevice reports per device.
type deviceHealth struct{ online, total int32 }

func (d deviceHealth) degraded() bool { return d.total > 0 && d.online < d.total }

// Resources is the device pair a phase is decided from.
func (n NodeReading) Resources() deviceHealth {
	return deviceHealth{online: n.OnlineDevicesCount, total: n.DevicesCount}
}

// capacityWriteThresholdPercent is how much a node's used size has to move before
// the new reading is worth recording: one percent of the node's own total, so a
// larger node tolerates a larger absolute drift.
//
// Some threshold is required rather than merely economical. The reconciler watches
// its own objects, so every status write schedules another reconcile; writing a
// freshly sampled number every time would make the node reconcile itself in a loop
// for as long as any I/O was happening.
const capacityWriteThresholdPercent = 1

// worthWriting reports whether a sample says something the object does not already
// say. A first reading always does; after that the used size has to have moved by
// at least one percent of the total, or the total itself has to have changed,
// which is what a device joining or leaving looks like.
func worthWriting(
	current *simplyblockv1alpha2.StorageNodeCapacity, sample prometheus.Capacity,
) bool {
	if !sample.Sampled() {
		return false // nothing has measured this node; say nothing about it
	}
	if current == nil || current.UsedBytes == nil || current.TotalBytes == nil {
		return true
	}
	if *current.TotalBytes != sample.Total {
		return true
	}
	drift := *current.UsedBytes - sample.Used
	if drift < 0 {
		drift = -drift
	}
	return drift*100 >= sample.Total*capacityWriteThresholdPercent
}

// capacitySample reads one node's occupancy, or reports that there is none.
//
// A failure is not an error the caller has to handle: the rest of the status is
// correct without it, and a node whose capacity is momentarily unknown is worth
// publishing with the figure absent rather than not published at all (§12).
func (r *StorageNodeReconciler) capacitySample(
	ctx context.Context, clusterID, nodeID string,
) (prometheus.Capacity, bool) {
	if r.Capacity == nil || clusterID == "" || nodeID == "" {
		return prometheus.Capacity{}, false
	}
	samples, err := r.Capacity.NodeCapacity(ctx, clusterID)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("no capacity sample for this node",
			"cluster", clusterID, "node", nodeID, "err", err.Error())
		return prometheus.Capacity{}, false
	}
	sample, ok := samples[nodeID]
	return sample, ok
}

// raiseMaintenance keeps the node's maintenance window in step with its worker's
// cordon, and reports whether it changed anything.
//
// The operator raises this and a user does not, which is what §10 means by the
// trigger being the cordon. A user creating one by hand is accepted and behaves
// identically, which is what makes the flow testable without cordoning anything.
func (r *StorageNodeReconciler) raiseMaintenance(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (bool, error) {
	var worker corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: node.Spec.WorkerNode}, &worker); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !worker.Spec.Unschedulable {
		return r.releaseMaintenance(ctx, node)
	}
	return r.ensureOps(ctx, node, simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance,
		node.Name+"-maintenance")
}

// releaseMaintenance answers the cordon being undone, which is the signal that
// the maintenance is over however it went.
//
// Two things happen to the window, depending on how far it got.
//
// One still in Holding has done nothing to the node yet and is waiting for a
// slot, so an uncordon calls it off: the graph marks that step abortable for
// exactly this, and a window left running would hold the node's lock for six
// hours over a cordon that lasted a minute. From ShuttingDown onward the node
// is down and something has to bring it back, so the window runs on and the
// uncordon it is waiting for is the one AwaitingHost reads.
//
// A window that has finished is deleted, and that is not tidiness. The name is
// derived from the node's, so ensureOps finds the terminal record of the last
// maintenance on the next cordon and raises nothing — one window per node for
// the lifetime of the object, with every drain after the first unheld. The
// worker being schedulable again is the boundary the record belongs on.
//
// Regression: 2026-09-29-an-uncordon-does-not-reach-the-window.
func (r *StorageNodeReconciler) releaseMaintenance(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (bool, error) {
	var window simplyblockv1alpha2.StorageNodeOps
	key := types.NamespacedName{Name: node.Name + "-maintenance", Namespace: node.Namespace}
	if err := r.Get(ctx, key, &window); err != nil {
		return false, client.IgnoreNotFound(err)
	}

	if terminalOps(window.Status.Phase) {
		if err := r.Delete(ctx, &window); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return true, nil
	}

	// A window with no step recorded has been raised and not yet admitted, and
	// it is the one most worth calling off: nothing has happened to the node
	// at all. Matching on Holding alone left it running, and it would go on to
	// take the lock and shut a node down on a worker nobody is draining.
	if !callableOff(step(window.Status.Step.State)) || window.Spec.Abort {
		return false, nil
	}
	window.Spec.Abort = true
	if err := r.Update(ctx, &window); err != nil {
		return false, fmt.Errorf("call off the maintenance window on node %s: %w", node.Name, err)
	}
	return true, nil
}

// teardown drains the node before the object goes.
//
// A node with no status.uuid has no backend node behind it, so its finalizer is
// removed immediately. One that has data on it gets a Remove operation, owned by
// the node through a controller reference, and the finalizer is held until the
// node's lock is clear (§4.5).
func (r *StorageNodeReconciler) teardown(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(node, NodeFinalizer) {
		return ctrl.Result{}, nil
	}

	if node.Status.UUID == "" {
		r.unregister(node)
		// A node deleted while its add was outstanding is the one case where
		// nothing is left to release the slot afterward, and a slot no reconcile
		// will ever give back is a cap that never reopens.
		if err := r.releaseSlot(ctx, node); err != nil {
			return ctrl.Result{}, err
		}
		// The object goes: it is no backend node any more (observeNodeInfo).
		observeNodeInfo(node.Spec.ClusterRef, node.Name, "")
		controllerutil.RemoveFinalizer(node, NodeFinalizer)
		return ctrl.Result{}, r.Update(ctx, node)
	}

	// A cluster's finalizer is released only after the control plane deleted
	// the backend cluster with force, which shut down and deleted every node
	// of it. A node whose StorageCluster is gone has no backend node left,
	// and a removal raised against it would wait on a cluster that is not
	// there for as long as the operator ran.
	var cluster simplyblockv1alpha2.StorageCluster
	err := r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: node.Spec.ClusterRef}, &cluster)
	switch {
	case apierrors.IsNotFound(err):
		r.unregister(node)
		// The object goes: it is no backend node any more (observeNodeInfo).
		observeNodeInfo(node.Spec.ClusterRef, node.Name, "")
		controllerutil.RemoveFinalizer(node, NodeFinalizer)
		return ctrl.Result{}, r.Update(ctx, node)
	case err != nil:
		return ctrl.Result{}, err
	}

	if _, err := r.ensureOps(ctx, node,
		simplyblockv1alpha2.StorageNodeOpsActionRemove, node.Name+"-remove"); err != nil {
		return ctrl.Result{}, err
	}

	// The drain reaching a terminal phase says it has stopped, not that the node
	// is gone. Only a removal that succeeded releases the object; one that ended
	// otherwise holds it, because the object is the only handle on a node that may
	// still be running with its data on it.
	//
	// The node's lock is not the signal, and the difference is not cosmetic: a
	// drain that has just been raised holds no lock yet, so a teardown reading the
	// empty field would take "not started" for "finished" and drop the finalizer
	// on the same pass that asked for the drain. The object then goes, and with it
	// the operation it owns, and the backend node is left running with its data on
	// it and nothing in Kubernetes tracking it.
	ops, finished, err := r.drainOutcome(ctx, node)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !finished {
		return ctrl.Result{RequeueAfter: nodeRetry}, nil
	}
	if ops.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
		// The removal ended without the node leaving, so the object stays. The
		// refusal is repeated in the control plane's words on every pass, so it is
		// on the object that is still there.
		r.emit(node, corev1.EventTypeWarning, OperationFailed, ops.Status.Message)
		return ctrl.Result{RequeueAfter: nodeRetry}, nil
	}

	r.unregister(node)
	// The object goes: it is no backend node any more (observeNodeInfo).
	observeNodeInfo(node.Spec.ClusterRef, node.Name, "")
	controllerutil.RemoveFinalizer(node, NodeFinalizer)
	return ctrl.Result{}, r.Update(ctx, node)
}

// drainOutcome reads the removal this node raised for itself and reports whether
// it has reached a terminal phase.
//
// An operation that is not there is a drain that has not started rather than one
// that is over: the pass before this one raises it, and one deleted out of band
// is raised again. Treating a missing record as a finished drain is the same
// mistake as treating an unheld lock as one (§4.5).
func (r *StorageNodeReconciler) drainOutcome(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (*simplyblockv1alpha2.StorageNodeOps, bool, error) {
	var ops simplyblockv1alpha2.StorageNodeOps
	key := types.NamespacedName{Name: node.Name + "-remove", Namespace: node.Namespace}
	if err := r.Get(ctx, key, &ops); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read the removal of node %s: %w", node.Name, err)
	}
	return &ops, terminalOps(ops.Status.Phase), nil
}

// ensureOps raises one operation the entity created for itself, idempotently by
// name, and reports whether it created one.
//
// The entity owns the operation it raised for itself. That is the one direction
// ownership runs between the two categories: an operation never owns its target,
// and one an entity created for itself is a subordinate of it (§4.5).
func (r *StorageNodeReconciler) ensureOps(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	act simplyblockv1alpha2.StorageNodeOpsAction,
	name string,
) (bool, error) {
	var existing simplyblockv1alpha2.StorageNodeOps
	key := types.NamespacedName{Name: name, Namespace: node.Namespace}
	err := r.Get(ctx, key, &existing)
	if err == nil {
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}

	ops := &simplyblockv1alpha2.StorageNodeOps{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: node.Namespace},
		Spec: simplyblockv1alpha2.StorageNodeOpsSpec{
			NodeRef: node.Name,
			Action:  act,
		},
	}
	if err := controllerutil.SetControllerReference(node, ops, r.Scheme); err != nil {
		return false, fmt.Errorf("own the %s operation on node %s: %w", act, node.Name, err)
	}
	if err := r.Create(ctx, ops); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("raise the %s operation on node %s: %w", act, node.Name, err)
	}
	return true, nil
}

// register tells every stream which object a backend node id belongs to, and opens
// the node's device stream.
func (r *StorageNodeReconciler) register(
	node *simplyblockv1alpha2.StorageNode, clusterID, nodeID string,
) {
	if nodeID == "" {
		return
	}
	for _, registry := range r.Registries {
		registry.RegisterNode(nodeID, client.ObjectKeyFromObject(node))
	}
	if r.DeviceScopes != nil && clusterID != "" {
		r.DeviceScopes.Add(cpinformer.Scope{clusterID, nodeID})
	}
}

// unregister closes the node's device stream and stops naming events after it.
//
// The scope goes first: no further device event can arrive once the stream is
// closed, so the name mappings are dropped second and nothing is left naming
// objects after a node on its way out.
//
// It closes by the node's own id rather than by the cluster-and-node key it was
// opened under, because the two happen at different moments with different
// things readable. The open has the node freshly placed in its cluster, so the
// cluster's id is there; the teardown may run with the cluster already gone,
// which is the ordinary case when a cluster is deleted with its nodes. Requiring
// the cluster's id here left the scope in the set, and the stream behind it
// reconnecting against a 404 for the life of the process.
func (r *StorageNodeReconciler) unregister(node *simplyblockv1alpha2.StorageNode) {
	if node.Status.UUID == "" {
		return
	}
	if r.DeviceScopes != nil {
		r.DeviceScopes.RemoveLeaf(node.Status.UUID)
	}
	for _, registry := range r.Registries {
		registry.UnregisterNode(node.Status.UUID)
	}
}

// nodeReading is what the control plane currently says about the node, from the
// stream's cache once it has delivered its snapshot and from the control plane
// until then.
func (r *StorageNodeReconciler) nodeReading(
	ctx context.Context, clusterID, nodeID string,
) (NodeReading, bool, error) {
	if r.Nodes != nil && r.Nodes.Synced(scopeOf(clusterID)) {
		if _, dto, ok := r.Nodes.Lookup(nodeID); ok {
			return readingFromDTO(dto), true, nil
		}
		return NodeReading{}, false, nil
	}
	return r.API.StorageNode(ctx, clusterID, nodeID)
}

// clusterNodes returns every backend node of the cluster, preferring the stream's
// cache once its snapshot has arrived. The gate is the snapshot rather than a
// preference: an empty unsynced cache and a cluster with no nodes look identical,
// and adoption would read the first as the second and keep waiting for a node that
// is already there.
func (r *StorageNodeReconciler) clusterNodes(
	ctx context.Context, clusterID string,
) ([]NodeReading, error) {
	if r.Nodes != nil && r.Nodes.Synced(scopeOf(clusterID)) {
		cached := r.Nodes.List(scopeOf(clusterID))
		out := make([]NodeReading, 0, len(cached))
		for _, dto := range cached {
			out = append(out, readingFromDTO(dto))
		}
		return out, nil
	}
	return r.API.StorageNodes(ctx, clusterID)
}

// clusterNodeObjects are this node's siblings: every StorageNode of the same
// cluster.
func (r *StorageNodeReconciler) clusterNodeObjects(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) ([]simplyblockv1alpha2.StorageNode, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	err := r.List(ctx, &nodes,
		client.InNamespace(node.Namespace),
		client.MatchingFields{clusterRefField: node.Spec.ClusterRef})
	if err != nil {
		return nil, fmt.Errorf("list the cluster's nodes: %w", err)
	}
	return nodes.Items, nil
}

// workerIdentity is what the two sides of a node both know about one machine.
//
// The firmware UUID is the identity: Kubernetes reads it from the host and
// reports it as Node.status.nodeInfo.systemUUID, and the control plane reads it
// from the same place and reports it as a node's system_uuid. Neither invents
// it and no network carries it.
//
// The address is kept for the control plane that reports no UUID. It was the
// only match there was, and it works wherever the storage plane and Kubernetes
// share a network, which is every deployment that has been matched this way so
// far.
type workerIdentity struct {
	address    string
	systemUUID string
}

// owns reports whether a reading is a node of this worker.
//
// The UUID decides it whenever both sides have one, because it is the answer
// that does not depend on which network the reading's address is on. Falling
// back to the address where the reading carries no UUID keeps the older control
// plane working; falling back where it carries a different one would undo the
// whole point, so a UUID that disagrees is a node of another machine.
func (w workerIdentity) owns(reading NodeReading) bool {
	if reading.SystemUUID != "" && w.systemUUID != "" {
		return strings.EqualFold(reading.SystemUUID, w.systemUUID)
	}
	return w.address != "" && reading.ManagementIP == w.address
}

// workerIdentity reads both from the worker's Node object.
func (r *StorageNodeReconciler) workerIdentity(
	ctx context.Context, worker string,
) (workerIdentity, error) {
	var object corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: worker}, &object); err != nil {
		return workerIdentity{}, client.IgnoreNotFound(err)
	}
	identity := workerIdentity{systemUUID: object.Status.NodeInfo.SystemUUID}
	for _, address := range object.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			identity.address = address.Address
			break
		}
	}
	return identity, nil
}

// hostsFoundationDB reports whether a worker runs a FoundationDB pod, which is
// what makes its node add sequential regardless of the parallel-add cap.
func (r *StorageNodeReconciler) hostsFoundationDB(
	ctx context.Context, namespace, worker string,
) bool {
	var pods corev1.PodList
	err := r.List(ctx, &pods,
		client.InNamespace(namespace), client.HasLabels{utils.LabelFDBClusterName})
	if err != nil {
		// An unreadable list is treated as a yes, which serializes rather than
		// parallelizes. The
		// cost of being wrong that way is a slower expansion; the other way it is
		// two simultaneous reboots of the control plane's own store.
		return true
	}
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName == worker {
			return true
		}
	}
	return false
}

// upgradeAdoption reports whether this deployment is being adopted wholesale,
// which is the same signal the cluster's own creation path reads.
func (r *StorageNodeReconciler) upgradeAdoption(
	ctx context.Context, namespace, cluster string,
) bool {
	var secret corev1.Secret
	key := types.NamespacedName{
		Name:      fmt.Sprintf("simplyblock-%s-upgrade", cluster),
		Namespace: namespace,
	}
	return r.Get(ctx, key, &secret) == nil
}

// addParams is what the node-add call carries. The node describes itself, so every
// value but the subsystem cap comes from its own spec.config (§3.1).
func (r *StorageNodeReconciler) addParams(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	cluster *simplyblockv1alpha2.StorageCluster,
) utils.StorageNodeSetAddParams {
	config := node.Spec.Config
	workload := cluster.Spec.StorageNodes
	if workload == nil {
		workload = &simplyblockv1alpha2.StorageNodesSpec{}
	}

	params := utils.StorageNodeSetAddParams{
		NodeAddress:    r.Workload.NodeAddress(ctx, node.Namespace, node.Spec.ClusterRef, node.Spec.WorkerNode),
		InterfaceName:  firstNonEmpty(config.MgmtInterface, workload.MgmtInterface),
		SPDKImage:      config.SpdkImage,
		SPDKProxyImage: config.SpdkProxyImage,
		DataNics:       nicsOf(config.DataInterfaces, workload.DataInterfaces),
		Namespace:      node.Namespace,
		JMPercent:      journalPercent(config.JournalManager),
		Partitions:     partitionsPerDevice(workload, cluster.Spec.DeviceClass),
		HaJMCount:      journalCount(config.JournalManager),
		CRName:         cluster.Name,
		CRNameSpace:    cluster.Namespace,
		CRPlural:       "storageclusters",
		Format4K:       ptr.BoolFromOrFalse(workload.EnableFormat4K),
		// Deprecated, and still sent for the release it is kept.
		SpdkSystemMemory: config.SpdkSystemMemory, //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		Expand:           ptr.BoolFromOrFalse(config.Expand),
	}

	// The control plane's failure domain is an integer, and this API's is a label.
	// The cluster's status.failureDomains translates one into the other. A cluster
	// created without failure domains refuses an add that names one, and a node
	// carries a label there whenever discovery read a zone but left the feature
	// off, so the label is sent only to a cluster that has the feature.
	if !ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) {
		return params
	}
	if index := domainIndex(config.FailureDomain, cluster.Status.FailureDomains); index != nil {
		params.FailureDomain = index
	}
	return params
}

// firstNonEmpty is the node's own NIC name, or the cluster's for a node created
// before NICs were stated per node.
func firstNonEmpty(node, cluster string) string {
	if node != "" {
		return node
	}
	return cluster
}

// nicsOf is the node's own data NICs, or the cluster's for a node that names none.
func nicsOf(node, cluster []string) []string {
	if len(node) > 0 {
		return node
	}
	return cluster
}

// domainIndex is the integer the control plane's own field takes for a
// failure-domain label, and nil for a label it has none for.
//
// The two vocabularies genuinely differ: this API names a fault group after the
// rack, the zone, or the power feed somebody would say out loud, and the control
// plane indexes one. The deployment that introduced a label recorded its index
// in the cluster's status.failureDomains. A label it did not record (a node
// written by hand, or a cluster deployed before the mapping existed) is sent as
// its number when it is one, which is what every label was before, and is
// otherwise left to the control plane to assign — which is why
// status.failureDomain reports what was assigned rather than what was asked for
// (§3.3).
func domainIndex(domain string, mapping []simplyblockv1alpha2.FailureDomainIndex) *int {
	if domain == "" {
		return nil
	}
	for _, entry := range mapping {
		if entry.Name == domain {
			return ptr.To(int(entry.Index))
		}
	}
	index, err := strconv.Atoi(domain)
	if err != nil {
		return nil
	}
	return &index
}

// partitionsPerDevice is how many partitions each device is carved into, which is
// one when the journal has a device of its own and two when it shares.
// partitionsPerDevice translates spec.enableJournalDevice into the count the
// control plane wants: 0 gives a whole device to the journal manager, and 1
// carves a journal partition out of each storage device. Unset is 1, which is
// what the retired spec.partitions field defaulted to.
//
// The numbers are not arbitrary and are not a preference. The backend compares
// what a device already carries against 1 + this count and repartitions when
// they differ, and it cannot repartition a device whose table SPDK's gpt module
// has claimed — which is every device of a machine that has run this product
// before. A count one higher than the fleet was built with therefore does not
// lay the disks out differently; it makes the node impossible to add.
//
// A logical block-device cluster always answers 0. Its journal is either the
// dedicated device or, without enableJournalDevice, the journal partition the
// node's configure carved from its smallest device; the control plane flags
// that partition in the node's configuration and adds it as the journal
// device, and it refuses the per-device journal partitions for this class.
func partitionsPerDevice(workload *simplyblockv1alpha2.StorageNodesSpec,
	class simplyblockv1alpha2.StorageClusterDeviceClass) int {
	if class == simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock {
		return 0
	}
	if ptr.BoolFromOrFalse(workload.EnableJournalDevice) {
		return 0
	}
	return 1
}

func journalPercent(spec *simplyblockv1alpha2.JournalManagerSpec) int {
	if spec == nil {
		return 3
	}
	return ptr.IntFrom(spec.PercentPerDevice, 3)
}

// journalCount is how many journal managers a node is added with, and zero when
// the deployment has not said.
//
// Zero is omitted from the request (ha_jm_count is omitempty), and an absent
// ha_jm_count is what the control plane computes for itself: four where the
// cluster can lose two chunks, four where failure domains are enabled at any
// level, and three otherwise. The rule has two triggers and a cap, it is the
// control plane's, and it is the kind of rule that grows a third trigger.
//
// Three used to be sent here whenever a node stated no count. It was right for
// every deployment until one was laid out 2+2, and then wrong for every node of
// it: the add was refused inside the task rather than at it, retried with the
// same parameters forever, and held the cluster's only node-add slot while it
// did. Copying the formula over would have fixed that one deployment and left
// the failure-domain trigger to be discovered the same way.
func journalCount(spec *simplyblockv1alpha2.JournalManagerSpec) int {
	if spec == nil {
		return 0
	}
	return ptr.IntFrom(spec.Count, 0)
}

// recordStep persists the step the machine is about to be in, with the instant it
// expires. Both travel together, because a step persisted without its deadline
// restores as a step that can never time out.
func (r *StorageNodeReconciler) recordStep(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	next nodeStep,
	deadline *metav1.Time,
) error {
	const failed = simplyblockv1alpha2.StorageNodePhaseFailed
	knownFailed := node.Status.Phase == failed
	return r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		if status.Phase == failed && !knownFailed {
			// It failed after this pass read it, and the step is the one it had.
			return
		}
		status.Phase = simplyblockv1alpha2.StorageNodePhaseProvisioning
		status.Step = statemachine.KubeSnapshot{State: string(next), Deadline: deadline}
		if next == stepPosting {
			// The task on record is an earlier add's, and this step makes a new one.
			status.NodeAddTaskID = ""
		}
	})
}

// moveDeadline gives a step its whole budget again, for a wait on another node
// that is not this one's to end. It writes only once half of the budget is gone,
// so that a wait is not a status write on every pass.
func (r *StorageNodeReconciler) moveDeadline(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, step nodeStep, budget time.Duration,
) error {
	if until, bounded := node.Status.Step.KubeDeadline(); bounded && time.Until(until) > budget/2 {
		return nil
	}
	deadline := metav1.NewTime(time.Now().Add(budget))
	return r.recordStep(ctx, node, step, &deadline)
}

// hold reports a provisioning step that is waiting on something outside this
// process. It is not a failure, so the deadline keeps running.
func (r *StorageNodeReconciler) hold(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, message string,
) error {
	return r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		if status.Phase == "" {
			status.Phase = simplyblockv1alpha2.StorageNodePhasePending
		}
		status.Message = message
	})
}

// fail ends provisioning. A node whose machine cannot be resumed, or whose step
// outlived its budget, is Failed with the reason in its message rather than
// retrying forever.
func (r *StorageNodeReconciler) fail(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, reason, message string,
) error {
	r.emit(node, corev1.EventTypeWarning, reason, message)
	// Failed is written first. A pass between the two writes would otherwise find a
	// node that holds no slot and has not failed, and go on with it.
	if err := r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		status.Phase = simplyblockv1alpha2.StorageNodePhaseFailed
		status.Message = message
	}); err != nil {
		return err
	}
	// A node that has given up holds nothing. The slot of a failed node counts as
	// free (heldSlots), so a release that does not happen here is not lost.
	return r.releaseSlot(ctx, node)
}

// writeStatus applies the mutation and patches only when something changed, which
// is what keeps a node serving I/O from reconciling itself in a loop.
func (r *StorageNodeReconciler) writeStatus(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	mutate func(*simplyblockv1alpha2.StorageNodeStatus),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh simplyblockv1alpha2.StorageNode
		if err := r.Get(ctx, client.ObjectKeyFromObject(node), &fresh); err != nil {
			return err
		}

		desired := *fresh.Status.DeepCopy()
		mutate(&desired)
		desired.ObservedGeneration = fresh.Generation

		if equalNodeStatus(fresh.Status, desired) {
			node.Status = desired
			node.ResourceVersion = fresh.ResourceVersion
			return nil
		}

		patch := client.MergeFromWithOptions(fresh.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		fresh.Status = desired
		if err := r.Status().Patch(ctx, &fresh, patch); err != nil {
			return err
		}
		node.Status = fresh.Status
		node.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

// emit raises an event about the node's own lifecycle, which is what an
// administrator looking at a worker has open.
func (r *StorageNodeReconciler) emit(
	node *simplyblockv1alpha2.StorageNode, eventType, reason, message string,
) {
	r.Recorder.Eventf(node, nil, eventType, reason, reason, "%s", message)
}

// emitStatus records a change of what the control plane reports for the node,
// under the SyncStatus action.
func (r *StorageNodeReconciler) emitStatus(
	node *simplyblockv1alpha2.StorageNode, eventType, reason, message string,
) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(node, nil, eventType, reason, actionSyncStatus, "%s", message)
}

// observePhase publishes the node's phase as a gauge, so a node stuck in
// Provisioning is alertable rather than merely visible.
func (r *StorageNodeReconciler) observePhase(node *simplyblockv1alpha2.StorageNode) {
	for _, phase := range []simplyblockv1alpha2.StorageNodePhase{
		simplyblockv1alpha2.StorageNodePhasePending,
		simplyblockv1alpha2.StorageNodePhaseProvisioning,
		simplyblockv1alpha2.StorageNodePhaseOnline,
		simplyblockv1alpha2.StorageNodePhaseRemoving,
		simplyblockv1alpha2.StorageNodePhaseRemoved,
		simplyblockv1alpha2.StorageNodePhaseOffline,
		simplyblockv1alpha2.StorageNodePhaseDegraded,
		simplyblockv1alpha2.StorageNodePhaseFailed,
	} {
		value := 0.0
		if node.Status.Phase == phase {
			value = 1
		}
		nodePhaseState.WithLabelValues(node.Spec.ClusterRef, node.Name, string(phase)).Set(value)
	}
	observeNodeInfo(node.Spec.ClusterRef, node.Name, node.Status.UUID)
}

// equalNodeStatus compares two statuses for the purpose of deciding whether to
// write. It is spelled out rather than reflect.DeepEqual because the status
// carries pointers, and two equal values behind two pointers are not deeply equal.
func equalNodeStatus(a, b simplyblockv1alpha2.StorageNodeStatus) bool {
	if a.Phase != b.Phase || a.UUID != b.UUID || a.NodeAddTaskID != b.NodeAddTaskID || a.Status != b.Status ||
		a.Health != b.Health || a.Hostname != b.Hostname || a.Uptime != b.Uptime ||
		a.FailureDomain != b.FailureDomain || a.ActiveOpsRef != b.ActiveOpsRef ||
		a.Message != b.Message || a.ObservedGeneration != b.ObservedGeneration ||
		a.Step.State != b.Step.State || !equalTime(a.Step.Deadline, b.Step.Deadline) {
		return false
	}
	if a.SpdkImage != b.SpdkImage || a.SpdkProxyImage != b.SpdkProxyImage ||
		a.DesiredSpdkImage != b.DesiredSpdkImage || a.DesiredSpdkProxyImage != b.DesiredSpdkProxyImage ||
		!equalBool(a.ImagesCurrent, b.ImagesCurrent) {
		return false
	}
	return equalResources(a.Resources, b.Resources) && equalPorts(a.Ports, b.Ports) &&
		equalNetworkStatus(a.Network, b.Network) && equality.Semantic.DeepEqual(a.Conditions, b.Conditions) &&
		equality.Semantic.DeepEqual(a.LastTermination, b.LastTermination)
}

func equalResources(a, b *simplyblockv1alpha2.StorageNodeResources) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !equalInt32(a.CPU, b.CPU) || a.Memory != b.Memory ||
		!equalInt32(a.Volumes, b.Volumes) {
		return false
	}
	if (a.Devices == nil) != (b.Devices == nil) {
		return false
	}
	if a.Devices != nil && *a.Devices != *b.Devices {
		return false
	}
	return equalCapacity(a.Capacity, b.Capacity)
}

func equalCapacity(a, b *simplyblockv1alpha2.StorageNodeCapacity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return equalInt64(a.TotalBytes, b.TotalBytes) &&
		equalInt64(a.UsedBytes, b.UsedBytes) &&
		equalTime(a.SampledAt, b.SampledAt)
}

func equalPorts(a, b *simplyblockv1alpha2.StorageNodePorts) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Management == b.Management && equalInt32(a.NvmeOf, b.NvmeOf) &&
		equalInt32(a.Lvol, b.Lvol) && equalInt32(a.Rpc, b.Rpc)
}

func equalInt32(a, b *int32) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
