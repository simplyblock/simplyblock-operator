// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The expansion machine: the graph a document walks, and what each of its four
// steps does.
//
//	Validating ──► CreatingCluster ──► AwaitingCluster ──► CreatingNodes
//
// It is a Config rather than a MultiConfig, because a document has no action to
// key one on: there is one expansion and it runs once.
//
// CreatingNodes also records an index for every failure-domain label the document
// introduces (failuredomains.go), since the control plane takes an integer.
//
// CreatingNodes is the step that must be idempotent, and it is by construction. A
// StorageNode is identified by its cluster, its worker, and its slot, so the step
// lists what exists for the cluster and creates only the slots that do not. A
// crash part-way through creates the rest on the next pass and duplicates nothing.
//
// design-clusterdeploymentconfig.md §4.2 is the specification.

package deployment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// configStep is the document's step type, aliased so the graph reads as the graph.
type configStep = simplyblockv1alpha2.ClusterDeploymentConfigStep

const (
	stepValidating      = simplyblockv1alpha2.ClusterDeploymentConfigStepValidating
	stepCreatingCluster = simplyblockv1alpha2.ClusterDeploymentConfigStepCreatingCluster
	stepAwaitingCluster = simplyblockv1alpha2.ClusterDeploymentConfigStepAwaitingCluster
	stepCreatingNodes   = simplyblockv1alpha2.ClusterDeploymentConfigStepCreatingNodes
	stepActivating      = simplyblockv1alpha2.ClusterDeploymentConfigStepActivating
)

// How long each step may take before it is reported as stuck.
//
// They differ by what the step is waiting on. Validation and the two creates are
// Kubernetes writes; awaiting the cluster is the control plane creating one, which
// is the only step here that waits on something outside Kubernetes at all.
const (
	validatingDeadline      = 5 * time.Minute
	creatingClusterDeadline = 5 * time.Minute
	awaitingClusterDeadline = 30 * time.Minute
	creatingNodesDeadline   = 10 * time.Minute

	// activatingDeadline bounds the step once no node add is on its way any
	// more: every node online and the activation not asked for, or a node that
	// has stopped short of Online. While a node is in a step of its add the
	// step's deadline is moved (nodeBeingProvisioned), because that wait is
	// already bounded and grows with the fleet: a node add per worker,
	// serialized by the cap. The longest of those bounds is the wait for a slot,
	// four hours for each node, so a document can stay Expanding that long for
	// a node before this deadline starts to run. It also covers the wait for
	// the control plane to finish the last node add once every node is Online
	// (nodeAddInFlight): that wait does not move the deadline, which keeps
	// running through it. A document that runs it out still activates if its
	// nodes arrive and the add finishes within lateActivationWindow
	// (activateLate).
	activatingDeadline = 60 * time.Minute
)

// expansionGraph declares the document's one state graph for a document that
// builds the given number of clusters: one, or a supercluster's members.
//
// CreatingNodes waits for every member before the last to have its nodes
// online before it creates the next member's, so it is given an activation's
// worth of time for each of them on top of its own.
func expansionGraph(members int) statemachine.Config[configStep] {
	nodesDeadline := creatingNodesDeadline
	if members > 1 {
		nodesDeadline += time.Duration(members-1) * activatingDeadline
	}
	deadline := func(d time.Duration) statemachine.TransitionFunc[configStep] {
		return func(context.Context, configStep, configStep) (time.Duration, error) {
			return d, nil
		}
	}
	return statemachine.Config[configStep]{
		Initial: stepValidating,
		States: map[configStep]statemachine.StateDef[configStep]{
			stepValidating: {
				To:      []configStep{stepCreatingCluster},
				OnEnter: deadline(validatingDeadline),
			},
			stepCreatingCluster: {
				To:      []configStep{stepAwaitingCluster},
				OnEnter: deadline(creatingClusterDeadline),
			},
			stepAwaitingCluster: {
				To:      []configStep{stepCreatingNodes},
				OnEnter: deadline(awaitingClusterDeadline),
			},
			stepCreatingNodes: {
				To:      []configStep{stepActivating},
				OnEnter: deadline(nodesDeadline),
			},
			stepActivating: {OnEnter: deadline(activatingDeadline)},
		},
	}
}

// nextStep is the step that follows the current one. The graph is a line, so the
// first edge is the only edge.
func nextStep(machine *statemachine.Machine[configStep]) (configStep, error) {
	current := machine.CurrentState()
	for next := range machine.AllowedTransitions() {
		return next, nil
	}
	return current, fmt.Errorf("step %s declares no successor and is not terminal", current)
}

// createCluster creates the StorageCluster the document describes, or resolves the
// one it names, and refuses the two combinations §6 will not perform.
//
// It stamps the device class it read off the groups. The document carries no field
// for it, so the step takes the member every group used and writes it, where it is
// immutable from that moment. Resolving an existing cluster writes nothing: the
// cluster's class already holds.
func (r *ClusterDeploymentConfigReconciler) createCluster(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (bool, error) {
	members, err := AddsMembers(ctx, r.Client, config)
	if err != nil {
		return false, err
	}
	if members {
		if config.Spec.Cluster == nil {
			return false, refusef(MemberSizingUnstated,
				"spec.clusterRef names supercluster %s, and the members the document adds have no "+
					"sizing: state it in spec.cluster", config.Spec.ClusterRef)
		}
		return r.createSupercluster(ctx, config)
	}
	name, err := targetClusterName(config)
	if err != nil {
		return false, err
	}

	var existing simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	getErr := r.Get(ctx, key, &existing)

	switch {
	case getErr == nil && config.Status.ClusterRef == name:
		// This document created it on an earlier pass and said so. Re-entering a
		// step is ordinary — a lost status write, a generation bump, a restart
		// mid-expansion — so a step that refused its own prior success would fail
		// the deployment on a retry rather than resume it.
		return true, r.recordCluster(ctx, config, name)

	case getErr == nil && config.Spec.ClusterRef == "":
		// The document asked to create a cluster and one is already there that it
		// did not put there. Merging would have the operator decide what a
		// difference means, and the differences that matter are of the form "this
		// node's device list changed" (§6).
		return false, refusef(ClusterExists,
			"spec.cluster.name is %s and a StorageCluster by that name already exists; "+
				"set spec.clusterRef to add nodes to it instead", name)

	case apierrors.IsNotFound(getErr) && config.Spec.ClusterRef != "":
		return false, refusef(ClusterNotFound,
			"spec.clusterRef names StorageCluster %s, which does not exist", name)

	case getErr == nil:
		// Growth against a cluster that is there. Nothing to create, and the
		// class is settled before the document existed.
		return true, r.recordCluster(ctx, config, name)

	case !apierrors.IsNotFound(getErr):
		return false, fmt.Errorf("reading StorageCluster %s: %w", name, getErr)
	}

	cluster, err := r.buildCluster(config, name)
	if err != nil {
		return false, err
	}
	if err := r.Create(ctx, cluster); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if config.Status.ClusterRef == name {
				// The read above was served from a cache that had not caught up
				// with this document's own earlier create. The same resumption as
				// at the top of the switch, reached by the other route.
				return true, r.recordCluster(ctx, config, name)
			}
			// The read above missed and somebody created the cluster between the
			// two. That is the ClusterExists case arriving by a different route,
			// not a success: the document asked to create a cluster and did not,
			// and nothing here proves the one that is there is the one it
			// described (§6).
			return false, refusef(ClusterExists,
				"spec.cluster.name is %s and a StorageCluster by that name was created "+
					"while this document was being expanded; set spec.clusterRef to add "+
					"nodes to it instead", name)
		}
		return false, fmt.Errorf("creating StorageCluster %s: %w", name, err)
	}
	r.emit(config, corev1.EventTypeNormal, ClusterCreated,
		fmt.Sprintf("Created StorageCluster %s", name))
	return true, r.recordCluster(ctx, config, name)
}

