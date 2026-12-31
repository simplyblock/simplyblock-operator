// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The four actions that are one call and one wait.
//
// Shutdown, Restart, Suspend, and Resume each issue a single request and then
// watch for the state it produces. Both halves are written against current state
// rather than against a transition: the call is skipped when the node is already
// at or past where that call would put it, and the wait is a predicate over what
// the control plane reports now.
//
// That is what makes a step recorded without its side effect having fired safe to
// re-enter, which is the whole reason this operator keeps no `triggered` flag
// beside the step. A suspend that was issued and whose response was lost is
// re-entered, reads a suspended node, and advances without a second suspend.
//
// design-storagenode.md §7.2 and §7.3.

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// requested runs the Requesting step of one action against a node the control
// plane reports in the given state, and reports what was asked of it.
func requested(
	t *testing.T,
	action simplyblockv1alpha2.StorageNodeOpsAction,
	status string,
) (*scriptedControlPlane, bool) {
	t.Helper()
	api := aControlPlane().reporting(status)
	r, _ := anOpsWorld(t, api)

	done, err := performing(t, r, anOperation("an-operation", action), stepRequesting)
	if err != nil {
		t.Fatalf("the %s request: %v", action, err)
	}
	return api, done
}

// A node that is already where the call would put it receives no call, and the
// step is finished. One call per action, and the state each skips on is the state
// that call produces.
func TestACallIsSkippedWhenTheNodeIsAlreadyThere(t *testing.T) {
	cases := []struct {
		action simplyblockv1alpha2.StorageNodeOpsAction
		status string
		call   string
	}{
		{simplyblockv1alpha2.StorageNodeOpsActionShutdown, nodeStatusOffline, "ShutdownNode"},
		{simplyblockv1alpha2.StorageNodeOpsActionSuspend, nodeStatusSuspended, "Suspend"},
		{simplyblockv1alpha2.StorageNodeOpsActionResume, nodeStatusOnline, "Resume"},
	}
	for _, c := range cases {
		t.Run(string(c.action), func(t *testing.T) {
			api, done := requested(t, c.action, c.status)

			if asked := api.asked(c.call); asked != 0 {
				t.Errorf("%s was issued %d time(s) against a node already %s",
					c.call, asked, c.status)
			}
			if !done {
				t.Error("the step did not finish against a node already where it was going")
			}
		})
	}
}

// A node that is not there yet receives the call.
func TestACallIsIssuedWhenTheNodeIsNotThereYet(t *testing.T) {
	cases := []struct {
		action simplyblockv1alpha2.StorageNodeOpsAction
		status string
		call   string
	}{
		{simplyblockv1alpha2.StorageNodeOpsActionShutdown, nodeStatusOnline, "ShutdownNode"},
		{simplyblockv1alpha2.StorageNodeOpsActionSuspend, nodeStatusOnline, "Suspend"},
		{simplyblockv1alpha2.StorageNodeOpsActionResume, nodeStatusSuspended, "Resume"},
	}
	for _, c := range cases {
		t.Run(string(c.action), func(t *testing.T) {
			api, _ := requested(t, c.action, c.status)

			if asked := api.asked(c.call); asked != 1 {
				t.Errorf("%s was issued %d time(s), want once", c.call, asked)
			}
		})
	}
}

// A restart of a node that is not offline is refused by the control plane unless
// it is forced, and the refusal is invisible: the request is accepted and the
// restart is dropped inside the control plane. So the operator refuses it
// first, terminally and with the reason, rather than issuing a call that does
// nothing and then reporting the node online as if it had been restarted.
//
// Regression: 2026-09-28-restart-of-an-online-node-is-a-silent-no-op — a Restart
// against an online node without spec.force reported Succeeded seconds after it
// was issued, and the node was never restarted.
func TestARestartOfAnOnlineNodeIsRefusedUnlessForced(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, _ := anOpsWorld(t, api)
	ops := anOperation("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart)

	_, err := performing(t, r, ops, stepRequesting)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) {
		t.Errorf("err = %v, want the restart refused terminally", err)
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) against an online node without force", asked)
	}

	forced := aControlPlane().reporting(nodeStatusOnline)
	r, _ = anOpsWorld(t, forced)
	ops = anOperation("a-forced-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	ops.Spec.Force = ptr.To(true)

	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the forced restart request: %v", err)
	}
	if asked := forced.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s) with force, want once", asked)
	}
}

