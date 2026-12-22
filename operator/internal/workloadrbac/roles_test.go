// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for DeleteStaleBinding: the step that lets an upgraded operator repoint
// a binding an earlier operator aimed at its own role (#183).

package workloadrbac

import (
	"context"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newFakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func clusterBinding(role string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "simplyblock-csi-node-binding"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
	}
}

func namespacedBinding(kind, role string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "simplyblock-prometheus", Namespace: "simplyblock"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: role},
	}
}

// A binding left pointing at the role an earlier operator wrote is deleted, so
// the apply that follows creates it against the shipped role.
func TestABindingToAnEarlierRoleIsDeleted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		live    client.Object
		desired client.Object
	}{
		{"cluster binding, other name", clusterBinding("simplyblock-csi-node-role"), clusterBinding(CSINode)},
		{"role binding, Role to ClusterRole", namespacedBinding("Role", Prometheus), namespacedBinding("ClusterRole", Prometheus)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeClient(t, tc.live)
			if err := DeleteStaleBinding(context.Background(), c, tc.desired); err != nil {
				t.Fatalf("DeleteStaleBinding: %v", err)
			}
			err := c.Get(context.Background(), client.ObjectKeyFromObject(tc.live), tc.live.DeepCopyObject().(client.Object))
			if !apierrors.IsNotFound(err) {
				t.Errorf("the binding to the earlier role survived: %v", err)
			}
		})
	}
}

// A binding that already points at the shipped role is kept: deleting it on
// every pass would drop the grant between the delete and the apply.
func TestABindingToTheShippedRoleIsKept(t *testing.T) {
	live := clusterBinding(CSINode)
	c := newFakeClient(t, live)
	if err := DeleteStaleBinding(context.Background(), c, clusterBinding(CSINode)); err != nil {
		t.Fatalf("DeleteStaleBinding: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(live), &rbacv1.ClusterRoleBinding{}); err != nil {
		t.Errorf("the current binding was deleted: %v", err)
	}
}

// No live binding, or an object that is not a binding, is nothing to do.
func TestNothingToReplaceIsNotAnError(t *testing.T) {
	c := newFakeClient(t)
	if err := DeleteStaleBinding(context.Background(), c, clusterBinding(CSINode)); err != nil {
		t.Errorf("absent binding: %v", err)
	}
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: CSINode}}
	if err := DeleteStaleBinding(context.Background(), c, role); err != nil {
		t.Errorf("a role: %v", err)
	}
}
