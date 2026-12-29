// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The prior-format record the filesystem layer consults when a device reads
// blank: which filesystem a volume is recorded as carrying, and which volume
// the record was written for.
//
// It lives beside the filesystem layer because that layer is its only reader,
// and its shape is the layer's to decide: a consumer keeps the record wherever
// it likes (the CSI driver keeps it on the volume's claim) and hands it over in
// this form.

package layers

// PriorRecord is what a volume is recorded as carrying.
type PriorRecord struct {
	// FsType is the recorded filesystem, and empty when there is no record.
	FsType string `json:"fsType"`

	// Owner says which volume the record was written for.
	Owner RecordOwner `json:"owner"`
}

// RecordOwner says which volume a prior-format record was written for.
//
// A record is kept away from the device so that losing the device does not
// lose it, which also means it can travel without the device: a claim
// recreated from a backup or a manifest carries the record of the volume it
// was copied from over a newly provisioned one. Which volume the record names
// is what tells the two apart.
type RecordOwner int

const (
	// RecordOwnerThisVolume is a record written for the volume being staged.
	// It is the zero value because it is the one that permits nothing: a
	// volume recorded as formatted is never formatted again, whatever its
	// device reads.
	RecordOwnerThisVolume RecordOwner = iota

	// RecordOwnerAnotherVolume is a record written for a different volume,
	// carried here by a copied claim. It says nothing about this volume.
	RecordOwnerAnotherVolume

	// RecordOwnerUnnamed is a record that names no volume: one written before
	// records named theirs, or by hand. It may be this volume's or a copy.
	RecordOwnerUnnamed
)

// String names the owner for a log line or an error.
func (o RecordOwner) String() string {
	switch o {
	case RecordOwnerThisVolume:
		return "this volume"
	case RecordOwnerAnotherVolume:
		return "another volume"
	case RecordOwnerUnnamed:
		return "no named volume"
	default:
		return "an unknown owner"
	}
}
