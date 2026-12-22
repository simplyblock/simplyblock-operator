// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What each step of each action does, and how it knows it is finished.
//
// Every entry here obeys the same two rules, and both come from §7.2:
//
//   - A step completes on a state, not on a transition. The "finished" half of
//     each step is a predicate over what the control plane reports now, never an
//     observation of a change, because a coalescing stream delivers current truth
//     rather than an edit log and a node that moved through three states between
//     two readings arrives as the last one once.
//   - A call is skipped when its target is already at or past the state that call
//     would produce. That is what makes a step recorded without its side effect
//     having fired safe to re-enter: the re-entry reads the state and either acts
//     or advances, so the question a `triggered` flag answers is one this
//     controller never asks.
//
// The four single-step actions live here in full, and Restart is the one whose
// wait has two halves: the node leaving online, and then returning to it. The
// three multi-step actions are each a file of their own, because a drain, a
// relocation, and a maintenance window are each a workflow rather than a call.
//
// design-storagenode.md §7.3 is the specification for what is here.

package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/deviceclaim"
)

// perform runs one step of one action and reports whether it has finished.
//
// A step that has not finished is waiting on the control plane, and the caller
// requeues. An ordinary error is retried; a terminalStepError is not, and a
// blockedStepError holds with an event.
//
// It dispatches on the action rather than on the step, because two actions can
// share a step's name: Remove and HostMaintenance both run ShuttingDown, and
// each means its own thing by it.
func (r *StorageNodeOpsReconciler) perform(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, machine *statemachine.Machine[step],
) (bool, error) {
	current := machine.CurrentState()
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageNodeOpsActionRemove:
		return r.performRemoveStep(ctx, ops, machine)
	case simplyblockv1alpha2.StorageNodeOpsActionMigrate:
		return r.performMigrateStep(ctx, ops, current)
	case simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance:
		return r.performMaintenanceStep(ctx, ops, current)
	}

	switch current {
	case stepRequesting:
		return r.request(ctx, ops)
	case stepDeparting:
		return r.awaitDeparture(ctx, ops)
	case stepAwaiting:
		return r.await(ctx, ops, machine)
	default:
		return false, fatalf("step %s belongs to no action this operator runs", current)
	}
}

// request issues the one call the four single-step actions make. Each is skipped
// when the node is already where the call would put it, which is what makes
// re-entering the step after a crash harmless, and each is made under a claim on
// the step, which is what stops a pass reading the step from a cache that has
// not seen the previous pass make the call from making it again.
func (r *StorageNodeOpsReconciler) request(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (bool, error) {
	clusterID, nodeID, err := r.target(ctx, ops)
	if err != nil {
		return false, err
	}
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}

	var call func() error
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageNodeOpsActionShutdown:
		// A node in shutdown is one the call landed on: the control plane accepts
		// a shutdown and performs it on a thread, and refuses a second one with
		// 409 for as long as the first runs.
		if reading.Status == nodeStatusOffline || reading.Status == nodeStatusInShutdown {
			return true, nil
		}
		call = func() error {
			return answered(r.API.ShutdownNode(ctx, clusterID, nodeID, boolValue(ops.Spec.Force)),
				ActionDeferred, "the shutdown of node "+ops.Spec.NodeRef,
				"spec.force shuts the node down past it")
		}

	case simplyblockv1alpha2.StorageNodeOpsActionRestart:
		// A node in restart is past where the call would put it, and it is the
		// one state a re-entered step must skip on: a forced restart into a node
		// already restarting is two restarts of one node.
		if reading.Status == nodeStatusInRestart {
			return true, nil
		}
		// A node shutting down is offline once the shutdown ends, and a restart
		// of an offline node needs no force. A Restart queued behind a Shutdown
		// that was aborted while the control plane still carried it out meets the
		// node here, and is held rather than refused.
		//
		// Regression: 2026-12-22-restart-cr-wedge.
		if reading.Status == nodeStatusInShutdown {
			return false, blockedf(ActionDeferred, "node %s is shutting down, and the restart "+
				"is issued once the shutdown has ended", ops.Spec.NodeRef)
		}
		// The control plane restarts only a node that is offline unless the
		// restart is forced, and it says so nowhere a caller can see: the request
		// is accepted and the restart is dropped on the thread that would have
		// performed it. Refusing here, with the reason, is what turns an
		// operation that would report an online node as a finished restart into
		// one that says what it needs.
		if reading.Status != nodeStatusOffline && !boolValue(ops.Spec.Force) {
			return false, fatalf("node %s is %s, and the control plane restarts only "+
				"a node that is offline unless the restart is forced; "+
				"shut the node down first, or set spec.force",
				ops.Spec.NodeRef, reading.Status)
		}
		call, err = r.restartCall(ctx, ops, clusterID, nodeID)
		if err != nil {
			return false, err
		}

	case simplyblockv1alpha2.StorageNodeOpsActionSuspend:
		if reading.Status == nodeStatusSuspended {
			return true, nil
		}
		call = func() error {
			return answered(r.API.Suspend(ctx, clusterID, nodeID),
				ActionDeferred, "the suspension of node "+ops.Spec.NodeRef, "")
		}

	case simplyblockv1alpha2.StorageNodeOpsActionResume:
		if reading.Status == nodeStatusOnline {
			return true, nil
		}
		call = func() error {
			return answered(r.API.Resume(ctx, clusterID, nodeID),
				ActionDeferred, "the resumption of node "+ops.Spec.NodeRef, "")
		}

	default:
		return false, fatalf("action %s does not issue a single request", ops.Spec.Action)
	}
	claimed, err := r.once(ctx, ops, call)
	if err != nil || !claimed {
		return false, err
	}
	return true, nil
}

