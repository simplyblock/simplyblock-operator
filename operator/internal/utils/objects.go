// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"

	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

type ClusterGetResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type NodeStatusResponse struct {
	UUID   string `json:"id"`
	Status string `json:"status"`
	IP     string `json:"mgmt_ip"`
	// Site is the node's sync-replication site, empty off a sync cluster.
	Site string `json:"site"`
	// FailureDomain is the node's failure-domain index. Nil, like a negative
	// value, is a node in no failure domain: a control plane that does not
	// report the field leaves it unset.
	FailureDomain *int `json:"failure_domain,omitempty"`
	// SpdkImage and SpdkProxyImage are the images the control plane starts the
	// node with, empty from a control plane that does not report them.
	SpdkImage      string `json:"spdk_image"`
	SpdkProxyImage string `json:"spdk_proxy_image"`
}

type Lvol struct {
	UUID        string `json:"id"`
	Name        string `json:"name"`
	DoReplicate bool   `json:"do_replicate"`
	NQN         string `json:"nqn"`
	Status      string `json:"status"`

	RepInfo *ReplicationInfo `json:"rep_info,omitempty"`
}

type ReplicationInfo struct {
	LastSnapshotUUID        string    `json:"last_snapshot_id,omitempty"`
	LastReplicationTime     *FlexTime `json:"last_replication_time,omitempty"`
	LastReplicationDuration string    `json:"last_replication_duration,omitempty"`
	ReplicatedCount         int64     `json:"replicated_count,omitempty"`
}

type SnapshotTask struct {
	UUID         string `json:"id"`
	Status       string `json:"status"`
	FunctionName string `json:"function_name"`
	CreatedDT    string `json:"create_dt,omitempty"`
}

type lvolActiveSidesResponse struct {
	Source bool `json:"from_source"`
}

var ErrLvolNotFound = errors.New("lvol not found")

// ErrClusterNotFound is returned by cluster-lookup helpers when no
// StorageCluster with the given name exists in the requested namespace.
var ErrClusterNotFound = errors.New("storage cluster not found")

// ErrClusterUUIDNotReady is returned by cluster-lookup helpers when a
// matching StorageCluster exists but its Status.UUID has not been populated yet.
var ErrClusterUUIDNotReady = errors.New("storage cluster UUID not yet populated")

// ErrAggregateCluster is returned by cluster-lookup helpers when the named
// StorageCluster is a supercluster. A supercluster has no backend cluster: its
// status.uuid is an identifier the control plane does not know, so a caller
// that needs a backend cluster has to resolve one of the members instead.
var ErrAggregateCluster = errors.New("storage cluster is a supercluster, which has no backend cluster")

func ResolvePoolUUID(
	ctx context.Context,
	c client.Client,
	namespace string,
	clusterName string,
	poolName string,
) (string, error) {

	var pools simplyblockv1alpha2.StoragePoolList
	if err := c.List(ctx, &pools, client.InNamespace(namespace)); err != nil {
		return "", err
	}

	for _, p := range pools.Items {
		if p.Spec.ClusterRef == clusterName &&
			p.Name == poolName &&
			p.Status.UUID != "" {
			return p.Status.UUID, nil
		}
	}

	return "", fmt.Errorf("pool %q not found or UUID not ready", poolName)
}

func ResolveClusterUUID(
	ctx context.Context,
	c client.Client,
	namespace string,
	clusterName string,
) (string, error) {

	// A cluster on a different physical Kubernetes cluster has no local
	// StorageCluster object to match by name -- the object only exists on
	// that other cluster's own API server. The backend control plane is
	// shared across clusters and addresses cluster pairs by this same UUID,
	// so a raw UUID is passed through unresolved rather than requiring a
	// local name match that can never succeed for a genuinely remote target.
	if IsUUID(clusterName) {
		return clusterName, nil
	}

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := c.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return "", err
	}

	for _, cluster := range clusters.Items {
		if cluster.Name != clusterName {
			continue
		}
		if cluster.Spec.Supercluster != nil {
			return "", fmt.Errorf("%w: cluster %q in namespace %q", ErrAggregateCluster, clusterName, namespace)
		}
		if cluster.Status.UUID == "" {
			return "", fmt.Errorf("%w: cluster %q in namespace %q", ErrClusterUUIDNotReady, clusterName, namespace)
		}
		return cluster.Status.UUID, nil
	}

	return "", fmt.Errorf("%w: cluster %q in namespace %q", ErrClusterNotFound, clusterName, namespace)
}