// A node the control plane already reports restarting is past where a restart
// would put it, so the call is skipped and the step is finished. The second call
// is the one that matters: a forced restart into a node already in restart is
// two restarts of one node.
//
// Regression: 2026-09-28-restart-of-an-online-node-is-a-silent-no-op — a
// Requesting step re-entered after a crash issued the restart again.
func TestARestartIsNotIssuedIntoANodeAlreadyRestarting(t *testing.T) {
	api, done := requested(t, simplyblockv1alpha2.StorageNodeOpsActionRestart, nodeStatusInRestart)

	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) into a node already restarting", asked)
	}
	if !done {
		t.Error("the step did not finish against a node already restarting")
	}
}

// A node the control plane reports shutting down is past where a shutdown would
// put it: the request landed and the control plane is performing it.
//
// Regression: 2026-09-28-restart-of-an-online-node-is-a-silent-no-op — a
// Requesting step re-entered after a crash issued the shutdown again, which the
// control plane refuses with 409 for as long as the first one runs.
func TestAShutdownIsNotIssuedIntoANodeAlreadyShuttingDown(t *testing.T) {
	api, done := requested(t, simplyblockv1alpha2.StorageNodeOpsActionShutdown, nodeStatusInShutdown)

	if asked := api.asked("ShutdownNode"); asked != 0 {
		t.Errorf("ShutdownNode was issued %d time(s) into a node already shutting down", asked)
	}
	if !done {
		t.Error("the step did not finish against a node already shutting down")
	}
}

// A restart is asynchronous: the control plane accepts it and performs it on a
// thread, so the node keeps reporting online for a moment after the call. A
// restart that completes on the node being online is therefore one that can
// complete before it began. The operation waits for the node to leave online
// first, and only then for it to be back.
//
// Regression: 2026-09-28-restart-of-an-online-node-is-a-silent-no-op — a forced
// Restart of an online node reported Succeeded on the pass after the request,
// while the control plane was still restarting the node.
func TestARestartWaitsForTheNodeToLeaveBeforeItWaitsForItToReturn(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	ops := anAdvancingOperation("a-restart",
		simplyblockv1alpha2.StorageNodeOpsActionRestart, stepRequesting)
	ops.Spec.Force = ptr.To(true)
	r, apiClient := anOpsWorld(t, api, ops)
	lockedBy(t, apiClient, "a-restart")

	// The request is issued, and the node has not moved yet.
	pass(t, r, "a-restart")
	pass(t, r, "a-restart")
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Fatalf("RestartNode was issued %d time(s), want once", asked)
	}
	got := operationRead(t, apiClient, "a-restart")
	if got.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
		t.Fatal("the restart reported Succeeded against a node that never left online")
	}

	// The node leaves, and comes back.
	api.reporting(nodeStatusInRestart)
	pass(t, r, "a-restart")
	pass(t, r, "a-restart")
	if got := operationRead(t, apiClient, "a-restart"); terminalOps(got.Status.Phase) {
		t.Fatalf("phase = %q (%s) while the node is still restarting", got.Status.Phase, got.Status.Message)
	}

	api.reporting(nodeStatusOnline)
	pass(t, r, "a-restart")
	pass(t, r, "a-restart")
	got = operationRead(t, apiClient, "a-restart")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded {
		t.Errorf("phase = %q (%s), want Succeeded once the node is back",
			got.Status.Phase, got.Status.Message)
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s) over the whole restart, want once", asked)
	}
}

