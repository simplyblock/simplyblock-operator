package problems

import (
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// MaxRolledUp is how many open problems a roll-up lists. The counts are not
// capped.
const MaxRolledUp = 20

// Source is one object whose conditions a roll-up reads.
type Source struct {
	Kind, Name string
	Conditions []metav1.Condition
}

// Open is every open problem of a set of objects (§6.5): each condition of a
// problem type that is True. Other conditions an object carries are not
// problems. The most severe come first, then the oldest, then by object.
func Open(sources []Source) []simplyblockv1alpha2.OpenProblem {
	var items []simplyblockv1alpha2.OpenProblem
	for _, source := range sources {
		for _, c := range source.Conditions {
			if _, isProblem := severities[c.Type]; !isProblem || c.Status != metav1.ConditionTrue {
				continue
			}
			items = append(items, simplyblockv1alpha2.OpenProblem{
				Kind: source.Kind, Name: source.Name, Type: c.Type,
				Severity: string(severities[c.Type]), Since: c.LastTransitionTime, Message: c.Message,
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Severity != b.Severity {
			return a.Severity == string(SeverityCritical)
		}
		if !a.Since.Equal(&b.Since) {
			return a.Since.Before(&b.Since)
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})
	return items
}

// RollUp is the open problems of a set of objects as a cluster's status
// publishes them: counted in full, listed up to MaxRolledUp.
func RollUp(sources []Source) simplyblockv1alpha2.OpenProblems {
	items := Open(sources)
	out := simplyblockv1alpha2.OpenProblems{Count: int32(len(items))} //nolint:gosec // a count of conditions
	for _, item := range items {
		if item.Severity == string(SeverityCritical) {
			out.Critical++
		}
	}
	if len(items) > MaxRolledUp {
		items = items[:MaxRolledUp]
	}
	out.Items = items
	return out
}