func ResolveClusterIdentifier(ctx context.Context, k8sClient client.Client, namespace, cluster string) (string, error) {
	if IsUUID(cluster) {
		// When the caller supplies a raw UUID, validate that a StorageCluster
		// with that UUID actually exists in the requested namespace. Without
		// this check a caller in namespace A could supply the UUID of a cluster
		// in namespace B and bypass namespace isolation entirely.
		var list simplyblockv1alpha2.StorageClusterList
		if err := k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
			return "", fmt.Errorf("failed to validate cluster UUID %q in namespace %q: %w", cluster, namespace, err)
		}
		for i := range list.Items {
			if list.Items[i].Status.UUID != cluster {
				continue
			}
			if list.Items[i].Spec.Supercluster != nil {
				return "", fmt.Errorf("%w: cluster %q in namespace %q",
					ErrAggregateCluster, list.Items[i].Name, namespace)
			}
			return cluster, nil
		}
		return "", fmt.Errorf("cluster UUID %q not found in namespace %q", cluster, namespace)
	}
	return ResolveClusterUUID(ctx, k8sClient, namespace, cluster)
}

// ResolveClusterCRByUUID finds the StorageCluster CR in namespace whose backend
// UUID matches the given one. Used to go from a cross-cluster reference (which only
// carries the backend UUID) back to the CR, to read config the backend doesn't
// expose, such as a cluster's backup credentials secret.
func ResolveClusterCRByUUID(
	ctx context.Context,
	c client.Client,
	namespace string,
	uuid string,
) (*simplyblockv1alpha2.StorageCluster, error) {

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := c.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	for i := range clusters.Items {
		if clusters.Items[i].Status.UUID == uuid {
			return &clusters.Items[i], nil
		}
	}

	return nil, fmt.Errorf("%w: cluster UUID %q in namespace %q", ErrClusterNotFound, uuid, namespace)
}

func ResolvePoolIdentifier(ctx context.Context, k8sClient client.Client, namespace, cluster, pool string) (string, error) {
	if pool == "" {
		return "", nil
	}
	if IsUUID(pool) {
		return pool, nil
	}
	return ResolvePoolUUID(ctx, k8sClient, namespace, cluster, pool)
}

func ResolveClusterCR(
	ctx context.Context,
	c client.Client,
	namespace string,
	clusterName string,
) (*simplyblockv1alpha2.StorageCluster, error) {

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := c.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	for i := range clusters.Items {
		cluster := &clusters.Items[i]

		if cluster.Name == clusterName {
			return cluster, nil
		}
	}

	return nil, fmt.Errorf("cluster %q not found", clusterName)
}

func CountOnlineHealthyNodes(
	nodes []simplyblockv1alpha1.NodeStatus,
) int {
	count := 0
	for _, n := range nodes {
		if n.Status == NodeStatusOnline && n.Health {
			count++
		}
	}
	return count
}

// ExpectedNodesPerHost returns how many backend storage-nodes the control-plane
// will create for a single Kubernetes worker when socketsToUse is configured.
// Without socketsToUse it is always 1.
func ExpectedNodesPerHost(snCR *simplyblockv1alpha1.StorageNodeSet) int {
	if len(snCR.Spec.SocketsToUse) == 0 {
		return 1
	}
	nodesPerSocket := 1
	if snCR.Spec.NodesPerSocket != nil && *snCR.Spec.NodesPerSocket > 0 {
		nodesPerSocket = int(*snCR.Spec.NodesPerSocket)
	}
	return len(snCR.Spec.SocketsToUse) * nodesPerSocket
}