// The two modifiers travel only when the operation states them, because the
// control plane defaults them itself and not sending one is not the same as
// sending false. The node is offline, which is the one state an unforced restart
// is accepted in.
func TestOnlyTheFlagsTheOperationStatesAreSent(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, _ := anOpsWorld(t, api)

	ops := anOperation("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}
	if len(api.restarts) != 1 {
		t.Fatalf("%d restarts were issued, want one", len(api.restarts))
	}
	if api.restarts[0].Force || api.restarts[0].ReattachVolume {
		t.Errorf("params = %+v, want both flags left to the control plane's own defaults",
			api.restarts[0])
	}

	stated := aControlPlane()
	r, _ = anOpsWorld(t, stated)
	ops = anOperation("a-forced-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	ops.Spec.Force = ptr.To(true)
	ops.Spec.ReattachVolume = ptr.To(true)
	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the forced restart request: %v", err)
	}
	if !stated.restarts[0].Force || !stated.restarts[0].ReattachVolume {
		t.Errorf("params = %+v, want what the operation stated", stated.restarts[0])
	}
}

// The wait is over when the node reports the state the action was for, and not
// before.
func TestTheWaitIsOverWhenTheNodeReportsWhatTheActionWasFor(t *testing.T) {
	cases := []struct {
		action simplyblockv1alpha2.StorageNodeOpsAction
		wanted string
		other  string
	}{
		{simplyblockv1alpha2.StorageNodeOpsActionShutdown, nodeStatusOffline, nodeStatusOnline},
		{simplyblockv1alpha2.StorageNodeOpsActionRestart, nodeStatusOnline, nodeStatusInRestart},
		{simplyblockv1alpha2.StorageNodeOpsActionSuspend, nodeStatusSuspended, nodeStatusOnline},
		{simplyblockv1alpha2.StorageNodeOpsActionResume, nodeStatusOnline, nodeStatusSuspended},
	}
	for _, c := range cases {
		t.Run(string(c.action), func(t *testing.T) {
			r, _ := anOpsWorld(t, aControlPlane().reporting(c.other))
			ops := anOperation("an-operation", c.action)

			done, err := performing(t, r, ops, stepAwaiting)
			if err != nil {
				t.Fatalf("the wait: %v", err)
			}
			if done {
				t.Errorf("the wait finished against a node reporting %s", c.other)
			}

			r, _ = anOpsWorld(t, aControlPlane().reporting(c.wanted))
			done, err = performing(t, r, ops, stepAwaiting)
			if err != nil {
				t.Fatalf("the wait: %v", err)
			}
			if !done {
				t.Errorf("the wait did not finish against a node reporting %s", c.wanted)
			}
		})
	}
}

// An action that runs a graph of its own does not issue a single request, and a
// step reached under one that does is a hand-edited object or a downgrade.
// Neither resolves by reconciling again, so both are terminal.
func TestAStepThatBelongsToNoActionEndsTheOperation(t *testing.T) {
	for name, at := range map[string]step{
		"a step of another action":  stepRequesting,
		"a step no action declares": step("Nowhere"),
	} {
		t.Run(name, func(t *testing.T) {
			ops := anAdvancingOperation("a-drain",
				simplyblockv1alpha2.StorageNodeOpsActionRemove, at)
			r, apiClient := anOpsWorld(t, aControlPlane(), ops)
			lockedBy(t, apiClient, "a-drain")

			pass(t, r, "a-drain")

			got := operationRead(t, apiClient, "a-drain")
			if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed {
				t.Errorf("phase = %q, want Failed for a Remove recorded at %s", got.Status.Phase, at)
			}
		})
	}
}

// A node the object has no UUID for has not been provisioned, which no number of
// passes will change.
func TestAnUnprovisionedNodeEndsTheOperation(t *testing.T) {
	node := anOpsNode()
	node.Status.UUID = ""
	r, apiClient := anOpsWorld(t, aControlPlane())
	if err := apiClient.Delete(context.Background(), anOpsNode()); err != nil {
		t.Fatalf("clearing the provisioned node: %v", err)
	}
	if err := apiClient.Create(context.Background(), node); err != nil {
		t.Fatalf("seeding the unprovisioned node: %v", err)
	}

	_, err := performing(t, r,
		anOperation("an-operation", simplyblockv1alpha2.StorageNodeOpsActionSuspend), stepRequesting)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) {
		t.Errorf("err = %v, want the terminal kind for a node with no backend behind it", err)
	}
}

