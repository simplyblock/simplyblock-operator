// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the operator records in simplyblock-images (design-image-list.md §8.1,
// §8.3): the release's defaults without overrides, and the comparison of two
// releases' defaults.

package images

import (
	"reflect"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestTheDefaultsLeaveOutEveryOverride(t *testing.T) {
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey: overridesYAML("  csi-provisioner: registry.example.com/csi-provisioner:v9@" + digestA),
	}, nil)
	defaults, err := r.Defaults(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res := defaults[CSIProvisioner]; res.From != SourceDefault {
		t.Errorf("defaults.yaml records %+v, want the release's", res)
	}
}

func TestTheOverriddenEntriesAndKeys(t *testing.T) {
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey:                        overridesYAML("  csi-provisioner: registry.example.com/x:v1@" + digestA),
		"storage.production-overrides.yaml": overridesYAML("  ultra: registry.example.com/u:v1@" + digestA),
	}, map[string]string{
		"storage.staging-overrides.yaml": overridesYAML("  ultra: registry.example.com/u:v2@" + digestB),
	})
	got, err := r.Overridden(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Installation, []Name{CSIProvisioner}) {
		t.Errorf("installation = %v", got.Installation)
	}
	want := []ClusterKeyInfo{
		{Cluster: production, Key: "storage.production-overrides.yaml", ConfigMap: OverridesConfigMap,
			Entries: []Name{Name(Ultra)}},
		{Cluster: staging, Key: "storage.staging-overrides.yaml", ConfigMap: ImagesConfigMap, Entries: []Name{Name(Ultra)}},
	}
	if !reflect.DeepEqual(got.ClusterKeys, want) {
		t.Errorf("cluster keys = %+v", got.ClusterKeys)
	}
}

func TestTheEnvironmentOverridesAreExposed(t *testing.T) {
	r := newResolver(t, Config{EnvOverrides: map[Name]string{
		NUMAPlugin: "registry.example.com/numa:v9", "rebalancer": "",
	}})
	if got := r.EnvironmentOverrides(); !reflect.DeepEqual(got, map[Name]string{NUMAPlugin: "registry.example.com/numa:v9"}) {
		t.Errorf("environment overrides = %v", got)
	}
}

func TestTheComparisonOfTwoReleasesDefaults(t *testing.T) { // U-117, U-118
	old := map[Name]Resolution{
		"same":     {Image: "quay.io/x/same:v1@" + digestA, Digest: digestA},
		"reformed": {Image: "quay.io/x/r:v1@" + digestA, Digest: digestA},
		"moved":    {Image: "quay.io/x/m:v1@" + digestA, Digest: digestA},
		"retired":  {Image: "quay.io/x/old:v1@" + digestA, Digest: digestA},
		"tagged":   {Image: "quay.io/x/t:v1"},
		"rejected": {Rejected: true},
	}
	updated := map[Name]Resolution{
		"same":     {Image: "quay.io/x/same:v1@" + digestA, Digest: digestA},
		"reformed": {Image: "quay.io/x/r@" + digestA, Digest: digestA},
		"moved":    {Image: "quay.io/x/m:v2@" + digestB, Digest: digestB},
		"new":      {Image: "quay.io/x/new:v1@" + digestB, Digest: digestB},
		"tagged":   {Image: "quay.io/x/t:v2"},
		"rejected": {Rejected: true},
	}
	got := CompareDefaults(old, updated)
	want := []DefaultChange{
		{Name: "moved", Old: old["moved"], New: updated["moved"], Kind: ChangeMoved},
		{Name: "new", New: updated["new"], Kind: ChangeAdded},
		{Name: "retired", Old: old["retired"], Kind: ChangeRemoved},
		{Name: "tagged", Old: old["tagged"], New: updated["tagged"], Kind: ChangeMoved},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes =\n%+v\nwant\n%+v", got, want)
	}
}

func TestTheSpecKindsAreTheTablesKinds(t *testing.T) {
	kinds := SpecKinds()
	if len(kinds) != len(specSources) || !slices.ContainsFunc(kinds, func(gk schema.GroupKind) bool {
		return gk.Kind == "SimplyblockDriver"
	}) {
		t.Errorf("spec kinds = %v", kinds)
	}
}
