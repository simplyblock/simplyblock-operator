// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package controlplane is the CSI driver's client for the simplyblock
// control-plane v2 REST API: the HTTP transport, the request paths, and the
// response types every caller works in. It is a leaf, and knows nothing about
// CSI, Kubernetes, or the node's fabric.
//
// This file holds the transport and the endpoints. cluster.go holds the
// cluster-scoped client callers actually hold.
package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/simplyblock/atlas/errs/deferrers"
	"github.com/simplyblock/atlas/nqn"
	"k8s.io/klog"
)

// errors deserve special care
var (
	ErrVolumeNotFound = errors.New("volume not found")
	// ErrVolumeHeldByMove is a connect the control plane refused with a 409
	// because a consistency-group subsystem move holds the volume's subsystem.
	// Transient: the move's suspend window is bounded. A caller retries it and
	// never attaches from anything older, because the subsystem the volume is
	// in is about to change.
	ErrVolumeHeldByMove = errors.New("volume held by a consistency-group subsystem move")
	ErrVolumeExists     = errors.New("volume already exists")
	ErrSnapshotNotFound = errors.New("snapshot not found")
	ErrSnapshotExists   = errors.New("snapshot already exists")
	// ErrSiteConflict is a create on a stretched cluster pinned to a node of
	// another site than the one it names.
	ErrSiteConflict = errors.New("the volume's host is on another site")

	// ErrClusterNotFound means the clusterID referenced by a request is no longer
	// present in the driver's secret configuration, i.e., the cluster has been
	// removed from management. Any volume/snapshot on such a cluster is
	// unmanageable and, from the CSI perspective, effectively gone. Callers should
	// treat delete operations for these as idempotently successful rather than
	// retrying forever.
	ErrClusterNotFound = errors.New("cluster not found in secret configuration")

	// internal errors
	ErrVolumeUnpublished = errors.New("volume not published")
)

// HTTPError implements error
type HTTPError struct {
	Method     string
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %d: %s", e.Method, e.StatusCode, e.Message)
}

// isHTTPStatus reports whether err is an HTTPError
// with the given status code.
func isHTTPStatus(err error, code int) bool {
	var e *HTTPError
	return errors.As(err, &e) && e.StatusCode == code
}

// ClusterAPI is the interface through which the CSI driver manages volumes,
// snapshots, and storage pools on a simplyblock cluster.
//
// Concurrency: CreateVolume is safe for concurrent calls. Publish/Unpublish/Delete
// for different volumes are safe concurrently. For the same volume they must be
// serialized by the caller.
//
// Idempotency: implementations must tolerate duplicate CSI requests (e.g., double
// publish) as required by the CSI spec.
type ClusterAPI interface {
	// Identity
	Info() string
	ClusterID() string
	PoolID() string

	// Storage pools
	ListStoragePools(ctx context.Context) ([]StoragePool, error)
	GetPoolUUIDByName(ctx context.Context, poolName string) (string, error)
	GetMasterLvols(ctx context.Context, poolUUID string) ([]MasterLvol, error)

	// Volumes
	CreateVolume(ctx context.Context, params *CreateLVolData) (string, error)
	GetVolumeSize(ctx context.Context, lvolID string) (string, error)
	ListVolumes(ctx context.Context) ([]*LvolResp, error)
	ResizeVolume(ctx context.Context, lvolID string, newSize int64) error
	DeleteVolume(ctx context.Context, lvolID string) error
	PublishVolume(ctx context.Context, lvolID string) error
	UnpublishVolume(ctx context.Context, lvolID string) error
	VolumeInfo(ctx context.Context, lvolID string, hostNQN string) (map[string]string, error)
	GetRelationship(ctx context.Context, lvolID string) (*ReplicationRelationship, error)
	CloneVolume(ctx context.Context, lvolID, cloneName, newSize, pvcName string) (string, error)

	// Snapshots
	CreateSnapshot(ctx context.Context, lvolID, snapshotName string) (string, error)
	ListSnapshots(ctx context.Context) ([]*SnapshotResp, error)
	DeleteSnapshot(ctx context.Context, snapshotID string) error
	CloneSnapshot(ctx context.Context, snapshotID, cloneName, newSize, pvcName, consistencyGroup string) (string, error)
}

