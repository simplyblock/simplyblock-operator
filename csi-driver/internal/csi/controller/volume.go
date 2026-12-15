// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Creating and deleting a volume, and the idempotency each RPC owes: the CSI
// spec lets kubelet retry any of them, so every one has to reconcile against a
// volume that may already exist.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/simplyblock/atlas/errs"
	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/csi-driver/internal/clusters"
	"github.com/simplyblock/csi-driver/internal/controlplane"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

// CreateVolume creates a new volume in the simplyblock storage system.
func (cs *Server) CreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume name is required")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities are required")
	}

	volumeID := req.GetName()
	unlock := cs.volumeLocks.Lock(volumeID)
	defer unlock()

	// fsType "pnfs" is served by an export rather than a block device. The
	// access mode does not decide it.
	pnfs, err := checkCapabilities(req)
	if err != nil {
		return nil, err
	}
	// Refused before the volume is created, not after: the clone returns early
	// from createVolume and the pNFS branch below would wrap whatever it made.
	if req.GetVolumeContentSource() != nil {
		if err := refusePNFSCloneTarget(pnfs); err != nil {
			return nil, err
		}
	}

	if err := cs.refuseWithoutMetadataServer(ctx, pnfs); err != nil {
		return nil, err
	}

	selection, err := cs.resolveClusterSelection(ctx, req)
	if err != nil {
		klog.Errorf("failed to resolve cluster selection for volume %s: %v", volumeID, err)
		if _, isStatus := status.FromError(err); isStatus {
			return nil, err
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	poolName := req.GetParameters()["pool_name"]
	sbClient, err := clusters.Client(ctx, selection.clusterID, poolName)
	if err != nil {
		return nil, err
	}

	// A class with a stripe_width of 2 or more makes a striped volume
	// (striped.go). Any other class takes createVolume, unchanged.
	csiVolume, err := cs.provisionVolume(ctx, req, sbClient, pnfs)
	if err != nil {
		klog.Errorf("failed to create volume, volumeID: %s err: %v", volumeID, err)
		if _, isStatus := status.FromError(err); isStatus {
			return nil, err
		}
		return nil, classifyCreateVolumeError(err)
	}

	if pnfs {
		// The backing volume exists; the export is the operator's from here.
		// Returns Aborted while it assembles, so the provisioner retries.
		return cs.createPNFSVolume(ctx, req, csiVolume)
	}

	volumeInfo, err := cs.publishVolume(ctx, csiVolume.GetVolumeId(), sbClient)
	if err != nil {
		klog.Errorf("failed to publish volume, volumeID: %s err: %v", volumeID, err)
		return nil, classifyCreateVolumeError(err)
	}

	// Copy the volume info the node service needs to reach the target: `ip`,
	// `port`, `nqn`, and the rest.
	if csiVolume.VolumeContext == nil {
		csiVolume.VolumeContext = volumeInfo
	} else {
		for k, v := range volumeInfo {
			csiVolume.VolumeContext[k] = v
		}
	}

	if csiVolume.VolumeContext == nil {
		csiVolume.VolumeContext = map[string]string{}
	}
	csiVolume.VolumeContext[csicommon.ParamClusterID] = selection.clusterID

	if volType, ok := req.GetParameters()["type"]; ok {
		csiVolume.VolumeContext["targetType"] = volType
	}

	// The node service cannot read whether a volume is encrypted off the volume
	// itself: the crypto bdev sits under the namespace it exports, so an empty
	// encrypted volume arrives as pseudo-random plaintext with no signature of
	// any kind. Forwarding the parameter is what lets the staging guard tell a
	// volume that is unreadable by construction from one that carries somebody
	// else's data.
	if encrypted, err := kube.BoolParam(
		req.GetParameters(), csicommon.ParamEncryption, false,
	); err == nil && encrypted {
		csiVolume.VolumeContext[csicommon.ParamEncryption] = strconv.FormatBool(true)
	}

	// Merge in DHCHAP's allowed-node segment so its PV gets nodeAffinity too
	// (issue #403), since resolveClusterSelection only tracks zone and region.
	topologySegments := copyTopologySegments(selection.topology)
	if key, val := dhchapAllowedNodeSegment(req); key != "" {
		if topologySegments == nil {
			topologySegments = map[string]string{}
		}
		topologySegments[key] = val
	}
	// Same mechanism for client-side compression/deduplication (issue #277): the
	// PV is pinned to a vdo-capable node the same way, and for the same reason
	// neither this nor DHCHAP's segment above is expressed as StorageClass
	// allowedTopologies (see vdoCapableSegment's own comment).
	if key, val := vdoCapableSegment(req); key != "" {
		if topologySegments == nil {
			topologySegments = map[string]string{}
		}
		topologySegments[key] = val
	}

	if len(topologySegments) > 0 {
		csiVolume.AccessibleTopology = []*csi.Topology{{Segments: topologySegments}}
	}
	// selection.topology is nil for a StorageClass that selects its cluster
	// directly via cluster_id (no zone or region routing configured), the
	// DHCHAP-gated case #403 added support for above. zoneFromSegments/
	// regionFromSegments nil-check internally, so this stays a no-op rather
	// than needing a guard here too.
	if zone := zoneFromSegments(selection.topology); zone != "" {
		csiVolume.VolumeContext[csicommon.TopologyKeyZoneStable] = zone
	}
	if region := regionFromSegments(selection.topology); region != "" {
		csiVolume.VolumeContext[csicommon.TopologyKeyRegionStable] = region
	}

	// placement-hint is a one-shot creation-time hint. Now that the volume is fully
	// created and published on the requested node, clear it so it does not linger
	// or get mistaken for a hard pin. selected-storage-node (a persistent pin) and
	// the legacy host-id (owned by pre-existing PVCs) are deliberately left
	// untouched. Best-effort: a failure to clear the hint must never fail
	// provisioning (and, since this runs only on the success path, a retried
	// CreateVolume still sees the hint if publish failed).
	params := req.GetParameters()
	pvcName, pvcNamespace := params[csicommon.CSIStorageNameKey], params[csicommon.CSIStorageNamespaceKey]
	if pvcName != "" && pvcNamespace != "" {
		if rerr := cs.removePVCAnnotations(ctx, pvcName, pvcNamespace,
			kube.Spellings(kube.KeyPlacementHint)...); rerr != nil {
			klog.Warningf("createVolume: could not clear placement-hint on PVC %s/%s: %v", pvcNamespace, pvcName, rerr)
		}
	}

	return &csi.CreateVolumeResponse{Volume: csiVolume}, nil
}

func (cs *Server) DeleteVolume(
	ctx context.Context,
	req *csi.DeleteVolumeRequest,
) (*csi.DeleteVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID is required")
	}

	// An export, if one serves this volume, goes first: the record is the only
	// description of a live mount and an exports entry on the host, and
	// deleting the volume under them pulls the namespace out from beneath a
	// mounted filesystem. A volume with no export takes the same path and
	// finds nothing, which is why nothing here has to know in advance which
	// kind it is holding.
	if err := deleteExportBefore(ctx, cs.exports, volumeID); err != nil {
		return nil, err
	}

	// Invalid format means the volume was never created by this driver - treat as already deleted.
	if _, err := csicommon.ParseVolumeHandle(volumeID); err != nil {
		klog.Warningf("invalid volume ID format, treating as already deleted: %s", volumeID)
		return &csi.DeleteVolumeResponse{}, nil
	}

	unlock := cs.volumeLocks.Lock(volumeID)
	defer unlock()

	// A striped volume is deleted member by member. It is never relocated or
	// replicated, so neither of the cleanups below has anything to find.
	if width := csicommon.StripeWidth(volumeID); width > 1 {
		handle, _ := csicommon.ParseVolumeHandle(volumeID)
		return cs.deleteStripedVolume(ctx, volumeID, handle, width)
	}

	// A handle on another site's control plane (split control planes) is a PV
	// Ramen restored here. Only the clone a fail-over made for it on this site
	// is deleted, and none of the steps below runs: each would act on the
	// other site's control plane.
	handle, _ := csicommon.ParseVolumeHandle(volumeID)
	if local, err := clusters.FailoverClusters(handle.ClusterID); err == nil && len(local) > 0 {
		if err := deleteFailedOverClone(ctx, volumeID, handle, local); err != nil {
			klog.Errorf("failed to delete this site's clone of volume %s: %v", volumeID, err)
			return nil, classifyDeleteVolumeError(err)
		}
		return &csi.DeleteVolumeResponse{}, nil
	}

	// A volume a Relocate moved is served by the volume its PV's mark names,
	// which this handle no longer reaches; it goes with the PV.
	if mark := cs.relocatedMark(ctx, volumeID); mark != "" {
		if err := cs.deleteRelocationTarget(ctx, mark); err != nil {
			klog.Errorf("failed to delete relocation target %s of volume %s: %v", mark, volumeID, err)
			return nil, classifyDeleteVolumeError(err)
		}
	}

	// no harm if volume already unpublished
	err := cs.unpublishVolume(ctx, volumeID)
	switch {
	case errors.Is(err, controlplane.ErrVolumeUnpublished):
		klog.Warningf("volume not published: %s", volumeID)
	case errors.Is(err, controlplane.ErrClusterNotFound):
		// The cluster this volume lived on has been removed from management. The
		// volume is unreachable and effectively gone, so report success and let the
		// external-provisioner drops its finalizer instead of retrying forever.
		klog.Warningf("cluster for volume %s no longer managed, treating as already deleted: %v", volumeID, err)
		return &csi.DeleteVolumeResponse{}, nil
	case err != nil:
		klog.Errorf("failed to unpublish volume, volumeID: %s err: %v", volumeID, err)
		return nil, classifyDeleteVolumeError(err)
	}

	// no harm if volume already deleted
	err = cs.deleteVolume(ctx, volumeID)
	switch {
	case errors.Is(err, controlplane.ErrVolumeNotFound):
		// deleted in previous request?
		klog.Warningf("volume not exists: %s", volumeID)
	case errors.Is(err, controlplane.ErrClusterNotFound):
		// The cluster this volume lived on has been removed from management (e.g.
		// its secret config changed between unpublish and delete). The volume is
		// unreachable and effectively gone, so report success and let the
		// external-provisioner drops its finalizer instead of retrying forever.
		klog.Warningf("cluster for volume %s no longer managed, treating as already deleted: %v", volumeID, err)
	case err != nil:
		klog.Errorf("failed to delete volume, volumeID: %s err: %v", volumeID, err)
		return nil, classifyDeleteVolumeError(err)
	}

	if err := cs.deleteRetiredReplicaChain(ctx, volumeID); err != nil {
		klog.Errorf("failed to delete retired replication copies of volume %s: %v", volumeID, err)
		return nil, classifyDeleteVolumeError(err)
	}

	return &csi.DeleteVolumeResponse{}, nil
}

