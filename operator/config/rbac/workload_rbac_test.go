// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Checks that the operator's write access to the workloads it deploys is
// granted in its own namespace and not cluster-wide (#204). The manifests are
// the input: role.yaml and role_binding.yaml in this directory, which Kustomize
// installs, and the Helm chart's copy of the manager role together with the
// chart's hand-written operator roles and bindings.

package rbac

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const (
	// chartDir is the development chart helm-sync writes into.
	chartDir = "../../../helm-charts/charts/simplyblock-operator"

	// chartOperatorManifest holds the chart's hand-written operator
	// ServiceAccount, roles, and bindings.
	chartOperatorManifest = chartDir + "/templates/simplyblock-operator.yaml"

	// chartManagerRole is the chart's copy of role.yaml.
	chartManagerRole = chartDir + "/templates/roles/manager_role.yaml"

	kindClusterRole = "ClusterRole"
	kindRole        = "Role"
)

// writeVerbs are the verbs that change an object. Any one of them on a
// workload kind is enough to run a pod of the grantee's choosing.
var writeVerbs = []string{"create", "update", "patch", "delete", "deletecollection", "*"}

// manifestObject is the part of an RBAC object these checks read.
type manifestObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules    []rbacv1.PolicyRule `json:"rules"`
	RoleRef  rbacv1.RoleRef      `json:"roleRef"`
	Subjects []rbacv1.Subject    `json:"subjects"`
}

// templateAction matches one Helm template action.
var templateAction = regexp.MustCompile(`\{\{-?[^}]*-?\}\}`)

// manifestObjects reads every document of a manifest file. A line that holds a
// template action is dropped rather than rendered: the RBAC objects these
// checks read carry actions only in values (a namespace, a conditional block
// of rules), and every rule a conditional could add is still read.
func manifestObjects(t *testing.T, file string) []manifestObject {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if templateAction.MatchString(line) {
			continue
		}
		lines = append(lines, line)
	}
	var objects []manifestObject
	for _, doc := range strings.Split(strings.Join(lines, "\n"), "\n---") {
		if !strings.Contains(doc, "rbac.authorization.k8s.io") {
			continue
		}
		var object manifestObject
		if err := yaml.Unmarshal([]byte(doc), &object); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		objects = append(objects, object)
	}
	return objects
}

// grantsWrite reports whether a rule grants a write verb on an apps kind.
func grantsWrite(rule rbacv1.PolicyRule, kind string) bool {
	if !slices.Contains(rule.APIGroups, "apps") && !slices.Contains(rule.APIGroups, "*") {
		return false
	}
	if !slices.Contains(rule.Resources, kind) && !slices.Contains(rule.Resources, "*") {
		return false
	}
	return slices.ContainsFunc(rule.Verbs, func(verb string) bool { return slices.Contains(writeVerbs, verb) })
}

// isEBSNodePluginGrant reports whether a rule is the one exception to the two
// checks below: applying the EBS CSI driver's DaemonSet, by name, which the
// operator installs in kube-system on EKS.
func isEBSNodePluginGrant(rule rbacv1.PolicyRule) bool {
	return slices.Equal(rule.Resources, []string{"daemonsets"}) &&
		slices.Equal(rule.ResourceNames, []string{"ebs-csi-node"}) &&
		slices.Equal(rule.Verbs, []string{"create", "patch"})
}

// Regression: #204 — the manager ClusterRole granted create, update, patch,
// and delete on daemonsets and statefulsets in every namespace, so a
// compromised operator could start a privileged DaemonSet on every node of the
// cluster. Every DaemonSet and StatefulSet the operator writes lives in its own
// namespace, where the ControlPlane, the SimplyblockDriver, and the
// StorageClusters are admitted.
func TestNoShippedClusterRoleWritesDaemonSetsOrStatefulSets(t *testing.T) {
	for _, file := range []string{"role.yaml", chartManagerRole, chartOperatorManifest} {
		for _, object := range manifestObjects(t, file) {
			if object.Kind != kindClusterRole {
				continue
			}
			for _, rule := range object.Rules {
				if isEBSNodePluginGrant(rule) {
					continue
				}
				for _, kind := range []string{"daemonsets", "statefulsets"} {
					if grantsWrite(rule, kind) {
						t.Errorf("%s: ClusterRole %s grants %s on %s in every namespace",
							file, object.Metadata.Name, strings.Join(rule.Verbs, ", "), kind)
					}
				}
			}
		}
	}
}

