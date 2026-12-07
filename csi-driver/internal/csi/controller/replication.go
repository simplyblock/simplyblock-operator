// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The csi-addons Replication service: EnableVolumeReplication,
// DisableVolumeReplication, GetVolumeReplicationInfo (design §5.1), and the
// Phase 2 lifecycle verbs PromoteVolume, DemoteVolume, and ResyncVolume
// (design §5.2). Each verb is a thin adapter onto the atlas-lib control-plane
// client's replication calls, resolved through the same
// {clusterID}:{poolID}:{lvolID} handle every other RPC uses.
package controller

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/csi-addons/spec/lib/go/replication"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/klog"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/errs"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/csi-driver/internal/clusters"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

// replicationPolicyParam is the VolumeReplicationClass parameter key naming
// the backend policy to attach. It is spelled as an id rather than the
// design's own `replicationPolicy` (a name, §7.1), because resolving a name
// to an id needs a policy-list-and-match call this phase does not yet wrap
// in atlas-lib. A future change adds that resolution and accepts either.
const replicationPolicyParam = "replicationPolicyID"

// sourceClusterIDParam is the VolumeReplicationClass parameter naming the
// cluster to resync from, when it isn't the one the backend already has on
// record for this volume's relationship. Optional: sbcli's replication_failback
// resolves it from the existing relationship when omitted (the common case,
// design §5.2's "Recovered source").
const sourceClusterIDParam = "sourceClusterID"

// volumeIDCarrier is every Replication request type: each exposes the legacy
// flat VolumeId field and the ReplicationSource oneof.
type volumeIDCarrier interface {
	GetVolumeId() string
	GetReplicationSource() *replication.ReplicationSource
}

// volumeIDFrom resolves a request's volume ID. The real upstream sidecar
// (kubernetes-csi-addons v0.15.0, internal/sidecar/service.ReplicationServer)
// proxies every Replication RPC through ReplicationSource and never sets the
// legacy flat VolumeId, so that field is checked first; the flat field is
// kept as a fallback for any caller that still sends it.
//
// A VolumeGroupReplication drives the SAME Replication verbs, but the sidecar
// sets the group source oneof (ReplicationSource.volumegroup.volume_group_id)
// rather than the per-volume one, carrying the "cg:{cluster}:{group}" handle.
// Reading only the volume oneof left the handle empty and every group verb
// failed with `invalid volume handle ""` (VGR promote, confirmed live
// 2026-09-26). The group handle is returned as-is so ParseGroupHandle routes it
// to the group-replication path.
func volumeIDFrom(req volumeIDCarrier) string {
	if v := req.GetReplicationSource().GetVolume().GetVolumeId(); v != "" {
		return v
	}
	if g := req.GetReplicationSource().GetVolumegroup().GetVolumeGroupId(); g != "" {
		return g
	}
	return req.GetVolumeId()
}

