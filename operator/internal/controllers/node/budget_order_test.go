// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The order in which a maintenance window writes its budget and its label.
//
// Every other budget over a pod the window holds excludes the window's label, so
// that no pod is ever selected by two budgets (the eviction API refuses such a
// pod outright). The label therefore moves a pod from its own budget to the
// window's, and a pod that carries the label while the window's budget is not
// there is selected by nothing: a drain evicts it on its next retry. The budget
// goes up before the first label, and the labels come off before the budget
// goes down.
//
// Regression: 2026-11-28-fdb-pod-two-budgets.

package node

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// writeLog records the window's writes in order, as "budget" for the budget and
// the pod's name for a label patch.
type writeLog []string

func (l *writeLog) funcs() interceptor.Funcs {
	record := func(obj client.Object) {
		switch obj.(type) {
		case *policyv1.PodDisruptionBudget:
			*l = append(*l, "budget")
		case *corev1.Pod:
			*l = append(*l, obj.GetName())
		}
	}
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			record(obj)
			return c.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			record(obj)
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			record(obj)
			return c.Delete(ctx, obj, opts...)
		},
	}
}

func (l writeLog) indexOf(entry string) int {
	for i, e := range l {
		if e == entry {
			return i
		}
	}
	return -1
}

func TestTheBudgetIsUpBeforeAnyPodCarriesTheLabel(t *testing.T) {
	var log writeLog
	fdb := anFDBPod(opsWorker)
	webAPI := aWebAPIPod(opsWorker)
	elsewhere := aWebAPIPod("worker-2")
	r, _ := anOpsWorldWith(t, aControlPlane(), log.funcs(),
		anSpdkPod(opsWorker, "4420"), fdb, webAPI, elsewhere)

	if err := r.Workload.BlockEviction(context.Background(), opsNamespace, opsCluster, opsWorker); err != nil {
		t.Fatalf("holding the eviction: %v", err)
	}
	if log.indexOf(elsewhere.Name) >= 0 {
		t.Errorf("pod %s on another worker was labeled; writes: %v", elsewhere.Name, log)
	}

	budget := log.indexOf("budget")
	if budget < 0 {
		t.Fatalf("no budget was created; writes: %v", log)
	}
	for _, pod := range []string{fdb.Name, webAPI.Name} {
		at := log.indexOf(pod)
		if at < 0 {
			t.Errorf("pod %s was not labeled; writes: %v", pod, log)
			continue
		}
		if at < budget {
			t.Errorf("pod %s was labeled before the budget existed, which leaves it under no budget; "+
				"writes: %v", pod, log)
		}
	}
}

func TestTheLabelsComeOffBeforeTheBudgetGoes(t *testing.T) {
	var log writeLog
	fdb := anFDBPod(opsWorker)
	webAPI := aWebAPIPod(opsWorker)
	r, apiClient := anOpsWorldWith(t, aControlPlane(), log.funcs(), anSpdkPod(opsWorker, "4420"), fdb, webAPI)
	if err := r.Workload.BlockEviction(context.Background(), opsNamespace, opsCluster, opsWorker); err != nil {
		t.Fatalf("holding the eviction: %v", err)
	}
	log = nil

	if err := r.Workload.AllowEviction(context.Background(), opsNamespace, opsCluster, opsWorker); err != nil {
		t.Fatalf("releasing the eviction: %v", err)
	}

	budget := log.indexOf("budget")
	if budget < 0 {
		t.Fatalf("the budget was not deleted; writes: %v", log)
	}
	for _, pod := range []string{fdb.Name, webAPI.Name} {
		if guarded(t, apiClient, pod) {
			t.Errorf("pod %s still carries the label after the release, which its own budget excludes", pod)
			continue
		}
		if at := log.indexOf(pod); at > budget {
			t.Errorf("pod %s was unlabeled after the budget went, which leaves it under no budget; "+
				"writes: %v", pod, log)
		}
	}
}
