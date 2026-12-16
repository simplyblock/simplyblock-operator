// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Checks the manager role against what the control plane's local storage code
// does with it (design-controlplane-storage.md §7.3): every verb it calls is
// granted, because envtest and the fake client enforce no RBAC, and no verb it
// never calls is granted cluster-wide on the admission policy kinds.

package rbac

import (
	"slices"
	"testing"
)

// verbsOn collects the verbs role.yaml grants on one resource of one group.
func verbsOn(t *testing.T, group, resource string) []string {
	t.Helper()
	var verbs []string
	for _, rule := range rulesIn(t, "role.yaml") {
		if slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) {
			verbs = append(verbs, rule.Verbs...)
		}
	}
	slices.Sort(verbs)
	return slices.Compact(verbs)
}

// An orphaned PV loses the provisioner's finalizer by a patch and is then
// deleted (localstorage_status.go removeIfOrphaned).
func TestTheManagerCanRemoveAnOrphanedVolume(t *testing.T) {
	got := verbsOn(t, "", "persistentvolumes")
	for _, want := range []string{"patch", "delete"} {
		if !slices.Contains(got, want) {
			t.Errorf("persistentvolumes verbs = %v, want %s", got, want)
		}
	}
}

// The class's admission policy is only applied: nothing reads it back through
// the cache, and nothing removes it.
func TestTheLocalStorageObjectsAreOnlyApplied(t *testing.T) {
	want := []string{"create", "get", "patch"}
	for _, r := range []struct{ group, resource string }{
		{"admissionregistration.k8s.io", "validatingadmissionpolicies"},
		{"admissionregistration.k8s.io", "validatingadmissionpolicybindings"},
	} {
		if got := verbsOn(t, r.group, r.resource); !slices.Equal(got, want) {
			t.Errorf("%s verbs = %v, want exactly %v", r.resource, got, want)
		}
	}
}