// StoragePool represents a simplyblock storage pool returned by the cluster API.
type StoragePool struct {
	Name string `json:"name"`
	UUID string `json:"id"`

	// DHCHAP reports that the pool's subsystems authenticate their hosts with
	// DH-HMAC-CHAP, under one key pair the pool shares.
	DHCHAP bool `json:"dhchap,omitempty"`
	// DHCHAPKeys is where that key pair stands, null for a pool without DHCHAP
	// and from a control plane that does not rotate keys. Read it through Keys.
	DHCHAPKeys *PoolDHCHAPKeys `json:"dhchap_keys,omitempty"`
}

// PoolDHCHAPKeys is where a DHCHAP pool's shared key pair stands. Generation
// counts the rotations of the pair, and RotationPending holds while a rotation
// has not yet reached every storage node. The control plane also reports when
// the pair last rotated and its rotation interval; the node needs neither.
type PoolDHCHAPKeys struct {
	Generation      int64 `json:"generation"`
	RotationPending bool  `json:"rotation_pending"`
}

// Keys is the pool's key state, nil for a pool that has none to follow.
func (p StoragePool) Keys() *PoolDHCHAPKeys {
	return p.DHCHAPKeys
}

type LvolConnectResp struct {
	Nqn            string `json:"nqn"`
	ReconnectDelay int    `json:"reconnect-delay"`
	NrIoQueues     int    `json:"nr-io-queues"`
	CtrlLossTmo    int    `json:"ctrl-loss-tmo"`
	Port           int    `json:"port"`
	TargetType     string `json:"transport"`
	IP             string `json:"ip"`
	Connect        string `json:"connect"`
	NSID           int    `json:"ns-id"`
	HostIface      string `json:"host-iface,omitempty"`
	// TargetLvolID is the clone UUID on the target cluster, set only when the
	// volume has been failed over. The CSI driver uses it for device lookup
	// instead of the original source lvol UUID.
	TargetLvolID string `json:"target-lvol-id,omitempty"`
	// KeepAliveTmo, FastIOFailTmo and TwoNode: on a two-node arbitrated
	// cluster (TwoNode) the host must connect with the control plane's
	// keep-alive, fast_io_fail and ctrl-loss values, or a frozen node's path is
	// detected late and a fenced path dropped (sbcli
	// docs/design/two-node-arbitration.md §9.1). Every other cluster keeps the
	// driver's own connect settings, except that a keep-alive shorter than a
	// regular cluster's (a multi-attach cluster's 3 s) is passed on as well.
	KeepAliveTmo  int  `json:"keep-alive-tmo,omitempty"`
	FastIOFailTmo int  `json:"fast-io-fail-tmo,omitempty"`
	TwoNode       bool `json:"two-node,omitempty"`
}

type connectionInfo struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// ReplicationRelationship is the response from the cluster-level relationship
// endpoint (/replication/relationships/{lvol_id}). It survives source volume
// deletion and lets the CSI driver redirect to the active volume on the target
// cluster when the source has been removed by replication-commit --delete-source.
type ReplicationRelationship struct {
	ReplicationID   string `json:"replication_id"`
	SourceLvolID    string `json:"source_lvol_id"`
	TargetLvolID    string `json:"target_lvol_id"`
	SourceClusterID string `json:"source_cluster_id"`
	TargetClusterID string `json:"target_cluster_id"`
	TargetPoolID    string `json:"target_pool_id"`
	Mode            string `json:"mode"`
	State           string `json:"state"`
	Active          string `json:"active"`
	ActiveLvolID    string `json:"active_lvol_id"`
}

// LvolResp is the v2 VolumeDTO returned by the simplyblock API
type LvolResp struct {
	Name     string `json:"name"`
	UUID     string `json:"id"`
	LvolSize int64  `json:"size"`
	Status   string `json:"status"`
}

