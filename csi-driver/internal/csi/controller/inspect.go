// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The read-only RPCs: what a volume is, and whether the driver can serve it the
// way a caller intends to use it.
package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/csi-driver/internal/clusters"
	"github.com/simplyblock/csi-driver/internal/controlplane"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

func (cs *Server) ValidateVolumeCapabilities(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest,
) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID is required")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities are required")
	}

	spdkVol, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "volume %q not found: %v", volumeID, err)
	}
	sbclient, err := clusters.Client(ctx, spdkVol.ClusterID, spdkVol.PoolRef)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// A moved volume's handle names a source the move deleted: the volume
	// serving it is the one to check.
	err = cs.onActiveVolume(ctx, volumeID, spdkVol, sbclient,
		func(h *lvol.Handle, c *controlplane.ClusterClient) error {
			_, err := c.VolumeInfo(ctx, h.VolumeID, "")
			return err
		})
	if err != nil {
		return nil, classifyValidateVolumeCapabilitiesError(err)
	}

	// make sure we support all requested caps
	for _, cap := range req.GetVolumeCapabilities() {
		supported := false
		for _, accessMode := range cs.Driver.GetVolumeCapabilityAccessModes() {
			if cap.GetAccessMode().GetMode() == accessMode.GetMode() {
				supported = true
				break
			}
		}
		if !supported {
			return &csi.ValidateVolumeCapabilitiesResponse{Message: ""}, nil
		}
	}
	// The advertised modes are the driver's, not every volume's: a ReadOnlyMany
	// filesystem is refused here as CreateVolume refuses it, because a static
	// or pre-existing volume reaches a node without passing CreateVolume.
	if err := refuseReadOnlyMany(req.GetVolumeCapabilities()); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: status.Convert(err).Message()}, nil
	}
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: req.GetVolumeCapabilities(),
		},
	}, nil
}

func (cs *Server) ControllerGetVolume(
	ctx context.Context,
	req *csi.ControllerGetVolumeRequest,
) (*csi.ControllerGetVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	unlock := cs.volumeLocks.Lock(volumeID)
	defer unlock()

	spdkVol, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return nil, err
	}

	// A peer cluster's volume that failed over onto this site is read from
	// its clone here, not from the other site, which may be cut off.
	if moved, ok := movedOnThisSite(ctx, volumeID, spdkVol); ok {
		spdkVol = moved
	}
	sbclient, err := clusters.Client(ctx, spdkVol.ClusterID, spdkVol.PoolRef)
	if err != nil {
		klog.Errorf("failed to create spdk client: %v", err)
		return nil, status.Error(codes.Unavailable, err.Error())
	}

	// A moved volume's handle names a source the move deleted, so its health
	// is the health of the volume serving it; reporting the deleted source
	// marked every failed-over or relocated volume abnormal ("not found").
	var volumeInfo map[string]string
	err = cs.onActiveVolume(ctx, volumeID, spdkVol, sbclient,
		func(h *lvol.Handle, c *controlplane.ClusterClient) error {
			info, err := c.VolumeInfo(ctx, h.VolumeID, "")
			volumeInfo = info
			return err
		})
	if err != nil {
		klog.Errorf("failed to get spdkVol for %s: %v", volumeID, err)

		return &csi.ControllerGetVolumeResponse{
			Volume: &csi.Volume{
				VolumeId: volumeID,
			},
			Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
				VolumeCondition: &csi.VolumeCondition{
					Abnormal: true,
					Message:  err.Error(),
				},
			},
		}, nil
	}

	// The volume is identified by the handle the caller asked about, which is
	// what the CSI spec requires and what the abnormal path above returns. The
	// lvol UUID inside it addresses the control plane, not the CSI volume.
	volume := &csi.Volume{
		VolumeId:      volumeID,
		VolumeContext: volumeInfo,
	}

	condition := &csi.VolumeCondition{}
	if width := csicommon.StripeWidth(volumeID); width > 1 {
		condition = stripedCondition(ctx, sbclient, volumeID, spdkVol.VolumeID, width)
	}
	return &csi.ControllerGetVolumeResponse{
		Volume: volume,
		Status: &csi.ControllerGetVolumeResponse_VolumeStatus{VolumeCondition: condition},
	}, nil
}

// stripedCondition is a striped volume's condition: abnormal when a member is
// missing or not online, naming it, since the striped device fails I/O to that
// member's share of every stripe. The first member was read already.
func stripedCondition(
	ctx context.Context, sbclient controlplane.ClusterAPI, volumeID, firstID string, width int,
) *csi.VolumeCondition {
	members, err := resolveStripeMembers(ctx, sbclient, firstID, width)
	if err != nil {
		return &csi.VolumeCondition{Abnormal: true, Message: fmt.Sprintf("read the members of %s: %v", volumeID, err)}
	}
	for i, m := range members {
		switch {
		case m == nil:
			return &csi.VolumeCondition{Abnormal: true,
				Message: fmt.Sprintf("member %d of striped volume %s is missing from the control plane", i, volumeID)}
		case !strings.EqualFold(m.Status, lvolOnline):
			return &csi.VolumeCondition{Abnormal: true,
				Message: fmt.Sprintf("member %d (%s) of striped volume %s is %s", i, m.UUID, volumeID, m.Status)}
		}
	}
	return &csi.VolumeCondition{}
}