// activateCluster waits for the nodes this document created and then asks for
// the cluster to be activated.
//
// The wait is over status.nodeRefs rather than over whatever nodes happen to
// name the cluster, because the document is answering for what it built: a node
// somebody else added later is not one this deployment is waiting on, and a node
// this deployment made that never came up is one it must not pass over.
//
// The activation is a StorageClusterOps like any other, raised by name so that
// re-entering the step finds the one it raised rather than asking twice. The
// name is the document's and the cluster's (activationRequestName), so each
// document of a cluster has a request of its own. What happens to it afterward
// is that operation's business; this document has described a deployment and
// asked for it, which is where its own job ends.
func (r *ClusterDeploymentConfigReconciler) activateCluster(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (bool, error) {
	done, _, _, err := r.activateTargets(ctx, config)
	return done, err
}

// activateTargets is activateCluster, and also reports for how many of the
// document's clusters it asked for the activation, and how many clusters it
// has. A cluster it asked nothing for is one that is activated already, or one
// whose nodes of this document were all removed.
//
// The step says so itself because nothing read afterward can: the request this
// pass created is not in the cache yet (second review of
// simplyblock-operator#1318).
func (r *ClusterDeploymentConfigReconciler) activateTargets(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (bool, int, int, error) {
	if config.Status.ClusterRef == "" {
		return false, 0, 0, refusef(ClusterNotFound,
			"the document records no cluster to activate")
	}
	targets, err := r.expansionTargets(ctx, config)
	if err != nil {
		return false, 0, 0, err
	}
	done, asked := true, 0
	for _, target := range targets {
		activated, own, err := r.activateTarget(ctx, config, target, len(targets) == 1)
		if err != nil {
			return false, 0, 0, err
		}
		done = done && activated
		if own {
			asked++
		}
	}
	return done, asked, len(targets), nil
}

// eachNodeSlot visits every slot the document's node sets ask for in a cluster:
// each worker of each group, once for every slot a worker of the cluster has.
// It is the one place that says which nodes a document builds, so the step
// that creates them and the step that asks which of them are a member's cannot
// come to differ. A visit that returns an error ends the walk with it.
func eachNodeSlot(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	cluster *simplyblockv1alpha2.StorageCluster,
	visit func(set simplyblockv1alpha2.NodeSet, group simplyblockv1alpha2.NodeGroup, worker string, slot int32) error,
) error {
	for _, set := range config.Spec.NodeSets {
		for _, group := range set.Groups {
			for _, worker := range group.Workers {
				for slot := int32(0); slot < slotsPerWorker(cluster); slot++ {
					if err := visit(set, group, worker, slot); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// nodeNamesOf is the names of the nodes the document builds for one of its
// clusters, over the slots createNodesFor creates them for. It is how a node on the
// document's record whose object cannot be read is told to a member: the
// object would have said, and it is not there.
func (r *ClusterDeploymentConfigReconciler) nodeNamesOf(
	ctx context.Context, target expansionTarget,
) (map[string]bool, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: target.document.Namespace, Name: target.cluster}
	if err := r.Get(ctx, key, &cluster); err != nil {
		return nil, fmt.Errorf("reading StorageCluster %s: %w", target.cluster, err)
	}
	names := map[string]bool{}
	// The visit returns no error, so the walk returns none.
	_ = eachNodeSlot(target.document, &cluster,
		func(_ simplyblockv1alpha2.NodeSet, _ simplyblockv1alpha2.NodeGroup, worker string, slot int32) error {
			// Any of the slot's names: the first one can be held by a node that
			// moved or was removed (createUnderAFreeName).
			for attempt := range nodeNameAttempts {
				names[nodeNameAt(cluster.Name, worker, slot, attempt)] = true
			}
			return nil
		})
	return names, nil
}

// nodeAddInFlight reports a cluster the control plane is still adding a node
// to, and says so on the document.
//
// A node is Online before its add has finished: the control plane's add ends by
// connecting every other node of the cluster to the new one, some seconds per
// node, and it writes their records as it goes. An activation asked for in that
// tail assigned the secondary and tertiary roles while the add was still
// writing, lost them on half the nodes, and brought a storage node down
// (sixteen nodes, 2026-12-16). So the last thing waited on is the task rather
// than the phase.
//
// It reads the tasks the StorageCluster publishes in status.tasks, which holds
// only tasks that have not finished: a node add leaves the list when it is done
// or canceled. A cluster object that is gone holds nothing to wait on, and the
// operation raised for it says so itself.
//
// The list has three blind spots, and in each of them the activation is not
// held here. It is capped at twenty entries in the control plane's own order, so
// a node add past the twentieth is not in it. It is the previous list when the
// last read of the control plane failed. It is empty until the first read has
// filled it. The control plane makes the same check before it activates
// (simplyblock/sbcli#1868), which is what covers these, and an activation
// somebody asks for by hand.
func (r *ClusterDeploymentConfigReconciler) nodeAddInFlight(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig, cluster string,
) (bool, error) {
	var object simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: config.Namespace, Name: cluster}
	if err := r.Get(ctx, key, &object); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("reading StorageCluster %s: %w", cluster, err)
	}
	task, inFlight := utils.UnfinishedTask(&object, utils.TaskTypeNodeAdd)
	if !inFlight {
		return false, nil
	}
	r.emit(config, corev1.EventTypeNormal, AwaitingNodeAdds, fmt.Sprintf(
		"every node of cluster %s is Online and its %s task %s is still %s",
		cluster, task.Type, task.ID, task.Status))
	return true, nil
}

// clusterStatus is the control plane's status of the cluster, as its object
// reports it. A cluster object that is gone says nothing.
//
// It reads status.status, the control plane's own word, and not the phase:
// a cluster under a node add is in_expansion, which the phase reports as
// Provisioning, and that is the status an activated cluster has exactly when a
// document that adds workers to it reaches the Activating step.
func (r *ClusterDeploymentConfigReconciler) clusterStatus(
	ctx context.Context, namespace, cluster string,
) (string, error) {
	var object simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cluster}, &object); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading StorageCluster %s: %w", cluster, err)
	}
	return object.Status.Status, nil
}

// activateTarget asks for one cluster to be activated once every node the
// document created for it is online and no node add is in flight, and reports
// the step done once it has asked. A supercluster's members are independent
// clusters, so each is activated without waiting for the others.
//
// The second answer is whether the document asked for the cluster's
// activation: its request was found, or raised here. sole says the target is
// the document's only one, so every node on its record is this cluster's.
func (r *ClusterDeploymentConfigReconciler) activateTarget(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
	target expansionTarget, sole bool,
) (bool, bool, error) {
	cluster := target.cluster
	opName := activationRequestName(config.Name, cluster)

	// An activation this document already asked for is this step done,
	// whatever the nodes and the tasks say since. A node that leaves Online
	// after the request, or a node add somebody starts after it, is not
	// something this deployment waits on any more: what holds the activation
	// back is what came before the request.
	//
	// The request has to be this document's own, and the name says so: it
	// carries the document's. Another document's request for the same cluster
	// answered for other nodes, and under one name for the cluster a document
	// that adds workers found it and reported Expanded while its own nodes
	// were not up (simplyblock-operator#1313).
	asked, taken, err := r.activationAskedFor(ctx, config, cluster, opName)
	if err != nil {
		return false, false, err
	}
	if asked {
		return true, true, nil
	}

	online, removed, unread := 0, 0, ""
	var own map[string]bool
	for _, name := range config.Status.NodeRefs {
		node, err := r.readNodeOnRecord(ctx, config.Namespace, name)
		if err != nil {
			return false, false, err
		}
		if node == nil {
			if unread != "" {
				continue
			}
			// The record is every member's nodes, and an object that is not
			// there does not say whose it is. Its name does: held by any
			// member's missing node, a member whose own nodes were all removed
			// waited where it had finished before.
			if !sole {
				if own == nil {
					if own, err = r.nodeNamesOf(ctx, target); err != nil {
						return false, false, err
					}
				}
				if !own[name] {
					continue
				}
			}
			unread = name
			continue
		}
		if node.Spec.ClusterRef != cluster {
			continue
		}
		// A node the document created and somebody has since removed is not
		// one to wait for. The deployment it described is what it built, and
		// this is no longer part of it. It is counted for the cluster it was
		// built for, which its object still names.
		if node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			removed++
			continue
		}
		if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseOnline {
			r.emit(config, corev1.EventTypeNormal, AwaitingNodes, fmt.Sprintf(
				"StorageNode %s is %s rather than Online", name, node.Status.Phase))
			return false, false, nil
		}
		online++
	}

	if online == 0 && unread != "" {
		// No node of the document is online and at least one could not be
		// read. An object that is not found is not known to be removed: the
		// read is of the cache, which may not have seen a node an earlier pass
		// created. Taken for removed, the document finished here for good,
		// asked for nothing, and left a cluster nobody had activated with
		// nothing saying why. It waits instead, as a member does for a node it
		// cannot read yet (firstNodeNotOnline), and the step's deadline ends
		// the wait if the nodes were deleted (review of
		// simplyblock-operator#1318).
		r.emit(config, corev1.EventTypeNormal, AwaitingNodes, fmt.Sprintf(
			"StorageNode %s cannot be read, and no node of the document is Online in cluster %s",
			unread, cluster))
		return false, false, nil
	}
	if online == 0 && removed > 0 {
		// Every node this document built for the cluster is in phase Removed.
		// There is nothing of it left to activate, and an activation of a
		// cluster without nodes is not one to ask for. The count is the
		// cluster's own: a member the document records no node for is not
		// finished by the nodes of the other members.
		return true, false, nil
	}
	if online == 0 {
		// The document records no node for this cluster: none online, none
		// removed, none unread. "Every node is online" would be true of
		// nothing, and the activation would be of a cluster this document is
		// not known to have put a node into. It is not finished either, since
		// nothing says its nodes were removed. The step waits and says so, as
		// it does for a node it cannot read, and its deadline ends the wait.
		r.emit(config, corev1.EventTypeNormal, AwaitingNodes, fmt.Sprintf(
			"the document records no node for cluster %s, so its activation is not asked for", cluster))
		return false, false, nil
	}
	// An activated cluster needs no activation, so none is asked for, and
	// there is nothing the tail of a node add could spoil: the hold below is
	// for an activation that would run inside it. Raising a request and
	// skipping the hold would not be the same. The request acts on what the
	// control plane says when it runs, and the object read here is older: a
	// cluster that had left its serving status in between would be activated
	// inside an add. A document that adds workers would also wait on every
	// other document's adds, since a node_add task names no document.
	//
	// The reverse error is the harmless one. A cluster that was serving and
	// is not any more was shut down by somebody, and bringing it back is not
	// this document's to ask for.
	status, err := r.clusterStatus(ctx, config.Namespace, cluster)
	if err != nil {
		return false, false, err
	}
	if utils.ClusterActivated(status) {
		r.emit(config, corev1.EventTypeNormal, ActivationNotNeeded, fmt.Sprintf(
			"Every node is online and cluster %s is activated already, so no activation was asked for", cluster))
		return true, false, nil
	}
	// The control plane re-activates a suspended cluster itself, once its nodes
	// are back. A request from here would take that activation over and skip the
	// check of the nodes (sbcli tasks_controller._take_over_gated_activation).
	if status == utils.ClusterStatusSuspended {
		r.emit(config, corev1.EventTypeNormal, AwaitingClusterRecovery, fmt.Sprintf(
			"Every node is online and cluster %s is suspended, so its activation is left to the control plane", cluster))
		return false, false, nil
	}
	if held, err := r.nodeAddInFlight(ctx, config, cluster); err != nil || held {
		return false, false, err
	}
	if taken {
		r.emitRequestTaken(config, opName, cluster)
		return false, false, nil
	}
	ops := &simplyblockv1alpha2.StorageClusterOps{
		ObjectMeta: metav1.ObjectMeta{Name: opName, Namespace: config.Namespace},
		Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
			ClusterRef: cluster,
			Action:     simplyblockv1alpha2.StorageClusterOpsActionActivate,
		},
	}
	if err := controllerutil.SetControllerReference(config, ops, r.Scheme); err != nil {
		return false, false, err
	}
	if err := r.Create(ctx, ops); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, false, fmt.Errorf("asking for cluster %s to be activated: %w", cluster, err)
		}
		// Usually raised on an earlier pass, which is the step being
		// re-entered rather than anything having gone wrong: the read above
		// did not show it, so it is newer than the cache. That is not known
		// until it is read, though. An object somebody wrote under the name
		// reads the same from here, and its outcome answers for nothing of
		// this document, so the step is done only once the object is read and
		// is this document's.
		asked, taken, err := r.activationAskedFor(ctx, config, cluster, opName)
		if err != nil {
			return false, false, err
		}
		if taken {
			r.emitRequestTaken(config, opName, cluster)
		}
		return asked, asked, nil
	}

	r.emit(config, corev1.EventTypeNormal, ActivationRequested, fmt.Sprintf(
		"Every node is online, so cluster %s was asked to activate", cluster))
	return true, true, nil
}

