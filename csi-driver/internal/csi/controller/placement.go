// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which cluster a volume is created in, and on which node it is placed.
//
// Every function here is a pure function of the topology the external
// provisioner passed and the parameters the class carries, which is what makes
// placement testable without a cluster.
package controller

import (
	"context"
	"fmt"
	rand "math/rand/v2"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/kube"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

type clusterSelection struct {
	clusterID string
	topology  map[string]string
}

func (cs *Server) resolveClusterSelection(
	ctx context.Context, req *csi.CreateVolumeRequest,
) (*clusterSelection, error) {
	params := req.GetParameters()
	if params == nil {
		return nil, fmt.Errorf("missing parameters in CreateVolumeRequest")
	}

	if id, ok := params[csicommon.ParamClusterID]; ok {
		id = strings.TrimSpace(id)
		if id != "" {
			// A cluster_id the secret does not carry may name a
			// supercluster, whose member the operator chooses.
			if !inSecret(id) {
				return cs.placeInSupercluster(ctx, req, id)
			}
			return &clusterSelection{clusterID: id}, nil
		}
	}

	var (
		zoneMap   map[string]string
		regionMap map[string]string
		err       error
	)

	if raw, ok := params[paramZoneClusterMap]; ok {
		zoneMap, err = parseStringMap(raw, paramZoneClusterMap)
		if err != nil {
			return nil, err
		}
	}

	if raw, ok := params[paramRegionClusterMap]; ok {
		regionMap, err = parseStringMap(raw, paramRegionClusterMap)
		if err != nil {
			return nil, err
		}
	}

	if len(zoneMap) == 0 && len(regionMap) == 0 {
		return nil, fmt.Errorf("no %s or %s provided and %s not set",
			paramZoneClusterMap, paramRegionClusterMap, csicommon.ParamClusterID)
	}

	topoReq := req.GetAccessibilityRequirements()

	tryList := func(list []*csi.Topology) *clusterSelection {
		for _, topo := range list {
			if sel := matchTopologyWithZoneMap(topo, zoneMap); sel != nil {
				return sel
			}
			if sel := matchTopologyWithRegionMap(topo, regionMap); sel != nil {
				return sel
			}
		}
		return nil
	}

	if topoReq != nil {
		if sel := tryList(topoReq.GetPreferred()); sel != nil {
			return sel, nil
		}
		if sel := tryList(topoReq.GetRequisite()); sel != nil {
			return sel, nil
		}
		// Topology was provided but contains no zone or region key recognized by
		// the StorageClass map. This means the worker node is missing the required
		// topology labels.
		nodeName := nodeNameFromTopology(topoReq.GetPreferred())
		if nodeName == "" {
			nodeName = nodeNameFromTopology(topoReq.GetRequisite())
		}
		return nil, fmt.Errorf(
			"node %q has no %s or %s topology label but the StorageClass uses %s/%s "+
				"for cluster routing; add the appropriate zone or region label to the node, "+
				"or switch the StorageClass to use %s",
			nodeName, csicommon.TopologyKeyZoneStable, csicommon.TopologyKeyRegionStable,
			paramZoneClusterMap, paramRegionClusterMap, csicommon.ParamClusterID,
		)
	}

	return nil, fmt.Errorf(
		"no topology requirements received; the StorageClass uses %s or %s for cluster "+
			"routing but the node has no topology labels — add %s or %s labels to the node, "+
			"or switch the StorageClass to use %s",
		paramZoneClusterMap, paramRegionClusterMap,
		csicommon.TopologyKeyZoneStable, csicommon.TopologyKeyRegionStable, csicommon.ParamClusterID,
	)
}

// nodeNameFromTopology extracts the node name from the simplyblock hostname
// fallback topology key set by the node plugin when no zone/region labels exist.
func nodeNameFromTopology(topos []*csi.Topology) string {
	for _, topo := range topos {
		if topo == nil {
			continue
		}
		if name, ok := topo.GetSegments()["topology.simplyblock.io/hostname"]; ok && name != "" {
			return name
		}
	}
	return "unknown"
}

// coLocatedHostID answers the storage node co-located with worker, the
// Kubernetes node the scheduler selected for the consuming pod, scoped to
// clusterID, or "" when that worker hosts none of the cluster's storage nodes.
//
// It reads the worker's storage-node slot labels from the API at CreateVolume
// time rather than from the request's topology. The operator adds and removes
// those labels as storage nodes come and go, while kubelet records a node
// plugin's topology keys in the CSINode once, at registration, so a key added
// later never reached the request and one removed later named a storage node
// that had left (#1090). The node plugin therefore no longer publishes them.
//
// A worker that is gone is no co-location. Any other read failure is returned,
// so that external-provisioner retries rather than placing the volume
// somewhere it cannot later be moved from.
func (cs *Server) coLocatedHostID(ctx context.Context, worker, clusterID string) (string, error) {
	if worker == "" || cs.kubeClient == nil {
		return "", nil
	}
	node, err := cs.kubeClient.CoreV1().Nodes().Get(ctx, worker, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", status.Errorf(codes.Unavailable,
			"read node %s for pod-affinity placement: %v", worker, err)
	}
	return coLocatedFromLabels(node.Labels, clusterID), nil
}