func ShouldActivateCluster(
	mod int,
	onlineHealthy int,
	snCR *simplyblockv1alpha1.StorageNodeSet,
) bool {

	required := mod + 1

	expected := len(snCR.Spec.WorkerNodes) * ExpectedNodesPerHost(snCR)

	return onlineHealthy == expected &&
		onlineHealthy >= required
}

func ClusterAlreadyActive(cluster *simplyblockv1alpha2.StorageCluster) bool {
	return cluster.Status.Status == "active"
}

func ClusterInExpansion(cluster *simplyblockv1alpha2.StorageCluster) bool {
	return cluster.Status.Status == "in_expansion"
}

// rebalancingTaskTypes are the control plane's jobs that redistribute data, and
// so refuse a volume migration for as long as they run.
//
// It is a list of the types this has been observed to happen for rather than of
// every type the control plane has: a job whose effect on placement is unknown
// is not assumed to block, because assuming it does stalls migrations for a
// reason nobody can name. Extend it against a get-tasks listing, not a guess.
var rebalancingTaskTypes = []string{
	TaskTypeNodeAdd,
	TaskTypeClusterExpand,
	TaskTypeNewDeviceMigration,
}

// UnfinishedTask is the first task of one of the given types in the cluster's
// published task list that is not done, in the list's own order.
//
// The StorageCluster controller publishes only tasks that have not finished, so
// a done task is not expected here. It is still skipped, because status.tasks
// is a field anybody with write access to the status can fill, and a done task
// is over whoever wrote it. That keeps ClusterRebalancing as it was before this
// was shared.
//
// What it cannot see is what the list does not hold: the list is capped at
// twenty entries in the control plane's order, it is the previous list when a
// read failed, and it is empty until the first read. A caller that must not
// miss a task has a second check behind this one.
func UnfinishedTask(
	cluster *simplyblockv1alpha2.StorageCluster, types ...string,
) (simplyblockv1alpha2.ClusterTask, bool) {
	for _, task := range cluster.Status.Tasks {
		if slices.Contains(types, task.Type) && task.Status != TaskStateDone {
			return task, true
		}
	}
	return simplyblockv1alpha2.ClusterTask{}, false
}

// ClusterRebalancing answers whether the control plane will refuse a volume
// migration because it is redistributing data.
//
// It asks twice, because the authoritative answer is not always there. The
// control plane knows — it refuses the migration with a 400 saying the cluster
// is rebalancing — but it does not always say so in the status it reports, and
// a cluster running two node_add jobs has been seen reporting `active`. So the
// status is read first and the mirrored task list second, and the second is
// what makes this usable before the first is fixed.
//
// The task list is a fallback and not a substitute. It is capped at twenty
// entries, it carries only the types named above, and nothing keeps the control
// plane from starting a job it does not list. A false negative here is the
// error the operation used to fail with, which is where it was before.
func ClusterRebalancing(cluster *simplyblockv1alpha2.StorageCluster) bool {
	if cluster.Status.Status == ClusterStatusRebalancing {
		return true
	}
	_, unfinished := UnfinishedTask(cluster, rebalancingTaskTypes...)
	return unfinished
}

func ActivateCluster(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
) error {

	endpoint := fmt.Sprintf("/api/v2/clusters/%s/activate", clusterUUID)

	body, status, err := apiClient.Do(
		ctx,
		http.MethodPost,
		endpoint,
		nil,
	)

	if err != nil {
		return err
	}

	if status >= 300 {
		return fmt.Errorf(
			"cluster activation failed: status=%d body=%s",
			status,
			webapi.ErrorDetail(body),
		)
	}

	return nil
}

// ClusterListEntry is a single item returned by GET /api/v2/clusters/.
type ClusterListEntry struct {
	UUID   string `json:"id"`
	Secret string `json:"secret"`
	Name   string `json:"name"`
	NQN    string `json:"nqn"`
	Status string `json:"status"`
	NDCS   int    `json:"distr_ndcs"`
	NPCS   int    `json:"distr_npcs"`
}

