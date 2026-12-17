// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Checks on the RBAC manifests the operator ships: the roles in this directory,
// which Kustomize installs, and their copies in the Helm chart. The test sits
// next to the manifests it reads because they are its only input.

package rbac

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const simplyblockGroup = "storage.simplyblock.io"

// chartRolesDir holds the chart's copies of the roles in this directory, which
// helm-charts/scripts/sync-from-operator.sh writes.
const chartRolesDir = "../../../helm-charts/charts/simplyblock-operator/templates/roles"

// Regression: #192 — four per-kind admin ClusterRoles (storagebackup,
// storagegroupbackup, storagenodeset, and task) granted verbs: ['*'] on their
// simplyblock kind. A wildcard grants every verb Kubernetes adds later, before
// anyone reviews it, and gave a subject bound to an "admin" role more than the
// explicit create, read, update, and delete verbs every other role carries.
func TestNoShippedRoleGrantsWildcardsOnSimplyblockResources(t *testing.T) {
	for _, dir := range []string{".", chartRolesDir} {
		files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no manifests found in %s", dir)
		}
		for _, file := range files {
			if filepath.Base(file) == "kustomization.yaml" {
				continue
			}
			for _, rule := range rulesIn(t, file) {
				if !slices.Contains(rule.APIGroups, simplyblockGroup) && !slices.Contains(rule.APIGroups, "*") {
					continue
				}
				if slices.Contains(rule.Verbs, "*") {
					t.Errorf("%s grants every verb on %s", file, strings.Join(rule.Resources, ", "))
				}
				if slices.Contains(rule.Resources, "*") {
					t.Errorf("%s grants %s on every resource in %s", file, strings.Join(rule.Verbs, ", "), simplyblockGroup)
				}
			}
		}
	}
}

// rulesIn returns the rules of every Role and ClusterRole in a manifest file,
// which may hold several documents.
func rulesIn(t *testing.T, file string) []rbacv1.PolicyRule {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var rules []rbacv1.PolicyRule
	for _, doc := range strings.Split(string(raw), "\n---") {
		var role struct {
			Kind  string              `json:"kind"`
			Rules []rbacv1.PolicyRule `json:"rules"`
		}
		if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if role.Kind == "Role" || role.Kind == "ClusterRole" {
			rules = append(rules, role.Rules...)
		}
	}
	return rules
}
