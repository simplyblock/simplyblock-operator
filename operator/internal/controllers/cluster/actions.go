// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What each step of each action does, and how it knows it is finished.
//
// Every entry here obeys the same two rules, and both come from §6.2:
//
//   - A step completes on a state, not on a transition. The "finished" half of
//     each step is a predicate over what the control plane reports now, never
//     an observation of a change, because a coalescing stream delivers current
//     truth rather than an edit log and a cluster that moved through three
//     states between two readings arrives as the last one once.
//   - A call is skipped when its target is already at or past the state that
//     call would produce. That is what makes a step recorded without its side
//     effect having fired safe to re-enter: the re-entry reads the state and
//     either acts or advances, so the question a `triggered` flag answers is
//     one this controller never asks.
//
// design-storagecluster.md §6.3 and §6.4 are the specification.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/stepclaim"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
	"github.com/simplyblock/simplyblock-operator/internal/erasurecoding"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// perform runs one step of one action and reports whether it has finished.
//
// A step that has not finished is waiting on the control plane, and the caller
// requeues. An ordinary error is retried; a terminalStepError is not.
func (r *StorageClusterOpsReconciler) perform(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, current step,
) (bool, error) {
	clusterID, err := r.clusterUUIDFor(ctx, ops)
	if err != nil {
		return false, err
	}

	if ops.Spec.Action == simplyblockv1alpha2.StorageClusterOpsActionSwitchWriteProtection {
		return r.switchWriteProtection(ctx, ops, clusterID, current)
	}

	switch current {
	case stepRequesting:
		return r.request(ctx, ops, clusterID)
	case stepAwaiting:
		return r.await(ctx, ops, clusterID)
	case stepShuttingDown:
		return r.shutDownCluster(ctx, ops, clusterID)
	case stepStarting:
		return r.startCluster(ctx, ops, clusterID)
	case stepCheckingPeers, stepShuttingDownNode, stepRefreshingPod,
		stepAwaitingPod, stepRestartingNode, stepRebalancing:
		return r.performNodeStep(ctx, ops, clusterID, current)
	default:
		return false, fatalf("step %s belongs to no action this operator runs", current)
	}
}

// request issues the one call the five single-call actions make. Each is
// skipped when the cluster is already where the call would put it, which is
// what makes re-entering the step after a crash harmless, and each is made
// under a claim on the step, which is what stops a pass reading the step from
// a cache that has not seen the previous pass leave it from making it again.
func (r *StorageClusterOpsReconciler) request(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	log := logf.FromContext(ctx)

	var call func() error
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageClusterOpsActionActivate:
		reading, err := r.clusterReading(ctx, clusterID)
		if err != nil {
			return false, err
		}
		// A cluster an activation already brought up is where the call would
		// put it (utils.ClusterActivated), and the control plane refuses only an
		// active one: on a degraded cluster, which a seed is until its third
		// node joins, it would run the whole re-activation on a cluster that is
		// serving. A cluster in_activation is past where the call would put it
		// too: an attempt is running, and the control plane would run a second
		// one beside it rather than refuse it. Awaiting is where that attempt
		// is waited on, and where a failed one is requested again.
		if utils.ClusterActivated(reading.Status) || reading.Status == utils.ClusterStatusInActivation {
			return true, nil
		}
		// Both gates after the check above rather than before it, so that an
		// Activate of a cluster that is already serving is never held: they
		// exist to stop a layout being brought up wrong, and a live cluster's
		// layout is already a fact. The failure-domain gate ran first, and an
		// Activate of a serving cluster whose domains held unequal hosts, as
		// they do while workers are being added, stayed in Requesting with the
		// cluster's lock until its deadline and failed.
		if ready, err := r.failureDomainsReady(ctx, ops); err != nil || !ready {
			return false, err
		}
		if ready, err := r.stripeNodesReady(ctx, ops, ActivationKindOf(reading.Status)); err != nil || !ready {
			return false, err
		}
		call = func() error {
			if err := r.API.Activate(ctx, clusterID); err != nil {
				return fmt.Errorf("activate cluster %s: %w", ops.Spec.ClusterRef, err)
			}
			return nil
		}

	case simplyblockv1alpha2.StorageClusterOpsActionExpand:
		// An expansion has no state of its own to skip on: a cluster is active
		// before it and active after it, so the only guard is the step record
		// (§13, Q1 leaves what an expansion takes as a parameter open).
		call = func() error {
			if err := r.API.Expand(ctx, clusterID); err != nil {
				return fmt.Errorf("expand cluster %s: %w", ops.Spec.ClusterRef, err)
			}
			return nil
		}

	case simplyblockv1alpha2.StorageClusterOpsActionShutdown:
		down, err := r.clusterShutDown(ctx, clusterID)
		if err != nil || down {
			return down, err
		}
		took, err := r.shutdownCallTook(ctx, ops, clusterID)
		if err != nil || took {
			return took, err
		}
		call = func() error {
			if err := r.API.Shutdown(ctx, clusterID); err != nil {
				return fmt.Errorf("shut down cluster %s: %w", ops.Spec.ClusterRef, err)
			}
			return nil
		}

	case simplyblockv1alpha2.StorageClusterOpsActionStart:
		active, err := r.clusterActive(ctx, clusterID)
		if err != nil {
			return false, err
		}
		if active {
			return true, nil
		}
		call = func() error {
			if err := r.API.Start(ctx, clusterID); err != nil {
				return fmt.Errorf("start cluster %s: %w", ops.Spec.ClusterRef, err)
			}
			return nil
		}

	case simplyblockv1alpha2.StorageClusterOpsActionCancelTask:
		return r.requestCancel(ctx, ops, clusterID)

	case simplyblockv1alpha2.StorageClusterOpsActionGrowDevices:
		return r.requestGrowDevices(ctx, ops, clusterID)

	default:
		return false, fatalf("action %s does not issue a request", ops.Spec.Action)
	}

	claimed, err := r.once(ctx, ops, call)
	if err != nil || !claimed {
		return false, err
	}
	log.Info("the action was accepted by the control plane",
		"operation", ops.Name, "action", ops.Spec.Action, "cluster", ops.Spec.ClusterRef)
	return true, nil
}