// emitRequestTaken says that an object carries the name of this document's
// activation request and is not this document's: one written by hand, or what
// a deleted document of the same name left and the garbage collector has not
// removed yet. Its outcome says nothing about this document's nodes, and a
// second object cannot take the name, so the step waits and names it.
func (r *ClusterDeploymentConfigReconciler) emitRequestTaken(
	config *simplyblockv1alpha2.ClusterDeploymentConfig, opName, cluster string,
) {
	r.emit(config, corev1.EventTypeWarning, ActivationRequestTaken, fmt.Sprintf(
		"StorageClusterOps %s carries the name of this document's activation request for cluster %s "+
			"and is not this document's; the activation is asked for once it is deleted", opName, cluster))
}

// activationRequestSuffix ends the name of every activation request a document
// raises.
const activationRequestSuffix = "-activate"

// maxActivationRequestName is what an object's name may be.
const maxActivationRequestName = 253

// activationRequestName is the name of the request a document raises for the
// activation of one of its clusters: <document>-<cluster>-<hash>-activate.
//
// It carries the document's name because the request is the document's. Named
// for the cluster alone, the documents of one cluster shared it, so only one
// of them could own it: the others found it, raised none, and could not tell a
// request that failed from one that did what they needed
// (simplyblock-operator#1342).
//
// The hash is of the document and the cluster, and every name carries it. The
// two names are joined with a hyphen and may each hold one, so the joined name
// alone does not say where the document's ends: document a-b with cluster c
// and document a with cluster b-c would share it, and so would a document and
// the old name of a cluster called <document>-<cluster>. A document's name may
// also be as long as an object's name may be, and a name that does not fit is
// cut ahead of the hash. The same two names always give the same request name,
// which is what lets a later pass find the request.
func activationRequestName(document, cluster string) string {
	sum := sha256.Sum256([]byte(document + "/" + cluster))
	tail := "-" + hex.EncodeToString(sum[:])[:10] + activationRequestSuffix
	head := document + "-" + cluster
	if len(head)+len(tail) > maxActivationRequestName {
		head = strings.TrimRight(head[:maxActivationRequestName-len(tail)], "-.")
	}
	return head + tail
}

// legacyActivationRequestName is the name the request had when it was named
// for the cluster alone: <cluster>-activate.
func legacyActivationRequestName(cluster string) string {
	return cluster + activationRequestSuffix
}

// activationAskedFor reports whether the document has asked for the activation
// of the cluster. taken reports an object under the document's request name
// that is not the document's, which holds the name against the request.
//
// A request under the cluster's old name counts when this document controls
// it: it is the one this document raised before the request was named for the
// document, and asking again under the new name would be a second activation
// request for nodes that have one. Another document's request under the old
// name is not looked at. It answered for that document's nodes, and it no
// longer stands where this document's request goes.
func (r *ClusterDeploymentConfigReconciler) activationAskedFor(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig, cluster, opName string,
) (asked, taken bool, err error) {
	for _, name := range []string{opName, legacyActivationRequestName(cluster)} {
		var raised simplyblockv1alpha2.StorageClusterOps
		getErr := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, &raised)
		if apierrors.IsNotFound(getErr) {
			continue
		}
		if getErr != nil {
			return false, false, fmt.Errorf("reading StorageClusterOps %s: %w", name, getErr)
		}
		if metav1.IsControlledBy(&raised, config) {
			return true, false, nil
		}
		if name == opName {
			taken = true
		}
	}
	return false, taken, nil
}

