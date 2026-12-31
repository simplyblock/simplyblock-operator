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

	atlascp "github.com/simplyblock/atlas/controlplane"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/stepclaim"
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

	var (
		call func() error
		also []func()
	)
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
		var record func()
		call, record, err = r.restartCall(ctx, ops, clusterID, nodeID, reading, 0)
		if err != nil {
			return false, err
		}
		also = append(also, record)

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
	claimed, err := r.once(ctx, ops, call, also...)
	if err != nil || !claimed {
		return false, err
	}
	return true, nil
}

// restartCall is the Restart's call to the control plane, made by Requesting and
// made again when the control plane answers `not now` (restartAnswered), with
// record, which writes status.restartCall in the claim's own patch before the
// call. before is the node as read just before the call, and reissue counts the
// calls made again, zero for the first.
//
// The record keeps the node's answer time as read before the call, so only an
// answer the control plane records afterward is read as this call's
// (restartAnswer), and the images the call asks for, so a node back on others
// is not reported as restarted (imagesAsAsked).
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) restartCall(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, clusterID, nodeID string,
	before NodeReading, reissue int32,
) (call func() error, record func(), err error) {
	// The devices the restart adds are listed on the node once it is back
	// (await), not here: the control plane may still refuse them.
	params, err := r.withDesiredImages(ctx, ops, RestartParams{
		Force:          boolValue(ops.Spec.Force),
		ReattachVolume: boolValue(ops.Spec.ReattachVolume),
		NewSsdPcie:     addedDevices(ops),
	})
	if err != nil {
		return nil, nil, err
	}
	answerBefore := ""
	if at := before.LastRestartRefusalAt; at != nil {
		answerBefore = at.UTC().Format(time.RFC3339Nano)
	}
	previous := ops.Status.RestartCall.DeepCopy()
	var written simplyblockv1alpha2.RestartCallStatus
	record = func() {
		now := metav1.Now()
		written = simplyblockv1alpha2.RestartCallStatus{
			AnswerBefore:   answerBefore,
			CalledAt:       &now,
			Reissues:       reissue,
			SpdkImage:      params.SpdkImage,
			SpdkProxyImage: params.SpdkProxyImage,
		}
		ops.Status.RestartCall = written.DeepCopy()
	}
	call = func() error {
		// ops is what the API server answered the claim's patch with. A CRD
		// installed before status.restartCall prunes the record and accepts the
		// rest, and a call made without it is one whose answer and images are
		// never read. It is held as a claim that was not stored is.
		if !restartCallStored(ops.Status.RestartCall, written) {
			return fmt.Errorf("%w: StorageNodeOps %s kept no status.restartCall",
				stepclaim.ErrClaimNotStored, client.ObjectKeyFromObject(ops))
		}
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
		answer := restartCallAnswer(r.API.RestartNode(ctx, clusterID, nodeID, params), ops.Spec.NodeRef)
		// A call made again on a `not now` that is itself answered `not now`
		// changed nothing, and the answer it was made on is still the one to
		// act on. So is one that got a 5xx or no answer: a restart it started
		// marks the node in_restart, which is waited on, and one it did not
		// start leaves nothing newer to read. The answer time is put back, so
		// the next pass reads that answer as new again and asks once more after
		// the backoff. The call still counts toward the backoff and the limit.
		// Requesting needs none of this: its claim makes the call again.
		var refused *terminalStepError
		if reissue > 0 && previous != nil && answer != nil && !errors.As(answer, &refused) {
			if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageNodeOpsStatus) {
				if status.RestartCall != nil {
					status.RestartCall.AnswerBefore = previous.AnswerBefore
				}
			}); err != nil {
				return fmt.Errorf("put back the answer the restart of node %s was asked for again on: %w",
					ops.Spec.NodeRef, err)
			}
		}
		return answer
	}
	return call, record, nil
}

// restartCallStored reports whether the record the API server answered with is
// the one written. CalledAt is compared in whole seconds, the precision a status
// timestamp is stored at.
func restartCallStored(
	answered *simplyblockv1alpha2.RestartCallStatus, written simplyblockv1alpha2.RestartCallStatus,
) bool {
	if answered == nil || answered.CalledAt == nil || written.CalledAt == nil {
		return false
	}
	return answered.AnswerBefore == written.AnswerBefore && answered.Reissues == written.Reissues &&
		answered.SpdkImage == written.SpdkImage && answered.SpdkProxyImage == written.SpdkProxyImage &&
		answered.CalledAt.Unix() == written.CalledAt.Unix()
}

