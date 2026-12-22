// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// An operation that is waiting on the control plane, and the ways out of it: an
// abort at a waiting step, an abort of an operation still in the queue, a delete,
// and what a restart that left its node offline reports. The control plane's
// answer to a restart is read in restart_answer_test.go.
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
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/statemachine"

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

// carrying is the first event that carries the reason, empty when none does.
func carrying(raised []string, reason string) string {
	for _, e := range raised {
		if strings.Contains(e, reason) {
			return e
		}
	}
	return ""
}

// enteredAgo is an operation at the given step, entered the given time ago, with
// the deadline the step's budget gives it from there. It started a minute before
// it entered the step.
func enteredAgo(
	name string, action simplyblockv1alpha2.StorageNodeOpsAction, at step, ago time.Duration,
) *simplyblockv1alpha2.StorageNodeOps {
	ops := anAdvancingOperation(name, action, at)
	deadline := metav1.NewTime(time.Now().Add(stepBudgets[at] - ago))
	ops.Status.Step.Deadline = &deadline
	started := metav1.NewTime(time.Now().Add(-ago - time.Minute))
	ops.Status.StartedAt = &started
	return ops
}

// aRestartAdding is a Restart adding the given devices, at the given step,
// entered four minutes ago.
func aRestartAdding(name string, at step, devices ...string) *simplyblockv1alpha2.StorageNodeOps {
	ops := enteredAgo(name, simplyblockv1alpha2.StorageNodeOpsActionRestart, at, 4*time.Minute)
	ops.Spec.Restart = &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: devices}
	return ops
}

// answering records the control plane's answer to a restart of the node under
// operation, dated at, as sbcli#1924 records it.
func (c *scriptedControlPlane) answering(answer string, at time.Time) *scriptedControlPlane {
	reading := c.nodes[opsNodeID]
	reading.LastRestartRefusal = ptr.To(answer)
	reading.LastRestartRefusalAt = ptr.To(controlPlaneStamp(at))
	c.nodes[opsNodeID] = reading
	return c
}

