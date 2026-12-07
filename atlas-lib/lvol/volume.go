// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package lvol

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// VolumeHandle is the stable, cluster-wide identifier of a logical volume,
// the value used as the CSI volume_id. It encodes the three simplyblock UUIDs
// a volume is addressed by, colon-separated:
//
//	<clusterID>:<poolID>:<volumeID>
type VolumeHandle string

// NewVolumeHandle assembles a handle from the three ids it encodes. It is
// [VolumeHandle.Split]'s inverse, and exists so that the one place that knows
// the encoding is the one place that knows how to read it: the format is
// otherwise hand-written wherever a handle is produced, and a separator that
// changed would have to be found in every one of them.
//
// The ids are not parsed. A caller holding UUIDs that came from the control
// plane has already established they are UUIDs, and Split is what validates a
// handle that arrives from outside.
func NewVolumeHandle(clusterID, poolID, volumeID string) VolumeHandle {
	return VolumeHandle(clusterID + ":" + poolID + ":" + volumeID)
}

// Split decomposes the handle into the cluster, pool, and volume UUIDs it
// encodes. It returns an error unless the handle is exactly three
// colon-separated UUIDs.
//
// Surrounding whitespace is trimmed first. A handle is read back out of a
// PersistentVolume, which is a YAML document a human may have written or
// edited, so a leading indent or a trailing newline says how the value was
// transported and not what it names. Whitespace inside the handle is left
// alone: that is a malformed value, and it still fails.
func (h VolumeHandle) Split() (clusterID, poolID, volumeID uuid.UUID, err error) {
	parts := strings.Split(strings.TrimSpace(string(h)), ":")
	if len(parts) != 3 {
		return uuid.Nil, uuid.Nil, uuid.Nil,
			fmt.Errorf("invalid volume handle %q: want clusterID:poolID:volumeID", h)
	}
	if clusterID, err = uuid.Parse(parts[0]); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("volume handle %q: cluster id: %w", h, err)
	}
	if poolID, err = uuid.Parse(parts[1]); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("volume handle %q: pool id: %w", h, err)
	}
	if volumeID, err = uuid.Parse(parts[2]); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("volume handle %q: volume id: %w", h, err)
	}
	return clusterID, poolID, volumeID, nil
}

// Volume is the identity of a simplyblock logical volume, independent of
// where (or whether) a host currently has it attached.
type Volume struct {
	ID        VolumeHandle
	Name      string
	Pool      string
	SizeBytes uint64
	NQN       string // subsystem NQN this volume is published under

	// StorageNodeID is the storage node hosting the volume's primary, in the
	// control plane's UUID spelling, and empty when the control plane reports
	// none. It is where the data lives rather than where a host reaches it,
	// and it is what a migration changes: every volume of one subsystem has
	// the same one, because the control plane moves a subsystem as a whole.
	StorageNodeID string

	// Status is the control plane's own lifecycle string for the volume, in the
	// control plane's spelling and therefore not an enum here. It is what
	// separates a volume that exists from one that is usable: a volume restored
	// from a backup exists the moment the restore is accepted and is readable
	// only once it reports online, and a transfer that gave up reports
	// restore_failed rather than disappearing.
	Status string

	// GroupID is the consistency group the volume is an open member of, and
	// empty when it is in none.
	GroupID string
}

// The control plane's lifecycle strings for a volume that is on its way out.
// It deletes a volume in the background: the volume reports in_deletion and
// stays in every listing until the storage node has released it.
const (
	StatusInDeletion = "in_deletion"
	StatusDeleted    = "deleted"
)

// Deleting reports whether the control plane is deleting the volume or has
// deleted it. Such a volume still has its name and its handle, and neither can
// be connected again.
func (v Volume) Deleting() bool {
	return v.Status == StatusInDeletion || v.Status == StatusDeleted
}