// maxChainHops bounds deleteRetiredReplicaChain: a guard against a looping
// relationship record, not a limit on how often a volume may move. Same value
// as the walks in atlas-lib's controlplane and the node package.
const maxChainHops = 256

// deleteRetiredReplicaChain removes the RETIRED members of the volume's
// replication pairing chain. Ramen's S3-restore keeps every PV on the
// ORIGINAL volumeHandle across fail-overs, so the DeleteVolume that cleans up
// a retired side arrives carrying an identity whose own lvol record is
// already reaped, while the actual local copy -- the pairing's superseded
// target clone -- lives on untouched (confirmed live 2026-09-24, relocate
// M-02's round trip: cluster B kept clone 6102a48e, policy still attached,
// after its PV was deleted). Walking source->target and deleting every member
// that is NOT the pairing's active volume removes exactly those leftovers.
//
// The active volume is never deleted through a stale handle: the workload is
// running on it, and its own deletion arrives through this same path once no
// pairing supersedes it. A missing ActiveLvolID (backend predating the field)
// deletes nothing, erring toward leaking a clone over destroying live data.
func (cs *Server) deleteRetiredReplicaChain(ctx context.Context, volumeID string) error {
	h, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return nil // unparsable handles were already tolerated as deleted above
	}
	cur := h
	// One hop per past move, never compacted: the 8-hop cap the chain walks
	// lost on 2026-10-03 left the ninth retired copy here. A loop ends at the
	// hop whose target is the active volume, so the bound is a cycle guard.
	for range maxChainHops {
		client, err := clusters.ReplicationClient(ctx, cur.ClusterID)
		if err != nil {
			return err
		}
		rel, err := client.GetVolumeReplicationRelationship(ctx, cur.Handle())
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return nil // no pairing: an ordinary volume, nothing retired to clean
			}
			return err
		}
		if rel.ActiveLvolID == "" || rel.TargetLvolID == "" || rel.TargetLvolID == rel.ActiveLvolID {
			return nil
		}
		target := &lvol.Handle{ClusterID: rel.TargetClusterID, PoolRef: rel.TargetPoolID, VolumeID: rel.TargetLvolID}
		targetClient, err := clusters.ReplicationClient(ctx, target.ClusterID)
		if err != nil {
			return err
		}
		if err := targetClient.DeleteVolume(ctx, target.Handle()); err != nil {
			return err
		}
		cur = target
	}
	return nil
}

