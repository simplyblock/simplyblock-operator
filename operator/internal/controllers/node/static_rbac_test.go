// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The storage node's binding names the role the install ships, and the
// operator writes no ClusterRole for it (#183).

package node

import (
	"context"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlaskube "github.com/simplyblock/atlas/kube"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac/workloadrbactest"
)

// Regression: #183. reconcileRBAC wrote simplyblock-storage-node-role, which
// needed write and escalate on ClusterRoles.
func TestTheStorageNodeBindsTheShippedRoleAndWritesNone(t *testing.T) {
	cluster := aNamedCluster(secondCluster, secondClusterUUID, atlaskube.DerivedWorkloadNames(secondCluster))
	r := aNamesReconciler(t, localControlPlaneSingleton(), cluster)
	if err := r.reconcileRBAC(context.Background(), cluster); err != nil {
		t.Fatalf("reconcileRBAC: %v", err)
	}

	var roles rbacv1.ClusterRoleList
	var bindings rbacv1.ClusterRoleBindingList
	for _, list := range []client.ObjectList{&roles, &bindings} {
		if err := r.List(context.Background(), list); err != nil {
			t.Fatalf("list: %v", err)
		}
	}
	objects := make([]client.Object, 0, len(roles.Items)+len(bindings.Items))
	for i := range roles.Items {
		objects = append(objects, &roles.Items[i])
	}
	for i := range bindings.Items {
		objects = append(objects, &bindings.Items[i])
	}
	if len(bindings.Items) == 0 {
		t.Fatal("reconcileRBAC bound nothing")
	}
	workloadrbactest.AssertBindsOnlyShippedRoles(t, objects)
}
