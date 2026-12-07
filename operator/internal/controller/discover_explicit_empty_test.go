// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A StorageSiteDeployment or StretchedCluster written with explicit empties in
// its discover block (workers: [], nodeSelector: {}) must take the
// controller's finalizer write. The block's immutability rule compares it as
// stored, and a typed update re-serializes the spec through omitempty, which
// drops the empties and reads as a different discovery. Only a real API server
// evaluates the rule, so this runs against envtest.

package controller

import (
	"context"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// discoverEnvClient starts a test apiserver with this repository's CRDs.
func discoverEnvClient(t *testing.T) (client.Client, *runtime.Scheme) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: celEnvtestAssets(),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start the test apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c, scheme
}

// explicitEmpties is a discover block as a hand-written manifest or the fleet
// may state it.
func explicitEmpties() map[string]any {
	return map[string]any{"workers": []any{}, "nodeSelector": map[string]any{}}
}

// createUnstructured creates kind from spec exactly as written and returns
// its key.
func createUnstructured(t *testing.T, c client.Client, kind string, spec map[string]any) client.ObjectKey {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": simplyblockv1alpha2.GroupVersion.String(),
		"kind":       kind,
		"metadata":   map[string]any{"generateName": "empties-", "namespace": "default"},
		"spec":       spec,
	}}
	if err := c.Create(context.Background(), u); err != nil {
		t.Fatalf("create %s: %v", kind, err)
	}
	return client.ObjectKeyFromObject(u)
}

func TestASiteDeploymentWithAnExplicitlyEmptyDiscoverTakesItsFinalizer(t *testing.T) {
	c, scheme := discoverEnvClient(t)
	key := createUnstructured(t, c, "StorageSiteDeployment",
		map[string]any{"cluster": "site-a", "discover": explicitEmpties()})

	r := &StorageSiteDeploymentReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("the finalizer write was refused: %v", err)
	}
	var got simplyblockv1alpha2.StorageSiteDeployment
	if err := c.Get(context.Background(), key, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) == 0 {
		t.Error("the StorageSiteDeployment carries no finalizer")
	}
}

func TestAStretchedClusterWithAnExplicitlyEmptySiteDiscoverTakesItsFinalizer(t *testing.T) {
	c, scheme := discoverEnvClient(t)
	key := createUnstructured(t, c, "StretchedCluster", map[string]any{
		"clusterName": "stretched",
		"sites": []any{
			map[string]any{"cluster": "site-a", "site": "a", "role": "Leader", "discover": explicitEmpties()},
			map[string]any{"cluster": "site-b", "site": "b", "role": "Follower", "discover": explicitEmpties()},
		},
	})

	r := &StretchedClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("the finalizer write was refused: %v", err)
	}
	var got simplyblockv1alpha2.StretchedCluster
	if err := c.Get(context.Background(), key, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) == 0 {
		t.Error("the StretchedCluster carries no finalizer")
	}
}
