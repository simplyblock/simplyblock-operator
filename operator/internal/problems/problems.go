// Package problems keeps the problems that last on the objects they concern
// (design-control-plane-event-bridge.md §6.3–§6.5).
//
// An event expires within the hour, while a fence loop or a cluster below its
// resource floor lasts until something fixes it. Such a problem is therefore a
// condition, True while it is open, and each change of it is announced once: a
// Warning named after the problem when it opens, and a Normal
// <Type>Resolved, saying how long it lasted, when it closes. The condition
// says what is open now; the pair of events says when it opened and closed.
//
// The reconcilers decide whether a problem is open from what the control plane
// reports now, never from its log entries: an entry can be missed, and several
// problems write no entry when they end.
package problems

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
)

// The problem types. Each is a condition type on the object it concerns.
const (
	// BelowFloor is a StorageCluster whose online resources are below an
	// erasure-coding resource floor. The cluster is degraded for it.
	BelowFloor = "BelowFloor"
	// PortFenceLoop is a StorageNode whose client port for an lvstore is left
	// fenced, because SPDK fenced it again after every release.
	PortFenceLoop = "PortFenceLoop"
	// CoreDumpsNotKept is a StorageNode whose host keeps no core of a crash
	// of its SPDK: its core_pattern sends the core where the SPDK container
	// cannot read it, or nowhere (operator#1218). Nothing fails for it until
	// SPDK crashes, and then the crash cannot be diagnosed.
	CoreDumpsNotKept = "CoreDumpsNotKept"
)

// ReasonResolved is the reason of a problem's condition once it has closed.
const ReasonResolved = "Resolved"

// actionProblem is the action every problem event carries.
const actionProblem = "ReportProblem"

// Severity is how bad an open problem is, for the cluster's roll-up (§6.5).
type Severity string

const (
	// SeverityCritical is a problem with which I/O is or may be failing.
	SeverityCritical Severity = "Critical"
	// SeverityWarning is a problem that reduces protection or headroom.
	SeverityWarning Severity = "Warning"
)

// severities is fixed per type, so a roll-up can order problems without
// reading their messages.
var severities = map[string]Severity{
	BelowFloor:    SeverityCritical,
	PortFenceLoop: SeverityCritical,
	// Nothing fails for it; a crash's cause is what is lost.
	CoreDumpsNotKept: SeverityWarning,
}

// SeverityOf is the severity of a problem type; a type not listed is a
// warning.
func SeverityOf(problemType string) Severity {
	if s, ok := severities[problemType]; ok {
		return s
	}
	return SeverityWarning
}

// Problem is what a reconciler found about one problem type on one object.
type Problem struct {
	Type string
	// Open is whether the problem is there now.
	Open bool
	// Reason is the condition's reason while open, in CamelCase.
	Reason string
	// Message says what is wrong while open, and what resolved it when closed.
	Message string
}

// ChangeKind is what one Set did to a problem.
type ChangeKind int

const (
	// Unchanged is a problem still open, or still closed.
	Unchanged ChangeKind = iota
	// Opened is a problem that was not open and now is.
	Opened
	// Resolved is a problem that was open and no longer is.
	Resolved
)

// Change is a problem's transition, which Announce records.
type Change struct {
	Kind    ChangeKind
	Type    string
	Message string
	// OpenFor is how long a resolved problem was open.
	OpenFor time.Duration
}

// Set applies a problem to an object's conditions.
//
// An open problem is a True condition whose transition time is when it
// opened; a newer message replaces the old without moving that time. A closed
// problem is False with ReasonResolved. A problem that was never open adds no
// condition: an object carries only the problems it has had.
func Set(conds *[]metav1.Condition, generation int64, p Problem, now metav1.Time) Change {
	current := meta.FindStatusCondition(*conds, p.Type)
	wasOpen := current != nil && current.Status == metav1.ConditionTrue
	change := Change{Type: p.Type, Message: p.Message}

	if !p.Open {
		if current == nil {
			return change
		}
		if wasOpen {
			change.Kind = Resolved
			change.OpenFor = now.Sub(current.LastTransitionTime.Time)
		}
		meta.SetStatusCondition(conds, metav1.Condition{
			Type: p.Type, Status: metav1.ConditionFalse, Reason: ReasonResolved,
			Message: p.Message, ObservedGeneration: generation, LastTransitionTime: now,
		})
		return change
	}

	if !wasOpen {
		change.Kind = Opened
	}
	meta.SetStatusCondition(conds, metav1.Condition{
		Type: p.Type, Status: metav1.ConditionTrue, Reason: p.Reason,
		Message: p.Message, ObservedGeneration: generation, LastTransitionTime: now,
	})
	return change
}

// Announce records a change as an event on the object it concerns: a Warning
// named after the problem when it opened, a Normal <Type>Resolved when it
// closed, and nothing when nothing changed. Callers announce after the status
// write that made the change, so a failed write announces nothing.
func Announce(recorder events.EventRecorder, object runtime.Object, change Change) {
	if recorder == nil {
		return
	}
	switch change.Kind {
	case Opened:
		recorder.Eventf(object, nil, corev1.EventTypeWarning, change.Type, actionProblem, "%s", change.Message)
	case Resolved:
		note := "resolved, open for " + change.OpenFor.Round(time.Second).String()
		if change.Message != "" {
			note += ": " + change.Message
		}
		recorder.Eventf(object, nil, corev1.EventTypeNormal, change.Type+"Resolved", actionProblem, "%s", note)
	}
}
