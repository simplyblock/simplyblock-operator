// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a Restart makes of the control plane's answers: the answer to its call,
// 409 for a refusal and 503 for `not now`, and the answer the control plane
// records on the node for a restart it stopped in the background
// (sbcli#1924), which a Restart reads as its own only when it was recorded since
// its latest call, whose record has to be stored. Also what it asks for again on
// `not now`, and how often, and the images a node back online runs, which are
// checked before its devices are listed.

package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aRestartAt is a Restart at the given step, entered four minutes ago, whose
// call was made five minutes ago when the node's latest answer was an hour old.
func aRestartAt(at step) *simplyblockv1alpha2.StorageNodeOps {
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, at, 4*time.Minute)
	return calledAgo(ops, 5*time.Minute, time.Now().Add(-time.Hour), 0)
}

// restartCallOf reads the operation's record of its latest restart call.
func restartCallOf(t *testing.T, r *StorageNodeOpsReconciler) *simplyblockv1alpha2.RestartCallStatus {
	t.Helper()
	call := operationRead(t, r.Client, "a-restart").Status.RestartCall
	if call == nil {
		t.Fatal("the operation recorded no restart call")
	}
	return call
}

// Regression: 2026-12-22-restart-cr-wedge (review): the control plane records
// why it refused a restart (sbcli#1924), and nothing retries that restart. The
// operation waited half an hour on a node nothing was bringing back. It fails at
// once with the reason, at either wait.
func TestARestartTheControlPlaneRefusedFailsWithTheReason(t *testing.T) {
	const refusal = "Node node-1111 cannot reserve its huge pages: 2 GiB short"
	for _, c := range []struct {
		at       step
		reported string
	}{
		{stepDeparting, nodeStatusOnline},
		{stepAwaiting, nodeStatusOffline},
	} {
		t.Run(string(c.at), func(t *testing.T) {
			api := aControlPlane().reporting(c.reported).answering(refusal, time.Now().Add(-time.Minute))
			ops := aRestartAt(c.at)
			ops.Spec.Force = ptr.To(c.reported == nodeStatusOnline)
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed {
				t.Fatalf("phase = %q (%s), want Failed on the control plane's refusal",
					got.Status.Phase, got.Status.Message)
			}
			if !strings.Contains(got.Status.Message, refusal) {
				t.Errorf("message = %q, want the control plane's reason in it", got.Status.Message)
			}
			if asked := api.asked("RestartNode"); asked != 0 {
				t.Errorf("RestartNode was issued %d time(s) into a refusal", asked)
			}
			if holder := lockHolder(t, apiClient); holder != "" {
				t.Errorf("the node is still held by %q", holder)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): an answer was read as the
// operation's when it was dated no earlier than 30 seconds before the operation
// started. A Restart queued behind one the control plane refused is admitted
// seconds after that refusal, so it read the refusal as its own and failed, at
// Departing even while its own restart ran, and let the node go mid-restart. The
// answer time read before the call now tells the two apart.
func TestARestartQueuedBehindARefusedOneDoesNotInheritItsRefusal(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline).
		answering("Node node-1111 cannot reserve its huge pages: 2 GiB short", time.Now().Add(-10*time.Second))
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepRequesting, 0)
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Fatalf("RestartNode was issued %d time(s), want the restart asked for once", asked)
	}
	refusedAt := *api.nodes[opsNodeID].LastRestartRefusalAt
	if call := operationRead(t, apiClient, "a-restart").Status.RestartCall; call == nil || call.AnswerBefore != refusedAt {
		t.Errorf("the call recorded %+v, want the answer before it dated %q", call, refusedAt)
	}

	// The operation's own restart runs, through Departing and into Awaiting.
	api.reporting(nodeStatusInRestart)
	for range 2 {
		pass(t, r, "a-restart")
		if got := operationRead(t, apiClient, "a-restart"); got.Status.Phase !=
			simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
			t.Fatalf("phase = %q at step %s (%s), want the restart awaited",
				got.Status.Phase, got.Status.Step.State, got.Status.Message)
		}
	}
	if holder := lockHolder(t, apiClient); holder != "a-restart" {
		t.Errorf("the node is held by %q during the operation's own restart", holder)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): another caller's restart
// (a rolling restart, a maintenance window, a relocation, the CLI) answered
// before this operation's call was read as this operation's answer. A refusal
// failed the operation, and a `not now` asked for the restart again. Neither
// is acted on, nor is a fresh answer read by an operation whose call recorded
// no answer time. The answer time the call read is the same answer however it
// is spelled.
func TestAnAnswerRecordedBeforeTheCallIsNotTheOperations(t *testing.T) {
	answeredAt := time.Now().Add(-20 * time.Second)
	for _, c := range []struct {
		name   string
		answer string
		// recorded is whether the call recorded the answer as the latest
		// before it. An operation started before the record existed has none.
		recorded bool
		// spelled is how the call wrote the answer time down, the control
		// plane's spelling when empty.
		spelled string
	}{
		{"a refusal before the call", "the host cannot run the node", true, ""},
		{"a not now before the call", "not now: a peer restarts", true, ""},
		{"a call that recorded no answer time", "the host cannot run the node", false, ""},
		{"an answer time spelled another way", "the host cannot run the node", true,
			answeredAt.UTC().Format("2006-01-02 15:04:05.999999999-07:00")},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOffline).answering(c.answer, answeredAt)
			ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, 4*time.Minute)
			if c.recorded {
				calledAgo(ops, 10*time.Second, answeredAt, 0)
				if c.spelled != "" {
					ops.Status.RestartCall.AnswerBefore = c.spelled
				}
			}
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
				t.Errorf("phase = %q (%s), want the operation still waiting", got.Status.Phase, got.Status.Message)
			}
			if asked := api.asked("RestartNode"); asked != 0 {
				t.Errorf("RestartNode was issued %d time(s) on an answer that is not this operation's", asked)
			}
		})
	}
}