// buildCluster is the StorageCluster the document's template describes.
func (r *ClusterDeploymentConfigReconciler) buildCluster(
	config *simplyblockv1alpha2.ClusterDeploymentConfig, name string,
) (*simplyblockv1alpha2.StorageCluster, error) {
	template := config.Spec.Cluster
	if template == nil {
		return nil, refusef(ClusterNotFound,
			"the document neither names an existing cluster nor describes one to create")
	}

	class := DeviceClassOf(config)

	// An absent ports block stands in as an empty one, leaving the base port
	// unset for the cluster's own default to decide.
	ports := template.Ports
	if ports == nil {
		ports = &simplyblockv1alpha2.ClusterPortsSpec{}
	}

	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: template.MaxSubsystemCount,
			VCPUCount:         template.VCPUCount,
			// All three are immutable on the cluster, so this is the only
			// moment any of them can be set at all. Copied as stated, nil
			// included: an unstated setting leaves the cluster's own default
			// to decide rather than having the expansion invent one.
			EnableChecksumValidation: template.EnableChecksumValidation,
			EnableAtomicity4K:        template.EnableAtomicity4K,
			EnableMetadataJournal:    template.EnableMetadataJournal,
			MinHugePagesSize:         template.MinHugePagesSize,
			Stripe:                   template.Stripe,
			RaidDevices:              template.RaidDevices,
			MultiAttach:              template.MultiAttach.DeepCopy(),
			ClusterMode:              template.ClusterMode,
			EnableArbitration:        template.EnableArbitration,
			Arbitration:              template.Arbitration,
			FabricType:               template.FabricType,
			EnableFailureDomains:     template.EnableFailureDomains,
			EnableNodeAffinity:       template.EnableNodeAffinity,
			NvmfBasePort:             ports.NVMf,
			KMS:                      template.KMS,
			// Where the backups go, stated on the document for the reason the
			// key store is: the cluster is created here and read back on the
			// next pass, so a store stated on the document is present at
			// creation rather than patched in afterward.
			Backup:      template.Backup,
			DeviceClass: class,
			// The workload every node runs as. The document's per-group network
			// interfaces are the same for every group of a cluster in practice,
			// and the cluster is where a DaemonSet can carry them at all
			// (design-storagenode.md §5.1).
			StorageNodes: r.buildWorkload(config),
		},
	}
	return cluster, nil
}

// openShiftOf is the OpenShift block a document's cluster template states, or
// an empty one where it states none.
//
// An empty block is not nothing: its presence is what says the deployment is on
// OpenShift, and the machine-config pool inside it defaults to the role every
// pool already selects. This is only ever called for a document whose
// environment is OpenShift.
func openShiftOf(template *simplyblockv1alpha2.ClusterTemplate) *simplyblockv1alpha2.OpenShiftSpec {
	if template == nil || template.OpenShift == nil {
		return &simplyblockv1alpha2.OpenShiftSpec{}
	}
	return template.OpenShift.DeepCopy()
}

// buildWorkload resolves the cluster template and spec.environment into the
// workload every storage node of the cluster runs as.
//
// The groups' NICs are not part of it. They differ between machines, and each
// node carries its own group's in spec.config, which the node-add sends (see
// buildNode).
func (r *ClusterDeploymentConfigReconciler) buildWorkload(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
) *simplyblockv1alpha2.StorageNodesSpec {
	workload := &simplyblockv1alpha2.StorageNodesSpec{}
	if template := config.Spec.Cluster; template != nil {
		// The socket layout decides how many storage nodes a worker runs, and
		// CreatingNodes reads it back off the cluster. Leaving it unset here gave
		// every cluster a document created one node on socket 0, whatever the
		// document said.
		workload.SocketsToUse = template.SocketsToUse
		workload.NodesPerSocket = template.NodesPerSocket
		// How many workers the node controller may add at once. Left here, a
		// document that stated a budget was expanded into a cluster carrying the
		// default of one, and the deployment it described was added serially.
		// Unstated stays unstated, so the cluster's own default decides it.
		workload.NodeProvisioningBudget = template.NodeProvisioningBudget
		// The document says a drive is to be formatted; this is where that is
		// resolved to how, because the how is not the same operation twice. An
		// NVMe device is reformatted to a 4K block size by the control plane at
		// node-add, and a logical block device has its signatures wiped on the
		// worker before the node is added. Setting the NVMe field for a block
		// cluster asked a control plane to reformat a namespace the cluster does
		// not have, and left the wipe undone.
		if DeviceClassOf(config) == simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock {
			workload.EnableBlockFormat = template.EnableDriveFormat
		} else {
			workload.EnableFormat4K = template.EnableDriveFormat
		}
		// What the storage-node container is sized with. Left here, a document
		// that stated a fleet's sizing produced a cluster carrying the modest
		// default, and the correction was an edit to the cluster.
		if template.ContainerResources != nil {
			workload.ContainerResources = *template.ContainerResources
		}
		// And the init containers, which are sized apart from it: both are gone
		// before the container the fleet's sizing is about starts.
		if template.InitContainerResources != nil {
			workload.InitContainerResources = *template.InitContainerResources
		}
		// What the storage-node pods tolerate. A fleet that dedicates machines
		// to storage taints them, and a DaemonSet that tolerates nothing lands
		// on none of them: the document that described the deployment would
		// have produced a cluster whose nodes never start, and the correction
		// was an edit to the cluster it had just written.
		workload.Tolerations = template.Tolerations
		// The journal layout is the cluster's and immutable on it, so the
		// document is the only place it can still be stated. Dropping it here
		// partitioned a journal out of every drive on a deployment reviewed for
		// a dedicated one.
		workload.EnableJournalDevice = template.EnableJournalDevice
		// The network is the cluster's alone and fixed when it is created, so this
		// is the only place it can be stated. Copied, so the document and the
		// cluster never share one.
		workload.Network = template.Network.DeepCopy()
	}

	// The nodeAgent slot of spec.images. It is read here rather than in
	// buildCluster because the field it fills is on the workload, and it is
	// spent only on this path: a document naming an existing cluster in
	// clusterRef never reaches buildCluster at all, so the slot is ignored for
	// the same reason spec.cluster is.
	if images := config.Spec.Images; images != nil && images.NodeAgent != nil {
		workload.Image = images.NodeAgent.Image
		workload.ImagePullPolicy = images.NodeAgent.ImagePullPolicy
	}
	// The talosctl slot is the fleet's too: one Job image for every Talos worker
	// the DaemonSet reaches. Unstated leaves the node agent's default in place.
	if images := config.Spec.Images; images != nil && images.Talosctl != nil {
		workload.TalosctlImage = images.Talosctl.Image
	}

	// The host OS is spent here too, and on one flag. Ubuntu keeps the NVMe-oF
	// modules in linux-modules-extra rather than in the base install, so a
	// storage node on one installs the package for its running kernel before it
	// starts. Stating any other distribution states that it must not, which is
	// not the same as a document that states no host OS at all: that one leaves
	// the cluster's own default to decide, as a hand-written cluster does.
	if os := config.Spec.HostOS; os != nil && os.Distro != "" {
		workload.UbuntuHost = ptr.To(os.Distro == simplyblockv1alpha2.DistroUbuntu)
	}

	// The environment is a shorthand and this is where it is spent. Naming
	// OpenShift once decides all three, after which nothing reads the field
	// again and the nodes carry the resolved flags (§3.1).
	switch config.Spec.Environment {
	case simplyblockv1alpha2.KubernetesEnvironmentOpenShift:
		// The block's presence is the statement, and the document's own block
		// is what fills it: a deployment onto a fleet whose workers sit in a
		// custom machine-config pool names that pool there.
		workload.OpenShift = openShiftOf(config.Spec.Cluster)
		workload.EnableCpuTopology = ptr.To(true)
		// Stated rather than left nil. The renderer reads an unset flag as skipping
		// the kubelet configuration, and the settings this product has shipped
		// for OpenShift all configure it, so silence here would change what an
		// OpenShift deployment does.
		workload.EnableKubeletConfiguration = ptr.To(true)
	case simplyblockv1alpha2.KubernetesEnvironmentTalos:
		// Talos has no package manager and no writable kubelet configuration
		// file, but it has the Talos API: the node configures the kubelet's
		// CPU topology through machine.kubelet.extraConfig, the way it reserves
		// huge pages, so the kubelet configuration is enabled as on any other
		// distribution. Stated to the node as well, which is what selects that
		// path over a write to a host it cannot reach. The CPU topology is on,
		// as on OpenShift: it is what the kubelet configuration is for, and a
		// Talos document cannot state it itself.
		workload.Talos = ptr.To(true)
		workload.EnableKubeletConfiguration = ptr.To(true)
		workload.EnableCpuTopology = ptr.To(true)
		// Who writes the machine config those settings live in. Unstated is
		// Preprovisioned, the agent's own default, left unstated here too so
		// the cluster reads as the document did.
		if config.Spec.Cluster != nil {
			workload.TalosMachineConfig = config.Spec.Cluster.TalosMachineConfig
		}
	case simplyblockv1alpha2.KubernetesEnvironmentEKS,
		simplyblockv1alpha2.KubernetesEnvironmentGKE,
		simplyblockv1alpha2.KubernetesEnvironmentAKS,
		simplyblockv1alpha2.KubernetesEnvironmentOKE:
		// A managed service owns the kubelet configuration and builds it again
		// for every node it replaces, so an edit is lost on the next node. EKS,
		// GKE, and AKS also keep it outside the path the storage node rewrites.
		workload.EnableKubeletConfiguration = ptr.To(false)
	case simplyblockv1alpha2.KubernetesEnvironmentVanilla,
		simplyblockv1alpha2.KubernetesEnvironmentRancher,
		simplyblockv1alpha2.KubernetesEnvironmentK3s:
		workload.EnableKubeletConfiguration = ptr.To(true)
	}

	// What the environment decides above is the default, and a document that
	// states either flag replaces it. The environment describes the platform,
	// not where a particular fleet keeps its kubelet configuration: a fleet that
	// manages its pool's KubeletConfig itself states the kubelet flag false on
	// OpenShift, and one whose Vanilla workers are built like a managed service's
	// states it false there. Admission used to refuse a stated flag everywhere
	// but Vanilla, to keep a reviewer from overriding a decision they did not
	// understand; it went when that turned out to be a setting fleets need.
	if template := config.Spec.Cluster; template != nil {
		if template.EnableKubeletConfiguration != nil {
			workload.EnableKubeletConfiguration = ptr.To(*template.EnableKubeletConfiguration)
		}
		if template.EnableCpuTopology != nil {
			workload.EnableCpuTopology = ptr.To(*template.EnableCpuTopology)
		}
	}
	return workload
}

