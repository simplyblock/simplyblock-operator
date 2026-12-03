package eventbridge

// Which control-plane log entries become Kubernetes events, and what those
// events say (design-control-plane-event-bridge.md §6, §8).

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

type entry = subscriptions.LogEntry

func TestWhichEntriesAreForwardedAndAsWhat(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    entry
		want string // "" = dropped
	}{
		{"a warning about anything", entry{Level: "Warning", Event: "STATUS_CHANGE", ObjectKind: "StorageNode"}, corev1.EventTypeWarning},
		{"an error", entry{Level: "Error", Event: "DISTR_IO_ERROR"}, corev1.EventTypeWarning},
		{"a critical", entry{Level: "Critical", Event: "LUN_TAKEOVER", ObjectKind: "NVMeDevice"}, corev1.EventTypeWarning},
		{"a floor restored", entry{Level: "Info", Event: "FLOOR", ObjectKind: "Cluster"}, corev1.EventTypeNormal},
		{"a LUN taken over", entry{Level: "Info", Event: "LUN_TAKEOVER", ObjectKind: "NVMeDevice"}, corev1.EventTypeNormal},
		{"a node added", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "StorageNode"}, corev1.EventTypeNormal},
		{"a device removed", entry{Level: "Info", Event: "OBJ_DELETED", ObjectKind: "NVMeDevice"}, corev1.EventTypeNormal},
		{"a pool added", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "Pool"}, corev1.EventTypeNormal},
		// Recorded as "created" on a node, but a firewall toggle, not the node.
		{"a port allowed", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "StorageNode", Code: "port_allowed"}, ""},
		{"a port denied", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "StorageNode", Code: "port_deny"}, ""},
		{"a node added, by code", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "StorageNode", Code: "snode_add"}, corev1.EventTypeNormal},
		{"a device removed, by code", entry{Level: "Info", Event: "OBJ_DELETED", ObjectKind: "NVMeDevice", Code: "device_delete"}, corev1.EventTypeNormal},
		{"a pool removed, by code", entry{Level: "Info", Event: "OBJ_DELETED", ObjectKind: "Pool", Code: "pool_remove"}, corev1.EventTypeNormal},
		// The operator reports these itself from its own reading (§6.2).
		{"a node's plain status change", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "StorageNode"}, ""},
		{"a cluster's plain status change", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "Cluster"}, ""},
		// One per object, and the bulk of a busy log (§10).
		{"a volume created", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "LVol"}, ""},
		{"a snapshot created", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "SnapShot"}, ""},
		{"a task update", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "JobSchedule"}, ""},
		{"debug", entry{Level: "Debug", Event: "STATUS_CHANGE"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := forwardAs(tc.e)
			if (tc.want == "") == ok || got != tc.want {
				t.Errorf("forwardAs = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

func TestTheReasonNamesTheSituationAndTheSource(t *testing.T) {
	for _, tc := range []struct {
		e    entry
		want string
	}{
		{entry{Code: "snode_rpc_timeout", Event: "STATUS_CHANGE"}, "ControlPlaneSnodeRpcTimeout"},
		{entry{Code: "two_node_host_fenced", Event: "TWO_NODE_HOST_FENCED"}, "ControlPlaneTwoNodeHostFenced"},
		// Written before the control plane recorded a code: the coarse event.
		{entry{Event: "FENCE_LOOP"}, "ControlPlaneFenceLoop"},
		{entry{}, "ControlPlaneEvent"},
	} {
		if got := reasonOf(tc.e); got != tc.want {
			t.Errorf("reasonOf(%+v) = %q, want %q", tc.e, got, tc.want)
		}
	}
}

func TestTheActionIsTheDomain(t *testing.T) {
	if got := actionOf(entry{Domain: "distr"}); got != "Distr" {
		t.Errorf("action %q", got)
	}
	if got := actionOf(entry{}); got != "ControlPlane" {
		t.Errorf("action without a domain %q", got)
	}
}

// The name is what makes a second sighting of one entry harmless (§9.1).
func TestTheEventNameIsTheSameForTheSameEntryAndObject(t *testing.T) {
	e := entry{ID: "aeaeaeae-aeae-aeae-aeae-aeaeaeaeaeae"}
	a, b := eventName(nodeName, e), eventName(nodeName, e)
	if a != b || a != "node-a.cp-aeaeaeaeaeaeaeae" {
		t.Errorf("names %q and %q", a, b)
	}
	if eventName("node-b", e) == a {
		t.Error("two objects share one name")
	}
	other := entry{ID: "bbbbbbbb-aeae-aeae-aeae-aeaeaeaeaeae"}
	if eventName(nodeName, other) == a {
		t.Error("two entries share one name")
	}
}

func TestTheNoteCarriesWhatFindsTheEntryInTheLog(t *testing.T) {
	disk := 3
	e := entry{ID: "aeaeaeae-aeae-aeae-aeae-aeaeaeaeaeae", Message: "rpc timeout on node n1", CausedBy: "monitor",
		Date: time.Date(2026, 12, 3, 10, 4, 11, 0, time.UTC), StorageID: &disk}

	note := noteOf(e)

	for _, want := range []string{"rpc timeout on node n1", "cp-event aeaeaeae-aeae-aeae-aeae-aeaeaeaeaeae", "monitor",
		"2026-12-03T10:04:11Z", "storage_id 3"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q does not carry %q", note, want)
		}
	}
}

func TestALongNoteIsCutToWhatTheAPIAccepts(t *testing.T) {
	// Both byte parities, so the cut lands inside a two-byte character in one.
	for _, message := range []string{strings.Repeat("é", 2000), "x" + strings.Repeat("é", 2000)} {
		note := noteOf(entry{ID: "x", Message: message})
		if len(note) > maxNoteBytes {
			t.Errorf("note of %d bytes", len(note))
		}
		if !strings.Contains(note, "cp-event x") {
			t.Error("cutting the message lost the entry id")
		}
		if !utf8.ValidString(note) {
			t.Error("the cut split a character")
		}
	}
}