// The other half of the move: the writes the operator needs on its own
// workloads are granted by a Role and bound to its ServiceAccount, by
// Kustomize and by the chart alike. Without it the operator could no longer
// deploy the control plane, the CSI driver, or a storage node.
func TestWorkloadWritesAreGrantedInTheOperatorNamespace(t *testing.T) {
	var role *manifestObject
	for _, object := range manifestObjects(t, "role.yaml") {
		if object.Kind == kindRole && object.Metadata.Name == "manager-role" {
			role = &object
		}
	}
	if role == nil {
		t.Fatal("role.yaml holds no namespaced Role manager-role")
	}
	if role.Metadata.Namespace != "system" {
		t.Errorf("Role manager-role is in namespace %q, want system, which Kustomize replaces with the operator's",
			role.Metadata.Namespace)
	}
	for _, kind := range []string{"daemonsets", "statefulsets", "deployments"} {
		if !slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool { return grantsWrite(rule, kind) }) {
			t.Errorf("Role manager-role grants no write on %s", kind)
		}
	}

	boundBy := func(file, roleName, account string) bool {
		for _, object := range manifestObjects(t, file) {
			if object.Kind != "RoleBinding" || object.RoleRef.Kind != kindRole || object.RoleRef.Name != roleName {
				continue
			}
			for _, subject := range object.Subjects {
				if subject.Kind == "ServiceAccount" && subject.Name == account {
					return true
				}
			}
		}
		return false
	}
	if !boundBy("role_binding.yaml", "manager-role", "controller-manager") {
		t.Error("role_binding.yaml binds no Role manager-role to the controller-manager ServiceAccount")
	}
	if !boundBy(chartOperatorManifest, "simplyblock-operator-manager-role", "simplyblock-operator") {
		t.Errorf("%s binds no Role simplyblock-operator-manager-role to the simplyblock-operator ServiceAccount",
			chartOperatorManifest)
	}

	// The chart's copy omits the namespace, which Helm then fills with the
	// release's: a template action there would not survive the sync.
	var chartRole *manifestObject
	for _, object := range manifestObjects(t, chartManagerRole) {
		if object.Kind == kindRole {
			chartRole = &object
		}
	}
	switch {
	case chartRole == nil:
		t.Errorf("%s holds no namespaced Role", chartManagerRole)
	case chartRole.Metadata.Namespace != "":
		t.Errorf("%s: the Role names namespace %q, which a release in any other namespace would not own",
			chartManagerRole, chartRole.Metadata.Namespace)
	}
}

// Regression: #204 — the chart bound its hand-written ClusterRole to the
// operator, and that role granted every verb on pods and pods/exec in every
// namespace, undoing the reduction of the generated role. The operator never
// creates a pod and never execs into one; the generated role grants what it
// does on pods.
func TestChartGrantsTheOperatorNoPodExecOrPodCreate(t *testing.T) {
	for _, object := range manifestObjects(t, chartOperatorManifest) {
		if object.Kind != kindClusterRole && object.Kind != kindRole {
			continue
		}
		for _, rule := range object.Rules {
			if !slices.Contains(rule.APIGroups, "") {
				continue
			}
			if slices.Contains(rule.Resources, "pods/exec") {
				t.Errorf("%s %s grants %s on pods/exec", object.Kind, object.Metadata.Name, strings.Join(rule.Verbs, ", "))
			}
			if slices.Contains(rule.Resources, "pods") && slices.Contains(rule.Verbs, "create") {
				t.Errorf("%s %s grants create on pods", object.Kind, object.Metadata.Name)
			}
		}
	}
}

// The S3 gateway is the one workload outside the operator's namespace: an
// ObjectStore deploys it in the namespace it is created in. Its writes on
// deployments therefore stay cluster-wide, and this pins that they are the
// only apps writes that do, beside the EBS CSI driver's one DaemonSet.
func TestOnlyDeploymentWritesStayClusterWide(t *testing.T) {
	for _, object := range manifestObjects(t, "role.yaml") {
		if object.Kind != kindClusterRole {
			continue
		}
		for _, rule := range object.Rules {
			if !slices.Contains(rule.APIGroups, "apps") || isEBSNodePluginGrant(rule) {
				continue
			}
			for _, resource := range rule.Resources {
				if resource != "deployments" && grantsWrite(rule, resource) {
					t.Errorf("ClusterRole %s grants %s on apps/%s in every namespace",
						object.Metadata.Name, strings.Join(rule.Verbs, ", "), resource)
				}
			}
		}
	}
}
