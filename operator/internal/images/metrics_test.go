// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether the operator reads a sealed file, as it reports it at startup
// (design-image-list.md §11, §12).

package images

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// sealedCopy writes the base file with release set, as the seal does.
func sealedCopy(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(baseFilePath)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "images.yaml")
	sealed := strings.Replace(string(raw), "\nversion: 1\n", "\nversion: 1\nrelease: v26.4.0\n", 1)
	if err := os.WriteFile(path, []byte(sealed), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestARelease(t *testing.T) { // I-13 (unit half), I-15
	for _, tc := range []struct {
		operator string
		release  bool
	}{
		{"quay.io/simplyblock-io/simplyblock-operator:v26.4.0", true},
		{"quay.io/simplyblock-io/simplyblock-operator:v26.4.0-1@sha256:" + strings.Repeat("a", 64), true},
		{"quay.io/simplyblock-io/simplyblock-operator:v26.4.0-beta7", true},
		{"registry.simplyblock.ai/simplyblock/simplyblock-operator:main", false},
		{"registry.simplyblock.ai/simplyblock/simplyblock-operator:pr.1111", false},
	} {
		r := baseResolver(t, Config{OperatorImage: tc.operator})
		if got := r.UnsealedRelease(); got != tc.release {
			t.Errorf("%q with the base file: UnsealedRelease = %v, want %v", tc.operator, got, tc.release)
		}
	}
	r := newResolver(t, Config{ListPath: sealedCopy(t)})
	if r.UnsealedRelease() {
		t.Error("a release reading the sealed file reads as unsealed")
	}
}

func TestTheSealedGauge(t *testing.T) { // I-18 (unit half)
	RecordSealed(baseResolver(t, Config{}))
	if got := testutil.ToFloat64(sealedGauge); got != 0 {
		t.Errorf("simplyblock_images_sealed_state = %v with the base file", got)
	}
	RecordSealed(newResolver(t, Config{ListPath: sealedCopy(t)}))
	if got := testutil.ToFloat64(sealedGauge); got != 1 {
		t.Errorf("simplyblock_images_sealed_state = %v with a sealed file", got)
	}
}
