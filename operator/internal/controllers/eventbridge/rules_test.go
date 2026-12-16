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
		// An end of SPDK is a happening, one per end (design-spdk-termination-capture.md
		// §9.2): a crash or a requested kill is forwarded, a planned end is not news.
		{"SPDK crashed", entry{Level: "Error", Event: "STATUS_CHANGE", ObjectKind: "StorageNode", Code: "snode_spdk_terminated"}, corev1.EventTypeWarning},
		{"SPDK killed for a hung RPC", entry{Level: "Warning", Event: "STATUS_CHANGE", ObjectKind: "StorageNode", Code: "snode_spdk_terminated"}, corev1.EventTypeWarning},
		{"SPDK stopped by a shutdown", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "StorageNode", Code: "snode_spdk_terminated"}, ""},
		// The operator reports these itself from its own reading (§6.2).
		{"a node's plain status change", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "StorageNode"}, ""},
		{"a cluster's plain status change", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "Cluster"}, ""},
		// One per object, and the bulk of a busy log (§10).
		{"a volume created", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "LVol"}, ""},
		{"a snapshot created", entry{Level: "Info", Event: "OBJ_CREATED", ObjectKind: "SnapShot"}, ""},
		{"a task update", entry{Level: "Info", Event: "STATUS_CHANGE", ObjectKind: "JobSchedule"}, ""},
		{"debug", entry{Level: "Debug", Event: "STATUS_CHANGE"}, ""},
		// A distrib's report that a device went away is the transition the
		// operator reports as DeviceStateUnknown itself (§6.6).
		{"a distrib's device removal", entry{Level: "Error", Domain: "distr", Event: "device_status", Code: "device_status",
			Message: "SPDK_BDEV_EVENT_REMOVE"}, ""},
		// Its I/O errors are not: they are happenings the operator cannot see.
		{"a distrib's read error", entry{Level: "Error", Domain: "distr", Event: "device_status", Code: "device_status",
			Message: "error_read"}, corev1.EventTypeWarning},
		{"a distrib's open error", entry{Level: "Error", Domain: "distr", Event: "device_status", Code: "device_status",
			Message: "error_open"}, corev1.EventTypeWarning},
		// The API appends the repeat count to a distrib's device report, as
		// cluster_111's and cluster_61's live runs read it.
		{"a distrib's device removal, with its count", entry{Level: "Error", Domain: "distr", Event: "device_status",
			Code: "device_status", Message: "SPDK_BDEV_EVENT_REMOVE (1)"}, ""},
		{"a distrib's read error, with its count", entry{Level: "Error", Domain: "distr", Event: "device_status",
			Code: "device_status", Message: "error_read (3)"}, corev1.EventTypeWarning},
		// Problems that last are conditions: BelowFloor and PortFenceLoop (§6.3).
		{"a floor violation", entry{Level: "Warning", Event: "FLOOR", Code: "cluster_floor_violation"}, ""},
		{"a floor restored, by code", entry{Level: "Info", Event: "FLOOR", Code: "cluster_floor_restored"}, ""},
		{"a fence loop", entry{Level: "Error", Event: "FENCE_LOOP", Code: "snode_fence_loop_detected"}, ""},
		{"a stalled replication, which no condition reports yet",
			entry{Level: "Error", Event: "REPLICATION_STALLED", Code: "replication_merge_failing"}, corev1.EventTypeWarning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := forwardAs(tc.e)
			if (tc.want == "") == ok || got != tc.want {
				t.Errorf("forwardAs = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

// A problem that lasts is a condition, not an event (§6.2, §6.3). Its entries
// are dropped, but only those of a problem a condition already reports, so a
// problem never goes unreported while its condition is still to come.
func TestAnEntryOfAProblemAConditionReportsIsDropped(t *testing.T) {
	saved := reportedByCondition
	t.Cleanup(func() { reportedByCondition = saved })
	reportedByCondition = map[string]string{"snode_fence_loop_detected": "PortFenceLoop"}

	if _, ok := forwardAs(entry{Level: "Error", Event: "FENCE_LOOP", Code: "snode_fence_loop_detected"}); ok {
		t.Error("a fence loop the PortFenceLoop condition reports was forwarded")
	}
	if got, ok := forwardAs(entry{Level: "Error", Event: "REPLICATION_STALLED", Code: "replication_merge_failing"}); !ok ||
		got != corev1.EventTypeWarning {
		t.Error("a problem no condition reports yet was dropped")
	}
	// An older control plane writes no code, and its entry cannot be told
	// apart from the situations a condition does not cover: it is forwarded.
	if _, ok := forwardAs(entry{Level: "Error", Event: "FENCE_LOOP"}); !ok {
		t.Error("an entry without a code was dropped")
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