// restartCallAnswer maps the control plane's answer to a restart call. The
// control plane checks a restart before it runs it in the background, and
// answers what stops it there, having changed nothing: 409 is a refusal, which
// ends the operation, and 503 is `not now`, on which the step holds with
// ActionDeferred and the call is made again. Any other answer is read as for
// every action (answered). A control plane older than sbcli#1924 answers 202
// to every restart.
//
// Regression: 2026-12-22-restart-cr-wedge.
func restartCallAnswer(err error, nodeRef string) error {
	var answer *atlascp.StatusError
	if errors.As(err, &answer) {
		switch answer.StatusCode {
		case http.StatusConflict:
			return fatalf("the control plane refused the restart of node %s: %s",
				nodeRef, refusalReason(answer.Body))
		case http.StatusServiceUnavailable:
			return blockedf(ActionDeferred, deferredCall+"the restart of node %s: %s"+deferredAgain,
				nodeRef, refusalReason(answer.Body))
		}
	}
	return answered(err, ActionDeferred, "the restart of node "+nodeRef, "")
}

// deferredCall opens the message of a step held on an answer that changed
// nothing: a 409, or a restart's 503. A step that holds on it made no call that
// the control plane may still carry out (callMayHaveGoneOut). deferredAgain
// closes it with what the step does next, which a step that outlived its
// deadline no longer does (withoutWhatIsNext).
const (
	deferredCall  = "the control plane deferred "
	deferredAgain = "; it is asked again"
)

// answered maps a control-plane answer to the step's outcome. A 409 is a call the
// control plane cannot run yet: the step holds with held and the reason, plus
// hint when there is one, and asks again until its deadline. Any other 4xx is
// final and ends the operation. A 5xx or no answer is retried. The hint comes
// before deferredAgain, so a message without what is next keeps it.
func answered(err error, held, what, hint string) error {
	var answer *atlascp.StatusError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &answer) && answer.StatusCode == http.StatusConflict:
		message := deferredCall + what + ": " + refusalReason(answer.Body)
		if hint != "" {
			message += "; " + hint
		}
		return blockedf(held, "%s", message+deferredAgain)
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
// neither, and its final message keeps the reading alone (withoutWhatIsNext), as
// it keeps a deferral without deferredAgain.
const (
	stopWaiting = ". This operation waits for the node until the step's deadline; " +
		"set spec.abort or delete the operation to stop waiting and release the node"
	askedAgain = ", and the restart is asked for again until the step's deadline"
)