// requestGrowDevices grows every lblk data device of the cluster by the same
// factor and records the outcome.
//
// It is not issued under a claim: the call is synchronous and idempotent, so a
// pass that died after it and before its record repeats it and finds nothing
// left to grow. A refusal (a cluster that is not in lblk device mode), a
// shrunk block device, and a device that stopped the growth are final; any
// other failure is retried.
func (r *StorageClusterOpsReconciler) requestGrowDevices(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	growth, err := r.API.GrowDevices(ctx, clusterID)
	if err != nil {
		var refusal *ControlPlaneError
		if errors.As(err, &refusal) && refusal.Status == http.StatusConflict {
			return false, fatalf("the control plane refused to grow the devices of cluster %s: %s",
				ops.Spec.ClusterRef, webapi.ErrorDetail([]byte(refusal.Body)))
		}
		return false, fmt.Errorf("grow the devices of cluster %s: %w", ops.Spec.ClusterRef, err)
	}

	record := &simplyblockv1alpha2.ClusterDeviceGrowthStatus{
		Grown:  growth.Grown,
		Factor: strconv.FormatFloat(growth.Factor, 'f', -1, 64),
		Reason: growth.Reason,
		Errors: growth.Errors,
		Shrunk: growth.Shrunk,
	}
	if !growth.Grown {
		record.Factor = "1"
	}
	for _, d := range growth.Devices {
		record.Devices = append(record.Devices, simplyblockv1alpha2.DeviceGrowthStatus{
			DeviceID: d.DeviceID, Size: d.NewSize, UnusedBytes: d.UnusedSize,
		})
		record.UnusedBytes += d.UnusedSize
	}
	if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageClusterOpsStatus) {
		status.DeviceGrowth = record
	}); err != nil {
		return false, err
	}

	for _, id := range growth.Shrunk {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, DeviceShrunk, DeviceShrunk,
			"the block device of device %s of cluster %s is smaller than the device; shrinking is "+
				"not supported, restore the LUN to at least its previous size", id, ops.Spec.ClusterRef)
	}
	switch {
	case growth.Grown:
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, DevicesGrown, DevicesGrown,
			"%d devices of cluster %s grew by factor %s, %d bytes of the grown LUNs stay unused",
			len(record.Devices), ops.Spec.ClusterRef, record.Factor, record.UnusedBytes)
	case len(growth.Shrunk) > 0 || len(growth.Errors) > 0:
		return false, fatalf("the devices of cluster %s were not grown: %s",
			ops.Spec.ClusterRef, growth.Reason)
	default:
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, DevicesNotGrown, DevicesNotGrown,
			"the devices of cluster %s were not grown: %s", ops.Spec.ClusterRef, growth.Reason)
	}
	return true, nil
}

