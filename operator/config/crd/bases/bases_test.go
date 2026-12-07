// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that hold the installed CRDs to the one version the operator reads.
//
// These files are what the Helm chart, the OLM bundle, and the Kustomize
// installer put on a cluster. A CRD here that serves v1alpha1 next to v1alpha2
// needs the conversion webhook to answer every read of the old version, and no
// install channel deploys that webhook: only the upgrade tool does, and it
// carries its own two-version copies (config/crd/conversion).

package bases

import (
	"io/fs"
	"os"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// installed parses every embedded CRD, keyed by file name.
func installed(t *testing.T) map[string]*apiextensionsv1.CustomResourceDefinition {
	t.Helper()

	names, err := fs.Glob(FS, "*.yaml")
	if err != nil {
		t.Fatalf("listing the embedded CRDs: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("no CRDs are embedded, so the assertions below would hold vacuously")
	}

	out := make(map[string]*apiextensionsv1.CustomResourceDefinition, len(names))
	for _, name := range names {
		raw, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s is not a CRD: %v", name, err)
		}
		out[name] = &crd
	}
	return out
}

// Regression: PR #1061. Seven installed CRDs served v1alpha1 through a
// conversion webhook that only the upgrade tool deploys, so on an OLM install
// every v1alpha1 read failed and every install plan after the first object
// failed its existing-CR validation.
func TestInstalledCRDsServeOneVersion(t *testing.T) {
	for name, crd := range installed(t) {
		var served []string
		for _, version := range crd.Spec.Versions {
			if version.Served {
				served = append(served, version.Name)
			}
		}
		if len(served) != 1 {
			t.Errorf("%s serves %v; an installed CRD serves only the version the operator reads", name, served)
		}
	}
}

func TestInstalledCRDsNameNoConversionWebhook(t *testing.T) {
	for name, crd := range installed(t) {
		if crd.Spec.Conversion != nil && crd.Spec.Conversion.Strategy == apiextensionsv1.WebhookConverter {
			t.Errorf("%s converts through a webhook, which no install channel deploys", name)
		}
	}
}

// The OLM bundle's ClusterServiceVersion is written from this file, and OLM
// refuses an install whose CSV owns a CRD at a version that CRD does not serve.
const csvPath = "../../manifests/bases/simplyblock-operator.clusterserviceversion.yaml"

// Regression: PR #1064. Six owned entries of the CSV still named v1alpha1 after
// the installed CRDs stopped serving it, which blocks every OLM install.
func TestTheCSVOwnsEveryCRDAtAVersionItServes(t *testing.T) {
	crds := installed(t)
	servedBy := map[string]map[string]bool{}
	for _, crd := range crds {
		versions := map[string]bool{}
		for _, version := range crd.Spec.Versions {
			if version.Served {
				versions[version.Name] = true
			}
		}
		servedBy[crd.Name] = versions
	}

	raw, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("reading the CSV: %v", err)
	}
	var csv struct {
		Spec struct {
			CustomResourceDefinitions struct {
				Owned []struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"owned"`
			} `json:"customresourcedefinitions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &csv); err != nil {
		t.Fatalf("parsing the CSV: %v", err)
	}
	if len(csv.Spec.CustomResourceDefinitions.Owned) == 0 {
		t.Fatal("the CSV owns no CRD, so the assertion below would hold vacuously")
	}

	for _, owned := range csv.Spec.CustomResourceDefinitions.Owned {
		versions, known := servedBy[owned.Name]
		if !known {
			continue
		}
		if !versions[owned.Version] {
			t.Errorf("the CSV owns %s at %s, which the installed CRD does not serve", owned.Name, owned.Version)
		}
	}
}
