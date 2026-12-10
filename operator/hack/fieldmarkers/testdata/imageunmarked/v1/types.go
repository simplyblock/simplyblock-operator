// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A fixture API package whose spec carries an image field without a
// +simplyblock:image marker, which the image table refuses.

// +groupName=fixture.simplyblock.io
package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ImageReference is the type crdtypes.ImageReference is, by name.
type ImageReference string

// +kubebuilder:object:root=true

// Gizmo is the fixture kind.
type Gizmo struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GizmoSpec `json:"spec,omitempty"`
}

type GizmoSpec struct {
	// +simplyblock:image=spdkcsi
	Image string `json:"image,omitempty"`

	PluginImage string `json:"pluginImage,omitempty"`

	Liveness ImageReference `json:"liveness,omitempty"`
}
