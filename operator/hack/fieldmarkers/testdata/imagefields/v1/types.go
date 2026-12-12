// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A fixture API package for the image table of the field-marker generator:
// one kind whose spec image fields sit at every depth the walk resolves
// (direct, through an inline embed and a pointer, a *string, and a field that
// names two entries), a subtree exempted with +simplyblock:image=-, and a
// status field the table ignores.

// +groupName=fixture.simplyblock.io
package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Ref is a string type, as crdtypes.ImageReference is.
type Ref string

// +kubebuilder:object:root=true

// Gadget is the fixture kind.
type Gadget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GadgetSpec   `json:"spec,omitempty"`
	Status GadgetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type GadgetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Gadget `json:"items"`
}

type GadgetSpec struct {
	Base `json:",inline"`

	// +simplyblock:image=spdkcsi
	// +simplyblock:invisible
	Image string `json:"image,omitempty"`

	// +simplyblock:image=simplyblock,node-agent
	ControlImage Ref `json:"controlImage,omitempty"`

	Sidecars *Sidecars `json:"sidecarImages,omitempty"`

	// +simplyblock:image=rebalancer
	RebalancerImage *string `json:"rebalancerImage,omitempty"`

	// +simplyblock:image=-
	Images *Deployment `json:"images,omitempty"`
}

type Base struct {
	// +simplyblock:image=ultra
	SpdkImage string `json:"spdkImage,omitempty"`
}

type Sidecars struct {
	// +simplyblock:image=csi-provisioner
	Provisioner Ref `json:"provisioner,omitempty"`
}

type Deployment struct {
	Slots []Slot `json:"slots,omitempty"`
}

type Slot struct {
	Image string `json:"image,omitempty"`
}

type GadgetStatus struct {
	SpdkImage string `json:"spdkImage,omitempty"`
}