// withoutWhatIsNext is a held step's message without what the step said it does
// next.
func withoutWhatIsNext(message string) string {
	for _, next := range []string{stopWaiting, askedAgain, deferredAgain} {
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
		if _, open := answeredOnline(ops, reading); open {
			_, err := r.restartAnswered(ctx, ops, clusterID, nodeID, reading)
			return false, err
		}
		if askedAgainJustNow(ops) {
			return false, nil
		}
		if err := r.landed(ctx, ops, reading); err != nil {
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
		return false, blockedf(RestartNotLanded, "%s%s", restartNotLanded(ops), stopWaiting)
	}
	return false, nil
}

// landed does what an action owes once the node reports what the action was for.
// A Restart's node must run the images the restart asked for (imagesAsAsked). A
// node back on others was started by something other than this operation's call,
// such as the control plane's own restart task, which adds no devices, so the
// images are checked before any device is listed.
//
// A Restart that added devices then lists them on the node: the control plane
// checks them before it stops the node and drops a restart it refuses, so a node
// back online from the call took them, and only now are they listed, so the
// node's pod configures them at its next start. A device listed before the call
// stayed on the list whatever the control plane made of it. Listing is
// idempotent, so a pass that crashed after it lists nothing new.
func (r *StorageNodeOpsReconciler) landed(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, reading NodeReading,
) error {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionRestart {
		return nil
	}
	if err := imagesAsAsked(ops, reading); err != nil {
		return err
	}
	if added := addedDevices(ops); len(added) > 0 {
		// An answer left at landing is a `not now` to a restart not forced
		// (answeredOnline): the call was not carried out, and the node is back
		// from another restart, which took none of the devices.
		if answer, ok := restartAnswer(ops, reading); ok {
			return fatalf("node %s is back online, but the control plane answered its restart with %q "+
				"and did not carry it out, so %s were not added; restart with them again",
				ops.Spec.NodeRef, answer, strings.Join(added, ", "))
		}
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

// imagesAsAsked ends a Restart whose node came back online on images other than
// the ones its latest call asked for. A restart task of the control plane's own
// that carried the restart on without them starts the node on what it ran
// before, and reporting that as a finished restart is what an upgrade would
// read as done. A control plane that reports no images cannot be checked.
//
// Regression: 2026-12-22-restart-cr-wedge.
func imagesAsAsked(ops *simplyblockv1alpha2.StorageNodeOps, reading NodeReading) error {
	call := ops.Status.RestartCall
	if call == nil {
		return nil
	}
	for _, pair := range [][2]string{
		{call.SpdkImage, reading.SpdkImage},
		{call.SpdkProxyImage, reading.SpdkProxyImage},
	} {
		if !sameImage(pair[0], pair[1]) {
			return fatalf("node %s is back online on %s, and its restart asked for %s",
				ops.Spec.NodeRef, pair[1], pair[0])
		}
	}
	return nil
}

// sameImage reports whether the image a node runs is the image asked for.
// The control plane stores an image behind its cluster's registry prefix, which
// the operator does not know, so a running name that ends in "/" and the asked
// name is the same image. That is the rule the control plane applies itself
// where it does not read the prefix (restart_asks_only_back). An image not asked
// for, or not reported, cannot differ.
func sameImage(asked, running string) bool {
	return asked == "" || running == "" || running == asked || strings.HasSuffix(running, "/"+asked)
}

// restartNotLanded is what a Restart's wait reads in a node that is offline after
// its restart, with no answer from the control plane to the restart.
//
// A control plane that records answers (sbcli#1924) records none for a restart
// its own restart task carries on, so a call that recorded the answer time before
// it reads no answer as a restart that task may carry on. The control plane also
// records nothing when it cannot read its task list, when another of its drivers
// holds the restart, when the record fails, or when the replica running the
// restart goes, and a control plane older than sbcli#1924 records nothing at
// all, which the reading cannot tell from none recorded. So the message says
// both. Without the record, the step cannot tell a restart that failed from one
// that has not run.
func restartNotLanded(ops *simplyblockv1alpha2.StorageNodeOps) string {
	if ops.Status.RestartCall != nil {
		return fmt.Sprintf("node %s is offline after its restart, and the control plane has "+
			"recorded no answer to the restart since it was asked for: its restart task may "+
			"carry it on, or the restart failed or has not run; the control plane's log says which",
			ops.Spec.NodeRef)
	}
	return fmt.Sprintf("node %s is offline after its restart: the restart failed or has not run, "+
		"and the control plane's log says why", ops.Spec.NodeRef)
}

// restartReissues is how many times a Restart asks for its restart again after
// `not now`. A restart that fails the same way each time, such as one whose SPDK
// pod cannot be scheduled, is then not run again. Each run holds the cluster's
// one restart at a time for minutes.
const restartReissues = 3

// reissueBackoff is how long after its latest call a Restart waits before it
// asks for the restart again the nth time: one minute, doubled for each call
// made again before it, and at most eight. Three calls made again are spread
// over at least seven minutes, which a Departing step's five-minute budget cuts
// short and an Awaiting step's thirty-minute one does not.
func reissueBackoff(n int32) time.Duration {
	const most = 8 * time.Minute
	if n < 1 {
		n = 1
	}
	if n > 4 {
		return most
	}
	return min(time.Minute<<(n-1), most)
}

// restartAnswered acts on the control plane's answer to this operation's
// restart, and reports whether there was one to act on.
//
// The control plane runs a restart in the background, and it records an answer
// on the node (sbcli#1924) for every restart that stopped where nothing else
// carries it on: a refusal, or a reason that starts with restartAnswerNotNow,
// which means call again. The answer is this operation's when the control plane
// recorded it since the operation's latest call (restartAnswer), and a node
// restarting or shutting down is waited on whatever the answer, because the
// attempt the answer stopped has been replaced.
//
// A refusal ends the operation with its reason. A `not now` is the restart asked
// for again, once for each new answer, after reissueBackoff, and at most
// restartReissues times, and the step holds with ActionDeferred until its
// deadline. No task carries such a restart on, so waiting alone does not bring
// the node back. Once the calls made again run out, the step holds with
// RestartNotLanded and the latest answer.
//
// Regression: 2026-12-22-restart-cr-wedge.
func (r *StorageNodeOpsReconciler) restartAnswered(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, clusterID, nodeID string, reading NodeReading,
) (bool, error) {
	answer, ok := restartAnswer(ops, reading)
	if !ok || reading.Status == nodeStatusInRestart || reading.Status == nodeStatusInShutdown {
		return false, nil
	}
	if !strings.HasPrefix(answer, restartAnswerNotNow) {
		return true, restartRefused(ops, answer)
	}
	made := ops.Status.RestartCall.Reissues
	if made >= restartReissues {
		return true, blockedf(RestartNotLanded, "the control plane answered the restart of node %s with %q, "+
			"and the restart was asked for again %d times%s", ops.Spec.NodeRef, answer, made, stopWaiting)
	}
	held := blockedf(ActionDeferred, "the control plane answered the restart of node %s with %q%s",
		ops.Spec.NodeRef, answer, askedAgain)
	if called := ops.Status.RestartCall.CalledAt; called != nil && time.Since(called.Time) < reissueBackoff(made+1) {
		return true, held
	}
	call, record, err := r.restartCall(ctx, ops, clusterID, nodeID, reading, made+1)
	if err != nil {
		return true, err
	}
	if _, err := r.once(ctx, ops, call, record); err != nil {
		return true, err
	}
	return true, held
}

// restartAnswer is the node's latest restart answer when it answers this
// operation: one other than the answer the node carried just before the
// operation's latest call (status.restartCall.answerBefore). An operation that
// recorded no call, or a control plane that records no answers, has none.
//
// Another caller's call made after this operation's and answered before it is
// still read as this operation's. Telling the two apart takes a record of each
// call on the control plane (sbcli#1937).
func restartAnswer(ops *simplyblockv1alpha2.StorageNodeOps, reading NodeReading) (string, bool) {
	call := ops.Status.RestartCall
	if call == nil || reading.LastRestartRefusal == "" || reading.LastRestartRefusalAt == nil {
		return "", false
	}
	if !answeredSince(*reading.LastRestartRefusalAt, call.AnswerBefore) {
		return "", false
	}
	return reading.LastRestartRefusal, true
}

// answeredSince reports whether the answer dated at was recorded since the one
// dated before, as the call wrote it (restartCall). The node keeps only its
// latest answer and never puts an older one back, so an answer with any other
// time is a later one. Comparing the times for difference rather than for order
// leaves out the clocks of the control plane's hosts, which wrote them and need
// not agree. Times are compared as instants, so one instant spelled two ways is
// one answer. Any answer is new to a call that read none before it, or one it
// cannot read.
func answeredSince(at time.Time, before string) bool {
	previous, err := time.Parse(time.RFC3339Nano, before)
	if err != nil {
		return true
	}
	return !at.Equal(previous)
}

// restartRefused ends a Restart the control plane refused for good, with its
// reason.
func restartRefused(ops *simplyblockv1alpha2.StorageNodeOps, answer string) error {
	return fatalf("the control plane refused the restart of node %s: %s", ops.Spec.NodeRef, answer)
}

// answeredOnline is the control plane's answer to a Restart's latest call
// (restartAnswer) that its node reading online does not settle, for the step
// to act on before it reads the restart as landed.
//
// sbcli hands an online node back online when it refuses its restart after the
// restart took the node's claim and before it stopped anything
// (_leave_refused_restart). A forced restart of a serving node therefore reads
// online both when it landed and when it was not carried out, and Departing,
// which saw the node leave online for the claim, cannot tell. A refusal is
// returned whatever the restart: the call did not run, and what it would add
// was not added. A `not now` is returned for a forced restart, whose node
// online is the node as it was: the restart is asked for again, as Departing
// asks for it (restartAnswered). A restart not forced was made only of an
// offline node (request), which a refused one is handed back as, so a node
// online is back from another restart, such as the control plane's own restart
// task, and lands as one: its images are checked (imagesAsAsked), and the
// devices the call would add were not added (landed).
//
// Regression: review of #1290.
func answeredOnline(ops *simplyblockv1alpha2.StorageNodeOps, reading NodeReading) (string, bool) {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionRestart {
		return "", false
	}
	answer, ok := restartAnswer(ops, reading)
	if !ok || (strings.HasPrefix(answer, restartAnswerNotNow) && !boolValue(ops.Spec.Force)) {
		return "", false
	}
	return answer, true
}

// askedAgainJustNow reports a Restart whose restart was asked for again within
// restartTakeUp. A forced restart asked for again at Awaiting, its node online
// (answeredOnline), leaves the node online until the control plane takes the
// restart up, and a node read online then has not restarted yet. Departing waits
// for that departure, and Awaiting does not, so the restart is given the time
// the control plane takes to begin one. A restart asked for again elsewhere is
// at most delayed by as much.
//
// Regression: review of #1290.
func askedAgainJustNow(ops *simplyblockv1alpha2.StorageNodeOps) bool {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionRestart {
		return false
	}
	call := ops.Status.RestartCall
	return call != nil && call.Reissues > 0 && call.CalledAt != nil && time.Since(call.CalledAt.Time) < restartTakeUp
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
// A node still online is read against the control plane's answer
// (restartAnswered). A restart that stopped before it changed anything leaves an
// online node online, and without the answer this step waited out its budget on
// it. A node that has left online departs whatever the answer, and Awaiting
// reads the answer from there.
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
	if reading.Status != nodeStatusOnline {
		return true, nil
	}
	if handled, err := r.restartAnswered(ctx, ops, clusterID, nodeID, reading); handled {
		return false, err
	}
	return false, nil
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