// Connection holds the shared HTTP transport to a webappapi service.
// One Connection serves multiple clusters that share the same endpoint.
type Connection struct {
	Endpoint string
	HTTP     *http.Client
}

// APIClient is cluster-scoped: it carries the credentials for one cluster
// and borrows a Connection to reach the webappapi service.
// It is immutable after construction, and pool scoping is handled by the caller.
type APIClient struct {
	ClusterID  string
	Credential string // cluster_secret for v1, or SA JWT / cluster_secret for v2 Bearer auth
	conn       *Connection
}

// ClusterStatus is a partial view of the GET /clusters/{id}/ response in v2.
type ClusterStatus struct {
	Status string `json:"status"`
}

// SnapshotResp is the response of GET /snapshots/. Field tags match the v2 SnapshotDTO
type SnapshotResp struct {
	Name      string `json:"name"`
	UUID      string `json:"id"`
	Size      int64  `json:"size"`
	LvolURL   string `json:"lvol"` // URL path to source volume (may be empty in list responses)
	CreatedAt string `json:"created_at"`
	PoolID    string `json:"-"` // populated after fetch, not from JSON
	ClusterID string `json:"-"` // populated after fetch, not from JSON
}

// CreateVolResp is the response for volume create (legacy, kept for compat)
type CreateVolResp struct {
	LVols []string `json:"lvols"`
}

// ResizeVolReq is the request body for v2 volume resize
type ResizeVolReq struct {
	Size int64 `json:"size"`
}

// Error represents SBCLI's common error response
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// MasterLvol is the response of /storage-pools/{pool_uuid}/master-lvols
type MasterLvol struct {
	ID            string `json:"Id"`
	Name          string `json:"Name"`
	Size          string `json:"Size"`
	Hostname      string `json:"Hostname"`
	Status        string `json:"Status"`
	Namespaces    int    `json:"Namespaces"`
	MaxNamespaces int    `json:"MaxNamespaces"`
}

func (client APIClient) info() string {
	return client.ClusterID
}

// --- v2 URL path helpers ---

func (client APIClient) v2pools() string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/", client.ClusterID)
}

func (client APIClient) v2volumes(poolID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/volumes/", client.ClusterID, poolID)
}

func (client APIClient) v2volume(poolID, volumeID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/volumes/%s/", client.ClusterID, poolID, volumeID)
}

func (client APIClient) v2snapshots(poolID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/snapshots/", client.ClusterID, poolID)
}

func (client APIClient) v2snapshot(poolID, snapshotID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/snapshots/%s/", client.ClusterID, poolID, snapshotID)
}

func (client APIClient) v2volumeClone(poolID, volumeID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/volumes/%s/clone", client.ClusterID, poolID, volumeID)
}

func (client APIClient) v2volumeConnect(poolID, volumeID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/volumes/%s/connect", client.ClusterID, poolID, volumeID)
}

func (client APIClient) v2volumeSnapshots(poolID, volumeID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/volumes/%s/snapshots", client.ClusterID, poolID, volumeID)
}

func (client APIClient) v2poolMasterLvols(poolID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-pools/%s/master-lvols", client.ClusterID, poolID)
}

func (client APIClient) v2cluster() string {
	return fmt.Sprintf("api/v2/clusters/%s/", client.ClusterID)
}

func (client APIClient) v2storageNode(nodeID string) string {
	return fmt.Sprintf("api/v2/clusters/%s/storage-nodes/%s/", client.ClusterID, nodeID)
}

// --- API methods ---

// listStoragePools returns all available storage pools
func (client APIClient) listStoragePools(ctx context.Context) ([]StoragePool, error) {
	raw, err := client.do(ctx, http.MethodGet, client.v2pools(), nil)
	if err != nil {
		return nil, err
	}
	var result []StoragePool
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal pools response: %w", err)
	}
	return result, nil
}