// prepareCreateVolumeReq builds the control plane's create request from the
// CreateVolume request and the claim. It also answers the worker to co-locate
// the volume with: the Kubernetes node the scheduler selected, for a claim
// that opted into pod-affinity placement, and "" otherwise.
func (cs *Server) prepareCreateVolumeReq(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	capacityBytes int64,
) (*controlplane.CreateLVolData, string, error) {
	params := req.GetParameters()

	maxNamespace, err := kube.IntParam(params, "max_namespace_per_subsys", 1)
	if err != nil {
		return nil, "", err
	}

	encryption, err := kube.BoolParam(params, csicommon.ParamEncryption, false)
	if err != nil {
		return nil, "", err
	}

	pvcName, pvcNameSelected := params[csicommon.CSIStorageNameKey]
	pvcNamespace, pvcNamespaceSelected := params[csicommon.CSIStorageNamespaceKey]

	pvcFullName := pvcName
	if pvcNameSelected && pvcNamespaceSelected {
		pvcFullName = fmt.Sprintf("%s/%s", pvcNamespace, pvcName)
	}

	var pvcAnns, pvcLabels map[string]string
	if pvcNameSelected && pvcNamespaceSelected {
		pvcAnns, pvcLabels, err = cs.fetchPVCMeta(ctx, pvcName, pvcNamespace)
		if err != nil {
			return nil, "", err
		}
	}

	// host_id priority: selected-storage-node (hard pin) → placement-hint (one-shot
	// hint from the placement webhook) → host-id (legacy fallback for pre-existing
	// PVCs). Each is expanded into every prefix it has been written under, since a
	// claim outlives the operator that annotated it (design-crd-model.md §9.4).
	hostID := pvcAnnotation(pvcAnns, kube.Spellings(
		kube.KeySelectedStorageNode, kube.KeyPlacementHint, kube.KeyHostID)...)
	lvolID := pvcAnnotation(pvcAnns, annotationLvolID, deprecatedAnnotationLvolID)
	coLocateOn := ""
	if podAffinitive, _ := strconv.ParseBool(pvcAnns[annotationPodAffinity]); podAffinitive {
		coLocateOn = pvcAnns[annotationSelectedNode]
	}

	// QoS from the StorageClass, overridable per claim by an annotation.
	//
	// Each ceiling is read through an ordered list of keys rather than one, and
	// the first key that is set wins. Three generations of names are live at
	// once and none of them can be retired: a StorageClass's parameters are
	// immutable in the Kubernetes API, so a class an older operator generated
	// can never be rewritten into the current vocabulary, and a claim somebody
	// annotated long ago is still a claim. atlas-lib owns the lists, so the
	// operator that writes a key and the driver that reads it cannot disagree
	// about which spellings exist or which of them wins.
	maxRWIOPS := kube.QoSParam(params, kube.CeilingIOPS)
	maxRWmBytes := kube.QoSParam(params, kube.CeilingMBytesPerSec)
	maxRmBytes := kube.QoSParam(params, kube.CeilingReadMBytesPerSec)
	maxWmBytes := kube.QoSParam(params, kube.CeilingWriteMBytesPerSec)
	if pvcNameSelected && pvcNamespaceSelected {
		if v := kube.QoSAnnotation(pvcAnns, kube.CeilingIOPS); v != "" {
			maxRWIOPS = v
		}
		if v := kube.QoSAnnotation(pvcAnns, kube.CeilingMBytesPerSec); v != "" {
			maxRWmBytes = v
		}
		if v := kube.QoSAnnotation(pvcAnns, kube.CeilingReadMBytesPerSec); v != "" {
			maxRmBytes = v
		}
		if v := kube.QoSAnnotation(pvcAnns, kube.CeilingWriteMBytesPerSec); v != "" {
			maxWmBytes = v
		}
	}

	createVolReq := controlplane.CreateLVolData{
		LvolName:    req.GetName(),
		Size:        strconv.FormatInt(capacityBytes, 10),
		LvsName:     params["pool_name"],
		Fabric:      params["fabric"],
		MaxRWIOPS:   maxRWIOPS,
		MaxRWmBytes: maxRWmBytes,
		MaxRmBytes:  maxRmBytes,
		MaxWmBytes:  maxWmBytes,
		MaxSize:     params["max_size"],
		// The service class the pool's volumeDefaults.priorityClass names.
		PriorityClass: params[kube.ParamPriorityClass],
		MaxNamespace:  maxNamespace,
		Encryption:    encryption,
		HostID:        hostID,
		LvolID:        lvolID,
		Namespaced:    maxNamespace > 1,
		PvcName:       pvcFullName,
		// Join the volume to its consistency group at creation (design §4.1):
		// the PVC's storage.simplyblock.io/consistency-group label, forwarded so
		// the control plane pins placement and opens the member's epoch.
		ConsistencyGroup: pvcLabels[consistencyGroupLabel],
	}
	return &createVolReq, coLocateOn, nil
}