// GetClusterID returns the UUID for clusterCR. It uses Status.UUID when
// already populated; otherwise it falls back to querying the API by cluster
// name. Returns an error if the cluster cannot be found.
func GetClusterID(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterCR *simplyblockv1alpha2.StorageCluster,
) (string, error) {
	if clusterCR.Status.UUID != "" {
		return clusterCR.Status.UUID, nil
	}
	entry, err := GetClusterByName(ctx, apiClient, clusterCR.Name)
	if err != nil {
		return "", fmt.Errorf("GetClusterID: %w", err)
	}
	if entry == nil {
		return "", fmt.Errorf("GetClusterID: cluster %q not found in API", clusterCR.Name)
	}
	return entry.UUID, nil
}

// GetClusterByName lists all clusters and returns the one matching name.
// Returns nil if no match is found.
func GetClusterByName(ctx context.Context, apiClient *webapi.Client, name string) (*ClusterListEntry, error) {
	body, status, err := apiClient.Do(ctx, http.MethodGet, "/api/v2/clusters/", nil)
	if err != nil || status >= 300 {
		return nil, fmt.Errorf("list clusters failed, status %d: %v, body: %s", status, err, webapi.ErrorDetail(body))
	}
	var entries []ClusterListEntry
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("failed to parse cluster list: %w", err)
	}
	for i := range entries {
		if entries[i].Name == name {
			return &entries[i], nil
		}
	}
	return nil, nil
}

func IsClusterActive(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
) (bool, string, error) {

	endpoint := fmt.Sprintf("/api/v2/clusters/%s", clusterUUID)

	body, status, err := apiClient.Do(
		ctx,
		http.MethodGet,
		endpoint,
		nil,
	)
	if err != nil {
		return false, "", err
	}

	if status >= 300 {
		return false, "", fmt.Errorf(
			"failed to get cluster status: status=%d body=%s",
			status,
			webapi.ErrorDetail(body),
		)
	}

	resp, err := webapi.ParseClusterResponse(body)
	if err != nil {
		return false, "", err
	}

	return resp.Status == "active", resp.Status, nil
}

func WaitForClusterActive(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
	timeout time.Duration,
	pollInterval time.Duration,
) error {

	log := logf.FromContext(ctx)
	deadline := time.Now().Add(timeout)

	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for cluster %s to become active", clusterUUID)
		}

		active, status, err := IsClusterActive(
			ctx,
			apiClient,
			clusterUUID,
		)
		if err != nil {
			log.Error(err, "Failed to check cluster activation status")
		} else {
			log.Info("Waiting for cluster activation",
				"clusterUUID", clusterUUID,
				"status", status,
			)

			if active {
				log.Info("Cluster is now active", "clusterUUID", clusterUUID)
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func ActivateClusterAndWait(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
) error {

	if err := ActivateCluster(ctx, apiClient, clusterUUID); err != nil {
		return err
	}

	return WaitForClusterActive(
		ctx,
		apiClient,
		clusterUUID,
		5*time.Minute,  // total timeout
		10*time.Second, // poll interval
	)
}

func ClusterSuspended(ctx context.Context, apiClient *webapi.Client, clusterUUID string) (bool, error) {
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/", clusterUUID)
	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil || status >= 300 {
		return false, fmt.Errorf("failed to get cluster %s, status %d: %v, body: %s", clusterUUID, status, err, webapi.ErrorDetail(body))
	}

	var resp ClusterGetResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return false, fmt.Errorf("failed to unmarshal cluster response: %w", err)
	}

	return strings.EqualFold(resp.Status, ClusterStatusSuspended), nil
}

func AllStorageNodeSetsUnreachable(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
) (bool, error) {

	endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/", clusterUUID)

	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil || status >= 300 {
		return false, fmt.Errorf(
			"failed to list storage nodes for cluster %s, status %d: %v, body: %s",
			clusterUUID, status, err, webapi.ErrorDetail(body),
		)
	}

	var nodes []NodeStatusResponse
	if err := json.Unmarshal(body, &nodes); err != nil {
		return false, fmt.Errorf("failed to unmarshal storage nodes response: %w", err)
	}

	if len(nodes) == 0 {
		return false, nil
	}

	for _, n := range nodes {
		if !strings.EqualFold(n.Status, NodeStatusUnreachable) {
			return false, nil
		}
	}

	return true, nil
}

func RequiredNodesFromErasureCodingScheme(scheme string) (int, error) {
	parts := strings.Split(scheme, "x")
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid erasureCodingScheme format: expected <dataChunks>x<parityChunks> like %q, got %q", "2x1", scheme)
	}

	ndcs, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, err
	}

	npcs, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, err
	}

	return ndcs + npcs, nil
}