// createVolume creates a logical volume and returns its UUID
func (client APIClient) createVolume(ctx context.Context, poolID string, params *CreateLVolData) (string, error) {
	raw, err := client.do(ctx, http.MethodPost, client.v2volumes(poolID), params)
	if err != nil {
		if isHTTPStatus(err, http.StatusConflict) {
			// A name that exists is a plain detail; a host on another site is a
			// detail naming that site.
			var e *HTTPError
			_ = errors.As(err, &e)
			var conflict struct {
				NodeSite string `json:"node_site"`
			}
			if json.Unmarshal([]byte(e.Message), &conflict) == nil && conflict.NodeSite != "" {
				return "", fmt.Errorf("%w: %s", ErrSiteConflict, e.Message)
			}
			err = ErrVolumeExists
		}
		return "", err
	}
	var lvolID string
	if err := json.Unmarshal(raw, &lvolID); err != nil {
		return "", fmt.Errorf("unexpected response for createVolume: %w", err)
	}
	return lvolID, nil
}

// getVolumeByUUID fetches a single volume by its UUID
func (client APIClient) getVolumeByUUID(ctx context.Context, poolID, lvolID string) (*LvolResp, error) {
	raw, err := client.do(ctx, http.MethodGet, client.v2volume(poolID, lvolID), nil)
	if err != nil {
		return nil, err
	}
	var result LvolResp
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal volume response: %w", err)
	}
	return &result, nil
}

// listVolumes returns all volumes in the pool
func (client APIClient) listVolumes(ctx context.Context, poolID string) ([]*LvolResp, error) {
	raw, err := client.do(ctx, http.MethodGet, client.v2volumes(poolID), nil)
	if err != nil {
		return nil, err
	}
	var results []*LvolResp
	if err := json.Unmarshal(raw, &results); err != nil {
		return nil, fmt.Errorf("failed to unmarshal volumes response: %w", err)
	}
	return results, nil
}

// getVolumeInfo returns the NVMe connection info for a volume
func (client APIClient) getVolumeInfo(ctx context.Context, poolID, lvolID, hostNQN string) (map[string]string, error) {
	result, err := client.getLvolConnections(ctx, poolID, lvolID, hostNQN)
	if err != nil {
		return nil, err
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("empty connect response for volume %s", lvolID)
	}

	var connections []connectionInfo
	for _, r := range result {
		connections = append(connections, connectionInfo{IP: r.IP, Port: r.Port})
	}
	var model string
	if subsystem, ok := nqn.Parse(result[0].Nqn); ok {
		model = subsystem.LvolID
	}
	connectionsData, err := json.Marshal(connections)
	if err != nil {
		return nil, err
	}

	info := map[string]string{
		"name":           lvolID,
		"uuid":           lvolID,
		"nqn":            result[0].Nqn,
		"reconnectDelay": strconv.Itoa(result[0].ReconnectDelay),
		"nrIoQueues":     strconv.Itoa(result[0].NrIoQueues),
		"ctrlLossTmo":    strconv.Itoa(result[0].CtrlLossTmo),
		"model":          model,
		"targetType":     result[0].TargetType,
		"connections":    string(connectionsData),
		"nsId":           strconv.Itoa(result[0].NSID),
		"hostIface":      result[0].HostIface,
	}
	// For failed-over volumes the backend sets TargetLvolID to the clone UUID.
	// Store it separately so the initiator uses it for device lookup without
	// affecting the backend API calls that still use the original lvolID.
	if result[0].TargetLvolID != "" {
		info["targetLvolID"] = result[0].TargetLvolID
	}
	return info, nil
}

// deleteVolume deletes a volume by UUID
func (client APIClient) deleteVolume(ctx context.Context, poolID, lvolID string) error {
	_, err := client.do(ctx, http.MethodDelete, client.v2volume(poolID, lvolID), nil)
	if err != nil && isHTTPStatus(err, http.StatusNotFound) {
		err = ErrVolumeNotFound
	}
	return err
}