// coLocatedFromLabels picks the storage node co-located with a worker from its
// labels. A slot label's KEY is "<prefix><clusterUUID>.<slot>" and its VALUE
// is the storage node's UUID. When a worker hosts more than one storage node
// of the cluster (NUMA sockets), one of them is picked uniformly at random, so
// volumes placed here spread across every co-located instance instead of
// piling onto one. This is a host-level guarantee only, not socket-level
// affinity, which is not resolvable at CreateVolume time (kubelet's Topology
// Manager pins a pod to a NUMA socket only at container start). Returns "" if
// no label matches.
func coLocatedFromLabels(labels map[string]string, clusterID string) string {
	var candidates []string
	for key, uuid := range labels {
		if !strings.HasPrefix(key, kube.LabelStorageNodeUUIDPrefix) || uuid == "" {
			continue
		}
		slot := key[len(kube.LabelStorageNodeUUIDPrefix):]
		sep := strings.LastIndex(slot, ".")
		if sep < 0 {
			continue
		}
		labelCluster, ordinal := slot[:sep], slot[sep+1:]
		if labelCluster != clusterID {
			continue
		}
		if _, err := strconv.Atoi(ordinal); err != nil {
			continue
		}
		candidates = append(candidates, uuid)
	}
	if len(candidates) == 0 {
		return ""
	}
	return candidates[rand.IntN(len(candidates))]
}

func matchTopologyWithRegionMap(topo *csi.Topology, regionMap map[string]string) *clusterSelection {
	if topo == nil {
		return nil
	}

	region := regionFromTopology(topo)
	if region == "" {
		return nil
	}

	clusterID, ok := regionMap[region]
	if !ok {
		return nil
	}

	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return nil
	}

	return &clusterSelection{
		clusterID: clusterID,
		topology:  map[string]string{csicommon.TopologyKeyRegionStable: region},
	}
}

func matchTopologyWithZoneMap(topo *csi.Topology, zoneMap map[string]string) *clusterSelection {
	if topo == nil {
		return nil
	}

	zone := zoneFromTopology(topo)
	if zone == "" {
		return nil
	}

	clusterID, ok := zoneMap[zone]
	if !ok {
		return nil
	}

	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return nil
	}

	return &clusterSelection{
		clusterID: clusterID,
		topology:  copyTopologySegments(topo.GetSegments()),
	}
}

func zoneFromTopology(topo *csi.Topology) string {
	if topo == nil {
		return ""
	}
	return zoneFromSegments(topo.GetSegments())
}

func zoneFromSegments(segments map[string]string) string {
	if segments == nil {
		return ""
	}
	if zone, ok := segments[csicommon.TopologyKeyZoneStable]; ok && zone != "" {
		return zone
	}
	if zone, ok := segments[csicommon.TopologyKeyZoneBeta]; ok && zone != "" {
		return zone
	}
	return ""
}

func regionFromSegments(segments map[string]string) string {
	if segments == nil {
		return ""
	}
	if r, ok := segments[csicommon.TopologyKeyRegionStable]; ok && r != "" {
		return r
	}
	return ""
}

func regionFromTopology(topo *csi.Topology) string {
	if topo == nil {
		return ""
	}
	return regionFromSegments(topo.GetSegments())
}

func copyTopologySegments(segments map[string]string) map[string]string {
	if len(segments) == 0 {
		return nil
	}

	copied := make(map[string]string, len(segments))
	for k, v := range segments {
		copied[k] = v
	}
	return copied
}