// restartCall is the Restart's call to the control plane, made by Requesting and
// made again when the control plane answers "not now" (restartAnswered).
func (r *StorageNodeOpsReconciler) restartCall(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, clusterID, nodeID string,
) (func() error, error) {
	// The devices the restart adds are listed on the node once it is back
	// (await), not here: the control plane may still refuse them.
	params, err := r.withDesiredImages(ctx, ops, RestartParams{
		Force:          boolValue(ops.Spec.Force),
		ReattachVolume: boolValue(ops.Spec.ReattachVolume),
		NewSsdPcie:     addedDevices(ops),
	})
	if err != nil {
		return nil, err
	}
	return func() error {
		if added := params.NewSsdPcie; len(added) > 0 {
			node, err := r.node(ctx, ops)
			if err != nil {
				return err
			}
			if err := r.refuseClaimedDevices(ctx, node, node.Spec.WorkerNode,
				deviceclaim.Listing(added), "the restart would add "+strings.Join(added, ", "),
				"The restart was not issued. Delete the other cluster's node that claims them, or add other devices"); err != nil {
				return err
			}
		}
		return answered(r.API.RestartNode(ctx, clusterID, nodeID, params),
			ActionDeferred, "the restart of node "+ops.Spec.NodeRef, "")
	}, nil
}

// answered maps a control-plane answer to the step's outcome. A 409 is a call the
// control plane cannot run yet: the step holds with held and the reason, plus
// hint when there is one, and asks again until its deadline. Any other 4xx is
// final and ends the operation. A 5xx or no answer is retried.
func answered(err error, held, what, hint string) error {
	var answer *ControlPlaneError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &answer) && answer.Status == http.StatusConflict:
		message := fmt.Sprintf("the control plane deferred %s: %s; it is asked again",
			what, refusalReason(answer.Body))
		if hint != "" {
			message += ", and " + hint
		}
		return blockedf(held, "%s", message)
	case refused(err):
		return fatalf("the control plane refused %s: %v", what, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// restartTakeUp is how long the control plane may take to begin a restart it
// accepted. It marks the node in_restart seconds after it answers, so a
// restart's wait that still reads the node offline a minute in is reading a
// restart that failed or has not run.
const restartTakeUp = time.Minute

// stopWaiting and askedAgain are what a Restart's wait says it does next, after
// what it read: wait for the node, or ask for the restart again. They are kept
// apart from the reading, because an operation that fails at its deadline does
// neither, and its final message keeps the reading alone (withoutWhatIsNext).
const (
	stopWaiting = ". This operation waits for the node until the step's deadline; " +
		"set spec.abort or delete the operation to stop waiting and release the node"
	askedAgain = ", and the restart is asked for again until the step's deadline"
)

// withoutWhatIsNext is a held step's message without what the step said it does
// next.
func withoutWhatIsNext(message string) string {
	for _, next := range []string{stopWaiting, askedAgain} {
		message = strings.TrimSuffix(message, next)
	}
	return message
}

// await is the completion condition of the four single-step actions, read against
// the control plane's current answer rather than against a transition it might
// have missed.
//
// A Restart also reads the control plane's answer to its restart
// (restartAnswered). With no answer, a node offline a minute into the step is
// reported with RestartNotLanded, which says what the step reads and how to stop
// waiting, and the step holds until its deadline. It neither fails there nor
// restarts the node: a control plane that records answers records none while
// its own restart task carries the restart on, and one that records none cannot
// be told apart from a restart still starting.
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) await(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, machine *statemachine.Machine[step],
) (bool, error) {
	clusterID, nodeID, err := r.target(ctx, ops)
	if err != nil {
		return false, err
	}
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}

	wanted, ok := completionStatus[ops.Spec.Action]
	if !ok {
		return false, fatalf("action %s declares no completion condition", ops.Spec.Action)
	}
	if reading.Status == wanted {
		if err := r.landed(ctx, ops); err != nil {
			return false, err
		}
		return true, nil
	}
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionRestart {
		return false, nil
	}
	if handled, err := r.restartAnswered(ctx, ops, clusterID, nodeID, reading); handled {
		return false, err
	}
	if reading.Status == nodeStatusOffline && inStepFor(machine) >= restartTakeUp {
		return false, blockedf(RestartNotLanded, "%s%s", restartNotLanded(ops, reading), stopWaiting)
	}
	return false, nil
}

