// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Where the storage-node agent may write (#204): in its own namespace, where it
// runs the SPDK pods and its Jobs, and nowhere else. It reads pods on every
// namespace to count the hugepages a worker's other pods hold.

package node

import (
	"context"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlaskube "github.com/simplyblock/atlas/kube"
)

const storageNodeAccount = "simplyblock-storage-node-sa"

// grant is one verb on one resource of an API group.
type grant struct{ group, resource, verb string }

// accountMay reports whether the bindings in c let the storage-node account in
// accountNS have g in namespace.
func accountMay(t *testing.T, c client.Client, accountNS, namespace string, g grant) bool {
	t.Helper()
	ctx := context.Background()
	grants := func(rules []rbacv1.PolicyRule) bool {
		for _, r := range rules {
			if slices.Contains(r.APIGroups, g.group) && slices.Contains(r.Resources, g.resource) && slices.Contains(r.Verbs, g.verb) {
				return true
			}
		}
		return false
	}
	names := func(subjects []rbacv1.Subject) bool {
		for _, s := range subjects {
			if s.Kind == "ServiceAccount" && s.Name == storageNodeAccount && s.Namespace == accountNS {
				return true
			}
		}
		return false
	}
	clusterRole := func(name string) []rbacv1.PolicyRule {
		var role rbacv1.ClusterRole
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &role); err != nil {
			return nil
		}
		return role.Rules
	}

	var clusterBindings rbacv1.ClusterRoleBindingList
	if err := c.List(ctx, &clusterBindings); err != nil {
		t.Fatal(err)
	}
	for _, b := range clusterBindings.Items {
		if names(b.Subjects) && grants(clusterRole(b.RoleRef.Name)) {
			return true
		}
	}
	var bindings rbacv1.RoleBindingList
	if err := c.List(ctx, &bindings, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	for _, b := range bindings.Items {
		if !names(b.Subjects) {
			continue
		}
		rules := clusterRole(b.RoleRef.Name)
		if b.RoleRef.Kind == "Role" {
			var role rbacv1.Role
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: b.RoleRef.Name}, &role); err == nil {
				rules = role.Rules
			}
		}
		if grants(rules) {
			return true
		}
	}
	return false
}

// Regression: #204. The agent runs the SPDK pods, their Services, and its node
// preparation Jobs in its own namespace. A ClusterRoleBinding gave it those
// writes, exec, and Secret reads in every namespace, so one compromised storage
// node could exec into, or start a Job in, any namespace of the cluster.
func TestTheStorageNodeWritesOnlyInItsNamespace(t *testing.T) {
	cluster := aNamedCluster(secondCluster, secondClusterUUID, atlaskube.DerivedWorkloadNames(secondCluster))
	r := aNamesReconciler(t, localControlPlaneSingleton(), cluster)
	if err := r.reconcileRBAC(context.Background(), cluster); err != nil {
		t.Fatalf("reconcileRBAC: %v", err)
	}
	ns := cluster.Namespace

	var inItsNamespace []grant
	add := func(group, resource string, verbs ...string) {
		for _, v := range verbs {
			inItsNamespace = append(inItsNamespace, grant{group, resource, v})
		}
	}
	add("", "pods", "create", "delete")
	add("", "pods/exec", "create", "get")
	add("", "pods/log", "get")
	add("", "events", "list")
	add("", "secrets", "get")
	add("", "services", "get", "create", "update", "delete")
	add("batch", "jobs", "create", "delete", "get", "list", "watch")
	for _, g := range inItsNamespace {
		if !accountMay(t, r.Client, ns, ns, g) {
			t.Errorf("the agent cannot %s %s in its namespace %s", g.verb, g.resource, ns)
		}
		if accountMay(t, r.Client, ns, "kube-system", g) {
			t.Errorf("the agent may %s %s in kube-system", g.verb, g.resource)
		}
	}
	// The agent creates no Deployment anywhere.
	for _, verb := range []string{"create", "delete"} {
		if accountMay(t, r.Client, ns, ns, grant{"apps", "deployments", verb}) {
			t.Errorf("the agent may %s deployments", verb)
		}
	}
	// The hugepage count lists the pods of a worker in every namespace.
	for _, verb := range []string{"get", "list", "watch"} {
		if !accountMay(t, r.Client, ns, "kube-system", grant{"", "pods", verb}) {
			t.Errorf("the agent cannot %s pods in other namespaces", verb)
		}
	}
}
