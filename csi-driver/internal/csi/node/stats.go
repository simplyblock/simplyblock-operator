// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Capacity and health reporting for a staged volume, including the redirect a
// failed-over volume needs before either can be read.
package node

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/csi-driver/internal/clusters"
	"github.com/simplyblock/csi-driver/internal/controlplane"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/mount"
)

func (ns *Server) NodeGetVolumeStats(
	ctx context.Context,
	req *csi.NodeGetVolumeStatsRequest,
) (*csi.NodeGetVolumeStatsResponse, error) {
	volID := req.GetVolumeId()
	volumePath := req.GetVolumePath()

	if volID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if volumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_path is required")
	}

	// A stat on the mount can succeed after the NVMe-oF device behind it is
	// gone, so the stashed device path is checked on its own.
	if vc, err := lookupVolumeContext(req.GetStagingTargetPath()); err == nil {
		if devicePath := vc["devicePath"]; devicePath != "" && !pathExists(devicePath) {
			return abnormalStats("NVMe device %s not found; volume has disconnected", devicePath), nil
		}
	}

	// A pNFS export the operator reports unserved is answered before the mount
	// is touched: stat and statfs block on a hard mount whose server is down.
	if isNFSPath(volumePath) {
		if condition := ns.exportCondition(ctx, volID); condition.GetAbnormal() {
			return &csi.NodeGetVolumeStatsResponse{VolumeCondition: condition}, nil
		}
	}

	st, err := os.Stat(volumePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, status.Error(codes.NotFound, "volume_path not found")
		}
		// EIO or ENOTCONN here means the mount is unhealthy.
		return abnormalStats("stat %q failed: %v", volumePath, err), nil
	}

	if st.IsDir() {
		var s unix.Statfs_t
		if err := unix.Statfs(volumePath, &s); err != nil {
			return abnormalStats("statfs %q failed: %v", volumePath, err), nil
		}

		// Compute in uint64 (Bsize is int64 on Linux but uint32 on darwin, and the block
		// counts are uint64 on both) and convert the product once, so neither conversion
		// is a platform-dependent no-op.
		totalBytes := int64(s.Blocks * uint64(s.Bsize))
		availBytes := int64(s.Bavail * uint64(s.Bsize))
		usedBytes := totalBytes - availBytes
		if usedBytes < 0 {
			usedBytes = 0
		}

		totalInodes := int64(s.Files)
		availInodes := int64(s.Ffree)
		usedInodes := totalInodes - availInodes
		if usedInodes < 0 {
			usedInodes = 0
		}

		return &csi.NodeGetVolumeStatsResponse{
			Usage: []*csi.VolumeUsage{
				{
					Unit:      csi.VolumeUsage_BYTES,
					Total:     totalBytes,
					Used:      usedBytes,
					Available: availBytes,
				},
				{
					Unit:      csi.VolumeUsage_INODES,
					Total:     totalInodes,
					Used:      usedInodes,
					Available: availInodes,
				},
			},
			VolumeCondition: &csi.VolumeCondition{},
		}, nil
	}

	sizeBytes, err := mount.BlockSizeBytes(volumePath)
	if err != nil {
		return abnormalStats("get block size for %q failed: %v", volumePath, err), nil
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Unit:      csi.VolumeUsage_BYTES,
				Total:     int64(sizeBytes),
				Used:      0,
				Available: int64(sizeBytes),
			},
		},
		VolumeCondition: &csi.VolumeCondition{},
	}, nil
}

// abnormalStats is the answer for a volume whose usage cannot be read: no
// usage, and a condition kubelet turns into a Pod event.
func abnormalStats(format string, args ...any) *csi.NodeGetVolumeStatsResponse {
	return &csi.NodeGetVolumeStatsResponse{
		VolumeCondition: &csi.VolumeCondition{Abnormal: true, Message: fmt.Sprintf(format, args...)},
	}
}

// clusterClientFor resolves a cluster and pool to a control-plane client. A
// package variable, so redirectToActiveVolume's chain walk is testable with
// fake clients instead of a live secret file.
var clusterClientFor = func(ctx context.Context, clusterID, poolID string) (controlplane.ClusterAPI, error) {
	return clusters.Client(ctx, clusterID, poolID)
}