// awaitCluster waits for the control plane to have created the cluster, which is
// what status.uuid says.
func (r *ClusterDeploymentConfigReconciler) awaitCluster(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (bool, error) {
	targets, err := r.expansionTargets(ctx, config)
	if err != nil {
		return false, err
	}
	for _, target := range targets {
		var cluster simplyblockv1alpha2.StorageCluster
		key := client.ObjectKey{Namespace: config.Namespace, Name: target.cluster}
		if err := r.Get(ctx, key, &cluster); err != nil {
			return false, fmt.Errorf("reading StorageCluster %s: %w", target.cluster, err)
		}
		if cluster.Status.UUID == "" {
			return false, nil
		}
	}
	return true, nil
}

// createNodes writes one StorageNode per worker per slot, and creates only the
// slots that do not exist.
//
// The slot count comes from the cluster's own workload block, so a group of two
// workers on a two-socket layout produces four nodes. Reading it off the cluster
// rather than off the document is what makes a growth document produce nodes that
// match the fleet it is joining.
//
// A supercluster's members get their nodes one member at a time, in node-set
// order: a member's nodes are created once every node of the members before it
// is online. On OpenShift a member's first node add on a worker moves the worker
// into the member's MachineConfigPool and reboots it, and no pool knows the
// others, so members adding nodes together reboot every worker at once, the
// control plane's and FoundationDB's included (design-superclusters.md §5.4).
func (r *ClusterDeploymentConfigReconciler) createNodes(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (bool, error) {
	// The record is rebuilt from the slots the document describes rather than
	// accumulated across passes. A pass that created a node and then failed to
	// persist status.nodeRefs would otherwise skip it on the next pass, as one
	// that already exists, and the finished document would permanently omit a
	// node it created.
	targets, err := r.expansionTargets(ctx, config)
	if err != nil {
		return false, err
	}
	var created []string
	open, held := true, false
	for i, target := range targets {
		// Past the gate, a member's nodes already there stay on record and none
		// is created: an earlier member going offline after the later ones were
		// started does not take them out of what the document built.
		names, skipped, err := r.createNodesFor(ctx, target.document, target.cluster, open)
		if err != nil {
			return false, err
		}
		created = append(created, names...)
		held = held || skipped
		// A member still owed a node is not through, as one with a node that is
		// not online yet is not.
		open = open && !skipped
		if !open || i == len(targets)-1 {
			continue
		}
		waiting, err := r.firstNodeNotOnline(ctx, config.Namespace, names)
		if err != nil {
			return false, err
		}
		if waiting != "" {
			open = false
			r.emit(config, corev1.EventTypeNormal, AwaitingNodes, fmt.Sprintf(
				"StorageNode %s of member %s is not Online yet, so the next member's nodes are not created",
				waiting, target.cluster))
		}
	}

	sort.Strings(created)
	created = slices.Compact(created)
	return !held, r.recordNodes(ctx, config, created)
}

// firstNodeNotOnline names the first of the nodes that is not online, or none.
func (r *ClusterDeploymentConfigReconciler) firstNodeNotOnline(
	ctx context.Context, namespace string, names []string,
) (string, error) {
	for _, name := range names {
		var node simplyblockv1alpha2.StorageNode
		if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &node); err != nil {
			if apierrors.IsNotFound(err) {
				// Created this pass and not in the cache yet: not online either.
				return name, nil
			}
			return "", fmt.Errorf("reading StorageNode %s: %w", name, err)
		}
		// A removed node never comes online, and the member is no longer
		// waiting to have it (nodeOnRecord).
		if node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			continue
		}
		if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseOnline {
			return name, nil
		}
	}
	return "", nil
}

// nodeOnRecord reads one of the nodes a document created, and answers nil for
// one that has been removed since: its object is gone, or it is kept in phase
// Removed, which is how a removal through a StorageNodeOps leaves it. Either
// way the node is no longer part of what the document built, and nothing that
// waits for the document's nodes waits for it. Read in one place because a wait
// that knew only the first kind sat on a removed node until its deadline
// (review of simplyblock-operator#1318).
//
// The one caller that has to tell the two apart reads the object itself
// (readNodeOnRecord): an object that is not found may be one the cache has not
// seen yet, which matters where a document ends on "every node was removed"
// (activateTarget).
func (r *ClusterDeploymentConfigReconciler) nodeOnRecord(
	ctx context.Context, namespace, name string,
) (*simplyblockv1alpha2.StorageNode, error) {
	node, err := r.readNodeOnRecord(ctx, namespace, name)
	if err != nil || node == nil || node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
		return nil, err
	}
	return node, nil
}

// readNodeOnRecord reads one of the nodes a document created as it is, a node
// in phase Removed included, and answers nil for an object that is not found.
func (r *ClusterDeploymentConfigReconciler) readNodeOnRecord(
	ctx context.Context, namespace, name string,
) (*simplyblockv1alpha2.StorageNode, error) {
	var node simplyblockv1alpha2.StorageNode
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading StorageNode %s: %w", name, err)
	}
	return &node, nil
}

