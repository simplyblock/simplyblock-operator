// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the scheme the tool reads the cluster through. The retired kinds left
// the operator's API package, and the tool still has to read and retire them.

package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestTheSchemeKnowsTheRetiredKinds. A retired kind the scheme does not know
// fails discovery as a whole, so the upgrade could not list the objects it has to
// copy, absorb, or refuse.
//
// Regression: GitHub #269.
func TestTheSchemeKnowsTheRetiredKinds(t *testing.T) {
	scheme := newScheme()
	for _, kind := range []string{
		"BackupPolicy", "BackupRestore", "BackupImport", "VolumeMigration", "StorageNodeSet",
	} {
		gvk := schema.GroupVersionKind{Group: "storage.simplyblock.io", Version: "v1alpha1", Kind: kind}
		if !scheme.Recognizes(gvk) {
			t.Errorf("the scheme does not know %s", gvk)
		}
	}
}
