// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The tasks hold: what keeps the task runner's pod where it is while it is
// adding a storage node.
//
// The runner drives a node add as one long call. A pod replaced in the middle of
// it abandons the add after the node's SPDK pod has been started and before the
// control plane has recorded the node, and the add is started again from the
// beginning. A node drain replaces the pod without anybody asking for it, and a
// MachineConfig rollout drains every worker in turn, so an add running through
// one was restarted once per worker (OpenShift, 2026-11-25: five restarts in
// twenty-one minutes, and the deployment outlived its deadline). Each of those
// drains also moved a FoundationDB coordinator, which rolled the runner as well
// until the cluster file was mounted as a directory (clusterFileMount).
//
// While an add is in flight the runner's PodDisruptionBudget allows no
// disruption. It is released when the add has settled.
//
// A hold that only an add can end is a drain refused for as long as adds keep
// coming, and a fleet's adds follow one another without a gap. So the hold runs
// in turns: tasksHoldLimit held, then tasksHoldRelease open, for as long as an
// add is in flight. A drain waits one turn at most, and the add it interrupts
// in the open window is retried.
//
// One drain is let through at once: the drain of the worker the runner sits on,
// when that worker is still on its way into the storage plane. Joining it is
// part of adding its node (on OpenShift, the storage MachineConfigPool drains
// and reboots it), and the other adds wait for the pool behind it. A hold kept
// there is a deadlock that only its turn ends, and the next add in flight
// starts the next turn. Evicting the runner then costs one add that is retried,
// and the runner prefers a worker outside the storage plane when it comes back
// (tasksDeployment), so it does not land in the way of the next join.

package controlplane

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	// tasksHoldSinceAnnotation is on the runner's budget while a node add is in
	// flight, and says when the current run of adds began. The turns are counted
	// from it, which is what bounds the hold without the operator keeping
	// anything in memory.
	tasksHoldSinceAnnotation = "storage.simplyblock.io/node-add-hold-since"

	// tasksHoldLimit is how long the runner is held in one turn. An add takes
	// minutes, and a drain refused for an hour is a MachineConfigPool reporting
	// itself degraded.
	tasksHoldLimit = 20 * time.Minute

	// tasksHoldRunReport is how long a run of adds lasts before the control
	// plane says so. Every turn is bounded, but nothing bounds the run: a node
	// the control plane never takes out of in_creation keeps the turns coming
	// for good, and with them a runner that cannot be drained for twenty minutes
	// of every twenty-seven. A fleet's adds can legitimately run for hours, so
	// this is a notice and not a limit.
	tasksHoldRunReport = 2 * time.Hour

	// tasksHoldRelease is how long the hold then stays open before the next
	// turn. A drain that has been failing retries every five minutes and gives
	// each attempt a minute and a half, so the window has to be longer than
	// both together for the drain to be sure of landing in it.
	tasksHoldRelease = 7 * time.Minute
)

// tasksHold is the state of the hold on one pass.
type tasksHold struct {
	// since is when the current run of node adds began holding, and nil when no
	// add is in flight.
	since *time.Time
	// held is whether the runner is to be left alone on this pass.
	held bool
	// node is a storage node whose add is in flight, as namespace/name, and
	// into is how long the run has lasted. Both are for what the pass reports.
	node string
	into time.Duration
	// lifted is the worker the runner sits on when the hold is off for its
	// drain alone (runnerOnJoiningWorker), and "" otherwise.
	lifted string
}

// tasksHoldNow reads whether a node add is in flight and which turn of the hold
// the runner in the given namespace is in.
func (r *ControlPlaneReconciler) tasksHoldNow(ctx context.Context, namespace string) (tasksHold, error) {
	node, err := r.nodeAddInFlight(ctx)
	if err != nil || node == "" {
		return tasksHold{}, err
	}

	now := r.clock()
	since := now
	var live policyv1.PodDisruptionBudget
	err = r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ComponentTasks}, &live)
	if client.IgnoreNotFound(err) != nil {
		return tasksHold{}, err
	}
	if err == nil {
		// An annotation that does not parse is one nobody can have written on
		// purpose, and starting the hold again is the reading that releases it.
		if began, perr := time.Parse(time.RFC3339, live.Annotations[tasksHoldSinceAnnotation]); perr == nil {
			since = began
		}
	}
	// A run cannot have begun after now. A clock that went back, or a leader
	// change to a replica whose clock is behind, would otherwise leave the run
	// starting in the future, and the hold on until the clock caught up with it
	// and for a turn after that. The run starts again from now, and the budget
	// is written with that.
	if since.After(now) {
		since = now
	}
	into := now.Sub(since)
	hold := tasksHold{since: &since, held: heldAt(into), node: node, into: into}
	if !hold.held {
		return hold, nil
	}
	// The run of adds goes on, and so does its count: only this turn's refusal
	// is given up, so a runner that lands elsewhere is held in the same turn.
	if hold.lifted, err = r.runnerOnJoiningWorker(ctx, namespace); err != nil {
		return tasksHold{}, err
	}
	hold.held = hold.lifted == ""
	return hold, nil
}

