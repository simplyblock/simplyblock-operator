// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Issue #1136: the controller plugin runs with 2 or 3 replicas, of which one
// acts. Every sidecar and the plugin's own background work elect a leader
// through a Lease, and the replicas are spread across nodes and protected by
// a disruption budget. The workload stays the StatefulSet earlier releases
// applied, with the fields a StatefulSet cannot change left as they were.

package driver

import (
	"os"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/atlas/ptr"
)

// podNamespaceRef is the downward-API expansion every electing container's
// --leader-election-namespace carries.
const podNamespaceRef = "$(POD_NAMESPACE)"

var electingSidecars = []string{
	"csi-provisioner", "csi-snapshotter", "csi-attacher", "csi-resizer", "csi-health-monitor",
}

func envFieldPath(c *corev1.Container, name string) string {
	for _, e := range c.Env {
		if e.Name == name && e.ValueFrom != nil && e.ValueFrom.FieldRef != nil {
			return e.ValueFrom.FieldRef.FieldPath
		}
	}
	return ""
}

// The fields a StatefulSet refuses to change keep the values earlier releases
// applied: a new serviceName or podManagementPolicy would fail the apply on
// every existing cluster, and a new selector would too.
func TestTheControllerStaysAnUpdatableStatefulSet(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.ControllerReplicas = ptr.To(int32(2))
	n := names(d)

	sts := controllerStatefulSet(d, testImage)
	if sts.Name != n.controllerStatefulSet || sts.Spec.ServiceName != n.controllerStatefulSet {
		t.Errorf("name = %q, serviceName = %q, want both %q", sts.Name, sts.Spec.ServiceName, n.controllerStatefulSet)
	}
	if sts.Spec.PodManagementPolicy != "" {
		t.Errorf("podManagementPolicy = %q, want unset, which an existing StatefulSet cannot change",
			sts.Spec.PodManagementPolicy)
	}
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 2 {
		t.Errorf("replicas = %v, want 2", sts.Spec.Replicas)
	}
	if sts.Spec.Selector == nil || len(sts.Spec.Selector.MatchLabels) != 1 ||
		sts.Spec.Selector.MatchLabels["app"] != controllerLabels()["app"] {
		t.Errorf("selector = %v, want only app=csi-controller, the chart's", sts.Spec.Selector)
	}
}

// With leader election off every replica acts on every claim. The namespace
// comes from the downward API, which $(POD_NAMESPACE) expands only when the
// container itself defines the variable.
func TestEveryControllerSidecarElectsALeader(t *testing.T) {
	containers := controllerStatefulSet(testDriver("simplyblock"), testImage).Spec.Template.Spec.Containers

	for _, name := range electingSidecars {
		c := containerNamed(containers, name)
		if c == nil {
			t.Errorf("%s is not applied", name)
			continue
		}
		if !slices.Contains(c.Args, "--leader-election=true") {
			t.Errorf("%s args = %v, want --leader-election=true", name, c.Args)
		}
		if v, _ := argValue(c, "--leader-election-namespace"); v != podNamespaceRef {
			t.Errorf("%s --leader-election-namespace = %q, want %s", name, v, podNamespaceRef)
		}
		if got := envFieldPath(c, "POD_NAMESPACE"); got != "metadata.namespace" {
			t.Errorf("%s POD_NAMESPACE from %q, want metadata.namespace", name, got)
		}
	}
}

// The consistency-group label watcher runs in the plugin, behind no sidecar,
// so the plugin holds a lease of its own and names itself by its pod.
func TestTheControllerPluginElectsForItsOwnWork(t *testing.T) {
	c := containerNamed(
		controllerStatefulSet(testDriver("simplyblock"), testImage).Spec.Template.Spec.Containers, controllerPluginName)
	if c == nil {
		t.Fatal("the controller plugin is not applied")
	}
	if !slices.Contains(c.Args, "--leader-election=true") {
		t.Errorf("args = %v, want --leader-election=true", c.Args)
	}
	if v, _ := argValue(c, "--leader-election-namespace"); v != podNamespaceRef {
		t.Errorf("--leader-election-namespace = %q, want %s", v, podNamespaceRef)
	}
	if got := envFieldPath(c, "POD_NAMESPACE"); got != "metadata.namespace" {
		t.Errorf("POD_NAMESPACE from %q, want metadata.namespace", got)
	}
	if got := envFieldPath(c, "POD_NAME"); got != "metadata.name" {
		t.Errorf("POD_NAME from %q, want metadata.name", got)
	}
}

// Two replicas on one node are one node failure from none.
func TestControllerReplicasAreSpreadAcrossNodes(t *testing.T) {
	spec := controllerStatefulSet(testDriver("simplyblock"), testImage).Spec.Template.Spec
	if spec.Affinity == nil || spec.Affinity.PodAntiAffinity == nil {
		t.Fatal("no pod anti-affinity")
	}
	terms := spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(terms) != 1 {
		t.Fatalf("required anti-affinity terms = %d, want 1", len(terms))
	}
	if terms[0].TopologyKey != corev1.LabelHostname {
		t.Errorf("topologyKey = %q, want %q", terms[0].TopologyKey, corev1.LabelHostname)
	}
	if terms[0].LabelSelector == nil || terms[0].LabelSelector.MatchLabels["app"] != controllerLabels()["app"] {
		t.Errorf("labelSelector = %v, want app=csi-controller", terms[0].LabelSelector)
	}
}

