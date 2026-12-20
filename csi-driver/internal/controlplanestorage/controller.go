// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The controller service. In distributed provisioning it runs on every node
// and answers for that node only.

package controlplanestorage

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/simplyblock/atlas/luks"
)

// ControllerServer serves the CSI controller service.
type ControllerServer struct {
	csi.UnimplementedControllerServer
	d *Driver
}

// Controller returns the driver's controller service.
func (d *Driver) Controller() *ControllerServer { return &ControllerServer{d: d} }

// controllerCapabilities are the controller capabilities of design §5.7.
var controllerCapabilities = []csi.ControllerServiceCapability_RPC_Type{
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	csi.ControllerServiceCapability_RPC_GET_CAPACITY,
}

// ControllerGetCapabilities advertises creating, deleting, and capacity.
func (s *ControllerServer) ControllerGetCapabilities(
	context.Context, *csi.ControllerGetCapabilitiesRequest,
) (*csi.ControllerGetCapabilitiesResponse, error) {
	caps := make([]*csi.ControllerServiceCapability, 0, len(controllerCapabilities))
	for _, c := range controllerCapabilities {
		caps = append(caps, &csi.ControllerServiceCapability{Type: &csi.ControllerServiceCapability_Rpc{
			Rpc: &csi.ControllerServiceCapability_RPC{Type: c},
		}})
	}
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

// GetCapacity reports what this node can still hand out, as both the total
// available and the largest single volume: one volume can take all of it.
func (s *ControllerServer) GetCapacity(
	context.Context, *csi.GetCapacityRequest,
) (*csi.GetCapacityResponse, error) {
	avail, err := s.d.available()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	largest := avail
	// A new encrypted volume also takes its LUKS2 header (design §5.4).
	if s.d.cfg.KeyStore != "" {
		largest = max(0, avail-luks.HeaderBytes)
	}
	return &csi.GetCapacityResponse{
		AvailableCapacity: avail,
		MaximumVolumeSize: wrapperspb.Int64(largest),
	}, nil
}

// namespaceParameter is the claim's namespace, which the provisioner passes
// with --extra-create-metadata.
const namespaceParameter = "csi.storage.k8s.io/pvc/namespace"