// runnerOnJoiningWorker names the worker a task runner pod in the namespace
// sits on, when that worker is cordoned and still on its way into the storage
// plane (StorageNode.AddUnfinished), and returns "" otherwise.
//
// Both halves are needed, and together they cannot describe a worker the adds
// do not touch. A cordon alone is any drain, and refusing those is what the hold
// is for. A worker still being added that is not cordoned is not being drained,
// and the budget there protects the runner from an eviction that is not part
// of the add. The cordon comes first in every drain, the machine-config
// operator's included, so the budget is open before the eviction is asked for.
//
// A pod that is not scheduled, or whose worker the API server does not have,
// is on no worker being drained, and the hold stays as it was.
func (r *ControlPlaneReconciler) runnerOnJoiningWorker(ctx context.Context, namespace string) (string, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(namespace),
		client.MatchingLabels{appLabel: ComponentTasks}); err != nil {
		return "", err
	}
	var nodes *simplyblockv1alpha2.StorageNodeList
	for i := range pods.Items {
		worker := pods.Items[i].Spec.NodeName
		if worker == "" {
			continue
		}
		var object corev1.Node
		if err := r.Get(ctx, client.ObjectKey{Name: worker}, &object); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return "", err
			}
			continue
		}
		if !object.Spec.Unschedulable {
			continue
		}
		if nodes == nil {
			nodes = &simplyblockv1alpha2.StorageNodeList{}
			if err := r.List(ctx, nodes); err != nil {
				return "", err
			}
		}
		for j := range nodes.Items {
			if nodes.Items[j].Spec.WorkerNode == worker && nodes.Items[j].AddUnfinished() {
				return worker, nil
			}
		}
	}
	return "", nil
}

// heldAt reports whether the hold is on, that long into a run of adds. A time
// before the run began reads as its start; tasksHoldNow never hands one in.
func heldAt(into time.Duration) bool {
	if into < 0 {
		return true
	}
	return into%(tasksHoldLimit+tasksHoldRelease) < tasksHoldLimit
}

// applyTasksBudget works out the hold for this pass and writes the task
// runner's budget from it by itself. Reconcile calls it ahead of everything else a pass applies. Releasing the hold
// must not depend on the rest of the pass going through: a budget left at no
// disruption by a pass that failed further on is a drain refused with nothing
// counting its turn.
//
// It is also where a run of adds that has gone on for long is reported, once a
// pass, which the event recorder folds into one event with a count.
func (r *ControlPlaneReconciler) applyTasksBudget(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) error {
	hold, err := r.tasksHoldNow(ctx, cp.Namespace)
	if err != nil {
		return err
	}
	if hold.into >= tasksHoldRunReport {
		r.emit(cp, corev1.EventTypeWarning, NodeAddsRunningLong, fmt.Sprintf(
			"Storage nodes have been in the middle of being added since %s, and StorageNode %s still is; "+
				"the task runner is held for %s of every %s for as long as that lasts",
			hold.since.UTC().Format(time.RFC3339), hold.node,
			tasksHoldLimit, tasksHoldLimit+tasksHoldRelease))
	}
	if hold.lifted != "" {
		r.emit(cp, corev1.EventTypeNormal, NodeAddHoldLifted, fmt.Sprintf(
			"The task runner is on worker %s, which is being drained while it is still being added "+
				"as a storage node, so it is not held there; StorageNode %s is being added, and an add "+
				"interrupted by the eviction is retried", hold.lifted, hold.node))
	}
	return applyOne(ctx, r.Client, cp, r.Scheme, tasksDisruptionBudget(cp.Namespace, hold))
}

// nodeAddInFlight names a storage node the control plane is adding
// (StorageNode.AddInFlight), as namespace/name, or "" when there is none. The
// nodes of every namespace count: a StorageCluster in any namespace belongs to
// this installation, and its adds are driven by the one task runner.
func (r *ControlPlaneReconciler) nodeAddInFlight(ctx context.Context) (string, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		return "", err
	}
	for i := range nodes.Items {
		if nodes.Items[i].AddInFlight() {
			return nodes.Items[i].Namespace + "/" + nodes.Items[i].Name, nil
		}
	}
	return "", nil
}

// tasksDisruptionBudget is the task runner's budget. It always exists, so that
// raising the hold is a change to one field rather than a create racing the
// eviction it is there to refuse: no disruption while the hold is on, and one
// otherwise, which for a single replica is no budget at all.
func tasksDisruptionBudget(namespace string, hold tasksHold) *policyv1.PodDisruptionBudget {
	budget := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentTasks, Namespace: namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: ComponentTasks}},
			// A runner that is not ready is adding nothing, so the hold has
			// nothing to protect and must not keep it on a host being drained.
			UnhealthyPodEvictionPolicy: ptr.To(policyv1.AlwaysAllow),
		},
	}
	if hold.since != nil {
		budget.Annotations = map[string]string{
			tasksHoldSinceAnnotation: hold.since.UTC().Format(time.RFC3339),
		}
	}
	if hold.held {
		budget.Spec.MaxUnavailable = ptr.To(intstr.FromInt32(0))
	}
	return budget
}

// clock is the time the hold is measured against.
func (r *ControlPlaneReconciler) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// storageNodeRequests maps a StorageNode, in whichever namespace, to the
// ControlPlane that holds the install, so the hold is raised when an add is
// asked for and released when it settles rather than a steady-state pass later.
func (r *ControlPlaneReconciler) storageNodeRequests(ctx context.Context, _ client.Object) []reconcile.Request {
	holder, err := r.deploymentHolder(ctx)
	if err != nil || holder.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: holder}}
}

// nodeAddStepChanged passes the StorageNode events that can change the hold:
// a node's add beginning or ending. A node's status is written on every pass of
// its own controller, and none of those writes is a reason to reconcile the
// control plane.
func nodeAddStepChanged() predicate.Predicate {
	inStep := func(obj client.Object) bool {
		node, ok := obj.(*simplyblockv1alpha2.StorageNode)
		return ok && node.AddInFlight()
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return inStep(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return inStep(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return inStep(e.ObjectOld) != inStep(e.ObjectNew) },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
