// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The identity a run's probes write their reports as. The operator creates it
// with the run rather than a chart creating it beside the operator, so a run
// anywhere gets an account that exists where its Jobs do.

package deployment

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac"
	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac/workloadrbactest"
)

// reachedProbing is a runner whose run has created its probe Jobs.
func reachedProbing(t *testing.T) *runner {
	t.Helper()
	r := newRunner(t, discoverRun(nil), worker("worker-1"))
	r.step() // start
	r.step() // inspect
	r.step() // probe
	return r
}

// The probe's account and binding exist in the run's namespace under a name
// derived from the run, and the Job runs as that account. The binding names
// the shipped node-probe role, and no Role is written (#183).
func TestAProbeRunCreatesItsOwnIdentity(t *testing.T) {
	r := reachedProbing(t)
	name := "sb-nodeprobe-" + opsName
	key := client.ObjectKey{Namespace: opsNamespace, Name: name}

	var account corev1.ServiceAccount
	if err := r.client.Get(context.Background(), key, &account); err != nil {
		t.Fatalf("the probe's ServiceAccount was not created: %v", err)
	}
	var binding rbacv1.RoleBinding
	if err := r.client.Get(context.Background(), key, &binding); err != nil {
		t.Fatalf("the probe's RoleBinding was not created: %v", err)
	}
	var roles rbacv1.RoleList
	if err := r.client.List(context.Background(), &roles); err != nil {
		t.Fatalf("list Roles: %v", err)
	}
	objects := make([]client.Object, 0, 1+len(roles.Items))
	objects = append(objects, &binding)
	for i := range roles.Items {
		objects = append(objects, &roles.Items[i])
	}
	workloadrbactest.AssertBindsOnlyShippedRoles(t, objects)

	jobs := r.jobs()
	if len(jobs) != 1 || jobs[0].Spec.Template.Spec.ServiceAccountName != name {
		t.Errorf("the probe Job runs as %q, want %q", accountOf(jobs), name)
	}
	if binding.RoleRef.Name != workloadrbac.NodeProbe || len(binding.Subjects) != 1 || binding.Subjects[0].Name != name {
		t.Errorf("the binding does not join the role %q to the account: %+v", workloadrbac.NodeProbe, binding)
	}
}

func accountOf(jobs []batchv1.Job) string {
	if len(jobs) == 0 {
		return "no Job"
	}
	return jobs[0].Spec.Template.Spec.ServiceAccountName
}

// The shipped role grants the two verbs on the one kind the report needs, and
// list on the network attachments the report carries, and nothing else: a probe
// that could delete reports could delete another worker's.
func TestTheProbeRoleGrantsOnlyWhatTheReportNeeds(t *testing.T) {
	role := workloadrbactest.ShippedRole(t, workloadrbac.NodeProbe)
	if len(role.Rules) != 2 {
		t.Fatalf("the role has %d rules, want exactly two", len(role.Rules))
	}
	rule := role.Rules[0]
	if len(rule.Resources) != 1 || rule.Resources[0] != "configmaps" ||
		len(rule.Verbs) != 2 || rule.Verbs[0] != "create" || rule.Verbs[1] != "update" {
		t.Errorf("the role grants %v on %v, want create and update on configmaps",
			rule.Verbs, rule.Resources)
	}
	rule = role.Rules[1]
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "k8s.cni.cncf.io" ||
		len(rule.Resources) != 1 || rule.Resources[0] != "network-attachment-definitions" ||
		len(rule.Verbs) != 1 || rule.Verbs[0] != "list" {
		t.Errorf("the role grants %v on %v/%v, want list on k8s.cni.cncf.io/network-attachment-definitions",
			rule.Verbs, rule.APIGroups, rule.Resources)
	}
}

// The identity is owned by the run, so deleting the run takes it away.
func TestTheProbeIdentityIsOwnedByTheRun(t *testing.T) {
	r := reachedProbing(t)
	key := client.ObjectKey{Namespace: opsNamespace, Name: "sb-nodeprobe-" + opsName}

	var account corev1.ServiceAccount
	if err := r.client.Get(context.Background(), key, &account); err != nil {
		t.Fatalf("the probe's ServiceAccount was not created: %v", err)
	}
	if len(account.OwnerReferences) != 1 || account.OwnerReferences[0].Kind != "OperatorOps" ||
		account.OwnerReferences[0].Name != opsName {
		t.Errorf("owner references = %+v, want the run", account.OwnerReferences)
	}
}

// A second pass finds the identity and leaves it, which is what lets the probe
// step run on every requeue.
func TestAProbeRunsIdentityIsCreatedOnce(t *testing.T) {
	r := reachedProbing(t)
	r.step()

	var accounts corev1.ServiceAccountList
	if err := r.client.List(context.Background(), &accounts, client.InNamespace(opsNamespace)); err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	if len(accounts.Items) != 1 {
		t.Errorf("%d ServiceAccounts exist after a second pass, want 1", len(accounts.Items))
	}
}
