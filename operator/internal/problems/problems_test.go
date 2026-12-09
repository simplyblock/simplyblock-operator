package problems

// A problem that lasts is a condition that is True while it is open, and each
// change is announced once: a Warning when it opens, a Normal <Type>Resolved
// when it closes (design-control-plane-event-bridge.md §6.3, §6.4).

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

var (
	t0 = metav1.NewTime(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	t1 = metav1.NewTime(t0.Add(7 * time.Minute))
)

func open(message string) Problem {
	return Problem{Type: BelowFloor, Open: true, Reason: "NodeFloor", Message: message}
}

func TestAProblemOpensAsATrueCondition(t *testing.T) {
	var conds []metav1.Condition

	change := Set(&conds, 3, open("nodes online 3 < floor 4"), t0)

	c := meta.FindStatusCondition(conds, BelowFloor)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "NodeFloor" ||
		c.Message != "nodes online 3 < floor 4" || !c.LastTransitionTime.Equal(&t0) || c.ObservedGeneration != 3 {
		t.Fatalf("condition %+v", c)
	}
	if change.Kind != Opened {
		t.Errorf("change %+v, want opened", change)
	}
}

func TestAProblemStillOpenIsNotOpenedAgain(t *testing.T) {
	var conds []metav1.Condition
	Set(&conds, 1, open("nodes online 3 < floor 4"), t0)

	change := Set(&conds, 1, open("nodes online 2 < floor 4"), t1)

	c := meta.FindStatusCondition(conds, BelowFloor)
	if c.Message != "nodes online 2 < floor 4" {
		t.Errorf("message %q not updated", c.Message)
	}
	if !c.LastTransitionTime.Equal(&t0) {
		t.Errorf("transition time moved to %v; it is when the problem opened", c.LastTransitionTime)
	}
	if change.Kind != Unchanged {
		t.Errorf("change %+v, want none", change)
	}
}

func TestAProblemResolvesAndSaysHowLongItLasted(t *testing.T) {
	var conds []metav1.Condition
	Set(&conds, 1, open("nodes online 3 < floor 4"), t0)

	change := Set(&conds, 1, Problem{Type: BelowFloor, Message: "every floor is met again"}, t1)

	c := meta.FindStatusCondition(conds, BelowFloor)
	if c.Status != metav1.ConditionFalse || c.Reason != ReasonResolved || !c.LastTransitionTime.Equal(&t1) {
		t.Fatalf("condition %+v", c)
	}
	if change.Kind != Resolved || change.OpenFor != 7*time.Minute {
		t.Errorf("change %+v, want resolved after 7m", change)
	}
}

// Absent is not a problem: a resolved problem that never opened writes no
// condition, so an object only carries the conditions it has had.
func TestAProblemThatNeverOpenedWritesNothing(t *testing.T) {
	var conds []metav1.Condition

	change := Set(&conds, 1, Problem{Type: BelowFloor}, t0)

	if len(conds) != 0 || change.Kind != Unchanged {
		t.Errorf("conditions %+v, change %+v", conds, change)
	}
}

func TestAResolvedProblemThatReopensIsOpenedAgain(t *testing.T) {
	var conds []metav1.Condition
	Set(&conds, 1, open("a"), t0)
	Set(&conds, 1, Problem{Type: BelowFloor}, t1)

	if change := Set(&conds, 1, open("b"), metav1.NewTime(t1.Add(time.Minute))); change.Kind != Opened {
		t.Errorf("change %+v, want opened", change)
	}
}

type recorded struct{ eventType, reason, action, note string }

type capturingRecorder struct{ got []recorded }

func (r *capturingRecorder) Eventf(_, _ runtime.Object, eventtype, reason, action, note string, args ...any) {
	r.got = append(r.got, recorded{eventtype, reason, action, fmt.Sprintf(note, args...)})
}

func TestEachChangeIsAnnouncedOnce(t *testing.T) {
	rec := &capturingRecorder{}
	Announce(rec, nil, Change{Kind: Opened, Type: PortFenceLoop, Message: "lvstore LVS_1 fenced until 10:10"})
	Announce(rec, nil, Change{Kind: Unchanged, Type: PortFenceLoop})
	Announce(rec, nil, Change{Kind: Resolved, Type: PortFenceLoop, OpenFor: 7 * time.Minute,
		Message: "the loop's window has passed"})

	if len(rec.got) != 2 {
		t.Fatalf("events %+v, want an open and a resolve", rec.got)
	}
	opened, resolved := rec.got[0], rec.got[1]
	if opened.eventType != corev1.EventTypeWarning || opened.reason != "PortFenceLoop" ||
		opened.note != "lvstore LVS_1 fenced until 10:10" {
		t.Errorf("open event %+v", opened)
	}
	if resolved.eventType != corev1.EventTypeNormal || resolved.reason != "PortFenceLoopResolved" ||
		!strings.Contains(resolved.note, "open for 7m0s") || !strings.Contains(resolved.note, "the loop's window has passed") {
		t.Errorf("resolve event %+v", resolved)
	}
	if opened.action != actionProblem || resolved.action != actionProblem {
		t.Errorf("actions %q, %q", opened.action, resolved.action)
	}
}

func TestEveryProblemTypeHasASeverity(t *testing.T) {
	for _, typ := range []string{BelowFloor, PortFenceLoop} {
		if s := SeverityOf(typ); s != SeverityCritical && s != SeverityWarning {
			t.Errorf("%s has severity %q", typ, s)
		}
	}
	if SeverityOf("SomethingNew") != SeverityWarning {
		t.Error("an unlisted type is not a warning")
	}
}
