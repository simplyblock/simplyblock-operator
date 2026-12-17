// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the v1alpha1 schemas the upgrade tool serves while it migrates a
// cluster. The API server validates a request against the schema of the version
// it was sent in, so a rule the v1alpha2 schema carries and the v1alpha1 one
// does not is a rule a v1alpha1 client walks around for as long as the version
// is served.

package conversion

import (
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// v1alpha1Schema returns the v1alpha1 schema of one embedded CRD.
func v1alpha1Schema(t *testing.T, file string) *apiextensionsv1.JSONSchemaProps {
	t.Helper()
	raw, err := FS.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("%s is not a CRD: %v", file, err)
	}
	for _, version := range crd.Spec.Versions {
		if version.Name == "v1alpha1" {
			return version.Schema.OpenAPIV3Schema
		}
	}
	t.Fatalf("%s has no v1alpha1 version", file)
	return nil
}

// field walks a dotted path of properties, and returns nil where it ends.
func field(schema *apiextensionsv1.JSONSchemaProps, path string) *apiextensionsv1.JSONSchemaProps {
	node := schema
	for _, segment := range strings.Split(path, ".") {
		next, ok := node.Properties[segment]
		if !ok {
			return nil
		}
		node = &next
	}
	return node
}

// Regression: GitHub #261. The v1alpha2 StorageBackup cannot change the claim it
// backs up, and the v1alpha1 one could: an update sent at v1alpha1 is checked
// against v1alpha1's rules and then converted onto source.claimName.
func TestAV1alpha1StorageBackupCannotChangeWhatItBacksUp(t *testing.T) {
	schema := v1alpha1Schema(t, "storage.simplyblock.io_storagebackups.yaml")
	for _, path := range []string{"spec.pvcRef", "spec.snapshotName", "spec.sourceClusterUUID"} {
		node := field(schema, path)
		if node == nil {
			t.Fatalf("the v1alpha1 schema has no %s", path)
		}
		immutable := false
		for _, rule := range node.XValidations {
			if rule.Rule == "self == oldSelf" {
				immutable = true
			}
		}
		if !immutable {
			t.Errorf("%s can be changed through v1alpha1 after the backup was requested", path)
		}
	}
}

// Regression: GitHub #147. Four status fields of the v1alpha1 StorageCluster
// were served and never populated, so a v1alpha1 reader saw them always empty.
func TestTheV1alpha1StorageClusterCarriesNoUnpopulatedStatus(t *testing.T) {
	schema := v1alpha1Schema(t, "storage.simplyblock.io_storageclusters.yaml")
	for _, path := range []string{"status.mgmtNodes", "status.storageNodes", "status.lastUpdated", "status.created"} {
		if field(schema, path) != nil {
			t.Errorf("the v1alpha1 schema still has %s, which nothing populates", path)
		}
	}
}
