// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// An operation that is only waiting on the control plane, and the ways out of
// it: an abort at a waiting step, an abort of an operation still in the queue,
// and what a restart that left its node offline reports.
//
// They are one file because they are one incident. A Restart whose restart
// failed in the control plane sat at Awaiting with the node's lock until its
// deadline, refused spec.abort, and could not be deleted, and the maintenance
// window queued behind it waited with it. The only way out was a restart from
// the CLI.

package node

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// reasonsOf reads every event the reconciler has raised so far, once. Asking
// announcedReason twice reads an empty recorder the second time, so a test that
// checks one reason is there and another is not reads them here.
func reasonsOf(r *StorageNodeOpsReconciler) []string {
	return drainReasons(r.Recorder.(*events.FakeRecorder))
}

// among reports whether any of the events carries the reason.
func among(raised []string, reason string) bool {
	return slices.ContainsFunc(raised, func(e string) bool { return strings.Contains(e, reason) })
}

// enteredAgo is an operation at the given step, entered the given time ago, with
// the deadline the step's budget gives it from there.
func enteredAgo(
	name string, action simplyblockv1alpha2.StorageNodeOpsAction, at step, ago time.Duration,
) *simplyblockv1alpha2.StorageNodeOps {
	ops := anAdvancingOperation(name, action, at)
	deadline := metav1.NewTime(time.Now().Add(stepBudgets[at] - ago))
	ops.Status.Step.Deadline = &deadline
	return ops
}

// Regression: 2026-12-22-restart-cr-wedge: an abort at a step where the
// operation only waits for the control plane was refused, so the operation held
// its node's lock until its deadline and everything queued behind it waited.
// The call has been made and nothing the operation does afterward stops or
// undoes it, so calling the operation off ends it and lets the node go.
func TestAnAbortAtAWaitingStepEndsTheOperation(t *testing.T) {
	cases := []struct {
		action simplyblockv1alpha2.StorageNodeOpsAction
		at     step
		// reported is a status that does not finish the step, so the pass
		// would otherwise keep waiting.
		reported string
		call     string
	}{
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, stepDeparting, nodeStatusOnline, "RestartNode"},
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, nodeStatusInRestart, "RestartNode"},
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, nodeStatusOffline, "RestartNode"},
		{simplyblockv1alpha2.StorageNodeOpsActionShutdown, stepAwaiting, nodeStatusInShutdown, "ShutdownNode"},
		{simplyblockv1alpha2.StorageNodeOpsActionSuspend, stepAwaiting, nodeStatusOnline, "Suspend"},
		{simplyblockv1alpha2.StorageNodeOpsActionResume, stepAwaiting, nodeStatusSuspended, "Resume"},
	}
	for _, c := range cases {
		t.Run(string(c.action)+"/"+string(c.at)+"/"+c.reported, func(t *testing.T) {
			api := aControlPlane().reporting(c.reported)
			ops := enteredAgo("an-operation", c.action, c.at, 4*time.Minute)
			ops.Spec.Force = ptr.To(true)
			ops.Spec.Abort = true
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "an-operation")

			pass(t, r, "an-operation")

			got := operationRead(t, apiClient, "an-operation")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
				t.Errorf("phase = %q (%s), want Aborted", got.Status.Phase, got.Status.Message)
			}
			if holder := lockHolder(t, apiClient); holder != "" {
				t.Errorf("the node is still held by %q after the abort", holder)
			}
			raised := reasonsOf(r)
			if !among(raised, OperationAborted) {
				t.Error("nothing announced the abort")
			}
			if among(raised, AbortRefused) {
				t.Error("the abort was refused at a step that only waits")
			}
			if asked := api.asked(c.call); asked != 0 {
				t.Errorf("%s was issued %d time(s) by an operation being called off", c.call, asked)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge: a maintenance window called off
// while it waited behind another operation's lock stayed Pending until that lock
// was released, then took the lock only to give it back. An operation that has
// not been admitted has done nothing, so it ends where it waits and never takes
// the node.
func TestAnAbortedOperationInTheQueueEndsWithoutTakingTheNode(t *testing.T) {
	for _, act := range []simplyblockv1alpha2.StorageNodeOpsAction{
		simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance,
		simplyblockv1alpha2.StorageNodeOpsActionRestart,
	} {
		t.Run(string(act), func(t *testing.T) {
			ops := anOperation("queued", act)
			ops.Finalizers = []string{OpsFinalizer}
			ops.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhasePending
			ops.Spec.Abort = true
			api := aControlPlane()
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "the-restart")

			pass(t, r, "queued")

			got := operationRead(t, apiClient, "queued")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
				t.Errorf("phase = %q (%s), want Aborted while still in the queue",
					got.Status.Phase, got.Status.Message)
			}
			if holder := lockHolder(t, apiClient); holder != "the-restart" {
				t.Errorf("the node is held by %q, want the operation that held it all along", holder)
			}
			raised := reasonsOf(r)
			if among(raised, OperationStarted) {
				t.Error("an operation called off in the queue started")
			}
			if !among(raised, OperationAborted) {
				t.Error("nothing announced the abort")
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge: the control plane's restart failed
// (its SPDK pod stayed Pending, and SPDK did not answer within 180 seconds), and
// the control plane set the node offline, which is where it leaves a restart
// that failed. The operation said "waiting on Awaiting" for the half hour to its
// deadline, so nothing told a restart still running from one that had ended.
// It now says the node is offline after its restart and how to stop waiting, and
// a node the control plane brings back afterward still finishes it.
func TestARestartThatLeftTheNodeOfflineSaysSoAndWaitsForTheControlPlane(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart,
		stepAwaiting, 4*time.Minute)
	ops.Spec.Force = ptr.To(true)
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
		t.Fatalf("phase = %q (%s), want the operation still waiting for the control plane",
			got.Status.Phase, got.Status.Message)
	}
	if !announcedReason(r, RestartNotLanded) {
		t.Error("nothing says the restart left the node offline")
	}
	for _, want := range []string{"offline after its restart", "spec.abort"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("message = %q, want %q in it", got.Status.Message, want)
		}
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s); restarting again is the control plane's", asked)
	}
	if holder := lockHolder(t, apiClient); holder != "a-restart" {
		t.Errorf("the node is held by %q while its restart may still be retried", holder)
	}

	// The control plane's own retry brings the node back.
	api.reporting(nodeStatusOnline)
	pass(t, r, "a-restart")

	if got := operationRead(t, apiClient, "a-restart"); got.Status.Phase !=
		simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
		t.Errorf("phase = %q (%s), want Succeeded once the node is back", got.Status.Phase, got.Status.Message)
	}
}

