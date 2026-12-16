// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The CSI SnapshotMetadata service: GetMetadataAllocated and GetMetadataDelta,
// the changed block tracking a backup tool uses to copy only the ranges a
// snapshot holds, or only those that changed since an earlier snapshot. The
// external-snapshot-metadata sidecar calls it over the controller's socket.
//
// The control plane answers in pages of byte ranges at the lvstore's cluster
// granularity, and each page becomes one stream message. The ranges are a superset
// of what changed, never a subset, so they are reported as VARIABLE_LENGTH
// extents rather than fixed-size blocks.
package controller

import (
	"context"
	"errors"
	"net/http"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/csi-driver/internal/clusters"
	"github.com/simplyblock/csi-driver/internal/controlplane"
)

// maxSnapshotMetadataResults bounds one message, as the control plane does.
const maxSnapshotMetadataResults = 65536

// snapshotBlocksAPI is the one control-plane call the service makes.
type snapshotBlocksAPI interface {
	SnapshotBlocks(ctx context.Context, snapshotID, baseSnapshotID string,
		startingOffset int64, maxResults int32) (*controlplane.SnapshotBlocks, error)
}

// SnapshotMetadataServer serves the CSI SnapshotMetadata service.
type SnapshotMetadataServer struct {
	csi.UnimplementedSnapshotMetadataServer
	client func(ctx context.Context, clusterID, poolID string) (snapshotBlocksAPI, error)
}

// NewSnapshotMetadataServer returns the service, reaching each snapshot's
// cluster through the driver's configured clusters.
func NewSnapshotMetadataServer() *SnapshotMetadataServer {
	return &SnapshotMetadataServer{
		client: func(ctx context.Context, clusterID, poolID string) (snapshotBlocksAPI, error) {
			c, err := clusters.Client(ctx, clusterID, poolID)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
	}
}

// GetMetadataAllocated streams the ranges of a snapshot that may hold data.
// Ranges not listed read as zeroes.
func (s *SnapshotMetadataServer) GetMetadataAllocated(
	req *csi.GetMetadataAllocatedRequest,
	stream csi.SnapshotMetadata_GetMetadataAllocatedServer,
) error {
	target, err := parseMetadataSnapshotID("snapshot_id", req.GetSnapshotId())
	if err != nil {
		return err
	}
	return s.stream(stream.Context(), target, nil, req.GetStartingOffset(), req.GetMaxResults(),
		func(capacity int64, blocks []*csi.BlockMetadata) error {
			return stream.Send(&csi.GetMetadataAllocatedResponse{
				BlockMetadataType:   csi.BlockMetadataType_VARIABLE_LENGTH,
				VolumeCapacityBytes: capacity,
				BlockMetadata:       blocks,
			})
		})
}

// GetMetadataDelta streams the ranges that may differ between the base
// snapshot and the target. Ranges not listed are unchanged.
func (s *SnapshotMetadataServer) GetMetadataDelta(
	req *csi.GetMetadataDeltaRequest,
	stream csi.SnapshotMetadata_GetMetadataDeltaServer,
) error {
	target, err := parseMetadataSnapshotID("target_snapshot_id", req.GetTargetSnapshotId())
	if err != nil {
		return err
	}
	base, err := parseMetadataSnapshotID("base_snapshot_id", req.GetBaseSnapshotId())
	if err != nil {
		return err
	}
	if base.clusterID != target.clusterID {
		return status.Error(codes.InvalidArgument, "the base and target snapshots are in different clusters")
	}
	switch {
	case target.poolID == "":
		target.poolID = base.poolID
	case base.poolID != "" && base.poolID != target.poolID:
		return status.Error(codes.InvalidArgument, "the base and target snapshots are in different pools")
	}
	if base.snapshotID == target.snapshotID {
		return status.Error(codes.InvalidArgument, "the base snapshot is the target snapshot")
	}

	return s.stream(stream.Context(), target, base, req.GetStartingOffset(), req.GetMaxResults(),
		func(capacity int64, blocks []*csi.BlockMetadata) error {
			return stream.Send(&csi.GetMetadataDeltaResponse{
				BlockMetadataType:   csi.BlockMetadataType_VARIABLE_LENGTH,
				VolumeCapacityBytes: capacity,
				BlockMetadata:       blocks,
			})
		})
}

// parseMetadataSnapshotID reads a CSI snapshot id. A striped snapshot spans
// several lvstores, whose ranges this service cannot interleave yet.
func parseMetadataSnapshotID(field, id string) (*spdkSnapshot, error) {
	if id == "" {
		return nil, status.Errorf(codes.InvalidArgument, "%s is required", field)
	}
	if _, width, ok := lvol.SplitStripeMarker(id); ok && width > 1 {
		return nil, status.Errorf(codes.Unimplemented,
			"%s %s is a striped snapshot; snapshot metadata is not supported for those", field, id)
	}
	snap, err := parseSnapshotID(id)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%s: %v", field, err)
	}
	return snap, nil
}