// controlPlaneStamp is a time as the control plane writes it.
func controlPlaneStamp(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

// calledAgo records a restart call made the given time ago, before which the
// node's latest answer was dated answerBefore (the zero time for none), and
// after which the restart was asked for again reissues times.
func calledAgo(
	ops *simplyblockv1alpha2.StorageNodeOps, ago time.Duration, answerBefore time.Time, reissues int32,
) *simplyblockv1alpha2.StorageNodeOps {
	called := metav1.NewTime(time.Now().Add(-ago))
	ops.Status.RestartCall = &simplyblockv1alpha2.RestartCallStatus{CalledAt: &called, Reissues: reissues}
	if !answerBefore.IsZero() {
		ops.Status.RestartCall.AnswerBefore = controlPlaneStamp(answerBefore)
	}
	return ops
}

// Regression: 2026-12-22-restart-cr-wedge: an abort at a step where the
// operation waits for the control plane was refused, so the operation held its
// node's lock until its deadline and everything queued behind it waited. The
// call has been made and the abort does not undo it, so calling the operation
// off ends it and lets the node go.
func TestAnAbortAtAWaitingStepEndsTheOperation(t *testing.T) {
	cases := []struct {
		action simplyblockv1alpha2.StorageNodeOpsAction
		at     step
		// reported is a status that does not finish the step, so the pass
		// would otherwise keep waiting.
		reported string
		call     string
		// leftRunning is whether the control plane runs the action in the
		// background after the call. It suspends and resumes a node within
		// the call (204), so nothing of theirs is left running.
		leftRunning bool
	}{
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, stepDeparting, nodeStatusOnline, "RestartNode", true},
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, nodeStatusInRestart, "RestartNode", true},
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, nodeStatusOffline, "RestartNode", true},
		{simplyblockv1alpha2.StorageNodeOpsActionShutdown, stepAwaiting, nodeStatusInShutdown, "ShutdownNode", true},
		{simplyblockv1alpha2.StorageNodeOpsActionSuspend, stepAwaiting, nodeStatusOnline, "Suspend", false},
		{simplyblockv1alpha2.StorageNodeOpsActionResume, stepAwaiting, nodeStatusSuspended, "Resume", false},
	}
	for _, c := range cases {
		t.Run(string(c.action)+"/"+string(c.at)+"/"+c.reported, func(t *testing.T) {
			api := aControlPlane().reporting(c.reported)
			ops := enteredAgo("an-operation", c.action, c.at, 4*time.Minute)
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
			if got := among(raised, ActionLeftRunning); got != c.leftRunning {
				t.Errorf("warned that the action may still be carried out: %t, want %t", got, c.leftRunning)
			}
			if asked := api.asked(c.call); asked != 0 {
				t.Errorf("%s was issued %d time(s) by an operation being called off", c.call, asked)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a Restart that adds devices
// lists them on the node once the node is back. Aborted while the node is not
// back, it never lists them, and the record has to say so, or a restart the
// control plane finishes later leaves devices the node's next start does not
// configure, with nothing pointing at why.
func TestAnAbortedRestartNamesTheDevicesItLeavesUnlisted(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	ops := aRestartAdding("add-devices", stepAwaiting, "0000:04:00.0")
	ops.Spec.Abort = true
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "add-devices")
	listingDevices(t, apiClient, "0000:02:00.0")

	pass(t, r, "add-devices")

	got := operationRead(t, apiClient, "add-devices")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Fatalf("phase = %q (%s), want Aborted", got.Status.Phase, got.Status.Message)
	}
	for _, want := range []string{"0000:04:00.0", "spec.config.deviceNames"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("message = %q, want %q in it", got.Status.Message, want)
		}
	}
	if warning := carrying(reasonsOf(r), ActionLeftRunning); !strings.Contains(warning, "0000:04:00.0") {
		t.Errorf("warning = %q, want one naming the unlisted device", warning)
	}
	if listed := opsNodeDevices(t, apiClient); slices.Contains(listed, "0000:04:00.0") {
		t.Errorf("the node lists %v for a restart that is not back", listed)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): an abort that arrives after
// the restart landed ended the operation Aborted before the completion was read,
// so the devices the restart added were never listed and the record said the
// restart might still happen. The node is read first, and a node back online
// finishes the operation, devices listed.
func TestAnAbortAfterTheRestartLandedFinishesIt(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	ops := aRestartAdding("add-devices", stepAwaiting, "0000:04:00.0")
	ops.Spec.Abort = true
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "add-devices")
	listingDevices(t, apiClient, "0000:02:00.0")

	pass(t, r, "add-devices")

	got := operationRead(t, apiClient, "add-devices")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
		t.Errorf("phase = %q (%s), want Succeeded for a restart that is back", got.Status.Phase, got.Status.Message)
	}
	if listed := opsNodeDevices(t, apiClient); !slices.Contains(listed, "0000:04:00.0") {
		t.Errorf("the node lists %v, want the device the restart added", listed)
	}
	if among(reasonsOf(r), AbortRefused) {
		t.Error("the abort was refused at a step that only waits")
	}
	if holder := lockHolder(t, apiClient); holder != "" {
		t.Errorf("the node is still held by %q", holder)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a delete at a waiting step
// released the lock and said nothing. A Restart deleted before its node is back
// leaves its devices unlisted, and the warning names them. One deleted after the
// node is back lists them first.
func TestADeletedRestartSettlesItsDevices(t *testing.T) {
	for _, c := range []struct {
		name     string
		reported string
		listed   bool
	}{
		{"not back", nodeStatusOffline, false},
		{"back", nodeStatusOnline, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := aControlPlane().reporting(c.reported)
			ops := aRestartAdding("add-devices", stepAwaiting, "0000:04:00.0")
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "add-devices")
			listingDevices(t, apiClient, "0000:02:00.0")

			if err := apiClient.Delete(context.Background(), ops); err != nil {
				t.Fatalf("deleting the operation: %v", err)
			}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: client.ObjectKeyFromObject(ops),
			}); err != nil {
				t.Fatalf("reconciling the deleted operation: %v", err)
			}

			if holder := lockHolder(t, apiClient); holder != "" {
				t.Errorf("the node is held by %q, an operation that has been deleted", holder)
			}
			listed := slices.Contains(opsNodeDevices(t, apiClient), "0000:04:00.0")
			if listed != c.listed {
				t.Errorf("device listed = %v, want %v", listed, c.listed)
			}
			warning := carrying(reasonsOf(r), ActionLeftRunning)
			if c.listed && warning != "" {
				t.Errorf("a restart that is back was reported as left running: %q", warning)
			}
			if !c.listed && !strings.Contains(warning, "0000:04:00.0") {
				t.Errorf("warning = %q, want one naming the unlisted device", warning)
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

// Regression: 2026-12-22-restart-cr-wedge (review): the queued abort decides on
// the copy the pass read. A cache that serves the operation from before another
// pass admitted it must not end an operation that is already at its first step:
// that one is aborted at its step, where what it leaves running is said.
func TestAQueuedAbortReadFromAStaleCopyLeavesAnAdmittedOperationAlone(t *testing.T) {
	const name = "a-restart"
	ops := enteredAgo(name, simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting, 4*time.Minute)
	ops.Spec.Abort = true

	var (
		mu    sync.Mutex
		stale *simplyblockv1alpha2.StorageNodeOps
	)
	funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
		obj client.Object, opts ...client.GetOption) error {
		target, ok := obj.(*simplyblockv1alpha2.StorageNodeOps)
		if !ok || key.Name != name {
			return c.Get(ctx, key, obj, opts...)
		}
		mu.Lock()
		serve := stale
		stale = nil
		mu.Unlock()
		if serve == nil {
			return c.Get(ctx, key, obj, opts...)
		}
		serve.DeepCopyInto(target)
		return nil
	}}
	r, apiClient := anOpsWorldWith(t, aControlPlane().reporting(nodeStatusOffline), funcs, ops)
	lockedBy(t, apiClient, name)

	// The operation as a lagging cache hands the pass: still in the queue.
	queued := operationRead(t, apiClient, name)
	queued.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhasePending
	queued.Status.Step = statemachine.KubeSnapshot{}
	queued.ResourceVersion = "1"
	mu.Lock()
	stale = queued
	mu.Unlock()

	pass(t, r, name)

	got := operationRead(t, apiClient, name)
	if got.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseAborted &&
		got.Status.Message == "aborted before it started" {
		t.Fatalf("an operation at step %s was ended as one that never started", ops.Status.Step.State)
	}

	// The next pass reads the operation as it is and aborts it at its step.
	pass(t, r, name)

	got = operationRead(t, apiClient, name)
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted ||
		!strings.Contains(got.Status.Message, "may still carry out") {
		t.Errorf("phase = %q (%s), want Aborted at its step, saying what it leaves running",
			got.Status.Phase, got.Status.Message)
	}
	if holder := lockHolder(t, apiClient); holder != "" {
		t.Errorf("the node is still held by %q after the abort", holder)
	}
}

// Regression: 2026-12-22-restart-cr-wedge: the control plane's restart failed
// (its SPDK pod stayed Pending, and SPDK did not answer within 180 seconds), and
// the control plane set the node offline. The operation said "waiting on
// Awaiting" for the half hour to its deadline, so nothing told a restart still
// running from one that had ended. It now says the node is offline after its
// restart, what the control plane answered, and how to stop waiting, and a node
// the control plane brings back afterward still finishes it.
func TestARestartThatLeftTheNodeOfflineSaysSo(t *testing.T) {
	for _, c := range []struct {
		name    string
		answers bool
		// recorded is whether the operation's call recorded the answer time
		// before it, which an operation started before it did does not have.
		recorded bool
		want     string
	}{
		{"a control plane that records no answers", false, true, "the restart failed or has not run"},
		{"a control plane that answered nothing since the call", true, true, "its restart task may carry it on"},
		{"a call that recorded no answer time", true, false, "the restart failed or has not run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOffline)
			if c.answers {
				reading := api.nodes[opsNodeID]
				reading.LastRestartRefusal = ptr.To("")
				api.nodes[opsNodeID] = reading
			}
			ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart,
				stepAwaiting, 4*time.Minute)
			if c.recorded {
				calledAgo(ops, 5*time.Minute, time.Time{}, 0)
			}
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "a-restart")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
				t.Fatalf("phase = %q (%s), want the operation still waiting",
					got.Status.Phase, got.Status.Message)
			}
			if !announcedReason(r, RestartNotLanded) {
				t.Error("nothing says the restart left the node offline")
			}
			for _, want := range []string{"offline after its restart", c.want, "spec.abort"} {
				if !strings.Contains(got.Status.Message, want) {
					t.Errorf("message = %q, want %q in it", got.Status.Message, want)
				}
			}
			if strings.Contains(got.Status.Message, "may try the restart again") {
				t.Errorf("message = %q promises a retry nothing makes", got.Status.Message)
			}
			if asked := api.asked("RestartNode"); asked != 0 {
				t.Errorf("RestartNode was issued %d time(s) with no answer to act on", asked)
			}

			api.reporting(nodeStatusOnline)
			pass(t, r, "a-restart")

			if got := operationRead(t, apiClient, "a-restart"); got.Status.Phase !=
				simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
				t.Errorf("phase = %q (%s), want Succeeded once the node is back", got.Status.Phase, got.Status.Message)
			}
		})
	}
}