// reconcileExistingVolume handles a 409 (name already exists) on a volume create
// or clone. If an online volume with the name exists it is reused (after a size
// check). A non-online leftover from a failed earlier attempt is deleted so the
// caller can recreate. It returns the existing volume's UUID to reuse, "" to
// recreate, or an error (a size conflict, or a list/delete failure).
//
// lvolBytes is the size this create makes the volume at, which is larger than
// the request for one under an LVM stack (lvmBackedBytes). The request's own
// size is accepted as well, for a create a driver from before that padding
// started and this one retries; zero accepts only the request's.
func reconcileExistingVolume(
	ctx context.Context,
	sbclient controlplane.ClusterAPI,
	name string,
	requiredBytes, lvolBytes int64,
	sync bool,
) (string, error) {
	volumes, err := sbclient.ListVolumes(ctx)
	if err != nil {
		return "", err
	}
	for _, v := range volumes {
		if v.Name != name {
			continue
		}
		if strings.EqualFold(v.Status, "online") {
			if requiredBytes > 0 {
				aligned := alignToGiBBytes(requiredBytes)
				if v.LvolSize != aligned && (lvolBytes == 0 || v.LvolSize != lvolBytes) {
					return "", status.Errorf(
						codes.AlreadyExists,
						"volume %q exists with size %d but requested %d",
						name,
						v.LvolSize,
						aligned,
					)
				}
			}
			klog.Infof("reconcile: reusing online existing volume %q id=%s", name, v.UUID)
			return v.UUID, nil
		}
		// On a sync cluster a volume that is not online is also what a volume
		// whose site is down looks like, and a claim recreated on the surviving
		// site inherits it (design-stretched-sync-replication-ramen.md §9.6).
		// The create holds until it is online again or an administrator
		// removes it; it never deletes it.
		if sync {
			return "", status.Errorf(codes.Aborted,
				"volume %q exists with status %s on a sync cluster; waiting for it rather than replacing it",
				name, v.Status)
		}
		// Non-online leftover from a failed attempt: it will never come online.
		klog.Warningf("reconcile: deleting non-online leftover volume %q id=%s status=%s", name, v.UUID, v.Status)
		if delErr := sbclient.DeleteVolume(ctx, v.UUID); delErr != nil {
			return "", delErr
		}
	}
	return "", nil
}

