// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The generated name constants against the base file (design-image-list.md
// §6.3).

package images

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// names.go is what GenerateNames writes from the base file, byte for byte, so
// every entry has a constant and every constant an entry.
func TestNamesMatchTheBaseFile(t *testing.T) { // U-38
	want, err := GenerateNames(readBaseFile(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("names.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("names.go is stale: run `make -C operator generate`")
	}
}

// An entry of scope StorageCluster is a ClusterScoped constant and every other
// entry a Name, and a ClusterScoped constant converts to Name.
func TestNamesAreTypedByScope(t *testing.T) { // U-90
	src, err := GenerateNames(&List{Images: map[Name]Entry{
		"csi-provisioner":        {},
		"ultra":                  {Scope: ScopeStorageCluster},
		"fdb-kubernetes-monitor": {},
		"spdkcsi":                {},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`CSIProvisioner Name = "csi-provisioner"`,
		`FDBKubernetesMonitor Name = "fdb-kubernetes-monitor"`,
		`SPDKCSI Name = "spdkcsi"`,
		`Ultra ClusterScoped = "ultra"`,
	} {
		if !strings.Contains(strings.Join(strings.Fields(string(src)), " "), line) {
			t.Errorf("generated names lack %q:\n%s", line, src)
		}
	}
	if Name(Ultra) != "ultra" {
		t.Errorf("Name(Ultra) = %q", Name(Ultra))
	}
}
