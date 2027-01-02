// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A removal the control plane drains live.
//
// Where the control plane moves a node's data off it while it serves (its live
// drain), the node must still be running when prepare-removal arrives:
// prepare-removal drains it and then shuts it down itself. ShuttingDown leaves
// such a node running, and MigratingDevices follows the drain on an online node
// instead of reading it as a shutdown the control plane dropped.

package node

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// A node whose removal drains it is not shut down by the operator.
func TestShuttingDownLeavesANodeTheControlPlaneDrainsRunning(t *testing.T) {
	for _, state := range []string{"pending", "draining", "drained"} {
		t.Run(state, func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOnline)
			api.progress = RemovalProgress{Total: 2, NodeStatus: nodeStatusOnline, LiveDrain: state}
			r, _ := aDraining(t, api, &scriptedMover{})

			done, err := performing(t, r, aDrain(), stepShuttingDown)
			if err != nil || !done {
				t.Fatalf("done, err = %v, %v; want the step finished with nothing sent", done, err)
			}
			if asked := api.asked("ShutdownNode"); asked != 0 {
				t.Errorf("ShutdownNode was issued %d time(s); a node the control plane drains "+
					"must still serve when prepare-removal arrives", asked)
			}
		})
	}
}

// A control plane without live drain reports nothing, and the node is shut
// down as before.
func TestShuttingDownShutsANodeDownWithoutALiveDrain(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	api.progress = RemovalProgress{Total: 2, NodeStatus: nodeStatusOnline}
	r, _ := aDraining(t, api, &scriptedMover{})

	if _, err := performing(t, r, aDrain(), stepShuttingDown); err != nil {
		t.Fatalf("shutting down: %v", err)
	}
	if asked := api.asked("ShutdownNode"); asked != 1 {
		t.Errorf("ShutdownNode was issued %d time(s), want once", asked)
	}
}

// MigratingDevices starts the drain on the running node, and an online node
// is not a dropped shutdown while the control plane drains it, however long
// the drain takes.
func TestMigratingDevicesFollowsALiveDrainOnARunningNode(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	api.progress = RemovalProgress{Total: 2, NodeStatus: nodeStatusOnline, LiveDrain: "draining"}
	r, _, ops := aPendingDrain(t, api, &simplyblockv1alpha2.RemovalStatus{
		NodeStatus: nodeStatusOnline, LastProgressTime: minutesAgo(120),
	})

	done, err := performing(t, r, ops, stepMigratingDevices)
	if err != nil || done {
		t.Fatalf("done, err = %v, %v; want the step waiting on the drain", done, err)
	}
	if asked := api.asked("PrepareRemoval"); asked != 1 {
		t.Errorf("PrepareRemoval was issued %d time(s), want once: it starts the drain", asked)
	}
	if asked := api.asked("ShutdownNode"); asked != 0 {
		t.Errorf("ShutdownNode was issued %d time(s) during the drain", asked)
	}
}

// A drain the control plane gave up on fails the removal with the node still
// serving, once this operation has sent prepare-removal.
func TestALiveDrainTheControlPlaneGaveUpOnFailsTheRemoval(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	api.progress = RemovalProgress{Total: 2, Failed: 1, NodeStatus: nodeStatusOnline,
		LiveDrain: "pending", Message: "live drain: not finished within 4 h; put back"}
	r, _, ops := aPendingDrain(t, api, &simplyblockv1alpha2.RemovalStatus{
		NodeStatus: nodeStatusOnline, LastProgressTime: minutesAgo(5), LastPrepareTime: minutesAgo(5),
	})

	_, err := performing(t, r, ops, stepMigratingDevices)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "still serves") {
		t.Fatalf("err = %v, want the terminal kind saying the node still serves", err)
	}
	if asked := api.asked("PrepareRemoval"); asked != 0 {
		t.Errorf("PrepareRemoval was issued %d time(s); it would start the drain again", asked)
	}
}

// A failure left from an earlier removal does not end this one before it has
// asked for its own drain.
func TestAFailureLeftFromAnEarlierDrainDoesNotEndANewOne(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	api.progress = RemovalProgress{Total: 2, Failed: 1, NodeStatus: nodeStatusOnline, LiveDrain: "pending"}
	r, _ := aDraining(t, api, &scriptedMover{})

	done, err := performing(t, r, aDrain(), stepMigratingDevices)
	if err != nil || done {
		t.Fatalf("done, err = %v, %v; want the drain started and waited on", done, err)
	}
	if asked := api.asked("PrepareRemoval"); asked != 1 {
		t.Errorf("PrepareRemoval was issued %d time(s), want once", asked)
	}
}

// A drain the control plane refuses fails the removal with the node serving.
func TestARefusedLiveDrainFailsTheRemovalWithTheNodeServing(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline).refusing("PrepareRemoval",
		&ControlPlaneError{Status: http.StatusBadRequest,
			Body: `{"detail":"Can not remove node: live drain: the peers cannot hold its data"}`})
	api.progress = RemovalProgress{Total: 2, NodeStatus: nodeStatusOnline, LiveDrain: "pending"}
	r, _ := aDraining(t, api, &scriptedMover{})

	_, err := performing(t, r, aDrain(), stepMigratingDevices)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "still serves") {
		t.Fatalf("err = %v, want the terminal kind saying the node still serves", err)
	}
}

// Once the drain has emptied the node the control plane shuts it down, and
// the step goes on as after any shutdown: an offline node is sent
// prepare-removal again, which carries on from the drain.
func TestAfterTheDrainTheStepGoesOnAsAfterAShutdown(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusMigratingLvols)
	api.progress = RemovalProgress{Done: true, Total: 2, Completed: 2,
		NodeStatus: nodeStatusMigratingLvols, LiveDrain: "drained"}
	r, _ := aDraining(t, api, &scriptedMover{})

	done, err := performing(t, r, aDrain(), stepMigratingDevices)
	if err != nil || !done {
		t.Fatalf("done, err = %v, %v; want the step finished once the control plane reports it", done, err)
	}
}