// A guard, which passes with or without the answer being read: a `not now`
// while a restart of the node is under way is not asked again into it.
func TestANotNowWhileTheNodeRestartsIsLeftAlone(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusInRestart).answering("not now: a peer restarts", time.Now())
	r, apiClient := anOpsWorld(t, api, aRestartAt(stepAwaiting))
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")

	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) into a restart under way", asked)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): Departing read the answer
// before it read whether the node had left online, and failed on a refusal the
// control plane recorded while the restart it read as refused had moved on. A
// node that has left online departs, and Awaiting reads the answer.
func TestADepartingRestartLeavesTheAnswerToAwaiting(t *testing.T) {
	const refusal = "the host cannot run the node"
	api := aControlPlane().reporting(nodeStatusOffline).answering(refusal, time.Now().Add(-time.Minute))
	r, apiClient := anOpsWorld(t, api, aRestartAt(stepDeparting))
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning ||
		got.Status.Step.State != string(stepAwaiting) {
		t.Fatalf("phase = %q at step %s (%s), want a node that left online departed",
			got.Status.Phase, got.Status.Step.State, got.Status.Message)
	}

	pass(t, r, "a-restart")

	got = operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed ||
		!strings.Contains(got.Status.Message, refusal) {
		t.Errorf("phase = %q (%s), want Failed at Awaiting with the refusal", got.Status.Phase, got.Status.Message)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a `not now` the operation
// had already asked again on was read again after every claim lease, so each
// lease made another call, and at Departing that could restart a node that was
// serving again. A restart is asked for again once for each new answer.
func TestARestartIsAskedForAgainOncePerNewAnswer(t *testing.T) {
	const notNow = "not now: Cluster cluster-1111 is in activation"
	first := time.Now().Add(-time.Minute)
	api := aControlPlane().reporting(nodeStatusOffline).answering(notNow, first)
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, 4*time.Minute)
	r, apiClient := anOpsWorld(t, api, calledAgo(ops, 10*time.Minute, time.Now().Add(-time.Hour), 0))
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")

	if asked := api.asked("RestartNode"); asked != 1 {
		t.Fatalf("RestartNode was issued %d time(s), want the restart asked for again once", asked)
	}
	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning ||
		!strings.Contains(got.Status.Message, notNow) {
		t.Errorf("phase = %q (%s), want the operation holding with the answer", got.Status.Phase, got.Status.Message)
	}
	if !announcedReason(r, ActionDeferred) {
		t.Error("nothing says the restart was deferred")
	}
	if call := restartCallOf(t, r); call.AnswerBefore != controlPlaneStamp(first) || call.Reissues != 1 {
		t.Errorf("the call recorded answer time %q and %d calls made again, want %q and 1",
			call.AnswerBefore, call.Reissues, controlPlaneStamp(first))
	}

	// The claim's lease and the backoff run out with the same answer standing.
	stored := operationRead(t, apiClient, "a-restart")
	stored.Status.Step.Claim.LeaseUntil = metav1.NewTime(time.Now().Add(-time.Second))
	longAgo := metav1.NewTime(time.Now().Add(-time.Hour))
	stored.Status.RestartCall.CalledAt = &longAgo
	if err := apiClient.Status().Update(context.Background(), stored); err != nil {
		t.Fatalf("expiring the claim: %v", err)
	}
	pass(t, r, "a-restart")
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s) on one answer, want once", asked)
	}

	// A new answer is asked again on.
	api.answering(notNow, time.Now())
	pass(t, r, "a-restart")
	if asked := api.asked("RestartNode"); asked != 2 {
		t.Errorf("RestartNode was issued %d time(s) after a second answer, want twice", asked)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a restart that fails the
// same way every time, such as one whose SPDK pod cannot be scheduled, was asked
// for again once a minute until the step's deadline, each run holding the
// cluster's one restart at a time. The calls made again back off, one minute
// after the latest call, then two, then four, and stop after three, holding with
// RestartNotLanded and the latest answer.
func TestARestartAskedForAgainBacksOffAndStops(t *testing.T) {
	const notNow = "not now: the restart of node-1111 failed after it stopped SPDK"
	for _, c := range []struct {
		made   int32
		ago    time.Duration
		call   bool
		reason string
	}{
		{0, 30 * time.Second, false, ActionDeferred},
		{0, 61 * time.Second, true, ActionDeferred},
		{1, 90 * time.Second, false, ActionDeferred},
		{1, 121 * time.Second, true, ActionDeferred},
		{2, 3 * time.Minute, false, ActionDeferred},
		{2, 4*time.Minute + time.Second, true, ActionDeferred},
		{3, time.Hour, false, RestartNotLanded},
	} {
		t.Run(fmt.Sprintf("%d made, latest %v ago", c.made, c.ago), func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOffline).answering(notNow, time.Now().Add(-5*time.Second))
			ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, 4*time.Minute)
			r, apiClient := anOpsWorld(t, api, calledAgo(ops, c.ago, time.Now().Add(-time.Hour), c.made))
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			if asked := api.asked("RestartNode") == 1; asked != c.call {
				t.Errorf("the restart was asked for again: %t, want %t", asked, c.call)
			}
			if !announcedReason(r, c.reason) {
				t.Errorf("the hold is not announced with %s", c.reason)
			}
			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning ||
				!strings.Contains(got.Status.Message, notNow) {
				t.Errorf("phase = %q (%s), want the operation holding with the answer",
					got.Status.Phase, got.Status.Message)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): the control plane answers a
// restart it refuses with 409 and one it cannot run yet with 503, both having
// changed nothing (sbcli#1924). The operator read 409 as "asked again" and 503
// as an error to retry, the other way round. A 409 now ends the operation with
// the reason, and a 503 holds with ActionDeferred and asks again.
func TestARestartCallsAnswerIsReadAsTheControlPlaneMeansIt(t *testing.T) {
	const reason = "Node node-1111 is part of a node removal"
	t.Run("409", func(t *testing.T) {
		_, err := answeredBy(t, simplyblockv1alpha2.StorageNodeOpsActionRestart, &ControlPlaneError{
			Status: http.StatusConflict, Body: `{"detail":"` + reason + `"}`,
		})
		var fatal *terminalStepError
		if !errors.As(err, &fatal) || !strings.Contains(fatal.Error(), reason) {
			t.Errorf("err = %v, want the operation ended with the reason", err)
		}
	})
	t.Run("503", func(t *testing.T) {
		done, err := answeredBy(t, simplyblockv1alpha2.StorageNodeOpsActionRestart, &ControlPlaneError{
			Status: http.StatusServiceUnavailable, Body: `{"detail":"` + reason + `"}`,
		})
		var blocked *blockedStepError
		if done || !errors.As(err, &blocked) || blocked.reason != ActionDeferred ||
			!strings.Contains(blocked.message, reason) {
			t.Errorf("done, err = %t, %v; want the step held with %s and the reason", done, err, ActionDeferred)
		}
	})
}

// Regression: 2026-12-22-restart-cr-wedge (review): a restart asked for again on
// `not now` reads the call's own answer the same way. A 409 ends the operation.
// A 503 holds, and the answer the call was made on is read as new again, so the
// restart is asked for once more after the backoff. So is it after a 5xx, which
// is retried. The call counts either way.
func TestARestartAskedForAgainReadsTheCallsAnswer(t *testing.T) {
	const notNow = "not now: Cluster cluster-1111 is in activation"
	before := time.Now().Add(-time.Hour)
	for _, c := range []struct {
		status int
		phase  simplyblockv1alpha2.StorageNodeOpsPhase
		// held is whether the step holds with the call's answer, which a
		// retried error does not.
		held bool
	}{
		{http.StatusConflict, simplyblockv1alpha2.StorageNodeOpsPhaseFailed, true},
		{http.StatusServiceUnavailable, simplyblockv1alpha2.StorageNodeOpsPhaseRunning, true},
		{http.StatusBadGateway, simplyblockv1alpha2.StorageNodeOpsPhaseRunning, false},
	} {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOffline).answering(notNow, time.Now().Add(-time.Minute)).
				refusing("RestartNode", &ControlPlaneError{Status: c.status, Body: `{"detail":"the call's answer"}`})
			ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, 4*time.Minute)
			r, apiClient := anOpsWorld(t, api, calledAgo(ops, 10*time.Minute, before, 0))
			lockedBy(t, apiClient, "a-restart")

			// A retried error is the reconcile's own error, so the pass is not
			// asserted on.
			_, _ = r.Reconcile(context.Background(), ctrlRequest("a-restart"))

			if asked := api.asked("RestartNode"); asked != 1 {
				t.Fatalf("RestartNode was issued %d time(s), want once", asked)
			}
			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != c.phase {
				t.Errorf("phase = %q (%s), want %s", got.Status.Phase, got.Status.Message, c.phase)
			}
			if c.held && !strings.Contains(got.Status.Message, "the call's answer") {
				t.Errorf("message = %q, want the call's answer in it", got.Status.Message)
			}
			if c.phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
				return
			}
			if c.held && !announcedReason(r, ActionDeferred) {
				t.Error("nothing says the restart was deferred")
			}
			if call := restartCallOf(t, r); call.AnswerBefore != controlPlaneStamp(before) || call.Reissues != 1 {
				t.Errorf("the call recorded answer time %q and %d calls made again, want %q and 1",
					call.AnswerBefore, call.Reissues, controlPlaneStamp(before))
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): an operation ended at
// Requesting said nothing about a call that may have gone out. Once the step's
// claim is taken, the call may have been accepted with the answer unread, and
// the operation warns as at the waits. One that took no claim made no call, and
// one held on an answer that changed nothing has none running.
func TestARestartEndedAtRequestingAfterItsCallSaysItMayRun(t *testing.T) {
	for _, c := range []struct {
		name    string
		claimed bool
		message string
		warned  bool
	}{
		{"a call with no answer read", true, "the restart of node a-node: context deadline exceeded", true},
		{"no call", false, "", false},
		{"a call answered 503", true, deferredCall + "the restart of node a-node: a peer restarts; it is asked again", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepRequesting, time.Minute)
			ops.Spec.Abort = true
			ops.Status.Message = c.message
			if c.claimed {
				ops.Status.Step.Claim = &statemachine.KubeClaim{
					State:      string(stepRequesting),
					Attempt:    1,
					LeaseUntil: metav1.NewTime(time.Now().Add(-time.Second)),
				}
			}
			r, apiClient := anOpsWorld(t, aControlPlane().reporting(nodeStatusOffline), ops)
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
				t.Fatalf("phase = %q (%s), want Aborted", got.Status.Phase, got.Status.Message)
			}
			if warned := among(reasonsOf(r), ActionLeftRunning); warned != c.warned {
				t.Errorf("warned that the restart may still run: %t, want %t", warned, c.warned)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a Restart whose node came
// back online on images other than the ones it asked for was reported as
// finished, which is what an upgrade reads as done. It fails with both names. A
// name behind a registry prefix is the same image, and a control plane that
// reports no images cannot be checked.
func TestARestartBackOnOtherImagesIsNotReportedAsDone(t *testing.T) {
	const asked = "simplyblock/spdk:26.4.0"
	for _, c := range []struct {
		running string
		phase   simplyblockv1alpha2.StorageNodeOpsPhase
	}{
		{asked, simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded},
		{"registry.example.com/" + asked, simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded},
		{"", simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded},
		{"simplyblock/spdk:26.3.0", simplyblockv1alpha2.StorageNodeOpsPhaseFailed},
	} {
		t.Run("running "+c.running, func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOnline)
			reading := api.nodes[opsNodeID]
			reading.SpdkImage = c.running
			api.nodes[opsNodeID] = reading
			ops := aRestartAt(stepAwaiting)
			ops.Status.RestartCall.SpdkImage = asked
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != c.phase {
				t.Fatalf("phase = %q (%s), want %s", got.Status.Phase, got.Status.Message, c.phase)
			}
			if c.phase == simplyblockv1alpha2.StorageNodeOpsPhaseFailed &&
				(!strings.Contains(got.Status.Message, c.running) || !strings.Contains(got.Status.Message, asked)) {
				t.Errorf("message = %q, want both images named", got.Status.Message)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): an answer was the
// operation's only when it was dated after the answer time the call read. The
// control plane writes both on whichever of its hosts ran the restart, and a
// host whose clock is behind dated a later answer before the earlier one, which
// was then ignored. The node keeps only its latest answer, so one with any other
// time is the operation's.
func TestAnAnswerDatedBeforeTheOneTheCallReadIsStillNew(t *testing.T) {
	const refusal = "Node node-1111 cannot reserve its huge pages: 2 GiB short"
	read := time.Now().Add(-time.Minute)
	api := aControlPlane().reporting(nodeStatusOffline).answering(refusal, read.Add(-30*time.Second))
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, 4*time.Minute)
	r, apiClient := anOpsWorld(t, api, calledAgo(ops, 2*time.Minute, read, 0))
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed ||
		!strings.Contains(got.Status.Message, refusal) {
		t.Errorf("phase = %q (%s), want Failed with the control plane's refusal", got.Status.Phase, got.Status.Message)
	}
}

// pruningTheRestartCall is an API server whose schema has no
// status.restartCall: it applies a status write and answers with the object
// the record was pruned from, as a CRD installed before the field does.
func pruningTheRestartCall() interceptor.Funcs {
	prune := func(obj client.Object) {
		if ops, ok := obj.(*simplyblockv1alpha2.StorageNodeOps); ok {
			ops.Status.RestartCall = nil
		}
	}
	return interceptor.Funcs{
		SubResourcePatch: func(
			ctx context.Context, c client.Client, subResource string,
			obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			prune(obj)
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
		SubResourceUpdate: func(
			ctx context.Context, c client.Client, subResource string,
			obj client.Object, opts ...client.SubResourceUpdateOption,
		) error {
			prune(obj)
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): against a CRD installed
// before status.restartCall, the API server dropped the record and accepted the
// claim, and the restart was called with no record behind it, so its answer and
// its images were never read. The call is held, as a claim that was not stored
// is, until the CRDs are upgraded.
func TestARestartCallWhoseRecordWasNotStoredIsNotMade(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepRequesting, 0)
	r, apiClient := anOpsWorldWith(t, api, pruningTheRestartCall(), ops)
	lockedBy(t, apiClient, "a-restart")

	// The held call is the pass's own error, so the pass is not asserted on.
	_, _ = r.Reconcile(context.Background(), ctrlRequest("a-restart"))

	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) with no record of the call stored", asked)
	}
	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning ||
		!strings.Contains(got.Status.Message, "status.restartCall") {
		t.Errorf("phase = %q (%s), want the call held on the record that was not stored",
			got.Status.Phase, got.Status.Message)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a Restart that adds devices
// listed them on the node before it checked the images the node came back on.
// A node back on other images was started by something other than the call, and
// the control plane's own restart task adds no devices, so they are not listed.
func TestARestartBackOnOtherImagesListsNoDevices(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	reading := api.nodes[opsNodeID]
	reading.SpdkImage = "simplyblock/spdk:26.3.0"
	api.nodes[opsNodeID] = reading
	ops := calledAgo(aRestartAdding("a-restart", stepAwaiting, "0000:04:00.0"),
		5*time.Minute, time.Now().Add(-time.Hour), 0)
	ops.Status.RestartCall.SpdkImage = "simplyblock/spdk:26.4.0"
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")
	listingDevices(t, apiClient, "0000:02:00.0")

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed {
		t.Errorf("phase = %q (%s), want Failed on the other images", got.Status.Phase, got.Status.Message)
	}
	if listed := opsNodeDevices(t, apiClient); slices.Contains(listed, "0000:04:00.0") {
		t.Errorf("the node lists %v, a device of a restart that did not run", listed)
	}
}

// The control plane writes its times as ISO 8601, with a "T" or a space, and
// with or without a zone. Each is read, and an unreadable one answers nothing.
func TestControlPlaneTimesAreRead(t *testing.T) {
	want := time.Date(2026, 12, 22, 20, 0, 5, 123456000, time.UTC)
	for _, value := range []string{
		"2026-12-22T20:00:05.123456Z",
		"2026-12-22T20:00:05.123456+00:00",
		"2026-12-22 20:00:05.123456+00:00",
		"2026-12-22T20:00:05.123456",
	} {
		if got, ok := controlPlaneTime(value); !ok || !got.Equal(want) {
			t.Errorf("controlPlaneTime(%q) = %v, %v, want %v", value, got, ok, want)
		}
	}
	if _, ok := controlPlaneTime("yesterday"); ok {
		t.Error("an unreadable time was read")
	}
}