// shutdownRequests runs the Requesting step of a Shutdown against an online node
// through the HTTP client, and returns the query string of every shutdown request
// the control plane received. It goes through the wire rather than a scripted
// fake because the control plane reads force from the query, and a fake that
// records an argument cannot say whether the argument reached the request.
func shutdownRequests(t *testing.T, force *bool) []string {
	t.Helper()
	var (
		mu      sync.Mutex
		queries []string
	)
	nodePath := "/api/v2/clusters/" + opsClusterID + "/storage-nodes/" + opsNodeID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost && req.URL.Path == nodePath+"/shutdown":
			mu.Lock()
			queries = append(queries, req.URL.RawQuery)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		case req.Method == http.MethodGet && req.URL.Path == nodePath:
			_ = json.NewEncoder(w).Encode(NodeReading{UUID: opsNodeID, Status: nodeStatusOnline})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)

	r, _ := anOpsWorld(t, &httpControlPlane{client: webapi.NewClient(server.URL)})
	ops := anOperation("a-shutdown", simplyblockv1alpha2.StorageNodeOpsActionShutdown)
	ops.Spec.Force = force
	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the shutdown request: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return queries
}

// A forced Shutdown reaches the control plane forced, which is what lets it past
// the resource floors, and an unforced one does not.
//
// Regression: SFAM-2871 — a StorageNodeOps Shutdown with spec.force was sent
// unforced, refused with 409 on the 2+2 scheme's node floor, and failed its step
// deadline, while `sbctl sn shutdown --force` on the same cluster succeeded.
func TestAShutdownCarriesForceOnlyWhenTheSpecSetsIt(t *testing.T) {
	cases := []struct {
		name  string
		force *bool
		want  string
	}{
		{"forced", ptr.To(true), "force=true"},
		{"not forced", ptr.To(false), ""},
		{"force absent", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			queries := shutdownRequests(t, c.force)
			if len(queries) != 1 {
				t.Fatalf("the control plane received %d shutdown request(s), want one", len(queries))
			}
			if queries[0] != c.want {
				t.Errorf("the shutdown request carried query %q, want %q", queries[0], c.want)
			}
		})
	}
}

// answeredBy runs the Requesting step of action against a node in the state the
// call starts from, with the call answered by err.
func answeredBy(
	t *testing.T, action simplyblockv1alpha2.StorageNodeOpsAction, err error,
) (bool, error) {
	t.Helper()
	from := map[simplyblockv1alpha2.StorageNodeOpsAction]struct{ status, method string }{
		simplyblockv1alpha2.StorageNodeOpsActionShutdown: {nodeStatusOnline, "ShutdownNode"},
		simplyblockv1alpha2.StorageNodeOpsActionRestart:  {nodeStatusOffline, "RestartNode"},
		simplyblockv1alpha2.StorageNodeOpsActionSuspend:  {nodeStatusOnline, "Suspend"},
		simplyblockv1alpha2.StorageNodeOpsActionResume:   {nodeStatusSuspended, "Resume"},
	}[action]
	api := aControlPlane().reporting(from.status).refusing(from.method, err)
	r, _ := anOpsWorld(t, api)
	return performing(t, r, anOperation("an-action", action), stepRequesting)
}