// landed does what an action owes once the node reports what the action was for.
// A Restart that added devices lists them on the node: the control plane checks
// them before it stops the node and drops a restart it refuses, so a node back
// online took them, and only now are they listed, so the node's pod configures
// them at its next start. A device listed before the call stayed on the list
// whatever the control plane made of it. Listing is idempotent, so a pass that
// crashed after it lists nothing new.
func (r *StorageNodeOpsReconciler) landed(ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps) error {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionRestart {
		return nil
	}
	if added := addedDevices(ops); len(added) > 0 {
		node, err := r.node(ctx, ops)
		if err != nil {
			return err
		}
		if err := r.refuseClaimedDevices(ctx, node, node.Spec.WorkerNode, deviceclaim.Listing(added),
			"node "+node.Name+" is back online with "+strings.Join(added, ", "),
			"They are not listed in its spec.config.deviceNames, so its next start does not "+
				"configure them. Delete the other cluster's node that claims them, then restart with them again"); err != nil {
			return err
		}
	}
	return r.listNodeDevices(ctx, ops, addedDevices(ops))
}

// restartNotLanded is what a Restart's wait reads in a node that is offline after
// its restart, with no answer from the control plane to the restart.
func restartNotLanded(ops *simplyblockv1alpha2.StorageNodeOps, reading NodeReading) string {
	if reading.LastRestartRefusal != nil {
		return fmt.Sprintf("node %s is offline after its restart, and the control plane recorded "+
			"no answer to the restart, which leaves the restart to its own restart task",
			ops.Spec.NodeRef)
	}
	return fmt.Sprintf("node %s is offline after its restart: the restart failed or has not run, "+
		"and the control plane's log says why", ops.Spec.NodeRef)
}

// restartNotNow starts a restart answer that says to call again, as the control
// plane spells it (StorageNode.RESTART_NOT_NOW_PREFIX). Any other answer is a
// refusal.
const restartNotNow = "not now: "

// restartAnswerSlack is how much earlier than the operation's start a restart
// answer may be dated and still be read as this operation's. The answer is dated
// by the control plane's clock and the start by the operator's, and 30 seconds
// is far more than the skew of two clocks kept by NTP while far less than the
// time between two operations on one node.
const restartAnswerSlack = 30 * time.Second

// restartAnswered acts on the control plane's answer to this operation's
// restart, and reports whether there was one to act on.
//
// The control plane runs a restart in the background, and it records an answer
// on the node (sbcli#1924) for every restart that stopped where nothing else
// carries it on: a refusal, or a reason that starts with restartNotNow, which
// means call again. A refusal ends the operation with its reason. A "not now"
// is the restart asked for again, once per claim lease, while no restart or
// shutdown of the node is under way, and the step holds with ActionDeferred
// until its deadline. No task carries such a restart on, so waiting alone does
// not bring the node back.
//
// The answer is this operation's when it is dated after the operation started
// (restartAnswer). The time of the operation's latest call is not kept, so a
// "not now" to an earlier call is still read after a later call that the control
// plane left to its restart task without an answer. The restart is then asked
// for once per claim lease while the node is offline, and the control plane
// runs such a call under the restart task it already has (sbcli's
// _take_restart_task).
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) restartAnswered(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, clusterID, nodeID string, reading NodeReading,
) (bool, error) {
	answer, ok := restartAnswer(ops, reading)
	if !ok {
		return false, nil
	}
	if !strings.HasPrefix(answer, restartNotNow) {
		return true, fatalf("the control plane refused the restart of node %s: %s", ops.Spec.NodeRef, answer)
	}
	if reading.Status == nodeStatusInRestart || reading.Status == nodeStatusInShutdown {
		return false, nil
	}
	call, err := r.restartCall(ctx, ops, clusterID, nodeID)
	if err != nil {
		return true, err
	}
	if _, err := r.once(ctx, ops, call); err != nil {
		return true, err
	}
	return true, blockedf(ActionDeferred, "the control plane answered the restart of node %s with %q%s",
		ops.Spec.NodeRef, answer, askedAgain)
}