// ParityChunksFromErasureCodingScheme returns just npcs (the parity-chunk
// count: `2x1` yields 1) from a StorageCluster's erasureCodingScheme. This
// is the failure-domain risk budget the drain coordinator's fdDrainGate
// spends against — see RequiredNodesFromErasureCodingScheme for the sibling
// ndcs+npcs total.
func ParityChunksFromErasureCodingScheme(scheme string) (int, error) {
	parts := strings.Split(scheme, "x")
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid erasureCodingScheme format: expected <dataChunks>x<parityChunks> like %q, got %q", "2x1", scheme)
	}

	npcs, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, err
	}

	return npcs, nil
}

// PoolListEntry represents a single pool entry returned by the backend list API.
type PoolListEntry struct {
	UUID      string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	MaxRwIOPS int64  `json:"max_rw_ios_per_sec"`
	RWLimit   int64  `json:"max_rw_mbytes_per_sec"`
	RLimit    int64  `json:"max_r_mbytes_per_sec"`
	WLimit    int64  `json:"max_w_mbytes_per_sec"`
	QoSHost   string `json:"qos_host,omitempty"`
}

// GetPoolByName lists all pools for a cluster and returns the one matching name.
// Returns nil if no match is found.
func GetPoolByName(ctx context.Context, apiClient *webapi.Client, clusterUUID, name string) (*PoolListEntry, error) {
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-pools/", clusterUUID)
	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil || status >= 300 {
		return nil, fmt.Errorf("list pools failed, status %d: %v, body: %s", status, err, webapi.ErrorDetail(body))
	}
	var entries []PoolListEntry
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("failed to parse pool list: %w", err)
	}
	for i := range entries {
		if entries[i].Name == name {
			return &entries[i], nil
		}
	}
	return nil, nil
}

func GetPoolUUIDs(ctx context.Context, apiClient *webapi.Client, clusterUUID string) ([]string, error) {
	log := logf.FromContext(ctx)
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-pools/", clusterUUID)
	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil || status >= 300 {
		return nil, fmt.Errorf("failed to list pools, status %d: %v, body: %s", status, err, webapi.ErrorDetail(body))
	}

	log.Info("GetPoolUUIDs API call",
		"endpoint", endpoint,
		"status", status,
		"response", string(body),
	)

	var pools []struct {
		UUID string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &pools); err != nil {
		return nil, fmt.Errorf("failed to unmarshal pools: %w", err)
	}

	uuids := make([]string, 0, len(pools))
	for _, p := range pools {
		uuids = append(uuids, p.UUID)
	}
	return uuids, nil
}

func GetLvols(ctx context.Context, apiClient *webapi.Client, clusterUUID, poolUUID string) ([]Lvol, error) {
	log := logf.FromContext(ctx)
	endpoint := fmt.Sprintf(
		"/api/v2/clusters/%s/storage-pools/%s/volumes/",
		clusterUUID,
		poolUUID,
	)
	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil || status >= 300 {
		return nil, fmt.Errorf("failed to list lvols for pool %s, status %d: %v, body: %s", poolUUID, status, err, webapi.ErrorDetail(body))
	}

	log.Info("GetLvols API call",
		"endpoint", endpoint,
		"status", status,
		"response", string(body),
	)

	var lvols []Lvol
	if err := json.Unmarshal(body, &lvols); err != nil {
		return nil, fmt.Errorf("failed to unmarshal lvols: %w", err)
	}

	return lvols, nil
}