// createNodesFor writes the nodes of one cluster from the node sets of the
// document that builds it, and returns every node of those node sets that
// exists. With create unset it writes none, and reports whether a node it
// would have written is missing.
func (r *ClusterDeploymentConfigReconciler) createNodesFor(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig, name string, create bool,
) ([]string, bool, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	if err := r.Get(ctx, key, &cluster); err != nil {
		return nil, false, fmt.Errorf("reading StorageCluster %s: %w", name, err)
	}

	// The mapping is written before any node exists, so a node's add never runs
	// ahead of the index it is to be sent.
	if err := r.mapFailureDomains(ctx, config, &cluster); err != nil {
		return nil, false, err
	}

	existing, byName, err := r.nodesOfCluster(ctx, config.Namespace, cluster.Name)
	if err != nil {
		return nil, false, err
	}

	// The nodes on the document's record that still have an object.
	recorded := map[string]bool{}
	for _, name := range config.Status.NodeRefs {
		if _, exists := byName[name]; exists {
			recorded[name] = true
		}
	}

	var created []string
	skipped := false
	err = eachNodeSlot(config, &cluster,
		func(set simplyblockv1alpha2.NodeSet, group simplyblockv1alpha2.NodeGroup, worker string, slot int32) error {
			// A node this document already built for the slot stays on its
			// record, wherever it is now. A node removed or migrated while the
			// document is still creating the rest is what somebody asked for,
			// and the document does not undo it by building the slot a second
			// node.
			//
			// Asked before who fills the slot now: that can be the node another
			// document gave the worker after this document's node left it, and
			// it is the other document's to record.
			if name := builtFor(recorded, cluster.Name, worker, slot); name != "" {
				created = append(created, name)
				return nil
			}
			if holder, there := existing[slotKey{worker: worker, slot: slot}]; there {
				if leavesItsWorker(holder) {
					// Recorded, it would be the document's node for the slot, and
					// the step does not run again once the node is gone: the
					// document would finish with nothing on the worker.
					skipped = true
					r.emit(config, corev1.EventTypeNormal, AwaitingNodes, fmt.Sprintf(
						"StorageNode %s is being removed from worker %s slot %d, and the slot's new node "+
							"is created once it is gone", holder.Name, worker, slot))
					return nil
				}
				created = append(created, holder.Name)
				return nil
			}
			if !create {
				skipped = true
				return nil
			}
			node := r.buildNode(config, &cluster, set, group, worker, slot)
			wrote, err := r.createUnderAFreeName(ctx, config, node)
			if err != nil {
				return fmt.Errorf("creating StorageNode for worker %s slot %d: %w",
					worker, slot, err)
			}
			if wrote {
				// Counted here rather than from the length of the record,
				// which is rebuilt every pass and holds the nodes that were
				// already there as well.
				countNodesCreated(config.Namespace, 1)
			}
			created = append(created, node.Name)
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	return created, skipped, nil
}

// nodeNameAttempts is how many names createUnderAFreeName tries for one slot.
// A slot's first name is taken by at most the node that was built there and
// moved or was removed, and each later name by a node that then went the same
// way, so the bound is how often one worker's slot can have been vacated before
// somebody deletes an object.
const nodeNameAttempts = 16

// createUnderAFreeName creates the node under the first name of its slot that
// no other node holds, leaves that name on it, and reports whether it wrote.
//
// The name a slot derives is not the slot's alone. A node keeps its name when
// it is migrated to another worker, and a removed node keeps its object, so the
// name of a worker's slot can be held by a node that no longer fills it. Taking
// AlreadyExists as "this slot's node is there" recorded that other node as the
// one the document built, and the worker got nothing.
//
// A name that is held is read, from the API server (liveNodes), and the node
// holding it either fills this slot, in which case there is nothing to create,
// or does not, in which case the next name is tried and an event on the
// document says whose the first name is. A holder that is gone by the time it
// is read was deleted in between, and the pass fails so that the next one
// starts from the nodes there are then.
func (r *ClusterDeploymentConfigReconciler) createUnderAFreeName(
	ctx context.Context,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	node *simplyblockv1alpha2.StorageNode,
) (bool, error) {
	slot := ptr.FromOrZero(node.Spec.Slot)
	taken := ""
	for attempt := 0; attempt < nodeNameAttempts; attempt++ {
		node.Name = nodeNameAt(node.Spec.ClusterRef, node.Spec.WorkerNode, slot, attempt)
		err := r.Create(ctx, node)
		if err == nil {
			if taken != "" {
				r.emit(config, corev1.EventTypeNormal, NodeNameTaken, fmt.Sprintf(
					"%s, so the node of worker %s slot %d is created as %s",
					taken, node.Spec.WorkerNode, slot, node.Name))
			}
			return true, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		var holder simplyblockv1alpha2.StorageNode
		if err := r.liveNodes().Get(ctx, client.ObjectKeyFromObject(node), &holder); err != nil {
			if apierrors.IsNotFound(err) {
				return false, fmt.Errorf("StorageNode %s was deleted while the slot was being named", node.Name)
			}
			return false, fmt.Errorf("reading StorageNode %s: %w", node.Name, err)
		}
		if fillsSlot(&holder, node.Spec.ClusterRef, node.Spec.WorkerNode, slot) {
			return false, nil
		}
		if taken == "" {
			taken = "the name " + holder.Name + " is held by a StorageNode " + whereItIs(&holder)
		}
	}
	return false, fmt.Errorf("the first %d names of the slot are held by nodes that do not fill it",
		nodeNameAttempts)
}

// whereItIs says, for an event, why a node does not fill the slot its name
// was derived for.
func whereItIs(node *simplyblockv1alpha2.StorageNode) string {
	if node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
		return "that was removed"
	}
	return fmt.Sprintf("that runs on worker %s slot %d", node.Spec.WorkerNode, ptr.FromOrZero(node.Spec.Slot))
}

// builtFor names the node the document recorded for this slot, under any of the
// slot's names, or is empty when recorded, the nodes on its record that have an
// object, holds none. A recorded node that was deleted is a node the document
// owes again, like any other of its nodes that is missing; one that moved or
// was removed still has its object, and stays on the record.
//
// Every name is looked at, and the search does not end at the first one nobody
// holds: the object of an earlier name can have been deleted while the node
// under a later one is the document's.
func builtFor(recorded map[string]bool, cluster, worker string, slot int32) string {
	if len(recorded) == 0 {
		return ""
	}
	for attempt := range nodeNameAttempts {
		if name := nodeNameAt(cluster, worker, slot, attempt); recorded[name] {
			return name
		}
	}
	return ""
}

// leavesItsWorker reports whether a node that fills its slot is being removed
// from it. The phase is written from the control plane's status, so it still
// says Removing for the moment after the removal has finished.
func leavesItsWorker(node *simplyblockv1alpha2.StorageNode) bool {
	return !node.DeletionTimestamp.IsZero() ||
		node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoving
}

// fillsSlot reports whether node is the cluster's node in this slot of worker.
// A removed node fills nothing: its object stays, and the worker is free.
//
// A node that is being deleted still fills its slot. Its backend node is on
// the worker until the deletion is through, and a replacement created beside
// it would post an add against a worker that still runs the node it replaces.
// A document waits for such a slot (leavesItsWorker). The device claims
// skip a node being deleted (deviceclaim.Conflicts), which is a different
// question: whether its devices may be named by another node, not whether its
// place may be taken.
func fillsSlot(node *simplyblockv1alpha2.StorageNode, cluster, worker string, slot int32) bool {
	return node.Spec.ClusterRef == cluster &&
		node.Spec.WorkerNode == worker &&
		ptr.FromOrZero(node.Spec.Slot) == slot &&
		node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseRemoved
}

// slotKey is the identity a StorageNode has within its cluster, which is what
// makes the creation idempotent.
type slotKey struct {
	worker string
	slot   int32
}

// liveNodes is the reader the step that creates nodes sees StorageNodes
// through: the API server where the reconciler was given a reader of it, and
// the cache otherwise.
//
// The step decides from the nodes that exist, and the cache is behind in the
// two moments that matter. A node the pass before created is not in it yet, so
// a pass that failed to record that node could not tell it from a slot that is
// empty. A migration that has just re-pointed a node still shows it on the
// worker it left, so a growth document for that worker counted the node and
// built nothing. Both are one list read per pass of a step that runs for the
// minutes an expansion takes, over the handful of nodes a namespace holds.
func (r *ClusterDeploymentConfigReconciler) liveNodes() client.Reader {
	if r.Uncached != nil {
		return r.Uncached
	}
	return r.Client
}

// nodesOfCluster indexes the cluster's existing nodes by the slot each fills,
// and names every StorageNode of the namespace that has an object, whatever it
// fills. Read from the API server (liveNodes).
func (r *ClusterDeploymentConfigReconciler) nodesOfCluster(
	ctx context.Context, namespace, cluster string,
) (map[slotKey]*simplyblockv1alpha2.StorageNode, map[string]struct{}, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.liveNodes().List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return nil, nil, fmt.Errorf("listing the cluster's nodes: %w", err)
	}
	filled := map[slotKey]*simplyblockv1alpha2.StorageNode{}
	byName := make(map[string]struct{}, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		byName[node.Name] = struct{}{}
		slot := ptr.FromOrZero(node.Spec.Slot)
		if !fillsSlot(node, cluster, node.Spec.WorkerNode, slot) {
			continue
		}
		filled[slotKey{worker: node.Spec.WorkerNode, slot: slot}] = node
	}
	return filled, byName, nil
}

// slotsPerWorker is how many storage nodes a worker runs, which is one per socket
// per nodesPerSocket.
func slotsPerWorker(cluster *simplyblockv1alpha2.StorageCluster) int32 {
	workload := cluster.Spec.StorageNodes
	if workload == nil {
		return 1
	}
	return slotsOf(workload.SocketsToUse, workload.NodesPerSocket)
}

// slotsOf is the same arithmetic against the fields themselves, because the
// document states the layout on its cluster template and the cluster states it
// on its node workload, and a deployment counted by one rule and built by
// another is a deployment whose validation means nothing.
func slotsOf(socketsToUse []string, nodesPerSocket *int32) int32 {
	sockets := int32(len(socketsToUse))
	if sockets == 0 {
		// An empty list means socket 0 alone (design-storagenode.md §5.1).
		sockets = 1
	}
	perSocket := int32(1)
	if nodesPerSocket != nil && *nodesPerSocket > 0 {
		perSocket = *nodesPerSocket
	}
	return sockets * perSocket
}

// buildNode resolves the document's shorthands into one node.
//
// Nothing on the node refers back to the config, which is what makes the document
// safe to delete: the sizing is the cluster's, copied in, and the devices are the
// group's, expanded into one list.
func (r *ClusterDeploymentConfigReconciler) buildNode(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	cluster *simplyblockv1alpha2.StorageCluster,
	set simplyblockv1alpha2.NodeSet,
	group simplyblockv1alpha2.NodeGroup,
	worker string,
	slot int32,
) *simplyblockv1alpha2.StorageNode {
	socket, index := decomposeSlot(cluster, slot)

	node := &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nodeName(cluster.Name, worker, slot),
			Namespace: config.Namespace,
			Labels: map[string]string{
				"storage.simplyblock.io/cluster": cluster.Name,
				// A worker's name can be longer than a label value, and
				// the API server refuses the whole object for it.
				simplyblockv1alpha2.DeviceLabelWorker: workerLabelValue(worker),
			},
		},
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			ClusterRef: cluster.Name,
			NodeSet:    set.Name,
			WorkerNode: worker,
			SocketID:   socket,
			NodeIndex:  ptr.To(index),
			Slot:       ptr.To(slot),
			Config: simplyblockv1alpha2.StorageNodeConfig{
				// Two of the cluster's three sizing values are copied onto the
				// node, so it records the layout it was built with and the
				// operator can re-size one node at a time during a hardware
				// upgrade. maxSubsystemCount is read from the cluster instead
				// (design-storagenode.md §3.1).
				Sizing: simplyblockv1alpha2.StorageNodeSizing{
					VCPUCount:        cluster.Spec.VCPUCount,
					MinHugePagesSize: cluster.Spec.MinHugePagesSize,
				},
				// A node joining a cluster that already exists is an expansion,
				// which the control plane reads as a request to rebalance onto it
				// rather than to treat it as part of an initial layout. A growth
				// document is exactly that case.
				Expand:      expansionOf(config),
				DeviceNames: listedDevicesOf(group),
				// The NICs are the node's own: a fleet's workers do not agree on
				// what their NICs are called, and the node-add is made per node.
				MgmtInterface:  group.MgmtInterface,
				DataInterfaces: group.DataInterfaces,
				FailureDomain:  group.FailureDomain,
				// Deprecated, and still carried for the release it is kept.
				SpdkSystemMemory: group.SpdkSystemMemory, //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
				// The core ids this group's machines hold back. It reaches the
				// node's own entry in the per-node ConfigMap, which is where a
				// per-node value has somewhere to go: the pod's environment
				// variable is one object's for every worker it schedules.
				ReservedSystemCPU: group.ReservedSystemCPU,
				JournalManager:    group.JournalManager,
				// The two SPDK slots of spec.images. They are the document's
				// statement for the whole fleet and land per node, because the
				// fields are per node so that a later rollout can walk it one
				// machine at a time.
				SpdkImage:                imageOf(config, spdkSlot),
				SpdkImagePullPolicy:      pullPolicyOf(config, spdkSlot),
				SpdkProxyImage:           imageOf(config, spdkProxySlot),
				SpdkProxyImagePullPolicy: pullPolicyOf(config, spdkProxySlot),
			},
		},
	}
	return node
}

