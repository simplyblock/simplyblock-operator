// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The keys both CSI services speak, and the handle they both parse.
//
// A topology key is a contract between the two: the node service advertises it
// on every node, and the controller service matches a volume's placement
// against it. They cannot be spelled separately without eventually being
// spelled differently, and external-provisioner caches the key set at node
// registration and hard-errors when a live node diverges from it.

package csicommon

import (
	"fmt"

	"github.com/simplyblock/atlas/lvol"
)

const (
	// CSIStorageBaseKey and the two keys under it are how external-provisioner
	// passes the claim's identity into CreateVolume parameters, and how it
	// reaches the node service in the volume context.
	CSIStorageBaseKey      = "csi.storage.k8s.io/pvc"
	CSIStorageNameKey      = CSIStorageBaseKey + "/name"
	CSIStorageNamespaceKey = CSIStorageBaseKey + "/namespace"

	// CSIStoragePVNameKey is how external-provisioner names the PersistentVolume
	// in the same context. The node service writes it, with the claim's two
	// keys above, into the volume's LVM metadata as informational tags.
	CSIStoragePVNameKey = "csi.storage.k8s.io/pv/name"

	// ParamClusterID names the simplyblock cluster a StorageClass provisions
	// into.
	ParamClusterID = "cluster_id"

	// ParamEncryption names the StorageClass parameter that asks for an
	// encrypted volume, and the volume-context key the controller sends it on
	// under. Both halves are the same word because they are one fact read
	// at two moments: the control plane consumes the parameter at creation, and
	// the node service needs the answer at every stage, where the bytes on an
	// encrypted volume mean nothing and the guard against formatting somebody's
	// data has to defer to the record instead.
	ParamEncryption = "encryption"

	// The volume-context keys a pNFS export is mounted from. They are written
	// by the controller service and read by the node service, which is the
	// same reason the topology keys are here: two packages spelling one wire
	// contract separately eventually spell it differently, and a key that
	// differs by a character leaves the node taking the block branch for a
	// volume that has no block device.
	CtxAccessProtocol = "access_protocol"
	CtxExportService  = "export_service"
	CtxExportPath     = "export_path"

	// CtxNFSMountOptions carries comma-separated options added to a pNFS
	// mount. The operator's S3 bucket delivery writes it.
	CtxNFSMountOptions = "nfs_mount_options"

	// AccessProtocolNFS is what CtxAccessProtocol carries for a pNFS volume,
	// and the value the node branches on.
	AccessProtocolNFS = "nfs"

	// The volume-context keys a striped volume is staged from, written by the
	// controller service and read by the node service. CtxStripeMembers lists
	// the members' logical-volume UUIDs, comma separated, in stripe order: the
	// first is the volume's own identity, and the order is the order the node
	// stripes them in, so it is never rewritten after the volume is created.
	// CtxStripeChunkBytes is the chunk each member takes, in bytes.
	CtxStripeWidth      = "stripeWidth"
	CtxStripeMembers    = "stripeMembers"
	CtxStripeChunkBytes = "stripeChunkBytes"

	// CtxVDOLogicalBytes is the size the node creates a client-side compressed
	// or deduplicated volume's VDO volume at, the capacity the volume reports,
	// written by the controller service. The pool under it is larger by what VDO
	// and LVM keep for themselves. A volume created before it existed carries
	// none, and its VDO volume was sized by VDO.
	CtxVDOLogicalBytes = "vdoLogicalBytes"

	// The volume-context keys a new XFS filesystem is laid out from, written by
	// the controller service when it creates the volume. CtxECStripeBytes is the
	// full stripe of the volume's erasure coding, and CtxXFSBlockBytes the block
	// size, both in bytes. They are fixed at creation because a filesystem's block
	// size is, and a clone carries its source's. A volume created before they
	// existed carries neither and has 4 KiB blocks.
	CtxECStripeBytes = "ecStripeBytes"
	CtxXFSBlockBytes = "xfsBlockBytes"

	// The topology keys the node service reports and the controller service
	// places against. The beta zone key is still read because clusters upgraded
	// from it keep the label. The per-slot storage-node keys are
	// kube.LabelStorageNodeUUIDPrefix, which the operator writes too.
	TopologyKeyZoneStable   = "topology.kubernetes.io/zone"
	TopologyKeyZoneBeta     = "failure-domain.beta.kubernetes.io/zone"
	TopologyKeyRegionStable = "topology.kubernetes.io/region"
)

// ParseVolumeHandle decomposes a CSI volume id, which is a volume handle:
// {clusterUUID}:{poolUUIDOrName}:{lvolUUID}. The pool segment is a name on
// volumes provisioned before the v2 API migration, which is why it is carried
// as written and resolved against the control plane later.
//
// Both services parse it: the controller to address the volume it was asked
// about, the node to address the one it is staging.
//
// A striped volume's id carries a fourth segment naming its width
// (lvol.ParseStripedHandle), and parses to its first member, which is the
// volume's identity: the logical volume its PersistentVolume is found by, its
// lock, and the one whose name the other members are named after. A caller that
// acts on the volume's data rather than its identity has to ask StripeWidth as
// well, or it acts on the first member alone.
func ParseVolumeHandle(csiVolumeID string) (*lvol.Handle, error) {
	handle, _, ok := lvol.ParseStripedHandle(lvol.VolumeHandle(csiVolumeID))
	if !ok {
		return nil, fmt.Errorf("invalid volume handle %q (expected {clusterID}:{poolID}:{lvolID})", csiVolumeID)
	}
	return &handle, nil
}

// StripeWidth is how many members the volume an id names is striped across,
// and 1 for an ordinary volume and for an id that does not parse.
func StripeWidth(csiVolumeID string) int {
	_, width, ok := lvol.ParseStripedHandle(lvol.VolumeHandle(csiVolumeID))
	if !ok {
		return 1
	}
	return width
}