// requestingActions are the actions whose one call goes through request().
var requestingActions = []simplyblockv1alpha2.StorageNodeOpsAction{
	simplyblockv1alpha2.StorageNodeOpsActionShutdown,
	simplyblockv1alpha2.StorageNodeOpsActionRestart,
	simplyblockv1alpha2.StorageNodeOpsActionSuspend,
	simplyblockv1alpha2.StorageNodeOpsActionResume,
}

// Regression: 2026-12-07-shutdown-409-unexplained — the control plane answers a
// call it cannot run yet with 409 and the reason (a resource floor, a peer
// restarting, a node in the wrong state). Every action read it as an unexplained
// error, with no event, and the step ended with only its deadline expiry.
//
// A restart is the exception: the control plane answers a restart it refuses
// with 409 and one it cannot run yet with 503 (sbcli#1924), which
// TestARestartCallsAnswerIsReadAsTheControlPlaneMeansIt reads.
func TestA409IsHeldWithItsReasonByEveryAction(t *testing.T) {
	const reason = "Cannot shut down node: cluster would drop below the 2+2 node floor"
	for _, action := range requestingActions {
		if action == simplyblockv1alpha2.StorageNodeOpsActionRestart {
			continue
		}
		t.Run(string(action), func(t *testing.T) {
			done, err := answeredBy(t, action, &atlascp.StatusError{
				Op: "test", StatusCode: http.StatusConflict, Body: `{"detail":"` + reason + `"}`,
			})

			var blocked *blockedStepError
			if !errors.As(err, &blocked) || blocked.reason != ActionDeferred {
				t.Fatalf("err = %v, want the step held with %s", err, ActionDeferred)
			}
			if done {
				t.Error("the step finished on a refusal")
			}
			if !strings.Contains(blocked.message, reason) {
				t.Errorf("the hold says %q, want %q in it", blocked.message, reason)
			}
		})
	}
}

// A held shutdown says that spec.force takes the node down past the hold.
func TestAHeldShutdownPointsAtSpecForce(t *testing.T) {
	_, err := answeredBy(t, simplyblockv1alpha2.StorageNodeOpsActionShutdown,
		&atlascp.StatusError{Op: "test", StatusCode: http.StatusConflict, Body: `{"detail":"a peer is restarting"}`})

	if err == nil || !strings.Contains(err.Error(), "spec.force") {
		t.Errorf("err = %v, want it to name spec.force", err)
	}
}

// Any other 4xx is the control plane's decision, which asking again does not
// change, and the operation ends with it. No answer, or a 5xx, says nothing about
// whether the call took effect, and the step is retried.
//
// Regression: 2026-12-07-shutdown-409-unexplained — a refused call was retried
// until the step deadline.
func TestARefusalEndsEveryActionAndNoAnswerIsRetried(t *testing.T) {
	cases := map[string]struct {
		err      error
		terminal bool
	}{
		"a 400":     {&atlascp.StatusError{Op: "test", StatusCode: http.StatusBadRequest, Body: `{"detail":"bad node"}`}, true},
		"a 5xx":     {&atlascp.StatusError{Op: "test", StatusCode: http.StatusBadGateway, Body: "bad gateway"}, false},
		"no answer": {fmt.Errorf("http error: %w", context.DeadlineExceeded), false},
	}
	for _, action := range requestingActions {
		for name, c := range cases {
			t.Run(string(action)+"/"+name, func(t *testing.T) {
				done, err := answeredBy(t, action, c.err)

				var fatal *terminalStepError
				if got := errors.As(err, &fatal); got != c.terminal {
					t.Errorf("err = %v, terminal = %t, want %t", err, got, c.terminal)
				}
				if done || err == nil {
					t.Errorf("done, err = %t, %v; want the step unfinished with the error", done, err)
				}
			})
		}
	}
}
