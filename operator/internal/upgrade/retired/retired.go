// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package retired holds the five storage.simplyblock.io/v1alpha1 kinds the CRD
// redesign retired, renamed, or absorbed (design-crd-model.md §7.1):
// StorageNodeSet, VolumeMigration, BackupPolicy, BackupRestore, and
// BackupImport.
//
// No install channel ships their CRDs and no controller reconciles them. A
// cluster installed before the redesign still holds both, and the upgrade tool
// is the one reader left: it finds what is left of each kind, migrates it to
// its replacement, and refuses an upgrade over an operation that would be
// orphaned. The types live here rather than in api/v1alpha1 so that
// controller-gen writes no CRD for them and nothing outside the upgrade tool
// can start reading them again.
//
// The validation and printer-column markers on the types are what the CRDs
// those clusters hold were generated from. Nothing generates from them now, and
// they are kept so the types still describe the objects being read.
//
// +kubebuilder:object:generate=true
// +kubebuilder:skip
package retired

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the version the retired kinds were served at.
	GroupVersion = schema.GroupVersion{Group: "storage.simplyblock.io", Version: "v1alpha1"}

	// SchemeBuilder registers the retired kinds.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion} //nolint:staticcheck // SA1019: the same builder api/v1alpha1 uses

	// AddToScheme adds the retired kinds to a scheme. It registers them beside
	// api/v1alpha1's kinds of the same group and version, which a scheme
	// accepts, so a client can hold both.
	AddToScheme = SchemeBuilder.AddToScheme
)
