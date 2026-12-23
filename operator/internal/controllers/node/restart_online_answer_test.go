// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A Restart whose node reads online while the control plane's answer says the
// restart was not carried out (review of #1290).
//
// sbcli hands an online node back online when it refuses its restart after the
// restart took the node's claim and before it stopped anything
// (_leave_refused_restart). Departing saw the node leave online for the claim
// and moved on, and Awaiting read online as the restart landed: a refused
// forced restart, and one answered `not now`, ended Succeeded, and the devices
// the restart would add were listed on the node.

package node

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	addedByTheRestart = "0000:04:00.0"
	refusedForGood    = "Node node-1111 cannot reserve its huge pages: 2 GiB short"
	notNowAnswer      = restartAnswerNotNow + "another node restarts"
)

// handedBackOnline is a forced Restart at Awaiting adding a device, called five
// minutes ago, against a control plane that reports the node online and the
// given answer to the call, recorded a minute ago.
func handedBackOnline(t *testing.T, answer string, abort bool) (
	*StorageNodeOpsReconciler, client.Client, *scriptedControlPlane, *simplyblockv1alpha2.StorageNodeOps,
) {
	t.Helper()
	api := aControlPlane().reporting(nodeStatusOnline).answering(answer, time.Now().Add(-time.Minute))
	ops := calledAgo(aRestartAdding("a-restart", addedByTheRestart), 5*time.Minute, time.Now().Add(-time.Hour), 0)
	ops.Spec.Force = ptr.To(true)
	ops.Spec.Abort = abort
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")
	listingDevices(t, apiClient, "0000:02:00.0")
	return r, apiClient, api, ops
}

// deviceListed reports whether the device the restart would add is on the node.
func deviceListed(t *testing.T, apiClient client.Client) bool {
	t.Helper()
	return slices.Contains(opsNodeDevices(t, apiClient), addedByTheRestart)
}

// A refusal of a forced restart whose node was handed back online ends the
// operation with the reason, and the device is not listed.
func TestARefusedRestartOfAnOnlineNodeIsNotDone(t *testing.T) {
	r, apiClient, api, _ := handedBackOnline(t, refusedForGood, false)

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed ||
		!strings.Contains(got.Status.Message, refusedForGood) {
		t.Errorf("phase = %q (%s), want Failed with the refusal", got.Status.Phase, got.Status.Message)
	}
	if deviceListed(t, apiClient) {
		t.Error("the node lists a device of a restart the control plane refused")
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) after a refusal", asked)
	}
}

// A `not now` to a forced restart whose node was handed back online is the
// restart not carried out: it is asked for again, and the node online right
// after is not read as landed. Once the control plane has had the time to take
// the restart up, a node online is back from it, and the device is listed.
func TestANotNowToARestartOfAnOnlineNodeAsksForItAgain(t *testing.T) {
	r, apiClient, api, _ := handedBackOnline(t, notNowAnswer, false)

	pass(t, r, "a-restart")

	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
		t.Fatalf("phase = %q (%s), want the restart asked for again", got.Status.Phase, got.Status.Message)
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s), want the restart asked for again once", asked)
	}
	if deviceListed(t, apiClient) {
		t.Error("the node lists a device of a restart the control plane did not carry out")
	}

	// The node reads online before the control plane takes the restart up.
	pass(t, r, "a-restart")

	got = operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning || deviceListed(t, apiClient) {
		t.Fatalf("phase = %q (%s), device listed = %v, want the restart asked for again awaited",
			got.Status.Phase, got.Status.Message, deviceListed(t, apiClient))
	}

	// The restart was taken up and the node is back.
	earlier := metav1.NewTime(time.Now().Add(-2 * restartTakeUp))
	got.Status.RestartCall.CalledAt = &earlier
	if err := apiClient.Status().Update(context.Background(), got); err != nil {
		t.Fatalf("dating the call back: %v", err)
	}
	pass(t, r, "a-restart")

	got = operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
		t.Errorf("phase = %q (%s), want Succeeded once the node is back", got.Status.Phase, got.Status.Message)
	}
	if !deviceListed(t, apiClient) {
		t.Error("the device of the restart that landed is not listed")
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s), want once", asked)
	}
}

