// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// An update sent at v1alpha1, checked by a real API server against the v1alpha1
// schema the upgrade tool serves. The schema tests beside it read the rule; this
// one shows the API server applying it.

package conversion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// v1alpha1Only is one embedded CRD cut down to its v1alpha1 version, stored as
// itself. The API server validates a request against the schema of the version
// it was sent in, so the cut leaves that schema as the upgrade tool serves it
// and drops only the conversion webhook, which a test API server has no
// endpoint for.
func v1alpha1Only(t *testing.T, file string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := FS.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("%s is not a CRD: %v", file, err)
	}
	var kept []apiextensionsv1.CustomResourceDefinitionVersion
	for _, version := range crd.Spec.Versions {
		if version.Name == "v1alpha1" {
			version.Served, version.Storage = true, true
			kept = append(kept, version)
		}
	}
	if len(kept) != 1 {
		t.Fatalf("%s has no v1alpha1 version", file)
	}
	crd.Spec.Versions = kept
	crd.Spec.Conversion = nil
	return &crd
}

// envtestAssets is KUBEBUILDER_ASSETS when the Makefile sets it, else the first
// version under the repository-root .bin, so the test also runs from an editor.
func envtestAssets() string {
	if dir := os.Getenv("KUBEBUILDER_ASSETS"); dir != "" {
		return dir
	}
	matches, _ := filepath.Glob(filepath.Join("..", "..", "..", "..", ".bin", "k8s", "*"))
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

// TestAV1alpha1UpdateCannotChangeWhatABackupTook. A StorageBackup created at
// v1alpha1 keeps the claim, snapshot name, and source cluster it was created
// with: an update sent at v1alpha1 that changes or removes one is refused, as
// the v1alpha2 schema refuses it for the fields they convert to.
//
// Regression: GitHub #261.
func TestAV1alpha1UpdateCannotChangeWhatABackupTook(t *testing.T) {
	crd := v1alpha1Only(t, "storage.simplyblock.io_storagebackups.yaml")
	env := &envtest.Environment{
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{crd},
		BinaryAssetsDirectory: envtestAssets(),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting the test API server: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: runtime.NewScheme()})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	backup := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.simplyblock.io/v1alpha1",
		"kind":       "StorageBackup",
		"metadata":   map[string]any{"name": "nightly", "namespace": "default"},
		"spec": map[string]any{
			"clusterName":       "production",
			"pvcRef":            map[string]any{"name": "data", "namespace": "default"},
			"snapshotName":      "nightly-snapshot",
			"sourceClusterUUID": "cluster-uuid-a",
		},
	}}
	if err := c.Create(ctx, backup); err != nil {
		t.Fatalf("creating the backup: %v", err)
	}

	for _, change := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"rename the claim", func(o map[string]any) {
			_ = unstructured.SetNestedField(o, "other-data", "spec", "pvcRef", "name")
		}},
		{"drop the claim", func(o map[string]any) { unstructured.RemoveNestedField(o, "spec", "pvcRef") }},
		{"rename the snapshot", func(o map[string]any) {
			_ = unstructured.SetNestedField(o, "renamed", "spec", "snapshotName")
		}},
		{"drop the snapshot name", func(o map[string]any) { unstructured.RemoveNestedField(o, "spec", "snapshotName") }},
		{"move the source", func(o map[string]any) {
			_ = unstructured.SetNestedField(o, "cluster-uuid-b", "spec", "sourceClusterUUID")
		}},
		{"drop the source", func(o map[string]any) { unstructured.RemoveNestedField(o, "spec", "sourceClusterUUID") }},
	} {
		t.Run(change.name, func(t *testing.T) {
			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(backup.GroupVersionKind())
			if err := c.Get(ctx, client.ObjectKeyFromObject(backup), current); err != nil {
				t.Fatal(err)
			}
			change.mutate(current.Object)
			err := c.Update(ctx, current)
			if err == nil {
				t.Fatalf("the update to %s was admitted", change.name)
			}
			if !strings.Contains(err.Error(), "immutable") {
				t.Fatalf("the update to %s was refused for another reason: %v", change.name, err)
			}
		})
	}
}
