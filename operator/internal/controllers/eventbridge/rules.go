package eventbridge

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
)

// The control plane's log levels.
const (
	levelInfo     = "Info"
	levelWarning  = "Warning"
	levelError    = "Error"
	levelCritical = "Critical"
)

// The control plane's model names an entry can be about.
const (
	kindCluster     = "Cluster"
	kindStorageNode = "StorageNode"
	kindDevice      = "NVMeDevice"
	kindJMDevice    = "JMDevice"
	kindPool        = "Pool"
	kindVolume      = "LVol"
	kindSnapshot    = "SnapShot"
	// kindManagementNode is a control-plane management node.
	kindManagementNode = "MgmtNode"
)

// maxNoteBytes is the most an events.k8s.io/v1 note may hold.
const maxNoteBytes = 1024

// infoEventsForwarded are the Info entries that are news on their own: not a
// status the operator already reports, and not one per volume (§6.1).
var infoEventsForwarded = map[string]bool{"FLOOR": true, "LUN_TAKEOVER": true, "FENCE_LOOP": true}

// infoLifecycleKinds are the kinds whose Info creation and deletion are
// forwarded: few, and the objects the operator mirrors.
var infoLifecycleKinds = map[string]bool{kindStorageNode: true, kindDevice: true, kindJMDevice: true, kindPool: true}

// lifecycleCodes are the situations that are such an object's creation or
// deletion. Other entries recorded as created on a node, a port allowed or
// denied during a restart among them, are not; an entry with no code (an
// older control plane) is judged by its kind alone.
var lifecycleCodes = map[string]bool{
	"snode_add": true, "snode_delete": true,
	"device_create": true, "device_delete": true,
	"pool_add": true, "pool_remove": true,
}

// reportedByCondition maps the situations (`code`) of a problem that lasts to
// the condition that reports it (§6.3). Such an entry is not an event: the
// event would expire within the hour while the problem is still there, and
// the condition says when it opened and when it was resolved.
//
// A code is added here with the condition that reports it, never before, so a
// problem is never left with neither. An entry without a code (an older
// control plane) is not matched, since its coarse event also covers
// situations no condition reports.
var reportedByCondition = map[string]string{
	"cluster_floor_violation":   problems.BelowFloor,
	"cluster_floor_restored":    problems.BelowFloor,
	"snode_fence_loop_detected": problems.PortFenceLoop,
}

// The distrib's report that one of its devices went away. Every node using
// the device reports it, and the operator already records the transition
// on the StorageDevice from the device's own state (§6.6). The distrib's
// other device reports, its read, write and open errors, are happenings the
// operator cannot see, and stay.
const (
	distribDeviceStatus = "device_status"
	distribDeviceRemove = "SPDK_BDEV_EVENT_REMOVE"
)

// distribStatus is the status a distrib's device report names. The API
// appends the report's repeat count to the message ("SPDK_BDEV_EVENT_REMOVE
// (1)"), so the status is its first word.
func distribStatus(message string) string {
	status, _, _ := strings.Cut(message, " ")
	return status
}

// forwardAs is the type of the event an entry becomes, or false when it is
// not forwarded (design-control-plane-event-bridge.md §6.2).
//
// Every Warning, Error and Critical entry is forwarded, except one a
// condition reports and a distrib's device removal. Of the Info entries, only
// a floor restored, a LUN takeover, a fence loop, and a node, device or pool
// created or deleted are: a plain status change of a cluster, node, device or
// pool is one the operator already reports from its own reading (§6.6), and
// volume, snapshot and task entries are one per object and the bulk of a
// busy log (§10).
func forwardAs(e subscriptions.LogEntry) (string, bool) {
	if _, ok := reportedByCondition[e.Code]; ok {
		return "", false
	}
	if e.Code == distribDeviceStatus && distribStatus(e.Message) == distribDeviceRemove {
		return "", false
	}
	switch e.Level {
	case levelWarning, levelError, levelCritical:
		return corev1.EventTypeWarning, true
	case levelInfo:
		if infoEventsForwarded[e.Event] {
			return corev1.EventTypeNormal, true
		}
		if (e.Event == "OBJ_CREATED" || e.Event == "OBJ_DELETED") && infoLifecycleKinds[e.ObjectKind] &&
			(e.Code == "" || lifecycleCodes[e.Code]) {
			return corev1.EventTypeNormal, true
		}
	}
	return "", false
}

// reasonOf is ControlPlane followed by the entry's situation, or by its coarse
// event on an entry written before the control plane recorded one. The prefix
// keeps the control plane's account apart from the operator's own reasons.
func reasonOf(e subscriptions.LogEntry) string {
	situation := e.Code
	if situation == "" {
		situation = e.Event
	}
	if situation == "" {
		situation = "event"
	}
	return "ControlPlane" + camel(situation)
}

// actionOf is the part of the control plane the entry came from.
func actionOf(e subscriptions.LogEntry) string {
	if e.Domain == "" {
		return "ControlPlane"
	}
	return camel(e.Domain)
}

// eventName is the event's name: the object's and the entry's, so a second
// sighting of one entry (a reconnect's snapshot, a new leader) is a create
// the API refuses as already there (§9.1).
func eventName(object string, e subscriptions.LogEntry) string {
	id := strings.ReplaceAll(e.ID, "-", "")
	if len(id) > 16 {
		id = id[:16]
	}
	return fmt.Sprintf("%s.cp-%s", object, strings.ToLower(id))
}

// noteOf is the control plane's message, then what finds the entry in
// `sbctl cluster get-logs`: its id, who caused it, when, and the device or
// distrib it names. The message is cut, on a character boundary, to keep the
// whole within what the API accepts; the trailer is never cut.
func noteOf(e subscriptions.LogEntry) string {
	parts := []string{"cp-event " + e.ID}
	if e.CausedBy != "" {
		parts = append(parts, e.CausedBy)
	}
	if !e.Date.IsZero() {
		parts = append(parts, e.Date.UTC().Format(time.RFC3339))
	}
	if e.StorageID != nil {
		parts = append(parts, fmt.Sprintf("storage_id %d", *e.StorageID))
	}
	if e.VUID != nil {
		parts = append(parts, fmt.Sprintf("vuid %d", *e.VUID))
	}
	trailer := " [" + strings.Join(parts, ", ") + "]"

	message := e.Message
	if room := maxNoteBytes - len(trailer); len(message) > room {
		cut := room - len("…")
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:max(cut, 0)] + "…"
	}
	return message + trailer
}

// camel turns snake_case or SHOUTING_CASE into CamelCase.
func camel(s string) string {
	var b strings.Builder
	for _, word := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		lower := strings.ToLower(word)
		r, size := utf8.DecodeRuneInString(lower)
		b.WriteRune(unicode.ToUpper(r))
		b.WriteString(lower[size:])
	}
	return b.String()
}
