// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the control plane is permitted to do to Kubernetes, asserted as the work
// that needs the permission rather than as the shape of the rule.
//
// These live apart from workloads_test.go because a role is reviewed against a
// call site in the control plane's own source, not against the Deployment that
// happens to carry the account.

package controlplane

import (
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// machineConfigGroup is the API group of OpenShift's MachineConfigPools.
const machineConfigGroup = "machineconfiguration.openshift.io"

// permits reports whether the objects applied for this namespace let
// serviceAccountName perform verb on a core resource in it.
func permits(objects []client.Object, namespace, verb, resource string) bool {
	return permitsIn(objects, namespace, "", verb, resource)
}

// permitsIn reports whether the objects applied for this namespace let
// serviceAccountName perform verb on resource of the API group in it, through
// either a namespaced Role or a ClusterRole, as long as a binding names the
// account.
func permitsIn(objects []client.Object, namespace, group, verb, resource string) bool {
	return accountPermits(objects, namespace, namespace, group, verb, resource)
}

// accountPermits reports whether the objects applied for accountNS let that
// namespace's serviceAccountName perform verb on resource of group in target.
func accountPermits(objects []client.Object, accountNS, target, group, verb, resource string) bool {
	clusterRoles := map[string]*rbacv1.ClusterRole{}
	roles := map[string]*rbacv1.Role{}
	for _, obj := range objects {
		switch o := obj.(type) {
		case *rbacv1.ClusterRole:
			clusterRoles[o.Name] = o
		case *rbacv1.Role:
			roles[o.Name] = o
		}
	}

	grants := func(rules []rbacv1.PolicyRule) bool {
		for _, rule := range rules {
			if slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) &&
				slices.Contains(rule.Verbs, verb) {
				return true
			}
		}
		return false
	}

	boundToAccount := func(subjects []rbacv1.Subject) bool {
		for _, s := range subjects {
			if s.Kind == "ServiceAccount" && s.Name == serviceAccountName &&
				s.Namespace == accountNS {
				return true
			}
		}
		return false
	}

	for _, obj := range objects {
		switch b := obj.(type) {
		case *rbacv1.ClusterRoleBinding:
			if boundToAccount(b.Subjects) && b.RoleRef.Kind == "ClusterRole" {
				if role, ok := clusterRoles[b.RoleRef.Name]; ok && grants(role.Rules) {
					return true
				}
			}
		case *rbacv1.RoleBinding:
			if b.Namespace != target || !boundToAccount(b.Subjects) {
				continue
			}
			switch b.RoleRef.Kind {
			case "Role":
				if role, ok := roles[b.RoleRef.Name]; ok && grants(role.Rules) {
					return true
				}
			case "ClusterRole":
				if role, ok := clusterRoles[b.RoleRef.Name]; ok && grants(role.Rules) {
					return true
				}
			}
		}
	}
	return false
}

// When a node add fails after SPDK has already started, the control plane
// deletes the orphaned SPDK pod straight through the API server, because the
// node agent that would otherwise do it runs on the host the add is abandoning
// and is unreachable in exactly that case. Without delete on pods the teardown
// is a 403, the pod survives holding the host's hugepages, and every later add
// on that host gets "Insufficient hugepages-2Mi" and stays Pending.
func TestTheControlPlaneMayDeleteAnOrphanedSPDKPod(t *testing.T) {
	cp := localControlPlane()

	if !permits(managementAPIObjects(cp), cp.Namespace, "delete", "pods") {
		t.Errorf("the control plane's account cannot delete a pod in %s, "+
			"so the SPDK teardown after a failed node add is forbidden", cp.Namespace)
	}
}

// A node on the pod network has a Service in front of its SPDK pod, created by
// the agent before the pod. The same teardown deletes it straight through the
// API server, and so does a node removal. Without delete on services the
// control plane logs "services ... is forbidden" and the Service outlives the
// add, which is what an aborted add on an OpenShift master logged on 2026-11-06.
func TestTheControlPlaneMayDeleteTheServiceOfAnAbortedPodNetworkAdd(t *testing.T) {
	cp := localControlPlane()

	if !permits(managementAPIObjects(cp), cp.Namespace, "delete", "services") {
		t.Errorf("the control plane's account cannot delete a Service in %s, "+
			"so the teardown of a pod-network node's Service is forbidden", cp.Namespace)
	}
}