// Regression: 2026-12-22-restart-cr-wedge: a restart that never came back
// failed at its deadline with "last: waiting on Awaiting." That does not say
// the node had been offline since its restart failed. The final message keeps
// what the step read, drops what it told the reader to do while it waited, and
// says what the operation leaves running.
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
	for _, want := range []string{"outlived its deadline", "offline after its restart", "may still carry out"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("message = %q, want %q in it", got.Status.Message, want)
		}
	}
	if strings.Contains(got.Status.Message, "spec.abort") {
		t.Errorf("message = %q still tells the reader how to stop a wait that has ended", got.Status.Message)
	}
	if holder := lockHolder(t, apiClient); holder != "" {
		t.Errorf("the node is still held by %q after the operation failed", holder)
	}
}

// Regression: 2026-12-22-restart-cr-wedge (review): a Restart queued behind a
// Shutdown that was aborted while the control plane still carried it out found
// the node in_shutdown and failed, told to shut the node down first. It holds
// until the shutdown has ended.
func TestARestartIntoANodeShuttingDownHolds(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusInShutdown)
	ops := enteredAgo("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepRequesting, 0)
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
		t.Errorf("phase = %q (%s), want the restart held until the shutdown ends",
			got.Status.Phase, got.Status.Message)
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) into a shutdown", asked)
	}
	if !announcedReason(r, ActionDeferred) {
		t.Error("nothing says why the restart is held")
	}
}

// A guard that cannot be red: a restart that is starting or running is waited on
// without a warning. A node that was offline when its restart was asked for is
// still offline for the moment the control plane takes to mark it in_restart,
// and a node in_restart is a restart still running however long it takes.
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
