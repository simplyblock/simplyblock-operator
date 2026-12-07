// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the chart defaults an upgrade changes under a release that does
// not set them: the defaults read from each revision, the revision
// `helm upgrade` is applying, the target chart's embedded defaults, and the
// comparison itself.

package release

import (
	"reflect"
	"testing"
)

func TestDefaultChangesListsADefaultTheReleaseLeftToTheChart(t *testing.T) {
	from := map[string]any{"tls": map[string]any{"enabled": false, "issuer": "self"}}
	to := map[string]any{"tls": map[string]any{"enabled": true, "issuer": "self"}}

	got := DefaultChanges(from, to, nil)
	want := []DefaultChange{{Path: "tls.enabled", From: false, To: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes = %+v, want %+v", got, want)
	}
}

func TestDefaultChangesPassesOverWhatTheReleaseDecides(t *testing.T) {
	from := map[string]any{"tls": map[string]any{"enabled": false}, "storage": map[string]any{"class": "a"}}
	to := map[string]any{"tls": map[string]any{"enabled": true}, "storage": map[string]any{"class": "b"}}

	for name, set := range map[string]map[string]any{
		"the value itself":            {"tls": map[string]any{"enabled": false}, "storage": map[string]any{"class": "a"}},
		"a parent that is not a map":  {"tls": "off", "storage": nil},
		"the value set to the target": {"tls": map[string]any{"enabled": true}, "storage": map[string]any{"class": "b"}},
	} {
		if got := DefaultChanges(from, to, set); len(got) != 0 {
			t.Errorf("%s: changes = %+v, want none", name, got)
		}
	}
}

func TestDefaultChangesLeavesOutAValueOnlyOneChartHas(t *testing.T) {
	from := map[string]any{"old": 1, "kept": map[string]any{"a": 1}}
	to := map[string]any{"new": 2, "kept": map[string]any{"a": 1, "b": 2}}

	if got := DefaultChanges(from, to, nil); len(got) != 0 {
		t.Errorf("changes = %+v, want none: an added or removed value is not a changed default", got)
	}
}

func TestDefaultChangesComparesAListWhole(t *testing.T) {
	from := map[string]any{"zones": []any{"a", "b"}, "same": []any{"x"}}
	to := map[string]any{"zones": []any{"a", "c"}, "same": []any{"x"}}

	got := DefaultChanges(from, to, nil)
	if len(got) != 1 || got[0].Path != "zones" {
		t.Errorf("changes = %+v, want zones alone", got)
	}
}

func TestDefaultChangesIsSortedByPath(t *testing.T) {
	from := map[string]any{"b": 1, "a": map[string]any{"z": 1, "y": 1}}
	to := map[string]any{"b": 2, "a": map[string]any{"z": 2, "y": 2}}

	changes := DefaultChanges(from, to, nil)
	paths := make([]string, 0, len(changes))
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	if want := []string{"a.y", "a.z", "b"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
}

func TestARevisionCarriesItsChartsDefaults(t *testing.T) {
	defaults := map[string]any{"tls": map[string]any{"enabled": true}}
	deployed, found, err := Deployed(t.Context(),
		clusterWith(t, revisionWith(t, 1, beta6, "deployed", defaults, nil)), "simplyblock")
	if err != nil || !found {
		t.Fatalf("Deployed: %v, found %v", err, found)
	}
	if !reflect.DeepEqual(deployed.Defaults, defaults) {
		t.Errorf("defaults = %v, want %v", deployed.Defaults, defaults)
	}
}

// The pre-upgrade hook runs while `helm upgrade` has written its revision as
// pending-upgrade, which carries the target chart and the values it applies.
func TestPendingIsTheRevisionHelmIsApplying(t *testing.T) {
	config := map[string]any{"tls": map[string]any{"enabled": false}}
	c := clusterWith(t,
		revisionWith(t, 1, beta6, "superseded", nil, nil),
		revisionWith(t, 2, beta6, "deployed", nil, nil),
		revisionWith(t, 3, beta7, "pending-upgrade", map[string]any{"a": 1}, config))

	pending, found, err := Pending(t.Context(), c, "simplyblock", "simplyblock-operator")
	if err != nil || !found {
		t.Fatalf("Pending: %v, found %v", err, found)
	}
	if pending.Version != 3 || pending.ChartVersion != beta7 || !reflect.DeepEqual(pending.Values, config) {
		t.Errorf("pending = revision %d of %s with %v, want revision 3 of %s with %v",
			pending.Version, pending.ChartVersion, pending.Values, beta7, config)
	}
}

// Run by hand before `helm upgrade`, the prepare stage finds no pending
// revision, nor one of another release in the namespace.
func TestPendingWithoutAnUpgradeUnderwayIsNotFound(t *testing.T) {
	c := clusterWith(t, revisionWith(t, 2, beta6, "deployed", nil, nil))
	if _, found, err := Pending(t.Context(), c, "simplyblock", "simplyblock-operator"); err != nil || found {
		t.Errorf("Pending = found %v, %v; want nothing underway", found, err)
	}
	if _, found, err := Pending(t.Context(), c, "simplyblock", "another-release"); err != nil || found {
		t.Errorf("Pending of another release = found %v, %v; want nothing", found, err)
	}
}

// The embedded copy is the chart's values.yaml, so it holds what every chart
// version declares.
func TestTheTargetDefaultsAreTheChartsValues(t *testing.T) {
	defaults, err := TargetDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := defaults["chartDefaultsVersion"]; !ok {
		t.Errorf("defaults hold no chartDefaultsVersion: %d keys", len(defaults))
	}
	if image, ok := defaults["image"].(map[string]any); !ok || image["operator"] == nil {
		t.Errorf("defaults hold no image.operator")
	}
}