// The two slots of spec.images a node is built from, as accessors rather than as
// a switch, so that a slot added later is one function and not a case in four.
func spdkSlot(images *simplyblockv1alpha2.DeploymentImages) *simplyblockv1alpha2.ImageSpec {
	return images.SPDK
}

func spdkProxySlot(images *simplyblockv1alpha2.DeploymentImages) *simplyblockv1alpha2.ImageSpec {
	return images.SPDKProxy
}

// imageOf and pullPolicyOf read one slot, or the zero value when the document
// states no images or not that slot. The zero value is what the expansion writes
// for an unstated slot, so the field downstream keeps its own default rather than
// being overridden with nothing.
func imageOf(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	slot func(*simplyblockv1alpha2.DeploymentImages) *simplyblockv1alpha2.ImageSpec,
) string {
	if spec := imageSlot(config, slot); spec != nil {
		return string(spec.Image)
	}
	return ""
}

func pullPolicyOf(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	slot func(*simplyblockv1alpha2.DeploymentImages) *simplyblockv1alpha2.ImageSpec,
) corev1.PullPolicy {
	if spec := imageSlot(config, slot); spec != nil {
		return spec.ImagePullPolicy
	}
	return ""
}

func imageSlot(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
	slot func(*simplyblockv1alpha2.DeploymentImages) *simplyblockv1alpha2.ImageSpec,
) *simplyblockv1alpha2.ImageSpec {
	if config.Spec.Images == nil {
		return nil
	}
	return slot(config.Spec.Images)
}

// decomposeSlot renders a slot as the socket and the position within it, which is
// the pair a print column shows. Nothing but those columns reads either.
func decomposeSlot(
	cluster *simplyblockv1alpha2.StorageCluster, slot int32,
) (socket string, index int32) {
	workload := cluster.Spec.StorageNodes
	perSocket := int32(1)
	if workload != nil && workload.NodesPerSocket != nil && *workload.NodesPerSocket > 0 {
		perSocket = *workload.NodesPerSocket
	}

	position := slot / perSocket
	index = slot % perSocket
	if workload != nil && int(position) < len(workload.SocketsToUse) {
		return workload.SocketsToUse[position], index
	}
	return fmt.Sprintf("%d", position), index
}

// expansionOf reports whether the nodes this document creates are joining a
// cluster that already exists.
//
// The control plane reads the flag as a request to rebalance onto the new node
// rather than to treat it as part of an initial layout, so a growth document's
// nodes have to carry it: they are by definition an addition to an active
// cluster. A document that creates its own cluster is the initial layout, and
// leaves it unset.
func expansionOf(config *simplyblockv1alpha2.ClusterDeploymentConfig) *bool {
	if config.Spec.ClusterRef == "" {
		return nil
	}
	return ptr.To(true)
}

// listedDevicesOf is the group's devices as a node's spec.config.deviceNames:
// unset when the group names none, which leaves the node every eligible device
// of its worker. An empty list would name no device.
func listedDevicesOf(group simplyblockv1alpha2.NodeGroup) *[]string {
	devices := devicesOf(group)
	if len(devices) == 0 {
		return nil
	}
	return &devices
}

// devicesOf expands a group's device selection into the one list a node carries.
// Both members expand into the same field, which takes a PCI address and a device
// path alike.
func devicesOf(group simplyblockv1alpha2.NodeGroup) []string {
	if group.Devices == nil {
		return nil
	}
	if len(group.Devices.NVMe) > 0 {
		return group.Devices.NVMe
	}
	return group.Devices.Block
}

// DeviceClassOf reads the class off the document's groups, which is where it is
// stated: the device lists already say which class the deployment uses, so
// spec.cluster does not restate it.
//
// It is exported because admission asks the same question before the document
// becomes immutable (design-clusterdeploymentconfig.md §5.1), and a second
// reading of the groups would be free to disagree with this one.
func DeviceClassOf(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
) simplyblockv1alpha2.StorageClusterDeviceClass {
	for _, set := range config.Spec.NodeSets {
		for _, group := range set.Groups {
			if group.Devices == nil {
				continue
			}
			if len(group.Devices.NVMe) > 0 {
				return simplyblockv1alpha2.StorageClusterDeviceClassNVMe
			}
			if len(group.Devices.Block) > 0 {
				return simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock
			}
		}
	}
	// A document whose groups name no devices at all describes a cluster whose
	// class nothing states. NVMe is what the cluster's own field defaults to, and
	// stamping it explicitly here would be inventing a fact the document does not
	// carry.
	return ""
}

