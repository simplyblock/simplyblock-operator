// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// An OperatorOps written with explicit empties in spec.discover (workers: [],
// nodeSelector: {}) must take the controller's finalizer writes, adding and
// removing. spec.discover's immutability rule compares the block as stored,
// and a typed update re-serializes the spec through omitempty, which drops the
// empties and reads as a different discovery: the run could then neither
// start nor be deleted. Only a real API server evaluates the rule.

package deployment

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestAnOperatorOpsWithAnExplicitlyEmptyDiscoverTakesAndDropsItsFinalizer(t *testing.T) {
	c := apiServer(t)
	ctx := context.Background()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": simplyblockv1alpha2.GroupVersion.String(),
		"kind":       "OperatorOps",
		"metadata":   map[string]any{"generateName": "empties-", "namespace": "default"},
		"spec": map[string]any{
			"action":   string(simplyblockv1alpha2.OperatorOpsActionDiscover),
			"discover": map[string]any{"workers": []any{}, "nodeSelector": map[string]any{}},
		},
	}}
	if err := c.Create(ctx, u); err != nil {
		t.Fatalf("create: %v", err)
	}
	key := client.ObjectKeyFromObject(u)
	r := &OperatorOpsReconciler{Client: c, Scheme: scheme.Scheme}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("adding the finalizer was refused: %v", err)
	}
	var got simplyblockv1alpha2.OperatorOps
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) == 0 {
		t.Fatal("the OperatorOps carries no finalizer")
	}

	if err := c.Delete(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("removing the finalizer was refused: %v", err)
	}
}