// resolveToLocalReplica rewrites h to the volume that actually replicates
// data on this side of an existing pairing, when h names the OTHER (foreign)
// side of it instead. Ramen's S3-restore recreates a destination PV carrying
// the ORIGINAL source's own volumeHandle verbatim (confirmed live
// 2026-09-23, relocate M-02), and every Replication RPC parses its target
// straight from the handle it's given -- without this resolution, "promote"
// or "enable replication" would operate on the foreign, original volume
// instead of the local replica that has actually been receiving replicated
// data. The returned handle and client change together, since the target
// side may live on a different cluster with its own secret.json entry.
//
// Returns h and client unchanged when h has no replication relationship yet
// (errs.ErrNotFound -- the ordinary case for a volume never enabled for
// replication, e.g., M-01's first-ever protect) or when h already names the
// target side.
//
// The resolution WALKS chained pairings rather than taking one step: a
// relocate round trip leaves original -> hop-1 clone -> hop-2 clone, and the
// volume actually serving the workload is the LAST hop (each record names it
// as active_lvol_id, resolved transitively by the backend). Stopping at the
// first pairing's target landed every post-round-trip verb -- including the
// policy attach Enable performs -- on the retired middle clone, on the wrong
// cluster (confirmed live 2026-09-24). Each hop uses that record's own
// target triple, whose cluster/pool/lvol are consistent with each other;
// combining active_lvol_id with ANOTHER record's cluster is exactly the bug
// this walk exists to avoid. An empty ActiveLvolID (backend predating the
// field) stops after the first hop, the old single-step behavior.
//
// The chain behind a handle alternates between the sites: every fail-over
// adds a hop to the other side. The volume this driver must act on is the
// chain's last member on a LOCAL cluster (the secret marks the site's own
// clusters, clusters.Local), not the chain's end: after an unplanned
// fail-over A->B, Ramen makes the old primary on A secondary, and the
// chain's end is the NEW primary on B. Resolving to the end demoted -- and
// on VR deletion detached -- the live production volume on the other site
// (2026-10-02, WordPress: the demote fenced the live primary's paths and
// took demote snapshots of it; the fail-back never got PeerReady). A secret
// that marks no cluster local (an operator predating the flag) keeps the
// previous behavior, the chain's active end.
func resolveToLocalReplica(
	ctx context.Context, h *lvol.Handle, client *atlascp.Client,
) (*lvol.Handle, *atlascp.Client, error) {
	h, client, _, err := resolveReplica(ctx, h, client)
	return h, client, err
}

// resolveReplica is resolveToLocalReplica reporting also whether h has a
// replication relationship at all (known): the member it resolves to is then
// one of a chain the backend records, and a volume of that chain that no
// longer exists is a superseded, reaped old primary -- nothing left to demote
// or detach -- rather than an unknown handle.
func resolveReplica(
	ctx context.Context, h *lvol.Handle, client *atlascp.Client,
) (*lvol.Handle, *atlascp.Client, bool, error) {
	hops, known, err := resolveChain(ctx, h, client)
	if err != nil {
		return nil, nil, false, err
	}
	local, flagged, err := clusters.Local()
	if err != nil {
		return nil, nil, false, err
	}
	pick := chooseReplica(hops, local, flagged)
	return pick.h, pick.client, known, nil
}

// resolveChain walks the replication chain behind h: h itself, then every
// IsSource->target hop to the active end. known is whether h has a
// relationship at all. The walk is atlas-lib's, which the operator's
// verification of a move follows too, so the two agree on where a volume is.
func resolveChain(ctx context.Context, h *lvol.Handle, client *atlascp.Client) ([]chainHop, bool, error) {
	walked, known, err := atlascp.WalkChain(ctx, *h, client, clusters.ReplicationClient)
	if err != nil {
		return nil, false, err
	}
	hops := make([]chainHop, 0, len(walked))
	for _, hop := range walked {
		member := hop.Handle
		hops = append(hops, chainHop{h: &member, client: hop.Client})
	}
	return hops, known, nil
}