// stream pages through the control plane from startingOffset and sends each
// non-empty page as one message.
func (s *SnapshotMetadataServer) stream(
	ctx context.Context,
	target, base *spdkSnapshot,
	startingOffset int64,
	maxResults int32,
	send func(capacity int64, blocks []*csi.BlockMetadata) error,
) error {
	if startingOffset < 0 {
		return status.Error(codes.OutOfRange, "starting_offset must not be negative")
	}
	if maxResults > maxSnapshotMetadataResults {
		// The SP is always free to send fewer than asked.
		maxResults = maxSnapshotMetadataResults
	}
	baseID := ""
	if base != nil {
		baseID = base.snapshotID
	}

	api, err := s.client(ctx, target.clusterID, target.poolID)
	if err != nil {
		if errors.Is(err, controlplane.ErrClusterNotFound) {
			return status.Errorf(codes.NotFound, "cluster %s is not managed by this driver", target.clusterID)
		}
		return status.Errorf(codes.Unavailable, "cluster %s: %v", target.clusterID, err)
	}

	offset := startingOffset
	for {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		page, err := api.SnapshotBlocks(ctx, target.snapshotID, baseID, offset, maxResults)
		if err != nil {
			klog.Errorf("snapshot metadata of %s (base %q) from offset %d: %v",
				target.snapshotID, baseID, offset, err)
			return snapshotMetadataStatus(err)
		}
		if len(page.Ranges) > 0 {
			blocks := make([]*csi.BlockMetadata, 0, len(page.Ranges))
			for _, r := range page.Ranges {
				blocks = append(blocks, &csi.BlockMetadata{ByteOffset: r.Offset, SizeBytes: r.Length})
			}
			if err := send(page.VolumeSize, blocks); err != nil {
				return err
			}
		}
		if page.NextOffset == nil {
			return nil
		}
		if *page.NextOffset <= offset {
			return status.Errorf(codes.Internal, "the control plane did not advance past offset %d", offset)
		}
		offset = *page.NextOffset
	}
}

// snapshotMetadataStatus maps a control-plane failure to its gRPC code.
func snapshotMetadataStatus(err error) error {
	if errors.Is(err, controlplane.ErrSnapshotNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	if errors.Is(err, controlplane.ErrSnapshotMetadataUnsupported) {
		return status.Error(codes.Unimplemented, err.Error())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	var he *controlplane.HTTPError
	if !errors.As(err, &he) {
		// The request did not get an answer: the control plane is unreachable.
		return status.Error(codes.Unavailable, err.Error())
	}
	switch he.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return status.Error(codes.InvalidArgument, err.Error())
	case http.StatusNotFound:
		return status.Error(codes.NotFound, err.Error())
	case http.StatusRequestedRangeNotSatisfiable:
		return status.Error(codes.OutOfRange, err.Error())
	case http.StatusConflict, http.StatusServiceUnavailable, http.StatusTooManyRequests:
		// A 409 passes: a snapshot being created or deleted, or a leader
		// switch. The CSI spec reserves FAILED_PRECONDITION for changed
		// block tracking being off, which sends the backup tool to a full
		// copy; UNAVAILABLE has it retry.
		return status.Error(codes.Unavailable, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}