// requestCancel asks the control plane to stop one task. A task already gone is
// the outcome the operation asked for reached by another route, so it is
// success rather than an error, and the distinction between "canceled" and
// "finished first" lives in the events rather than in the phase.
func (r *StorageClusterOpsReconciler) requestCancel(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	if ops.Spec.CancelTask == nil || ops.Spec.CancelTask.TaskID == "" {
		return false, fatalf("action CancelTask names no task in spec.cancelTask.taskID")
	}
	taskID := ops.Spec.CancelTask.TaskID

	running, err := r.runningTask(ctx, clusterID, taskID)
	if err != nil {
		return false, err
	}
	if !running {
		return true, nil
	}
	return r.once(ctx, ops, func() error {
		if err := r.API.CancelTask(ctx, clusterID, taskID); err != nil {
			return fmt.Errorf("cancel task %s: %w", taskID, err)
		}
		return nil
	})
}

// await is the second half of the five single-call actions: the completion
// condition each of them waits on.
func (r *StorageClusterOpsReconciler) await(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageClusterOpsActionActivate:
		return r.awaitActivation(ctx, ops, clusterID)

	case simplyblockv1alpha2.StorageClusterOpsActionShutdown:
		return r.clusterShutDown(ctx, clusterID)

	case simplyblockv1alpha2.StorageClusterOpsActionCancelTask:
		// A cancel the control plane accepted is one it has started, and it
		// finishes the stopping in its own time. What is waited on is the task
		// leaving the running and pending set.
		running, err := r.runningTask(ctx, clusterID, ops.Spec.CancelTask.TaskID)
		if err != nil {
			return false, err
		}
		if !running {
			r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal,
				TaskCanceled, TaskCanceled,
				"Task %s is no longer running on cluster %s",
				ops.Spec.CancelTask.TaskID, ops.Spec.ClusterRef)
		}
		return !running, nil

	default:
		return r.clusterActive(ctx, clusterID)
	}
}

// runningTask reports whether one task is still in the control plane's running
// or pending set, from the task stream's cache once it has delivered the
// cluster's snapshot and from the control plane until then.
//
// The gate matters more here than anywhere else in this package, because a
// miss is the completion condition: an unsynced cache holds no tasks at all,
// and reading that as "the task is gone" would report every cancel complete
// the moment it was asked for.
func (r *StorageClusterOpsReconciler) runningTask(
	ctx context.Context, clusterID, taskID string,
) (bool, error) {
	scope := cpinformer.Scope{clusterID}
	if r.Tasks != nil && r.Tasks.Synced(scope) {
		task, ok := r.Tasks.Lookup(taskID)
		return ok && !task.Finished(), nil
	}

	tasks, err := r.API.Tasks(ctx, clusterID)
	if err != nil {
		return false, fmt.Errorf("read the tasks of cluster %s: %w", clusterID, err)
	}
	for _, task := range tasks {
		if task.ID == taskID {
			return !task.Finished(), nil
		}
	}
	return false, nil
}

// shutDownCluster is the first half of Restart, and startCluster the second.
// The control plane offers no restart of its own, which is what makes this the
// one action with two side effects (§6.4).
//
// Both halves wait in the step that makes the call, so this one is finished
// only once the shutdown is (clusterShutDown), and the call is made again only
// when nothing shows it took (shutdownCallTook): the sweep takes longer than
// the claim's lease, and a second sweep beside the first would chase it.
func (r *StorageClusterOpsReconciler) shutDownCluster(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	down, err := r.clusterShutDown(ctx, clusterID)
	if err != nil || down {
		return down, err
	}
	took, err := r.shutdownCallTook(ctx, ops, clusterID)
	if err != nil || took {
		return false, err
	}
	_, err = r.once(ctx, ops, func() error {
		if err := r.API.Shutdown(ctx, clusterID); err != nil {
			return fmt.Errorf("shut down cluster %s: %w", clusterID, err)
		}
		return nil
	})
	return false, err
}

// clusterShutDown is the completion condition of a cluster shutdown: the
// cluster has left active and every node the control plane's shutdown stops
// is offline.
//
// The cluster's status alone is not it. The control plane answers the call at
// once and stops the nodes one after another behind it, and the cluster is
// degraded, and then suspended, while most of them are still running: a
// shutdown read as finished there hands Start, or whoever powers the machines
// off, a cluster that is still going down (SFAM-2922).
//
// The status is still asked, so that a node list that is empty for any reason
// cannot read as a cluster with nothing left to stop.
func (r *StorageClusterOpsReconciler) clusterShutDown(
	ctx context.Context, clusterID string,
) (bool, error) {
	active, err := r.clusterActive(ctx, clusterID)
	if err != nil || active {
		return false, err
	}
	nodes, err := r.storageNodes(ctx, clusterID)
	if err != nil {
		return false, err
	}
	return len(nodesStillUp(nodes)) == 0, nil
}