func (cs *Server) createVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	sbclient controlplane.ClusterAPI,
) (*csi.Volume, error) {
	size := req.GetCapacityRange().GetRequiredBytes()
	if size == 0 {
		klog.Warningln("invalid volume size, resize to 1G")
		size = 1024 * 1024 * 1024
	}

	capacityBytes := alignToGiBBytes(size)
	vol := csi.Volume{
		CapacityBytes: capacityBytes,
		VolumeContext: req.GetParameters(),
		ContentSource: req.GetVolumeContentSource(),
	}

	klog.V(5).Info("provisioning volume from SDK node..")
	poolName := req.GetParameters()["pool_name"]
	if req.GetVolumeContentSource() != nil {
		clonedVolume, clonedErr := cs.handleVolumeContentSource(ctx, req, poolName, &vol, capacityBytes)
		if clonedErr != nil {
			return nil, clonedErr
		}
		if clonedVolume != nil {
			return clonedVolume, nil
		}
	}

	// A client-side compressed or deduplicated volume is staged under LVM and
	// VDO, which keep part of the device for themselves, so it is created that
	// much larger than it reports, and the node makes the VDO volume exactly
	// what it reports.
	lvolBytes := capacityBytes
	if key, _ := vdoCapableSegment(req); key != "" {
		lvolBytes = vdoBackedBytes(capacityBytes)
		vol.VolumeContext[csicommon.CtxVDOLogicalBytes] = strconv.FormatInt(capacityBytes, 10)
	}
	createVolReq, coLocateOn, err := cs.prepareCreateVolumeReq(ctx, req, lvolBytes)
	if err != nil {
		return nil, err
	}
	// A volume of a stretched cluster is born led from this driver's site
	// (design-stretched-sync-replication-ramen.md §9.5).
	createVolReq.Site = birthSite(sbclient.ClusterID())

	// Co-locate the volume's primary with the consuming pod's scheduled worker
	// (node-affinity placement) when no explicit host_id was already set from a
	// PVC annotation, since an explicit annotation is a deliberate override and wins,
	// and only when the PVC opted in via `simplyblock.io/pod-affinity: true`.
	// Without that annotation, Tier 1 is skipped for this PVC even if the pod's
	// selected worker hosts a co-located storage node.
	if coLocateOn != "" && createVolReq.HostID == "" {
		coLocated, err := cs.coLocatedHostID(ctx, coLocateOn, sbclient.ClusterID())
		if err != nil {
			return nil, err
		}
		if coLocated != "" {
			klog.Infof("createVolume: co-locating volume %s with storage node %s on worker %s",
				req.GetName(), coLocated, coLocateOn)
			createVolReq.HostID = coLocated
		}
	}

	// Store the effective QoS values into VolumeContext so the PV spec records
	// what was actually applied.
	vol.VolumeContext["qos_rw_iops"] = createVolReq.MaxRWIOPS
	vol.VolumeContext["qos_rw_mbytes"] = createVolReq.MaxRWmBytes
	vol.VolumeContext["qos_r_mbytes"] = createVolReq.MaxRmBytes
	vol.VolumeContext["qos_w_mbytes"] = createVolReq.MaxWmBytes

	volumeID, err := sbclient.CreateVolume(ctx, createVolReq)
	if err != nil {
		if errors.Is(err, controlplane.ErrSiteConflict) {
			return nil, status.Errorf(codes.FailedPrecondition, "createVolume %s: %v", req.GetName(), err)
		}
		if errors.Is(err, controlplane.ErrVolumeExists) {
			klog.Infof("createVolume: volume %q already exists, reconciling", req.GetName())
			existingUUID, rerr := reconcileExistingVolume(
				ctx,
				sbclient,
				req.GetName(),
				req.GetCapacityRange().GetRequiredBytes(),
				lvolBytes,
				syncCluster(sbclient.ClusterID()),
			)
			if rerr != nil {
				return nil, rerr
			}
			if existingUUID != "" {
				vol.VolumeId = fmt.Sprintf("%s:%s:%s", sbclient.ClusterID(), sbclient.PoolID(), existingUUID)
				return &vol, nil
			}
			// The non-online leftover, if any, has been cleaned up. Create a fresh one.
			volumeID, err = sbclient.CreateVolume(ctx, createVolReq)
			if err != nil {
				klog.Errorf("createVolume: recreate after cleanup failed: %v", err)
				return nil, err
			}
			vol.VolumeId = fmt.Sprintf("%s:%s:%s", sbclient.ClusterID(), sbclient.PoolID(), volumeID)
			return &vol, nil
		}
		klog.Errorf("error creating simplyBlock volume: %v", err)
		return nil, err
	}
	vol.VolumeId = fmt.Sprintf("%s:%s:%s", sbclient.ClusterID(), sbclient.PoolID(), volumeID)
	klog.V(5).Info("successfully created volume from Simplyblock with Volume ID: ", vol.GetVolumeId())

	return &vol, nil
}

