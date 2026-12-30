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
		return r.clusterDown(ctx, clusterID)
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

	case simplyblockv1alpha2.StorageClusterOpsActionShutdown,
		simplyblockv1alpha2.StorageClusterOpsActionRestart:
		// A Restart's first call is the shutdown; its start is the Starting
		// step. A cluster the control plane already reports suspended has
		// accepted a shutdown, which is where the call would put it: whether
		// its nodes are down yet is what the next step waits on. A cluster that
		// is merely not active, a degraded one, has not been shut down, and
		// skipping the call there finished a Shutdown that shut nothing down.
		reading, err := r.clusterReading(ctx, clusterID)
		if err != nil {
			return false, err
		}
		if reading.Status == utils.ClusterStatusSuspended {
			return true, nil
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
		return r.clusterDown(ctx, clusterID)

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

// clusterDown reports whether a shutdown has finished: the cluster is not
// active and none of its storage nodes is up or on its way down or up.
//
// The cluster's own status is not the answer. The control plane leaves
// `active` when the first node goes down and reports `suspended` while the
// rest are still being shut down one at a time, minutes before the last one is
// offline (lab, 2026-12-30: suspended at 56 s, the sixth node offline at 156
// s). A Shutdown read as finished there reported a cluster down that was still
// serving I/O, and a Restart issued its start into a shutdown still running.
//
// A node that is unreachable or timed out counts as down: it is not serving,
// and waiting for it to say `offline` would wait on a host that is gone.
func (r *StorageClusterOpsReconciler) clusterDown(ctx context.Context, clusterID string) (bool, error) {
	active, err := r.clusterActive(ctx, clusterID)
	if err != nil || active {
		return false, err
	}
	nodes, err := r.storageNodes(ctx, clusterID)
	if err != nil {
		return false, err
	}
	for i := range nodes {
		switch nodes[i].Status {
		case utils.NodeStatusOnline, utils.NodeStatusSuspended,
			utils.NodeStatusInShutdown, utils.NodeStatusInRestart:
			return false, nil
		}
	}
	return true, nil
}

// startCluster is a Restart's Starting step: the one start call, after which
// the operation moves to Awaiting.
//
// It finishes when the call was made rather than when the cluster is active.
// The control plane accepts a start and carries it out over several minutes,
// and a second start arriving meanwhile makes it shut the nodes down and begin
// again. Waiting here for `active` re-issued the call each time the step's
// claim lapsed, every ninety seconds, so the start never got to finish and the
// operation ran to its deadline with the cluster cycling (lab, 2026-12-30).
//
// The step is entered with every node down, so a node that is online or
// restarting is a start already under way: a pass that died after the call and
// before recording it finds that, and does not issue it again.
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
	nodes, err := r.storageNodes(ctx, clusterID)
	if err != nil {
		return false, err
	}
	for i := range nodes {
		if nodes[i].Status == utils.NodeStatusOnline || nodes[i].Status == utils.NodeStatusInRestart {
			return true, nil
		}
	}
	return r.once(ctx, ops, func() error {
		if err := r.API.Start(ctx, clusterID); err != nil {
			return fmt.Errorf("start cluster %s: %w", clusterID, err)
		}
		return nil
	})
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