// nodesStillUp lists the nodes a cluster shutdown has yet to take offline,
// each with the status it reports.
//
// A node a removal has already stopped is the removal's, and the control
// plane's shutdown passes it by (cluster_grace_shutdown skips the removal's
// shut-down statuses), so no status it reports is waited on. A node whose
// removal was only requested is still up and is stopped like any other.
func nodesStillUp(nodes []utils.NodeStatusResponse) []string {
	var up []string
	for _, node := range nodes {
		status := lower(node.Status)
		if status == utils.NodeStatusOffline ||
			(utils.NodeIsLeaving(status) && status != utils.NodeStatusPendingRemoval) {
			continue
		}
		up = append(up, fmt.Sprintf("%s (%s)", node.UUID, node.Status))
	}
	return up
}

// shutdownCallTook reports whether the current step has already made the call
// that shuts the cluster down and the cluster has left active since, which is
// the sweep that call started under way. It is asked of a shutdown that is not
// finished (clusterShutDown), to decide whether the call is made.
//
// A cluster that has left active is not by itself a shutdown under way: one
// that was degraded before the operation began still has every other node to
// stop, and nothing would stop them if the call were skipped on its status.
// The claim is what says the call was made, and the status that it took.
func (r *StorageClusterOpsReconciler) shutdownCallTook(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	claim := ops.Status.Step.Claim
	if claim == nil || claim.State != ops.Status.Step.State {
		return false, nil
	}
	active, err := r.clusterActive(ctx, clusterID)
	return !active, err
}

func (r *StorageClusterOpsReconciler) startCluster(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, clusterID string,
) (bool, error) {
	active, err := r.clusterActive(ctx, clusterID)
	if err != nil {
		return false, err
	}
	if active {
		return true, nil
	}
	_, err = r.once(ctx, ops, func() error {
		if err := r.API.Start(ctx, clusterID); err != nil {
			return fmt.Errorf("start cluster %s: %w", clusterID, err)
		}
		return nil
	})
	return false, err
}

// once makes call under a claim on the operation's current step, and reports
// whether this pass made it. A pass that loses the claim made no call: either
// another pass holds a live claim on the step, or this pass read the operation
// at a version a newer write has replaced, and the step it read may already be
// behind it. Either way it waits, and the next pass reads again.
func (r *StorageClusterOpsReconciler) once(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps, call func() error,
) (bool, error) {
	return statemachine.WithClaim(ctx, ops.Status.Step, claimLease,
		stepclaim.Writer(r.Client, ops, &ops.Status.Step), call)
}

// failureDomainsReady gates an activation on the cluster's failure domains
// holding an equal number of hosts, and reports the hold rather than failing.
//
// It is checked before the activate call ever fires and leaves the operation's
// status where it is on a refusal, so a cluster whose nodes are still arriving
// waits rather than failing. It is a no-op for a cluster that is not in
// failure-domain mode.
func (r *StorageClusterOpsReconciler) failureDomainsReady(
	ctx context.Context, ops *simplyblockv1alpha2.StorageClusterOps,
) (bool, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Name: ops.Spec.ClusterRef, Namespace: ops.Namespace}
	if err := r.Get(ctx, key, &cluster); err != nil {
		return false, err
	}
	if !ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) {
		return true, nil
	}

	hosts, err := FailureDomainHosts(ctx, r.Client, cluster.Namespace, cluster.Name)
	if err != nil {
		return false, fmt.Errorf("read the cluster's failure domains: %w", err)
	}
	reason := ActivationDomainCountViolation(erasurecoding.SchemeOf(cluster.Spec.Stripe), hosts)
	if reason == "" {
		return true, nil
	}

	r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning,
		FailureDomainNotReady, FailureDomainNotReady,
		"The activation is waiting on failure-domain readiness: %s", reason)
	return false, nil
}

// StripeParityChunks is the cluster's npcs, which is how many hosts a failure
// domain has to be able to lose. An unstated stripe is read as one parity
// chunk, matching what the control plane defaults to.
//
// It is exported for the same reason the failure-domain rules beside it are:
// the storage-node set's own activation gate asks the same question of the
// same cluster.
func StripeParityChunks(s *simplyblockv1alpha2.StripeSpec) int {
	if s == nil {
		return 1
	}
	return ptr.IntFrom(s.ParityChunks, 1)
}

// stripeDataChunks is the cluster's ndcs.
func stripeDataChunks(s *simplyblockv1alpha2.StripeSpec) int {
	if s == nil {
		return 1
	}
	return ptr.IntFrom(s.DataChunks, 1)
}

// nodeStatus is one node's control-plane status, lowercased, and whether the
// control plane still lists the node at all.
func nodeStatus(nodes []utils.NodeStatusResponse, nodeID string) (string, bool) {
	for _, node := range nodes {
		if node.UUID == nodeID {
			return lower(node.Status), true
		}
	}
	return "", false
}