// getPoolUUIDByName resolves a pool name to its UUID
func (client APIClient) getPoolUUIDByName(ctx context.Context, poolName string) (string, error) {
	pools, err := client.listStoragePools(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range pools {
		if p.Name == poolName {
			return p.UUID, nil
		}
	}
	return "", fmt.Errorf("pool %q not found", poolName)
}

// getMasterLvols returns master lvols for a pool
func (client APIClient) getMasterLvols(ctx context.Context, poolUUID string) ([]MasterLvol, error) {
	path := client.v2poolMasterLvols(poolUUID)
	raw, err := client.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return []MasterLvol{}, nil
	}
	var result []MasterLvol
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal master lvols response: %w", err)
	}
	if result == nil {
		return []MasterLvol{}, nil
	}
	return result, nil
}

// resizeVolume resizes a volume
func (client APIClient) resizeVolume(ctx context.Context, poolID, lvolID string, size int64) error {
	_, err := client.do(ctx, http.MethodPut, client.v2volume(poolID, lvolID), &ResizeVolReq{Size: size})
	return err
}

// publishVolume checks that a volume exists and is reachable.
func (client APIClient) publishVolume(ctx context.Context, poolID, lvolID string) error {
	_, err := client.do(ctx, http.MethodGet, client.v2volume(poolID, lvolID), nil)
	return err
}

// unpublishVolume checks that a volume is gone (404 → ErrVolumeUnpublished).
func (client APIClient) unpublishVolume(ctx context.Context, poolID, lvolID string) error {
	_, err := client.do(ctx, http.MethodGet, client.v2volume(poolID, lvolID), nil)
	if err != nil && isHTTPStatus(err, http.StatusNotFound) {
		return ErrVolumeUnpublished
	}
	return err
}

