// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Where the storage-node agent may write and exec into pods (#204): in its own
// namespace, where it runs the SPDK pods, and nowhere else. It reads pods on
// every namespace to count the hugepages a worker's other pods hold.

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

// accountMay reports whether the bindings in c let the storage-node account in
// accountNS do verb on a core resource in namespace.
func accountMay(t *testing.T, c client.Client, accountNS, namespace, resource, verb string) bool {
	t.Helper()
	ctx := context.Background()
	grants := func(rules []rbacv1.PolicyRule) bool {
		for _, r := range rules {
			if slices.Contains(r.APIGroups, "") && slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, verb) {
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

// Regression: #204. The agent creates, deletes, and execs into the SPDK pods in
// its own namespace. A ClusterRoleBinding gave it those verbs on every pod in
// the cluster, so one compromised storage node could exec into any pod.
func TestTheStorageNodeWritesAndExecsPodsOnlyInItsNamespace(t *testing.T) {
	cluster := aNamedCluster(secondCluster, secondClusterUUID, atlaskube.DerivedWorkloadNames(secondCluster))
	r := aNamesReconciler(t, localControlPlaneSingleton(), cluster)
	if err := r.reconcileRBAC(context.Background(), cluster); err != nil {
		t.Fatalf("reconcileRBAC: %v", err)
	}
	ns := cluster.Namespace

	for _, want := range []struct{ resource, verb string }{
		{"pods", "create"}, {"pods", "delete"}, {"pods/exec", "create"}, {"pods/exec", "get"},
	} {
		if !accountMay(t, r.Client, ns, ns, want.resource, want.verb) {
			t.Errorf("the agent cannot %s %s in its namespace %s", want.verb, want.resource, ns)
		}
		if accountMay(t, r.Client, ns, "kube-system", want.resource, want.verb) {
			t.Errorf("the agent may %s %s in kube-system", want.verb, want.resource)
		}
	}
	// The hugepage count lists the pods of a worker in every namespace.
	for _, verb := range []string{"get", "list", "watch"} {
		if !accountMay(t, r.Client, ns, "kube-system", "pods", verb) {
			t.Errorf("the agent cannot %s pods in other namespaces", verb)
		}
	}
}
