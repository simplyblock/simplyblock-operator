// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Checks that the operator cannot grant more than it holds (#183): it writes
// no Role or ClusterRole, holds no escalate, and binds only the workload roles
// the install ships. The manifests are the input, as in workload_rbac_test.go.

package rbac

import (
	"os"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac"
)

const (
	// workloadRoles is the file of ClusterRoles the operator binds.
	workloadRoles = "workload_role.yaml"

	// chartWorkloadRoles is the chart's copy of it.
	chartWorkloadRoles = chartDir + "/templates/roles/" + workloadRoles

	// kustomizePrefix is the namePrefix config/default applies.
	kustomizePrefix = "simplyblock-operator-"
)

// operatorRoleFiles hold every role bound to the operator's ServiceAccount.
var operatorRoleFiles = []string{"role.yaml", chartManagerRole, chartOperatorManifest}

// onRoles reports whether a rule covers Roles or ClusterRoles.
func onRoles(rule rbacv1.PolicyRule) bool {
	if !slices.Contains(rule.APIGroups, rbacv1.GroupName) && !slices.Contains(rule.APIGroups, "*") {
		return false
	}
	return slices.ContainsFunc(rule.Resources, func(r string) bool {
		return r == "roles" || r == "clusterroles" || r == "*"
	})
}

// Regression: #183 — the operator held escalate and bind on every Role and
// ClusterRole, so it could write a role granting anything and bind it to any
// account, itself included. Name-scoping escalate does not close it: a holder
// that may rewrite a role and bind it has every permission (shown on a live
// cluster). The operator now writes no role and deletes only the ones earlier
// versions created, by name.
func TestOperatorHoldsNoEscalateAndWritesNoRoles(t *testing.T) {
	for _, file := range operatorRoleFiles {
		for _, object := range manifestObjects(t, file) {
			if object.Kind != kindClusterRole && object.Kind != kindRole {
				continue
			}
			for _, rule := range object.Rules {
				if !onRoles(rule) {
					continue
				}
				for _, verb := range rule.Verbs {
					switch verb {
					case "escalate", "create", "update", "patch", "deletecollection", "*":
						t.Errorf("%s: %s %s grants %s on %s",
							file, object.Kind, object.Metadata.Name, verb, strings.Join(rule.Resources, ", "))
					case "delete", "bind":
						if len(rule.ResourceNames) == 0 {
							t.Errorf("%s: %s %s grants %s on every one of %s",
								file, object.Kind, object.Metadata.Name, verb, strings.Join(rule.Resources, ", "))
						}
					}
				}
			}
		}
	}
}

// The other half: what the operator may bind is exactly the roles its
// controllers bind. A name missing here fails the binding at run time, and a
// name too many is a role the operator could hand out for no reason.
func TestOperatorBindsExactlyTheRolesItsControllersBind(t *testing.T) {
	want := slices.Sorted(slices.Values(workloadrbac.Bindable()))
	for _, file := range []string{"role.yaml", chartManagerRole} {
		var names []string
		for _, object := range manifestObjects(t, file) {
			for _, rule := range object.Rules {
				if onRoles(rule) && slices.Contains(rule.Verbs, "bind") {
					names = append(names, rule.ResourceNames...)
				}
			}
		}
		slices.Sort(names)
		if !slices.Equal(slices.Compact(names), want) {
			t.Errorf("%s: bind names\n  %v\nwant\n  %v", file, names, want)
		}
	}
}

// Every role the operator binds is shipped by every install path under the
// name the operator uses: Kustomize and the OLM bundle through the namePrefix,
// and the chart through its synced copy.
func TestWorkloadRolesShipUnderTheNamesTheOperatorBinds(t *testing.T) {
	want := slices.Sorted(slices.Values(workloadrbac.Shipped()))

	kustomization, err := os.ReadFile("kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Resources []string `json:"resources"`
	}
	if err := yaml.Unmarshal(kustomization, &k); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(k.Resources, workloadRoles) {
		t.Errorf("kustomization.yaml does not list %s", workloadRoles)
	}

	for file, namePrefix := range map[string]string{workloadRoles: kustomizePrefix, chartWorkloadRoles: ""} {
		if _, err := os.Stat(file); err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		var names []string
		for _, object := range manifestObjects(t, file) {
			if object.Kind != kindClusterRole {
				t.Errorf("%s: %s %s, want only ClusterRoles", file, object.Kind, object.Metadata.Name)
			}
			names = append(names, namePrefix+object.Metadata.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, want) {
			t.Errorf("%s: ClusterRoles\n  %v\nwant\n  %v", file, names, want)
		}
	}
}