func GetLvol(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
	poolUUID string,
	lvolUUID string,
) (*Lvol, error) {
	log := logf.FromContext(ctx)

	endpoint := fmt.Sprintf(
		"/api/v2/clusters/%s/storage-pools/%s/volumes/%s",
		clusterUUID,
		poolUUID,
		lvolUUID,
	)

	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf(
			"failed to get lvol %s for pool %s: %w",
			lvolUUID, poolUUID, err,
		)
	}

	if status == http.StatusNotFound {
		return nil, fmt.Errorf("%w: lvol %s in pool %s", ErrLvolNotFound, lvolUUID, poolUUID)
	}

	if status >= 300 {
		return nil, fmt.Errorf(
			"failed to get lvol %s for pool %s, status %d: body: %s",
			lvolUUID, poolUUID, status, webapi.ErrorDetail(body),
		)
	}

	log.Info("GetLvol API call",
		"endpoint", endpoint,
		"status", status,
		"response", string(body),
	)

	var lvol Lvol
	if err := json.Unmarshal(body, &lvol); err != nil {
		return nil, fmt.Errorf("failed to unmarshal lvol %s: %w", lvolUUID, err)
	}

	return &lvol, nil
}

func ShouldFailoverToRepCluster(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
) (bool, error) {

	suspended, err := ClusterSuspended(ctx, apiClient, clusterUUID)
	if err != nil || !suspended {
		return suspended, err
	}

	allUnreachable, err := AllStorageNodeSetsUnreachable(ctx, apiClient, clusterUUID)
	if err != nil {
		return false, err
	}

	return allUnreachable, nil
}

func GetSnapshotTasks(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
	poolUUID string,
	lvolUUID string,
) ([]SnapshotTask, error) {

	log := logf.FromContext(ctx)

	endpoint := fmt.Sprintf(
		"/api/v2/clusters/%s/storage-pools/%s/volumes/%s/list_replication_tasks/",
		clusterUUID,
		poolUUID,
		lvolUUID,
	)

	body, status, err := apiClient.Do(
		ctx,
		http.MethodGet,
		endpoint,
		nil,
	)

	if err != nil || status >= 300 {
		return nil, fmt.Errorf(
			"failed to list snapshot tasks for lvol %s, status %d: %v, body: %s",
			lvolUUID,
			status,
			err,
			webapi.ErrorDetail(body),
		)
	}

	log.Info("GetSnapshotTasks API call",
		"endpoint", endpoint,
		"status", status,
		"response", string(body),
	)

	var tasks []SnapshotTask
	if err := json.Unmarshal(body, &tasks); err != nil {
		return nil, fmt.Errorf("failed to unmarshal snapshot tasks: %w", err)
	}

	return tasks, nil
}

func GetLastSnapshotTaskDoneStatus(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
	poolUUID string,
	lvolUUID string,
) (bool, *SnapshotTask, error) {
	tasks, err := GetSnapshotTasks(
		ctx,
		apiClient,
		clusterUUID,
		poolUUID,
		lvolUUID,
	)
	if err != nil {
		return false, nil, err
	}

	if len(tasks) == 0 {
		return true, &SnapshotTask{
			Status: "empty",
		}, nil
	}

	lastTask := tasks[len(tasks)-1]
	done := strings.EqualFold(lastTask.Status, TaskStateDone)
	return done, &lastTask, nil
}

func GetReplicationActiveSides(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
	poolUUID string,
	lvolUUID string,
) (bool, error) {
	endpoint := fmt.Sprintf(
		"/api/v2/clusters/%s/storage-pools/%s/volumes/%s/",
		clusterUUID,
		poolUUID,
		lvolUUID,
	)

	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("failed to get lvol %s: %w", lvolUUID, err)
	}
	if status >= 300 {
		return false, fmt.Errorf("failed to get lvol %s, status %d: %s", lvolUUID, status, webapi.ErrorDetail(body))
	}

	var resp lvolActiveSidesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return false, fmt.Errorf("failed to unmarshal lvol %s active side fields: %w", lvolUUID, err)
	}

	return resp.Source, nil
}