// An abort of a forced restart whose node was handed back online does not end
// it Succeeded: a refusal fails it with the reason, and a `not now` aborts it.
// Neither lists the device.
func TestAnAbortedRestartOfAnOnlineNodeThatWasAnsweredIsNotDone(t *testing.T) {
	for _, c := range []struct {
		name, answer string
		want         simplyblockv1alpha2.StorageNodeOpsPhase
	}{
		{"refused", refusedForGood, simplyblockv1alpha2.StorageNodeOpsPhaseFailed},
		{"not now", notNowAnswer, simplyblockv1alpha2.StorageNodeOpsPhaseAborted},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, apiClient, api, _ := handedBackOnline(t, c.answer, true)

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != c.want {
				t.Errorf("phase = %q (%s), want %q", got.Status.Phase, got.Status.Message, c.want)
			}
			if deviceListed(t, apiClient) {
				t.Error("the node lists a device of a restart the control plane did not carry out")
			}
			if asked := api.asked("RestartNode"); asked != 0 {
				t.Errorf("RestartNode was issued %d time(s) into an aborted operation", asked)
			}
		})
	}
}

// A delete of a forced restart whose node was handed back online does not
// report it done, and says what is left undone.
func TestADeletedRestartOfAnOnlineNodeThatWasAnsweredIsNotDone(t *testing.T) {
	for _, answer := range []string{refusedForGood, notNowAnswer} {
		t.Run(answer, func(t *testing.T) {
			r, apiClient, _, ops := handedBackOnline(t, answer, false)

			if err := apiClient.Delete(context.Background(), ops); err != nil {
				t.Fatalf("deleting the operation: %v", err)
			}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: client.ObjectKeyFromObject(ops),
			}); err != nil {
				t.Fatalf("reconciling the deleted operation: %v", err)
			}

			raised := reasonsOf(r)
			if done := carrying(raised, OperationSucceeded); done != "" {
				t.Errorf("a restart that was not carried out was reported done: %q", done)
			}
			if !among(raised, ActionLeftRunning) {
				t.Error("nothing says what the deleted operation left undone")
			}
			if deviceListed(t, apiClient) {
				t.Error("the node lists a device of a restart the control plane did not carry out")
			}
		})
	}
}

// A restart not forced was made of an offline node, so its node online after a
// `not now` is back from another restart, such as the control plane's own
// restart task. It lands as one, as before, unless the call added devices,
// which that restart did not add.
func TestARestartBackFromAnotherRestartAfterANotNowLandsWithoutItsDevices(t *testing.T) {
	for _, c := range []struct {
		name    string
		devices []string
		want    simplyblockv1alpha2.StorageNodeOpsPhase
	}{
		{"adding nothing", nil, simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded},
		{"adding a device", []string{addedByTheRestart}, simplyblockv1alpha2.StorageNodeOpsPhaseFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOnline).answering(notNowAnswer, time.Now().Add(-time.Minute))
			ops := calledAgo(aRestartAdding("a-restart", c.devices...), 5*time.Minute, time.Now().Add(-time.Hour), 0)
			r, apiClient := anOpsWorld(t, api, ops)
			lockedBy(t, apiClient, "a-restart")
			listingDevices(t, apiClient, "0000:02:00.0")

			pass(t, r, "a-restart")

			got := operationRead(t, apiClient, "a-restart")
			if got.Status.Phase != c.want {
				t.Errorf("phase = %q (%s), want %q", got.Status.Phase, got.Status.Message, c.want)
			}
			if deviceListed(t, apiClient) {
				t.Error("the node lists a device the restart that brought it back did not add")
			}
			if asked := api.asked("RestartNode"); asked != 0 {
				t.Errorf("RestartNode was issued %d time(s) to a node that is back", asked)
			}
		})
	}
}