// Activating a cluster on OpenShift narrows the storage MachineConfigPool's
// maxUnavailable from its bring-up width (set_storage_mcp_max_unavailable in
// the control plane's cluster_activate). The call is a patch of the pool.
// Without the verb it is a 403 the control plane logs as a warning, and the
// pool keeps the bring-up width: a MachineConfig rollout then takes that many
// workers at once, whatever the cluster can afford. The chart's role had the
// rule (#372) and the move of the role into the operator dropped it (#554).
func TestTheControlPlaneMayNarrowTheStorageMachineConfigPool(t *testing.T) {
	cp := localControlPlane()

	if !permitsIn(managementAPIObjects(cp), cp.Namespace, machineConfigGroup, "patch", "machineconfigpools") {
		t.Errorf("the control plane's account cannot patch a MachineConfigPool, " +
			"so the pool keeps its bring-up maxUnavailable after activation")
	}
}

// The control plane reads the pool before it patches it once the pool carries
// the limit its workers were under before simplyblock: a wider value is
// narrowed to that limit, which is on the pool and nowhere else.
func TestTheControlPlaneMayReadTheStorageMachineConfigPool(t *testing.T) {
	cp := localControlPlane()

	if !permitsIn(managementAPIObjects(cp), cp.Namespace, machineConfigGroup, "get", "machineconfigpools") {
		t.Errorf("the control plane's account cannot read a MachineConfigPool, " +
			"so it cannot keep to the limit recorded on it")
	}
}

// The machine-config grant is the pool and the two verbs. The MachineConfigs
// and KubeletConfigs a storage node needs are written by the node-bootstrap
// Job under its own account, and nothing in the control plane creates or
// deletes a pool.
func TestTheMachineConfigGrantIsThePoolAndTwoVerbs(t *testing.T) {
	cp := localControlPlane()
	objects := managementAPIObjects(cp)

	if !permitsIn(objects, cp.Namespace, machineConfigGroup, "patch", "machineconfigpools") {
		t.Fatal("there is no machine-config grant to bound")
	}
	for _, resource := range []string{"machineconfigpools", "machineconfigs", "kubeletconfigs", "*"} {
		for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete", "*"} {
			wanted := resource == "machineconfigpools" && (verb == "get" || verb == "patch")
			if got := permitsIn(objects, cp.Namespace, machineConfigGroup, verb, resource); got != wanted {
				t.Errorf("%s on %s: permitted=%t, want %t", verb, resource, got, wanted)
			}
		}
	}
}

// The teardown grant stays what it is: delete, in the install namespace, on the
// two objects a storage node leaves behind. Create beside it would let the
// account replace what it removes.
func TestTheTeardownRoleGrantsOnlyDelete(t *testing.T) {
	role := podTeardownRole("simplyblock")
	for _, rule := range role.Rules {
		for _, verb := range rule.Verbs {
			if verb != "delete" {
				t.Errorf("the teardown Role grants %q on %v, want delete only", verb, rule.Resources)
			}
		}
	}
}

// Regression: #204. The control plane execs only into the KMS pod, and patches
// only its own workloads on an upgrade, both in its own namespace. A
// ClusterRole gave it exec and those patches in every namespace, so a
// compromised control-plane pod could exec into any pod in the cluster.
func TestTheControlPlaneExecsAndPatchesWorkloadsOnlyInItsNamespace(t *testing.T) {
	cp := localControlPlane()
	objects := managementAPIObjects(cp)
	ns := cp.Namespace

	type grant struct{ group, resource, verb string }
	inItsNamespace := make([]grant, 0, 10)
	inItsNamespace = append(inItsNamespace, grant{"", "pods/exec", "create"}, grant{"", "pods/exec", "get"})
	for _, verb := range []string{"patch", "update"} {
		inItsNamespace = append(inItsNamespace, grant{"", "pods", verb})
		for _, kind := range []string{"deployments", "statefulsets", "daemonsets"} {
			inItsNamespace = append(inItsNamespace, grant{"apps", kind, verb})
		}
	}
	for _, g := range inItsNamespace {
		if !accountPermits(objects, ns, ns, g.group, g.verb, g.resource) {
			t.Errorf("the control plane cannot %s %s in its namespace %s", g.verb, g.resource, ns)
		}
		if accountPermits(objects, ns, "kube-system", g.group, g.verb, g.resource) {
			t.Errorf("the control plane may %s %s in kube-system", g.verb, g.resource)
		}
	}
	// It still reads pods and workloads in every namespace.
	for _, verb := range []string{"get", "list", "watch"} {
		if !accountPermits(objects, ns, "kube-system", "", verb, "pods") {
			t.Errorf("the control plane cannot %s pods in other namespaces", verb)
		}
	}
}