// cloneVolume clones a volume by UUID, returning the new volume's UUID
func (client APIClient) cloneVolume(
	ctx context.Context,
	poolID, lvolID, cloneName, newSize, pvcName string,
) (string, error) {
	q := url.Values{"clone_name": {cloneName}}
	if newSize != "" {
		q.Set("new_size", newSize)
	}
	if pvcName != "" {
		q.Set("pvc_name", pvcName)
	}

	klog.V(5).Infof("cloneVolume size: %s", newSize)

	raw, err := client.do(ctx, http.MethodPost, client.v2volumeClone(poolID, lvolID)+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	var lvID string
	if err := json.Unmarshal(raw, &lvID); err != nil {
		return "", fmt.Errorf("unexpected response for cloneVolume: %w", err)
	}
	return lvID, nil
}

// cloneSnapshot creates a new volume from a snapshot, returning the new volume's UUID
func (client APIClient) cloneSnapshot(
	ctx context.Context,
	poolID, snapshotID, cloneName, newSize, pvcName, consistencyGroup string,
) (string, error) {
	params := struct {
		Name       string `json:"name"`
		SnapshotID string `json:"snapshot_id"`
		Size       string `json:"size,omitempty"`
		PVCName    string `json:"pvc_name,omitempty"`
		// The restore PVC's consistency-group label: the clones form a NEW
		// group at provisioning when it is set (design §7.2).
		ConsistencyGroup string `json:"consistency_group,omitempty"`
	}{
		Name:             cloneName,
		SnapshotID:       snapshotID,
		Size:             newSize,
		PVCName:          pvcName,
		ConsistencyGroup: consistencyGroup,
	}

	klog.V(5).Infof("cloneSnapshot size: %s", newSize)

	raw, err := client.do(ctx, http.MethodPost, client.v2volumes(poolID), &params)
	if err != nil {
		return "", err
	}
	var lvolID string
	if err := json.Unmarshal(raw, &lvolID); err != nil {
		return "", fmt.Errorf("unexpected response for cloneSnapshot: %w", err)
	}
	return lvolID, nil
}

// listSnapshots returns all snapshots in the pool
func (client APIClient) listSnapshots(ctx context.Context, poolID string) ([]*SnapshotResp, error) {
	raw, err := client.do(ctx, http.MethodGet, client.v2snapshots(poolID), nil)
	if err != nil {
		return nil, err
	}
	var results []*SnapshotResp
	if err := json.Unmarshal(raw, &results); err != nil {
		return nil, fmt.Errorf("failed to unmarshal snapshots response: %w", err)
	}
	return results, nil
}

// listAllSnapshots iterates every pool in the cluster and collects all snapshots.
// Used when no pool is set (e.g., ListSnapshots CSI RPC).
func (client APIClient) listAllSnapshots(ctx context.Context) ([]*SnapshotResp, error) {
	pools, err := client.listStoragePools(ctx)
	if err != nil {
		return nil, err
	}
	var all []*SnapshotResp
	for _, pool := range pools {
		snaps, err := client.listSnapshots(ctx, pool.UUID)
		if err != nil {
			return nil, err
		}
		for _, s := range snaps {
			s.PoolID = pool.UUID
			s.ClusterID = client.ClusterID
		}
		all = append(all, snaps...)
	}
	return all, nil
}

// snapshot creates a snapshot of a volume and returns the snapshot UUID
func (client APIClient) snapshot(ctx context.Context, poolID, lvolID, snapShotName string) (string, error) {
	params := struct {
		Name string `json:"name"`
	}{Name: snapShotName}

	path := client.v2volumeSnapshots(poolID, lvolID)
	raw, err := client.do(ctx, http.MethodPost, path, &params)
	if err != nil {
		if isHTTPStatus(err, http.StatusConflict) {
			err = ErrSnapshotExists
		}
		return "", err
	}
	var snapshotID string
	if err := json.Unmarshal(raw, &snapshotID); err != nil {
		return "", fmt.Errorf("unexpected response for snapshot: %w", err)
	}
	return snapshotID, nil
}

// deleteSnapshot deletes a snapshot.
// If poolID is empty (legacy 2-part snapshot IDs), it scans all pools.
func (client APIClient) deleteSnapshot(ctx context.Context, poolID, snapshotID string) error {
	if poolID == "" {
		return client.deleteSnapshotScanPools(ctx, snapshotID)
	}
	_, err := client.do(ctx, http.MethodDelete, client.v2snapshot(poolID, snapshotID), nil)
	if err != nil && isHTTPStatus(err, http.StatusNotFound) {
		err = ErrSnapshotNotFound
	}
	return err
}

// deleteSnapshotScanPools finds a snapshot across all pools and deletes it.
// Used for backward compat with legacy 2-part CSI snapshot IDs that have no pool info.
func (client APIClient) deleteSnapshotScanPools(ctx context.Context, snapshotID string) error {
	pools, err := client.listStoragePools(ctx)
	if err != nil {
		return fmt.Errorf("failed to list pools while deleting snapshot %s: %w", snapshotID, err)
	}
	for _, pool := range pools {
		_, err := client.do(ctx, http.MethodDelete, client.v2snapshot(pool.UUID, snapshotID), nil)
		if err == nil {
			return nil
		}
		if !isHTTPStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return ErrSnapshotNotFound
}

// findPoolForVolume scans all storage pools to find which one contains the given
// volume UUID, and returns that pool's UUID. A volume no pool holds is
// reported as ErrVolumeNotFound, so callers can tell "not in this cluster"
// from a control plane that failed to answer.
func (client APIClient) findPoolForVolume(ctx context.Context, lvolID string) (string, error) {
	pools, err := client.listStoragePools(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list pools for volume %s: %w", lvolID, err)
	}
	for _, pool := range pools {
		_, err := client.getVolumeByUUID(ctx, pool.UUID, lvolID)
		if err == nil {
			return pool.UUID, nil
		}
		if !isHTTPStatus(err, http.StatusNotFound) {
			return "", fmt.Errorf("unexpected error searching for volume %s in pool %s: %w", lvolID, pool.UUID, err)
		}
	}
	return "", fmt.Errorf("volume %s not found in any pool: %w", lvolID, ErrVolumeNotFound)
}

// getLvolConnections returns the raw NVMe-oF connection list for a volume.
func (client APIClient) getLvolConnections(
	ctx context.Context,
	poolID, lvolID, hostNQN string,
) ([]*LvolConnectResp, error) {
	path := client.v2volumeConnect(poolID, lvolID)
	if hostNQN != "" {
		path += "?" + url.Values{"host_nqn": {hostNQN}}.Encode()
	}
	raw, err := client.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %s", ErrVolumeNotFound, httpErr.Message)
		}
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict {
			return nil, fmt.Errorf("%w: %s", ErrVolumeHeldByMove, httpErr.Message)
		}
		return nil, err
	}
	var result []*LvolConnectResp
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal connections response: %w", err)
	}
	return result, nil
}