// Regression: 2026-12-22-restart-cr-wedge: a restart that never came back
// failed at its deadline with "last: waiting on Awaiting." That does not say
// the node had been offline since its restart failed.
func TestARestartThatNeverCameBackFailsWithWhatItRead(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart,
		stepAwaiting, 29*time.Minute)
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")
	pass(t, r, "a-restart")

	// The deadline passes with the node still offline.
	stored := operationRead(t, apiClient, "a-restart")
	expired := metav1.NewTime(time.Now().Add(-time.Second))
	stored.Status.Step.Deadline = &expired
	if err := apiClient.Status().Update(context.Background(), stored); err != nil {
		t.Fatalf("expiring the step: %v", err)
	}
	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed {
		t.Fatalf("phase = %q (%s), want Failed at the deadline", got.Status.Phase, got.Status.Message)
	}
	for _, want := range []string{"outlived its deadline", "offline after its restart"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("message = %q, want %q in it", got.Status.Message, want)
		}
	}
	if holder := lockHolder(t, apiClient); holder != "" {
		t.Errorf("the node is still held by %q after the operation failed", holder)
	}
}

// A restart that is starting or running is waited on without a warning: a node
// that was offline when its restart was asked for is still offline for the
// moment the control plane takes to mark it in_restart, and a node in_restart is
// a restart still running however long it takes.
func TestARestartStartingOrRunningIsWaitedOnQuietly(t *testing.T) {
	for _, c := range []struct {
		reported string
		in       time.Duration
	}{
		{nodeStatusOffline, 5 * time.Second},
		{nodeStatusInRestart, 20 * time.Minute},
	} {
		t.Run(c.reported, func(t *testing.T) {
			api := aControlPlane().reporting(c.reported)
			ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart,
				stepAwaiting, c.in)
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
				t.Errorf("phase = %q (%s), want the restart still awaited",
					got.Status.Phase, got.Status.Message)
			}
			if announcedReason(r, RestartNotLanded) {
				t.Errorf("a node %s %v into the wait was reported as a restart that did not land",
					c.reported, c.in)
			}
		})
	}
}