// A drain evicts one controller replica at a time. With one replica the budget
// allows that replica's eviction, which is what an unprotected pod gets.
func TestControllerDisruptionBudgetAllowsOneAtATime(t *testing.T) {
	d := testDriver("simplyblock")
	pdb := controllerPodDisruptionBudget(d)

	if pdb.Namespace != d.Namespace || pdb.Name != names(d).controllerStatefulSet {
		t.Errorf("budget = %s/%s, want %s/%s", pdb.Namespace, pdb.Name, d.Namespace, names(d).controllerStatefulSet)
	}
	if pdb.Spec.MaxUnavailable == nil || *pdb.Spec.MaxUnavailable != intstr.FromInt32(1) {
		t.Errorf("maxUnavailable = %v, want 1", pdb.Spec.MaxUnavailable)
	}
	if pdb.Spec.Selector == nil || pdb.Spec.Selector.MatchLabels["app"] != controllerLabels()["app"] {
		t.Errorf("selector = %v, want app=csi-controller", pdb.Spec.Selector)
	}
}

// The sidecars and the plugin share the controller account, and each writes
// its own Lease in the pod's namespace.
func TestTheLeaderElectionRoleCoversLeasesOnly(t *testing.T) {
	d := testDriver("simplyblock")
	n := names(d)

	role := leaderElectionRole(d)
	if role.Namespace != d.Namespace {
		t.Errorf("role namespace = %q, want %q", role.Namespace, d.Namespace)
	}
	want := []rbacv1.PolicyRule{{
		APIGroups: []string{"coordination.k8s.io"},
		Resources: []string{"leases"},
		Verbs:     []string{"get", "watch", "list", "delete", "update", "create"},
	}}
	if !slices.EqualFunc(role.Rules, want, func(a, b rbacv1.PolicyRule) bool {
		return slices.Equal(a.APIGroups, b.APIGroups) && slices.Equal(a.Resources, b.Resources) &&
			slices.Equal(a.Verbs, b.Verbs) && len(a.ResourceNames) == 0
	}) {
		t.Errorf("rules = %+v, want %+v", role.Rules, want)
	}

	binding := leaderElectionRoleBinding(d)
	if binding.Namespace != d.Namespace || binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != role.Name {
		t.Errorf("binding = %s/%s -> %+v, want Role %s", binding.Namespace, binding.Name, binding.RoleRef, role.Name)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Name != n.controllerServiceAccount {
		t.Errorf("subjects = %+v, want the controller account", binding.Subjects)
	}
}

func TestTheObjectSetCarriesTheHAObjects(t *testing.T) {
	d := testDriver("simplyblock")
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}
	n := names(d)

	var statefulSet, budget, role, binding bool
	for _, obj := range desiredSet(t, r, d) {
		switch o := obj.(type) {
		case *appsv1.StatefulSet:
			statefulSet = o.Name == n.controllerStatefulSet
		case *policyv1.PodDisruptionBudget:
			budget = o.Name == n.controllerStatefulSet
		case *rbacv1.Role:
			role = role || o.Name == n.leaderElectionRole
		case *rbacv1.RoleBinding:
			binding = binding || o.Name == n.roleBinding(leaderElectionComponent)
		}
	}
	if !statefulSet || !budget || !role || !binding {
		t.Errorf("statefulSet=%t budget=%t role=%t binding=%t, want all true", statefulSet, budget, role, binding)
	}
}

// readYAML reads a repository file a default is stated in.
func readYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return out
}

// dig follows keys through nested maps, and through the first element of a
// list where one stands in the way.
func dig(v any, keys ...string) any {
	for _, k := range keys {
		if list, ok := v.([]any); ok && len(list) > 0 {
			v = list[0]
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// A fresh install runs the controller with three replicas, one active and two
// standbys: the CRD's default, the operator chart's value it renders into the
// bootstrap SimplyblockDriver, and the spdk-csi chart's, which installs
// without the operator.
func TestTheControllerDefaultsToThreeReplicas(t *testing.T) {
	crd := readYAML(t, "../../../config/crd/bases/storage.simplyblock.io_simplyblockdrivers.yaml")
	operatorChart := readYAML(t, "../../../../helm-charts/charts/simplyblock-operator/values.yaml")
	csiChart := readYAML(t, "../../../../csi-driver/charts/spdk-csi/latest/spdk-csi/values.yaml")

	for what, got := range map[string]any{
		"CRD default of spec.controllerReplicas": dig(crd, "spec", "versions", "schema", "openAPIV3Schema",
			"properties", "spec", "properties", "controllerReplicas", "default"),
		"operator chart driver.controllerReplicas": dig(operatorChart, "driver", "controllerReplicas"),
		"spdk-csi chart controller.replicas":       dig(csiChart, "controller", "replicas"),
	} {
		if n, ok := got.(float64); !ok || n != 3 {
			t.Errorf("%s = %v, want 3", what, got)
		}
	}
}