func (cs *Server) publishVolume(
	ctx context.Context,
	volumeID string,
	sbclient controlplane.ClusterAPI,
) (map[string]string, error) {
	spdkVol, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return nil, err
	}
	err = sbclient.PublishVolume(ctx, spdkVol.VolumeID)
	if err != nil {
		return nil, err
	}

	// hostNQN is not available in the controller path, so pass an empty string.
	// If the volume has allowed_hosts configured, this call will fail and the
	// node will re-fetch connection info at NodeStageVolume time using its own NQN.
	volumeInfo, err := sbclient.VolumeInfo(ctx, spdkVol.VolumeID, "")
	if err != nil {
		klog.Warningf("failed to get volume info for %s (will be fetched at stage time): %v", spdkVol.VolumeID, err)
		return map[string]string{}, nil
	}
	return volumeInfo, nil
}

func (cs *Server) deleteVolume(ctx context.Context, volumeID string) error {
	spdkVol, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return err
	}
	sbclient, err := clusters.Client(ctx, spdkVol.ClusterID, spdkVol.PoolRef)
	if err != nil {
		return err
	}
	return sbclient.DeleteVolume(ctx, spdkVol.VolumeID)
}

func (cs *Server) unpublishVolume(ctx context.Context, volumeID string) error {
	spdkVol, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return err
	}
	sbclient, err := clusters.Client(ctx, spdkVol.ClusterID, spdkVol.PoolRef)
	if err != nil {
		return err
	}
	return sbclient.UnpublishVolume(ctx, spdkVol.VolumeID)
}

// syncCluster reports whether the driver's secret marks clusterID as one site of
// a stretched, sync-replicated cluster. A secret that cannot be read is not one:
// the create then behaves as it always has.
func syncCluster(clusterID string) bool {
	_, sync, err := clusters.SyncSite(clusterID)
	return err == nil && sync
}

// birthSite is the site a new volume of clusterID is born led from: this
// driver's, when the secret marks the cluster sync-replicated, and none
// otherwise.
func birthSite(clusterID string) string {
	site, sync, err := clusters.SyncSite(clusterID)
	if err != nil || !sync {
		return ""
	}
	return site
}
