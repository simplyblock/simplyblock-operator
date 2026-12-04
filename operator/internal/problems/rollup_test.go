package problems

// Every open problem of a cluster in one place, so "is anything wrong" is one
// read (design-control-plane-event-bridge.md §6.5).

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func condition(typ string, status metav1.ConditionStatus, since time.Time, message string) metav1.Condition {
	return metav1.Condition{Type: typ, Status: status, LastTransitionTime: metav1.NewTime(since), Message: message}
}

func TestOnlyOpenProblemsAreRolledUp(t *testing.T) {
	sources := []Source{
		{Kind: "StorageCluster", Name: "c", Conditions: []metav1.Condition{
			condition(BelowFloor, metav1.ConditionFalse, t0.Time, "resolved"),
		}},
		{Kind: "StorageNode", Name: "n1", Conditions: []metav1.Condition{
			condition(PortFenceLoop, metav1.ConditionTrue, t0.Time, "LVS_1 fenced"),
			// Not a problem type: a node's other conditions are not problems.
			condition("Deprecated", metav1.ConditionTrue, t0.Time, "spec.config.x is deprecated"),
		}},
	}

	got := RollUp(sources)

	if got.Count != 1 || got.Critical != 1 || len(got.Items) != 1 {
		t.Fatalf("roll-up %+v, want the one fence loop", got)
	}
	item := got.Items[0]
	if item.Kind != "StorageNode" || item.Name != "n1" || item.Type != PortFenceLoop ||
		item.Severity != string(SeverityCritical) || !item.Since.Equal(&t0) || item.Message != "LVS_1 fenced" {
		t.Errorf("item %+v", item)
	}
}

func TestTheMostSevereAndOldestComeFirst(t *testing.T) {
	saved := severities
	t.Cleanup(func() { severities = saved })
	severities = map[string]Severity{BelowFloor: SeverityCritical, PortFenceLoop: SeverityCritical, "Minor": SeverityWarning}

	sources := []Source{
		{Kind: "StorageNode", Name: "n2", Conditions: []metav1.Condition{
			condition("Minor", metav1.ConditionTrue, t0.Add(-time.Hour), "old but minor"),
			condition(PortFenceLoop, metav1.ConditionTrue, t1.Time, "newer critical"),
		}},
		{Kind: "StorageCluster", Name: "c", Conditions: []metav1.Condition{
			condition(BelowFloor, metav1.ConditionTrue, t0.Time, "older critical"),
		}},
	}

	got := RollUp(sources)

	order := make([]string, 0, len(got.Items))
	for _, item := range got.Items {
		order = append(order, item.Message)
	}
	if fmt.Sprint(order) != "[older critical newer critical old but minor]" {
		t.Errorf("order %v", order)
	}
	if got.Count != 3 || got.Critical != 2 {
		t.Errorf("counts %d/%d, want 3/2", got.Count, got.Critical)
	}
}

// The list is capped so the status stays small; the counts are not.
func TestTheListIsCappedAndTheCountsAreNot(t *testing.T) {
	var conds []metav1.Condition
	sources := make([]Source, 0, 30)
	for i := range 30 {
		conds = []metav1.Condition{condition(PortFenceLoop, metav1.ConditionTrue, t0.Add(time.Duration(i)*time.Second), "x")}
		sources = append(sources, Source{Kind: "StorageNode", Name: fmt.Sprintf("n%02d", i), Conditions: conds})
	}

	got := RollUp(sources)

	if got.Count != 30 || len(got.Items) != MaxRolledUp {
		t.Errorf("count %d, items %d; want 30 and %d", got.Count, len(got.Items), MaxRolledUp)
	}
}

func TestNoOpenProblemIsAnEmptyRollUp(t *testing.T) {
	got := RollUp([]Source{{Kind: "StorageCluster", Name: "c"}})
	if got.Count != 0 || got.Critical != 0 || len(got.Items) != 0 {
		t.Errorf("roll-up %+v", got)
	}
}
