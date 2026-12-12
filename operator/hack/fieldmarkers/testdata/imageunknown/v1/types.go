// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A fixture API package whose image marker names an entry the list does not
// hold.

// +groupName=fixture.simplyblock.io
package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:object:root=true

// Gizmo is the fixture kind.
type Gizmo struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GizmoSpec `json:"spec,omitempty"`
}

type GizmoSpec struct {
	// +simplyblock:image=spdk-csi
	Image string `json:"image,omitempty"`
}