// TargetClusterName is the cluster the document acts on, whichever way it names
// one, and empty for a document that names none. It is exported for the reason
// DeviceClassOf is.
func TargetClusterName(config *simplyblockv1alpha2.ClusterDeploymentConfig) string {
	if config.Spec.ClusterRef != "" {
		return config.Spec.ClusterRef
	}
	if config.Spec.Cluster != nil {
		return config.Spec.Cluster.Name
	}
	return ""
}

// targetClusterName is TargetClusterName as the expansion needs it, where a
// document naming no cluster is a refusal rather than an empty string.
func targetClusterName(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (string, error) {
	if name := TargetClusterName(config); name != "" {
		return name, nil
	}
	return "", refusef(ClusterNotFound,
		"the document neither names an existing cluster nor describes one to create")
}

// nodeNameFormula names one node, from the cluster, the worker, and the slot
// (design-storagenode.md §3.1). All three are in the name's text while it fits and
// in its digest once the limit below forces a truncation, so two nodes differing
// only by worker never collide either way.
//
// The name is stable across a migration because Kubernetes never renames an
// object, not because the worker is kept out of it: a migration re-points
// spec.workerNode on the node that exists. So a node built on one worker and
// migrated to another keeps a name describing where it was built, and
// spec.workerNode rather than the name is where the current host is read.
//
// The limit is a label's 63 bytes and not the 253 an object name may be, because
// the name travels: the StorageDevice mirror writes it into
// storage.simplyblock.io/node on every device of the node. §19.1 of
// design-api-upgrade.md is the rule, and the arithmetic is not academic — a
// regional cluster name and a worker a cloud named after its fully qualified
// domain name are 68 bytes between them, so the overflow is what ordinary inputs
// produce rather than what a long one does.
//
// Shortening the limit does not strand the nodes of a cluster that already has
// some. A name that fitted the wider limit is returned unchanged whenever it also
// fits this one, and createNodes finds what exists by the worker and slot its spec
// records rather than by re-deriving the name — which is also why idempotent
// re-expansion rests on the spec rather than on this formula.
var nodeNameFormula = kube.Formula{Limit: kube.MaxLabelValueLength}

func nodeName(cluster, worker string, slot int32) string {
	return nodeNameFormula.Derive(cluster, worker, fmt.Sprintf("%d", slot)).Value
}

// nodeNameAt is the name a slot's node takes on the given attempt. The first is
// nodeName. The later ones are for a slot whose earlier names are held by nodes
// that moved to another worker or were removed, and say which refill of the
// slot the node is.
func nodeNameAt(cluster, worker string, slot int32, attempt int) string {
	if attempt == 0 {
		return nodeName(cluster, worker, slot)
	}
	return nodeNameFormula.Derive(cluster, worker, fmt.Sprintf("%d", slot), fmt.Sprintf("r%d", attempt)).Value
}

// recordCluster writes which cluster the expansion produced or joined.
func (r *ClusterDeploymentConfigReconciler) recordCluster(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig, name string,
) error {
	return r.writeStatus(ctx, config,
		func(status *simplyblockv1alpha2.ClusterDeploymentConfigStatus) {
			status.ClusterRef = name
		})
}

// recordNodes writes which nodes it created. It is a record rather than a
// dependency: nothing resolves it after the expansion.
func (r *ClusterDeploymentConfigReconciler) recordNodes(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig, names []string,
) error {
	return r.writeStatus(ctx, config,
		func(status *simplyblockv1alpha2.ClusterDeploymentConfigStatus) {
			status.NodeRefs = names
		})
}

// nodeBeingProvisioned describes a node the document created whose add is on
// its way under a deadline of its own, or "" when there is none. The
// description is what the document reports it is waiting on: the node, its
// phase, the step it is in, and the node's own message.
//
// Only such a node holds the step's deadline, because only then is the wait
// the add's and bounded by somebody. The steps that count are the ones the
// cap and the add produce (stepOfTheAdd). A node held in a configuration or
// network check is waiting on an administrator, for as long as a day, and a
// node that is Pending or Provisioning with no step, or with a step whose
// deadline has passed, is waiting on nothing that ends: one the control plane
// recorded and never finished creating, one nobody has reconciled. Those run
// the step's deadline as before, and so does any node that has stopped short
// of Online (Failed, Offline). activateLate is what finishes the deployment if
// they come online afterward.
func (r *ClusterDeploymentConfigReconciler) nodeBeingProvisioned(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (string, error) {
	var waiting string
	for _, name := range config.Status.NodeRefs {
		node, err := r.nodeOnRecord(ctx, config.Namespace, name)
		if err != nil {
			return "", err
		}
		if node == nil {
			continue
		}
		switch node.Status.Phase {
		case simplyblockv1alpha2.StorageNodePhaseOnline:
		case "", simplyblockv1alpha2.StorageNodePhasePending, simplyblockv1alpha2.StorageNodePhaseProvisioning:
			step := simplyblockv1alpha2.StorageNodeStep(node.Status.Step.State)
			deadline, bounded := node.Status.Step.KubeDeadline()
			if !stepOfTheAdd(step) || !bounded || !deadline.After(time.Now()) {
				return "", nil
			}
			if waiting == "" {
				waiting = fmt.Sprintf("StorageNode %s is %s in step %s",
					name, phaseOrPending(node.Status.Phase), step)
				if node.Status.Message != "" {
					waiting += ": " + node.Status.Message
				}
			}
		default:
			return "", nil
		}
	}
	return waiting, nil
}

// stepOfTheAdd reports a provisioning step that is part of a node add on its
// way: the wait for a slot under the cluster's cap, the add itself, and the
// wait for the worker the add rebooted. The checks ahead of them wait on what
// an administrator has yet to supply, which is not the add taking its time.
func stepOfTheAdd(step simplyblockv1alpha2.StorageNodeStep) bool {
	switch step {
	case simplyblockv1alpha2.StorageNodeStepAwaitingSlot,
		simplyblockv1alpha2.StorageNodeStepPosting,
		simplyblockv1alpha2.StorageNodeStepResolving,
		simplyblockv1alpha2.StorageNodeStepAwaitingWorker:
		return true
	default:
		return false
	}
}

// phaseOrPending names a node's phase, and one the node controller has not
// reported yet as Pending, which is what it is.
func phaseOrPending(phase simplyblockv1alpha2.StorageNodePhase) simplyblockv1alpha2.StorageNodePhase {
	if phase == "" {
		return simplyblockv1alpha2.StorageNodePhasePending
	}
	return phase
}

// everyNodeRefOnline reports whether the nodes the document created are all
// Online, and there is at least one. A node somebody removed is not waited for,
// as in the step; a document with none left has no cluster to activate.
func (r *ClusterDeploymentConfigReconciler) everyNodeRefOnline(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (bool, error) {
	found := 0
	for _, name := range config.Status.NodeRefs {
		node, err := r.nodeOnRecord(ctx, config.Namespace, name)
		if err != nil {
			return false, err
		}
		if node == nil {
			continue
		}
		if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseOnline {
			return false, nil
		}
		found++
	}
	return found > 0, nil
}

// rearmActivating moves the Activating step's deadline a full step ahead. It is
// written only once half of it is spent, not on every pass.
func (r *ClusterDeploymentConfigReconciler) rearmActivating(
	ctx context.Context, config *simplyblockv1alpha2.ClusterDeploymentConfig,
) error {
	if deadline, has := config.Status.Step.KubeDeadline(); has && time.Until(deadline) >= activatingDeadline/2 {
		return nil
	}
	rearmed := metav1.NewTime(time.Now().Add(activatingDeadline))
	return r.recordStep(ctx, config, stepActivating, &rearmed)
}

// workerLabelValue is a worker's name as a label value: as it is when it fits,
// cut and given a digest when it does not. It is the formula the node
// controllers label a migrated node and its devices with, so the three agree.
func workerLabelValue(worker string) string {
	return kube.Formula{Kind: kube.LabelValue}.Derive(worker).Value
}