// activeEndFallback is where a Resync or a status read goes when the local
// member of the chain is reaped: the chain's active end -- the live primary
// on the other site -- and, as the cluster to fail back to, the local one.
// sbcli's replication_failback is addressed to the failed-over clone and
// re-aims its replication at the original site's node (the recovered-source
// case: only the delta ships), which is exactly the fail-back of a site that
// lost its primary (live 2026-10-02, site A after the unplanned fail-over of
// WordPress: the old primary 80e3e748 was reaped, the clone e3d439ca on B
// holds the data).
func activeEndFallback(hops []chainHop, sourceClusterID string) (chainHop, string) {
	end := hops[len(hops)-1]
	if local, flagged, err := clusters.Local(); err == nil && flagged {
		ids := make([]string, 0, len(local))
		for id := range local {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, hop := range hops {
			if local[hop.h.ClusterID] {
				return end, hop.h.ClusterID
			}
		}
		if len(ids) > 0 {
			return end, ids[0]
		}
	}
	return end, sourceClusterID
}

// reapedChainMember is whether a Replication verb on a resolved chain member
// found the volume gone (404): a superseded old primary the control plane
// has reaped after its fail-over completed (deferred removal; live
// 2026-10-02 on site A). Demoting or detaching it is a no-op that succeeds;
// a 404 on a handle with no relationship stays NotFound.
func reapedChainMember(known bool, ce classifiedError) bool {
	return known && status.Code(ce) == codes.NotFound
}

// chainHop is one member of a replication chain, with the client of its
// cluster.
type chainHop struct {
	h      *lvol.Handle
	client *atlascp.Client
}

// chooseReplica picks the chain member a Replication RPC acts on: the last
// member on a local cluster when the secret marks local clusters (and the
// chain's end when none of the members is local, e.g., a volume that only
// ever lived elsewhere), else the chain's end.
func chooseReplica(hops []chainHop, local map[string]bool, flagged bool) chainHop {
	end := hops[len(hops)-1]
	if !flagged {
		return end
	}
	for i := len(hops) - 1; i >= 0; i-- {
		if local[hops[i].h.ClusterID] {
			return hops[i]
		}
	}
	return end
}

// EnableVolumeReplication attaches the volume to the policy named by the
// VolumeReplicationClass. Attaching to the policy the volume already follows
// is success (the backend's own idempotency, P0-2).
//
// The design (§5.1, §10) wants a different-policy attach refused with
// FAILED_PRECONDITION, because a silent re-attach forces a full re-sync. That
// refusal is NOT implemented here: it needs the volume's CURRENTLY attached
// policy id to compare against, and neither the P0-1 status read nor any
// other backend endpoint exposes it today (attach_policy in sbcli's
// replication_policy_controller.py detaches and re-attaches on a policy
// change without refusing). Until the backend adds that field, a
// different-policy attach silently re-syncs, exactly as it does through
// every other existing caller of this same endpoint.
func (cs *Server) EnableVolumeReplication(
	ctx context.Context,
	req *replication.EnableVolumeReplicationRequest,
) (*replication.EnableVolumeReplicationResponse, error) {
	if err := refuseStriped(volumeIDFrom(req), "replication"); err != nil {
		return nil, err
	}
	policyID := req.GetParameters()[replicationPolicyParam]
	// An empty replicationPolicyID is the FAIL-OVER TARGET: the side becoming
	// primary carries no reverse-direction policy yet, because the reverse
	// direction is a fail-back-time concern (design-ramen-integration.md §6.2) --
	// nothing on that side replicates until it becomes primary. csi-addons always
	// calls Enable before Promote for whichever side is becoming Primary, so this
	// Enable is a legitimate no-op there: there is nothing to attach, and
	// Promote/PromoteGroup is what clones the replicated snapshot (and, for a
	// group, reconstitutes it) and does the real work. Rejecting it as a hard
	// "required" error blocked every fail-over whose target class had no policy,
	// both per-volume and group. Mirrors the per-volume ErrNotFound tolerance
	// below (Enable handed a handle that names nothing yet).
	if policyID == "" {
		return &replication.EnableVolumeReplicationResponse{}, nil
	}
	// A group handle drives the whole consistency group as one unit through the
	// group-replication endpoints (design §14.4); a per-volume handle takes the
	// §5 path below unchanged.
	if gh, ok := lvol.ParseGroupHandle(lvol.VolumeHandle(volumeIDFrom(req))); ok {
		// The live group: after a relocate the named group is empty and the
		// re-protection attaches the group serving the data -- when that group
		// is this site's. While it is the peer's (this site is about to be
		// promoted), there is nothing here to attach this site's policy to:
		// see liveGroupOnPeer.
		gh, client, err := resolveGroupTarget(ctx, gh, groupActiveEnd)
		if err != nil {
			return nil, err
		}
		if liveGroupOnPeer(gh, localClusters(), req.GetParameters()[sourceClusterIDParam]) {
			klog.Infof("enable group replication %s: the live group is the peer's; left to the promote", gh.Handle())
			return &replication.EnableVolumeReplicationResponse{}, nil
		}
		if err := client.EnableGroupReplication(ctx, gh, policyID); err != nil {
			return nil, classifyEnableVolumeReplicationError(err)
		}
		return &replication.EnableVolumeReplicationResponse{}, nil
	}
	h, err := csicommon.ParseVolumeHandle(volumeIDFrom(req))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := clusters.ReplicationClient(ctx, h.ClusterID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	h, client, err = resolveToLocalReplica(ctx, h, client)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err := client.EnableVolumeReplication(ctx, h.Handle(), policyID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// This backend's replication is one-way: the destination never
			// carries a persistent, independently provisioned LVol of its
			// own -- the writable clone only comes into existence when
			// PromoteVolume clones the last replicated snapshot. csi-addons
			// always calls Enable before Promote, unconditionally, for
			// whichever side is becoming Primary, so on a first-ever
			// relocate (nothing for resolveToLocalReplica to redirect
			// through either, since no relationship exists until a promote
			// has actually happened) Enable is legitimately handed a handle
			// that names nothing yet. There is nothing to attach a policy
			// to, and nothing wrong either -- PromoteVolume is what actually
			// creates and validates the volume, and is what surfaces a real
			// error if there truly is nothing to clone from.
			return &replication.EnableVolumeReplicationResponse{}, nil
		}
		return nil, classifyEnableVolumeReplicationError(err)
	}
	return &replication.EnableVolumeReplicationResponse{}, nil
}

// DisableVolumeReplication detaches the volume from whatever policy it
// follows. Detaching an already-detached volume is success; a cutover in
// flight (409) is a retryable ABORTED, since Ramen re-drives every reconcile.
func (cs *Server) DisableVolumeReplication(
	ctx context.Context,
	req *replication.DisableVolumeReplicationRequest,
) (*replication.DisableVolumeReplicationResponse, error) {
	if err := refuseStriped(volumeIDFrom(req), "replication"); err != nil {
		return nil, err
	}
	if gh, ok := lvol.ParseGroupHandle(lvol.VolumeHandle(volumeIDFrom(req))); ok {
		// The local group: this site detaches what it holds, never the live
		// group on the other site.
		gh, client, err := resolveGroupTarget(ctx, gh, groupLocalSite)
		if err != nil {
			return nil, err
		}
		if err := client.DisableGroupReplication(ctx, gh); err != nil {
			return nil, classifyDisableVolumeReplicationError(err)
		}
		return &replication.DisableVolumeReplicationResponse{}, nil
	}
	h, err := csicommon.ParseVolumeHandle(volumeIDFrom(req))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := clusters.ReplicationClient(ctx, h.ClusterID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	h, client, known, err := resolveReplica(ctx, h, client)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err := client.DisableVolumeReplication(ctx, h.Handle()); err != nil {
		if ce := classifyDisableVolumeReplicationError(err); !reapedChainMember(known, ce) {
			return nil, ce
		}
	}
	return &replication.DisableVolumeReplicationResponse{}, nil
}

// GetVolumeReplicationInfo returns the volume's replicated-life status,
// resolved to the local replica first for the same reason as every other
// verb: Ramen polls this with the S3-restored, foreign volumeHandle, whose
// own lvol record may already be reaped (see ResyncVolume).
func (cs *Server) GetVolumeReplicationInfo(
	ctx context.Context,
	req *replication.GetVolumeReplicationInfoRequest,
) (*replication.GetVolumeReplicationInfoResponse, error) {
	if err := refuseStriped(volumeIDFrom(req), "replication"); err != nil {
		return nil, err
	}
	if gh, ok := lvol.ParseGroupHandle(lvol.VolumeHandle(volumeIDFrom(req))); ok {
		gh, client, err := resolveGroupTarget(ctx, gh, groupActiveEnd)
		if err != nil {
			return nil, err
		}
		info, err := client.GetGroupReplicationInfo(ctx, gh)
		if err != nil {
			return nil, classifyGetVolumeReplicationInfoError(err)
		}
		return replicationInfoResponse(info), nil
	}
	h, err := csicommon.ParseVolumeHandle(volumeIDFrom(req))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := clusters.ReplicationClient(ctx, h.ClusterID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	// The pairing's status is the ACTIVE END's: the volume that holds the
	// data and replicates. On the primary site that is the local volume; on
	// the secondary site the local member is the demoted or reaped old
	// primary, whose status says nothing about the pipe back to this site.
	hops, _, err := resolveChain(ctx, h, client)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	end := hops[len(hops)-1]
	h, client = end.h, end.client
	info, err := client.GetVolumeReplicationInfo(ctx, h.Handle())
	if err != nil {
		return nil, classifyGetVolumeReplicationInfoError(err)
	}
	return replicationInfoResponse(info), nil
}

// replicationInfoResponse maps the control plane's status of a volume or a
// group onto the csi-addons answer. csi-addons sets the Replicating condition
// from Status (HEALTHY is True, DEGRADED and ERROR are False), and Ramen copies
// that condition onto the VRG as ReplicationHealthy.
func replicationInfoResponse(info atlascp.ReplicationStatus) *replication.GetVolumeReplicationInfoResponse {
	resp := &replication.GetVolumeReplicationInfoResponse{
		Status:        replicationHealth(info.State),
		StatusMessage: "replication state " + info.State,
	}
	if info.LastReplicatedAt != nil {
		resp.LastSyncTime = timestamppb.New(*info.LastReplicatedAt)
	}
	if info.LastCycleSeconds != nil {
		resp.LastSyncDuration = durationpb.New(time.Duration(*info.LastCycleSeconds) * time.Second)
	}
	if info.LastCycleBytes != nil {
		resp.LastSyncBytes = int64(*info.LastCycleBytes)
	}
	return resp
}

// replicationHealth follows sbcli's own verdict (lvol_controller's "healthy"
// is in_sync or replicating). A volume or group with no replication attached
// reports not_replicating. On a primary that is a protection gap, so it is
// DEGRADED rather than UNKNOWN. A state this driver does not know is UNKNOWN.
func replicationHealth(state string) replication.GetVolumeReplicationInfoResponse_Status {
	switch state {
	case "in_sync", "replicating":
		return replication.GetVolumeReplicationInfoResponse_HEALTHY
	case "lagging", "degraded", "not_replicating":
		return replication.GetVolumeReplicationInfoResponse_DEGRADED
	case "error":
		return replication.GetVolumeReplicationInfoResponse_ERROR
	default:
		return replication.GetVolumeReplicationInfoResponse_UNKNOWN
	}
}

// failOverFromLocalCopies fails the group gh, of a cluster on another control
// plane, over onto the first of this site's clusters local that holds a
// complete replicated generation of it. Every cluster is tried in order, and
// the last error is returned when none succeeds: a 409 (no complete generation
// yet) stays retryable.
func failOverFromLocalCopies(ctx context.Context, local []string, gh lvol.GroupHandle) error {
	var lastErr error
	for _, cluster := range local {
		client, err := clusters.ReplicationClient(ctx, cluster)
		if err != nil {
			lastErr = err
			continue
		}
		if lastErr = client.FailoverReplicatedGroup(ctx, cluster, gh); lastErr == nil {
			return nil
		}
		klog.Warningf("fail-over of group %s on cluster %s: %v", gh.Handle(), cluster, lastErr)
	}
	return lastErr
}

// PromoteVolume brings the volume up as primary on this cluster (design
// §5.2). Force=true is the unplanned path: it clones the last fully
// replicated generation and ignores demote state entirely, because its whole
// premise is that the peer may never have been reachable to demote.
// Force=false is the planned path, refused with ABORTED (retryable) while a
// demote is still converging and FAILED_PRECONDITION when no demote was ever
// requested -- the split matters because the vendored csi-addons controller
// auto-escalates ANY FAILED_PRECONDITION from a force=false promote to
// force=true inline, with no wait-and-retry grace period of its own.
func (cs *Server) PromoteVolume(
	ctx context.Context,
	req *replication.PromoteVolumeRequest,
) (*replication.PromoteVolumeResponse, error) {
	if err := refuseStriped(volumeIDFrom(req), "replication"); err != nil {
		return nil, err
	}
	// A group handle promotes the whole consistency group atomically (design
	// §14.4): every member is cloned from the same group generation. The
	// planned/forced split is the backend group failover's own concern, so
	// force is not forwarded here.
	//
	// The named group, unresolved: the control plane's group fail-over resolves
	// the peer itself and tells apart "already promoted there" (a no-op), a
	// fail-back (clone the peer's members home) and a fail-over from the newest
	// replicated generation (sbcli failover_group). Promoting the live group
	// instead would turn a fail-back into a no-op on the group being left.
	if gh, ok := lvol.ParseGroupHandle(lvol.VolumeHandle(volumeIDFrom(req))); ok {
		// A split control plane: the group's cluster is on another site's
		// control plane, which may be cut off. This site's control plane fails
		// the group over from the copies it holds.
		local, err := clusters.FailoverClusters(gh.ClusterID)
		if err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		if len(local) > 0 {
			if err := failOverFromLocalCopies(ctx, local, gh); err != nil {
				return nil, classifyPromoteVolumeError(err)
			}
			return &replication.PromoteVolumeResponse{}, nil
		}
		client, err := clusters.ReplicationClient(ctx, gh.ClusterID)
		if err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		if err := client.PromoteGroup(ctx, gh); err != nil {
			return nil, classifyPromoteVolumeError(err)
		}
		return &replication.PromoteVolumeResponse{}, nil
	}
	h, err := csicommon.ParseVolumeHandle(volumeIDFrom(req))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := clusters.ReplicationClient(ctx, h.ClusterID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	// Promote is addressed to the chain's ACTIVE END, never to the local
	// member: the control plane's failover endpoint takes the volume that
	// currently holds the data (the source of the pairing) and creates the
	// clone on the replication target -- this site. The local member here
	// is the volume being replaced: a demoted old primary, or one the
	// control plane already reaped (2026-10-02: promote on site A hit the
	// reaped 80e3e748 and 404ed while the live primary e3d439ca on B held
	// the data).
	hops, _, err := resolveChain(ctx, h, client)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	end := hops[len(hops)-1]
	h, client = end.h, end.client
	if err := client.PromoteVolume(ctx, h.Handle(), req.GetForce()); err != nil {
		return nil, classifyPromoteVolumeError(err)
	}
	// Deliberately NOT attaching the class's policy to the promoted volume
	// here, even though the new primary comes up unprotected (policy=NONE)
	// until the next VR creation re-runs Enable. Attaching at promote time
	// was tried and confirmed harmful live (2026-09-24, relocate M-02): the
	// attach starts policy-driven replication of the fresh clone immediately,
	// and when the relocate's fail-back then re-points the SAME volume's
	// replication at the original source node, the two chains collide -- the
	// fail-over clone build picked a snapshot from the policy's chain and
	// died on "Failed to create BDev" on the wrong LVS, wedging the whole
	// relocate. Re-protecting the new primary belongs to the planned-cutover
	// (replication_commit) flow, where it can be sequenced strictly after the
	// cutover completes instead of racing the fail-back.
	return &replication.PromoteVolumeResponse{}, nil
}

// DemoteVolume fences the source and confirms the last write replicated
// (P0-3) -- the lossless half of a planned swap. Synchronous and
// non-blocking: it never waits out the backend's own convergence loop.
// While still converging it returns ABORTED (retryable), matching the actual
// upstream reconciler's requeue-until-ready behavior for a Secondary
// transition that has not yet settled, rather than holding the RPC open.
func (cs *Server) DemoteVolume(
	ctx context.Context,
	req *replication.DemoteVolumeRequest,
) (*replication.DemoteVolumeResponse, error) {
	if err := refuseStriped(volumeIDFrom(req), "replication"); err != nil {
		return nil, err
	}
	if gh, ok := lvol.ParseGroupHandle(lvol.VolumeHandle(volumeIDFrom(req))); ok {
		// The local group: a relocate back demotes the group this site serves,
		// which after the first move is the peer of the group the VGR names.
		gh, client, err := resolveGroupTarget(ctx, gh, groupLocalSite)
		if err != nil {
			return nil, err
		}
		done, err := client.DemoteGroup(ctx, gh)
		if err != nil {
			return nil, classifyDemoteVolumeError(err)
		}
		if !done {
			return nil, status.Error(codes.Aborted, "group demote is still converging")
		}
		return &replication.DemoteVolumeResponse{}, nil
	}
	h, err := csicommon.ParseVolumeHandle(volumeIDFrom(req))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := clusters.ReplicationClient(ctx, h.ClusterID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	h, client, known, err := resolveReplica(ctx, h, client)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	done, err := client.DemoteVolume(ctx, h.Handle())
	if err != nil {
		ce := classifyDemoteVolumeError(err)
		if !reapedChainMember(known, ce) {
			return nil, ce
		}
		done = true
	}
	if !done {
		return nil, status.Error(codes.Aborted, "demote is still converging")
	}
	return &replication.DemoteVolumeResponse{}, nil
}

// ResyncVolume reconciles a diverged copy back onto the current primary's
// history. It configures the reverse direction only and reports readiness
// off the ordinary lag read -- it never cuts over, matching the design's own
// "it never merges" (§5.2): cutover is PromoteVolume's job, on a separate,
// later call.
//
// The resolveToLocalReplica step is what keeps a relocate's round trip alive:
// the Secondary side's VR carries the ORIGINAL source's volumeHandle
// (S3-restored verbatim), and by the second hop that source lvol record has
// been reaped by lvol_monitor's post-failover hold -- confirmed live
// 2026-09-24, when resync (then the only verb without the resolution) 404ed
// against the dead handle on every reconcile and stalled the relocate back.
func (cs *Server) ResyncVolume(
	ctx context.Context,
	req *replication.ResyncVolumeRequest,
) (*replication.ResyncVolumeResponse, error) {
	if err := refuseStriped(volumeIDFrom(req), "replication"); err != nil {
		return nil, err
	}
	if named, ok := lvol.ParseGroupHandle(lvol.VolumeHandle(volumeIDFrom(req))); ok {
		gh, client, err := resolveGroupTarget(ctx, named, groupActiveEnd)
		if err != nil {
			return nil, err
		}
		// The cluster to fail back TO is the one opposite the live group, not
		// the class parameter as given: see groupFailbackCluster (#34).
		source := groupFailbackCluster(named, gh, req.GetParameters()[sourceClusterIDParam])
		if err := client.ResyncGroup(ctx, gh, source); err != nil {
			return nil, classifyResyncVolumeError(err)
		}
		info, err := client.GetGroupReplicationInfo(ctx, gh)
		if err != nil {
			return nil, classifyGetVolumeReplicationInfoError(err)
		}
		ready := info.LagSeconds == nil || info.LagBudgetSeconds == nil || *info.LagSeconds <= *info.LagBudgetSeconds
		return &replication.ResyncVolumeResponse{Ready: ready}, nil
	}
	h, err := csicommon.ParseVolumeHandle(volumeIDFrom(req))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client, err := clusters.ReplicationClient(ctx, h.ClusterID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	// Resync is addressed to the chain's ACTIVE END with this site as the
	// cluster to fail back to: sbcli's replication_failback takes the volume
	// that holds the data (the failed-over clone) and re-aims its replication
	// at the recovered site's node, shipping only the delta. The local member
	// is the demoted or reaped old primary; re-aiming IT configured nothing
	// for the live clone (2026-10-02, Gitea after the unplanned fail-over:
	// the clones on A had no replication, lastGroupSyncTime stayed empty).
	hops, _, err := resolveChain(ctx, h, client)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	end, sourceClusterID := activeEndFallback(hops, req.GetParameters()[sourceClusterIDParam])
	h, client = end.h, end.client
	if err := client.ResyncVolume(ctx, h.Handle(), sourceClusterID); err != nil {
		return nil, classifyResyncVolumeError(err)
	}
	info, err := client.GetVolumeReplicationInfo(ctx, h.Handle())
	if err != nil {
		return nil, classifyGetVolumeReplicationInfoError(err)
	}
	ready := info.LagSeconds == nil || info.LagBudgetSeconds == nil || *info.LagSeconds <= *info.LagBudgetSeconds
	return &replication.ResyncVolumeResponse{Ready: ready}, nil
}