// redirectToActiveVolume is called when VolumeInfo returns ErrVolumeNotFound for
// the source volume, typically after a migration with --delete-source removed it
// or after a fail-over retired it. It follows the replication relationship
// (which survives volume deletion) to the volume actually serving the data and
// fetches connection info from there. Returns nil if redirection is not possible.
//
// The walk follows CHAINED pairings hop by hop: a relocate round trip leaves
// original -> hop-1 clone -> hop-2 clone, where only the last hop is live
// (each record names it as active_lvol_id, resolved transitively by the
// backend). Each hop uses that record's own target triple -- its cluster,
// pool, and lvol are consistent with EACH OTHER, while active_lvol_id may
// live on an entirely different cluster than the record's target fields
// describe. Pairing the first record's active_lvol_id with its target
// cluster asked cluster B for a volume living on cluster A, fell back to a
// stale stashed context, and timed the mount out (confirmed live 2026-09-24,
// relocate M-02's round trip).
func redirectToActiveVolume(
	ctx context.Context,
	srcClient controlplane.ClusterAPI,
	srcLvolID, volumeID string,
	vc map[string]string,
) map[string]string {
	client, lvolID := srcClient, srcLvolID
	// One hop per past fail-over, and the chain never shrinks: the PV keeps
	// the original handle while every relocate and fail-over appends a clone,
	// so a volume moved nine times is nine hops out. A cap of 8 stranded a
	// fail-over's clone behind the ninth hop and the node attached the
	// partitioned original instead (2026-10-03, WordPress's fifth move of
	// the day). The bound is a cycle guard now, not a length estimate.
	visited := map[string]bool{}
	for range maxChainHops {
		if visited[lvolID] {
			klog.Warningf("replication chain for deleted volume %s loops at %s", volumeID, lvolID)
			return nil
		}
		visited[lvolID] = true
		rel, err := client.GetRelationship(ctx, lvolID)
		if err != nil || rel == nil {
			klog.Warningf("replication relationship lookup failed for deleted volume %s (at hop %s): %v",
				volumeID, lvolID, err)
			return nil
		}
		if rel.TargetLvolID == "" || rel.TargetClusterID == "" || rel.TargetPoolID == "" {
			klog.Warningf("relationship for %s has incomplete target info (cluster=%s pool=%s lvol=%s)",
				volumeID, rel.TargetClusterID, rel.TargetPoolID, rel.TargetLvolID)
			return nil
		}
		tgtClient, err := clusterClientFor(ctx, rel.TargetClusterID, rel.TargetPoolID)
		if err != nil {
			klog.Warningf("target cluster %s not in secret file for deleted volume %s: %v",
				rel.TargetClusterID, volumeID, err)
			return nil
		}
		if rel.ActiveLvolID != "" && rel.ActiveLvolID != rel.TargetLvolID {
			// This pairing's target was itself superseded by a later
			// fail-over; keep walking from it toward the active volume.
			client, lvolID = tgtClient, rel.TargetLvolID
			continue
		}
		connInfo, err := tgtClient.VolumeInfo(ctx, rel.TargetLvolID, vc["hostNQN"])
		if errors.Is(err, controlplane.ErrVolumeNotFound) {
			// The record names its target active, but the target is gone: a
			// control plane that recorded only this move cannot know the
			// volume moved on again (A -> B -> C, each with --delete-source).
			// The target's own relationship carries the later move.
			client, lvolID = tgtClient, rel.TargetLvolID
			continue
		}
		if err != nil {
			klog.Warningf("failed to fetch connection info from target cluster %s for volume %s: %v",
				rel.TargetClusterID, rel.TargetLvolID, err)
			return nil
		}
		klog.Infof("redirected deleted volume %s → active volume %s on cluster %s",
			volumeID, rel.TargetLvolID, rel.TargetClusterID)
		// Override cluster_id and poolID so the initiator uses the active
		// volume's cluster for any subsequent API calls. Without this the
		// initiator inherits the source cluster_id from vc and fails looking
		// up the volume there.
		connInfo[csicommon.ParamClusterID] = rel.TargetClusterID
		connInfo["poolID"] = rel.TargetPoolID
		return connInfo
	}
	klog.Warningf("replication chain for deleted volume %s did not converge within %d hops", volumeID, maxChainHops)
	return nil
}

// redirectThroughLocalCluster is the redirect for a volume whose handle names
// a cluster on another site's control plane (a Peer entry in the secret, or
// none): on a split control plane, a fail-over clones it on this site, and
// this site's own control plane records the relationship under the source
// volume's id. The other site's control plane may be cut off, so it is not
// asked. Returns nil when the handle's cluster is not on another control
// plane, or when no cluster of this site holds a relationship for the volume.
func redirectThroughLocalCluster(
	ctx context.Context, clusterID, lvolID, volumeID string, vc map[string]string,
) map[string]string {
	local, err := clusters.FailoverClusters(clusterID)
	if err != nil || len(local) == 0 {
		return nil
	}
	for _, cluster := range local {
		client, err := clusterClientFor(ctx, cluster, "")
		if err != nil {
			klog.Warningf("volume %s: no client for this site's cluster %s: %v", volumeID, cluster, err)
			continue
		}
		if connInfo := redirectToActiveVolume(ctx, client, lvolID, volumeID, vc); connInfo != nil {
			return connInfo
		}
	}
	return nil
}

// maxChainHops bounds a replication-chain walk. A chain grows by one member
// per move and is never compacted, so this is a guard against a looping
// record, far above any chain a volume accumulates in its lifetime.
const maxChainHops = 256
