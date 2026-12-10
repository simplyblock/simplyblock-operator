// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The repository's base file, images.yaml at the repository root. Only the
// tests of this package reach across the module boundary for it, through
// baseFilePath (design-image-list.md §9.1).

package images

import (
	"os"
	"path/filepath"
	"testing"
)

// baseFilePath is the repository's base file, relative to this package.
var baseFilePath = filepath.Join("..", "..", "..", "images.yaml")

func readBaseFile(t *testing.T) *List {
	t.Helper()
	data, err := os.ReadFile(baseFilePath)
	if err != nil {
		t.Fatalf("read the base file: %v", err)
	}
	l, err := Parse(data)
	if err != nil {
		t.Fatalf("the base file fails validation: %v", err)
	}
	return l
}

// Parse runs every rule of §4.4, the exhaustive tie and completeness checks
// among them, so a base file that parses resolves to one image or one
// rejection in every combination.
func TestTheBaseFilePassesEveryRule(t *testing.T) { // U-01, U-11
	l := readBaseFile(t)
	if l.Release != "" {
		t.Errorf("the base file carries release %q, which only the seal writes", l.Release)
	}
	if len(l.Images) == 0 {
		t.Fatal("the base file lists no image")
	}
}
