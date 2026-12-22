// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The check the controllers' tests run on the objects they apply: no Role or
// ClusterRole among them, and every binding names a role in
// workloadrbac.Bindable. ShippedRole reads a shipped role for the tests that
// check what a workload is granted. It is a package of its own so production
// code does not import the testing package.

package workloadrbactest

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac"
)

// AssertBindsOnlyShippedRoles fails t for each role in objects and for each
// binding whose role the operator may not bind.
func AssertBindsOnlyShippedRoles(t testing.TB, objects []client.Object) {
	t.Helper()
	bindable := workloadrbac.Bindable()
	check := func(binding client.Object, ref rbacv1.RoleRef) {
		if ref.Kind != "ClusterRole" || !slices.Contains(bindable, ref.Name) {
			t.Errorf("%T %s binds %s %s, which is not a role the install ships for the operator to bind",
				binding, binding.GetName(), ref.Kind, ref.Name)
		}
	}
	for _, obj := range objects {
		switch o := obj.(type) {
		case *rbacv1.Role, *rbacv1.ClusterRole:
			t.Errorf("%T %s is written by the operator, which may only bind shipped roles", obj, obj.GetName())
		case *rbacv1.RoleBinding:
			check(o, o.RoleRef)
		case *rbacv1.ClusterRoleBinding:
			check(o, o.RoleRef)
		}
	}
}

// ShippedRole is the ClusterRole of that name in config/rbac/workload_role.yaml,
// named as the operator binds it.
func ShippedRole(t testing.TB, name string) *rbacv1.ClusterRole {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	file := filepath.Join(filepath.Dir(here), "../../../config/rbac/workload_role.yaml")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		var role rbacv1.ClusterRole
		if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if role.Name != "" && workloadrbac.Prefix+role.Name == name {
			role.Name = name
			return &role
		}
	}
	t.Fatalf("%s ships no ClusterRole %s", file, name)
	return nil
}