// getReplicationRelationship fetches the replication relationship for a volume
// by its UUID. This endpoint survives source volume deletion, making it usable
// for redirect lookups after replication-commit --delete-source.
func (client APIClient) getReplicationRelationship(
	ctx context.Context, lvolID string,
) (*ReplicationRelationship, error) {
	path := fmt.Sprintf("api/v2/clusters/%s/replication/relationships/%s", client.ClusterID, lvolID)
	raw, err := client.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var rel ReplicationRelationship
	if err := json.Unmarshal(raw, &rel); err != nil {
		return nil, fmt.Errorf("failed to unmarshal relationship response: %w", err)
	}
	return &rel, nil
}

// getStorageNodeStatus returns the status string for a storage node by UUID.
func (client APIClient) getStorageNodeStatus(ctx context.Context, nodeID string) (string, error) {
	raw, err := client.do(ctx, http.MethodGet, client.v2storageNode(nodeID), nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("failed to unmarshal node status response: %w", err)
	}
	return resp.Status, nil
}

// do executes an HTTP request against the simplyblock API and returns the raw
// JSON response body. Callers unmarshal directly into their typed structs.
//
// Response handling:
//   - 204 No Content → (nil, nil)
//   - 201 Created    → UUID extracted from Location header, encoded as a JSON string
//   - 2xx            → raw JSON body
//   - 4xx/5xx        → error with extracted message
func (client APIClient) do(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	rawPath, rawQuery, _ := strings.Cut(path, "?")
	rawPath = strings.TrimLeft(rawPath, "/")

	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		bodyReader = bytes.NewReader(data)
	}

	requestURL, err := url.JoinPath(client.conn.Endpoint, rawPath)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if rawQuery != "" {
		requestURL += "?" + rawQuery
	}
	klog.Infof("Calling Simplyblock API v2: %s %s", method, requestURL)

	req, err := http.NewRequestWithContext(ctx, method, requestURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}

	req.Header.Set("Authorization", client.authorizationHeader(rawPath))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.conn.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	defer deferrers.Close(resp.Body)

	// 204 No Content: success, no body
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}

	// 201 Created: return the UUID extracted from the Location header, encoded as a JSON string
	if resp.StatusCode == http.StatusCreated {
		location := resp.Header.Get("Location")
		if location == "" {
			return nil, fmt.Errorf("%s: 201 response missing Location header", method)
		}
		encoded, _ := json.Marshal(locationToUUID(location))
		return json.RawMessage(encoded), nil
	}

	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, fmt.Errorf("%s: failed to read response body: %w", method, readErr)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		msg := extractErrorMessage(raw)
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, &HTTPError{Method: method, StatusCode: resp.StatusCode, Message: msg}
	}

	return json.RawMessage(raw), nil
}

func (client APIClient) authorizationHeader(path string) string {
	if strings.HasPrefix(path, "api/v2/") {
		return "Bearer " + client.Credential
	}
	return client.ClusterID + " " + client.Credential
}

// locationToUUID extracts the last path segment from a Location header value.
// e.g., `/clusters/x/storage-pools/y/volumes/<uuid>/` yields the `<uuid>`
func locationToUUID(location string) string {
	trimmed := strings.TrimRight(location, "/")
	idx := strings.LastIndex(trimmed, "/")
	if idx < 0 {
		return trimmed
	}
	return trimmed[idx+1:]
}

// extractErrorMessage pulls a human-readable message from a FastAPI error response body.
func extractErrorMessage(body []byte) string {
	var resp struct {
		Detail any    `json:"detail"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return string(body)
	}
	if resp.Detail != nil {
		switch v := resp.Detail.(type) {
		case string:
			return v
		default:
			b, _ := json.Marshal(v)
			return string(b)
		}
	}
	if resp.Error != "" {
		return resp.Error
	}
	return string(body)
}
