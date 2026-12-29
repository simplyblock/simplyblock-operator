// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node service.

package controlplanestorage

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// NodeServer serves the CSI node service.
type NodeServer struct {
	csi.UnimplementedNodeServer
	d *Driver
}

// Node returns the driver's node service.
func (d *Driver) Node() *NodeServer { return &NodeServer{d: d} }

// nodeCapabilities are the node capabilities of design §5.7.
var nodeCapabilities = []csi.NodeServiceCapability_RPC_Type{
	csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
	csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
}

// NodeGetInfo reports the node as its own topology segment, which the
// provisioner on that node uses to pick the claims it serves.
func (s *NodeServer) NodeGetInfo(
	context.Context, *csi.NodeGetInfoRequest,
) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{
		NodeId: s.d.cfg.NodeID,
		AccessibleTopology: &csi.Topology{Segments: map[string]string{
			TopologyKey: s.d.cfg.NodeID,
		}},
	}, nil
}

// NodeGetCapabilities advertises staging and volume statistics.
func (s *NodeServer) NodeGetCapabilities(
	context.Context, *csi.NodeGetCapabilitiesRequest,
) (*csi.NodeGetCapabilitiesResponse, error) {
	caps := make([]*csi.NodeServiceCapability, 0, len(nodeCapabilities))
	for _, c := range nodeCapabilities {
		caps = append(caps, &csi.NodeServiceCapability{Type: &csi.NodeServiceCapability_Rpc{
			Rpc: &csi.NodeServiceCapability_RPC{Type: c},
		}})
	}
	return &csi.NodeGetCapabilitiesResponse{Capabilities: caps}, nil
}
