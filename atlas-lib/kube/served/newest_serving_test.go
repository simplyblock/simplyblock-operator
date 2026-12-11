// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The newest version of a group that serves every resource named: a version
// that serves only some of them, such as one CRD left behind by an earlier
// release, does not count.

package served

import "testing"

var groupSnapshot = []string{"volumegroupsnapshots", "volumegroupsnapshotcontents", "volumegroupsnapshotclasses"}

func TestNewestVersionServingPassesOverAPartialVersion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resources map[string][]string
		want      string
	}{
		{"complete v1", map[string][]string{"groupsnapshot.storage.k8s.io/v1": groupSnapshot}, "v1"},
		{"the class alone", map[string][]string{
			"groupsnapshot.storage.k8s.io/v1": {"volumegroupsnapshotclasses"},
		}, ""},
		{"a partial v1 over a complete v1beta2", map[string][]string{
			"groupsnapshot.storage.k8s.io/v1":      {"volumegroupsnapshotclasses"},
			"groupsnapshot.storage.k8s.io/v1beta2": groupSnapshot,
		}, "v1beta2"},
		{"nothing", nil, ""},
	} {
		got, err := NewestVersionServing(t.Context(), newDiscovery(tc.resources),
			"groupsnapshot.storage.k8s.io", groupSnapshot, "v1", "v1beta2", "v1beta1")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: version = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Without resources it is NewestVersion.
func TestNewestVersionServingWithoutResourcesIsNewestVersion(t *testing.T) {
	d := newDiscovery(map[string][]string{"groupsnapshot.storage.k8s.io/v1beta2": nil})
	got, err := NewestVersionServing(t.Context(), d, "groupsnapshot.storage.k8s.io", nil, "v1", "v1beta2")
	if err != nil || got != "v1beta2" {
		t.Errorf("NewestVersionServing = %q, %v, want v1beta2", got, err)
	}
}

// One resource list per version, and the cached answer costs nothing more.
func TestCachedNewestVersionServingAsksOncePerVersion(t *testing.T) {
	c, d, _ := newCache(map[string][]string{"groupsnapshot.storage.k8s.io/v1": groupSnapshot})
	for range 3 {
		if got, err := c.NewestVersionServing(t.Context(), "groupsnapshot.storage.k8s.io", groupSnapshot,
			"v1", "v1beta2"); err != nil || got != "v1" {
			t.Fatalf("NewestVersionServing = %q, %v", got, err)
		}
	}
	if n := d.count(); n != 1 {
		t.Errorf("discovery called %d times, want once", n)
	}
}
