// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A fixture API package with a marked image field below a list, which one
// entry cannot name.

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
	Nodes []Node `json:"nodes,omitempty"`
}

type Node struct {
	// +simplyblock:image=ultra
	SpdkImage string `json:"spdkImage,omitempty"`
}