// restartAnswer is the node's latest restart answer when it answers this
// operation: dated no earlier than the operation's start, less
// restartAnswerSlack. The start is a bound on the operation's first call, which
// Requesting makes after it. An answer that cannot be dated answers nothing.
func restartAnswer(ops *simplyblockv1alpha2.StorageNodeOps, reading NodeReading) (string, bool) {
	if reading.LastRestartRefusal == nil || *reading.LastRestartRefusal == "" ||
		reading.LastRestartRefusalAt == nil {
		return "", false
	}
	at, ok := controlPlaneTime(*reading.LastRestartRefusalAt)
	if !ok {
		return "", false
	}
	started := ops.CreationTimestamp.Time
	if ops.Status.StartedAt != nil {
		started = ops.Status.StartedAt.Time
	}
	if started.IsZero() || at.Before(started.Add(-restartAnswerSlack)) {
		return "", false
	}
	return *reading.LastRestartRefusal, true
}

// controlPlaneTime parses a time the control plane wrote: ISO 8601, with a "T"
// or a space between date and time, and UTC when no zone is given.
func controlPlaneTime(value string) (time.Time, bool) {
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
	} {
		if at, err := time.Parse(layout, value); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

// inStepFor is how long the machine has been in its current step: the step's
// deadline less the budget the graph gave it. It is zero for a step with no
// deadline or no budget, which reads as just entered.
func inStepFor(machine *statemachine.Machine[step]) time.Duration {
	deadline, bounded := machine.Deadline()
	budget, ok := stepBudgets[machine.CurrentState()]
	if !bounded || !ok {
		return 0
	}
	return time.Since(deadline.Add(-budget))
}

// awaitDeparture is the first of a restart's two waits: the node has left
// online, which is the observation that the restart has begun. It is a predicate
// over the current reading like every other completion, and a node reporting
// anything but online satisfies it, including a node that was offline when the
// restart was requested and has not moved yet.
//
// A stream that coalesces can deliver online before and online after without
// what was in between, and this step then waits out its budget and fails an
// operation whose restart happened. That is the trade §16 Q4 records, and it is
// the right side of it: a false failure is visible and recoverable, and the
// false success it replaces released the node's lock while the node was
// restarting.
//
// The control plane's answer is read first (restartAnswered). A restart that
// stopped before it changed anything leaves an online node online, and without
// the answer this step waited out its budget on it.
func (r *StorageNodeOpsReconciler) awaitDeparture(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) (bool, error) {
	clusterID, nodeID, err := r.target(ctx, ops)
	if err != nil {
		return false, err
	}
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}
	if handled, err := r.restartAnswered(ctx, ops, clusterID, nodeID, reading); handled {
		return false, err
	}
	return reading.Status != nodeStatusOnline, nil
}

// completionStatus is what each single-step action waits for the node to report.
// The values are the control plane's own status strings, because a backend status
// is its vocabulary rather than this group's (§7.3).
var completionStatus = map[simplyblockv1alpha2.StorageNodeOpsAction]string{
	simplyblockv1alpha2.StorageNodeOpsActionShutdown: nodeStatusOffline,
	simplyblockv1alpha2.StorageNodeOpsActionRestart:  nodeStatusOnline,
	simplyblockv1alpha2.StorageNodeOpsActionSuspend:  nodeStatusSuspended,
	simplyblockv1alpha2.StorageNodeOpsActionResume:   nodeStatusOnline,
}

// boolValue reads an optional flag, absent meaning false. Both flags this is used
// for are modifiers the control plane defaults itself, so not sending one is not
// the same as sending false — which is why the spec fields are pointers and only
// the value that was stated travels.
func boolValue(v *bool) bool { return v != nil && *v }
