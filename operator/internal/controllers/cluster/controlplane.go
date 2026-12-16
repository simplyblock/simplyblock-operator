// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control-plane surface this package needs, and the HTTP client that
// satisfies it.
//
// It is an interface so that a test can drive both controllers, including the
// whole rolling-restart walk, without an HTTP server, and so that the one place
// a URL is spelled is the implementation below rather than scattered through
// the reconcilers. What it declares is the operator's question rather than the
// client's vocabulary: "shut this node down" rather than "POST this path."
//
// The endpoints are design-storagecluster.md §9. Three of them are specified
// there as `?watch=true` subscriptions, and all three are served by the
// control-plane informer: the cluster stream, the storage-node stream, and the
// task stream. What remains here is the fallback each reader takes until its
// scope reports synced, plus the calls that have no streamed counterpart at
// all — the readiness probe, the creation, the deletion, and the six actions.
//
// A predicate over current state reads the same whether the state arrived by
// stream or by poll (design-crd-model.md §7.7), which is what let the readers
// move without any step changing.

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"

	atlascp "github.com/simplyblock/atlas/controlplane"

	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// ControlPlane is everything the two reconcilers in this package ask of the
// simplyblock control plane.
type ControlPlane interface {
	// Ready reports whether the control plane can accept a cluster creation.
	// It is the one read with no streamed counterpart, because it is asked
	// once per creation rather than watched.
	Ready(ctx context.Context) error

	// CreateCluster is not idempotent, which is why the creation machine
	// claims its slot in Kubernetes before calling it.
	CreateCluster(ctx context.Context, params atlascp.CreateClusterParams) (atlascp.Cluster, error)

	// Cluster reads one cluster by its UUID.
	Cluster(ctx context.Context, clusterID string) (atlascp.Cluster, error)

	// ClusterByName finds a cluster the operator may not have created. It
	// reports false rather than an error when there is none, because "no such
	// cluster" is the ordinary answer on the creation path.
	ClusterByName(ctx context.Context, name string) (atlascp.Cluster, bool, error)
	// Clusters lists every cluster of the control plane, as ClusterByName
	// reads them.
	Clusters(ctx context.Context) ([]atlascp.Cluster, error)

	// DeleteCluster brings the cluster down completely: its storage nodes are
	// shut down and deleted without migration, and its pools deleted with
	// their volumes. It is retried until it succeeds, and the finalizer is
	// not removed before it does.
	DeleteCluster(ctx context.Context, clusterID string) error

	// The four cluster-level actions. Each must tolerate a repeat, because a
	// step recorded without its call having fired re-issues it.
	Activate(ctx context.Context, clusterID string) error
	Expand(ctx context.Context, clusterID string) error
	Shutdown(ctx context.Context, clusterID string) error
	Start(ctx context.Context, clusterID string) error

	// StorageNodes are the cluster's nodes as the control plane reports them,
	// which is what the rolling restart's every predicate is evaluated
	// against.
	StorageNodes(ctx context.Context, clusterID string) ([]utils.NodeStatusResponse, error)
	ShutdownNode(ctx context.Context, clusterID, nodeID string) error
	RestartNode(ctx context.Context, clusterID, nodeID string, images NodeImages) error

	// SetLeaderSite records site as the cluster's leader on the cluster record
	// of a stretched cluster. Setting the value it already has is a success.
	SetLeaderSite(ctx context.Context, clusterID, site string) error

	// SetClusterBackupConfig gives the cluster a backup store or moves it to
	// another one, and reports whether this call started that. Sending the
	// cluster's own store again changes nothing and reports false; a conflict
	// (*atlascp.StatusError, matching errs.ErrAlreadyExists) is a move already
	// in progress, or a control plane that predates moves and holds a store.
	SetClusterBackupConfig(ctx context.Context, clusterID string, backup atlascp.ClusterBackup) (bool, error)

	// Reachability has the control plane probe the given management addresses
	// once, with the storage-node monitor's own check. ErrReachabilityUnsupported
	// when the control plane has no such probe.
	Reachability(ctx context.Context, clusterID string, addresses []string) ([]WorkerReachability, error)

	// Tasks are the control plane's own asynchronous jobs, which
	// StorageCluster.status.tasks is a window on. It is the fallback the task
	// stream's cache is preferred over.
	Tasks(ctx context.Context, clusterID string) ([]subscriptions.TaskDTO, error)

	// CancelTask asks for one to stop. A task that is already gone is the
	// outcome being asked for reached by another route, so the implementation
	// reads a 404 as success.
	CancelTask(ctx context.Context, clusterID, taskID string) error

	// ServiceClasses reads the cluster's I/O service classes. A control plane
	// older than the endpoint answers 404.
	ServiceClasses(ctx context.Context, clusterID string) (ServiceClassConfig, error)

	// SetServiceClasses makes the cluster's classes exactly the ones given. It
	// is idempotent, and it is refused with 409 while a class it would remove
	// is still used by a volume.
	SetServiceClasses(ctx context.Context, clusterID string, config ServiceClassConfig) error

	// RegisterArray registers a multi-attach cluster's storage array, or
	// registers it again with a changed spec or login. The control plane
	// connects to the array first, so a refusal changes nothing.
	RegisterArray(ctx context.Context, clusterID string, reg atlascp.ArrayRegistration) (atlascp.Array, error)

	// GrowLUNs grows every LUN of a multi-attach cluster to sizeBytes at its
	// array and the cluster's devices onto them. A LUN that already has the
	// size is left alone, so a failed call is simply repeated.
	GrowLUNs(ctx context.Context, clusterID string, sizeBytes int64) (atlascp.LUNGrowth, error)

	// GrowDevices grows every lblk data device of the cluster by the same
	// factor, the smallest growth of their block devices. It is synchronous and
	// safe to repeat: without new growth nothing changes.
	GrowDevices(ctx context.Context, clusterID string) (atlascp.ClusterDeviceGrowth, error)

	// SwitchWriteProtection moves the cluster's distribs from v1 to v2 write
	// protection. It is idempotent, and a 409 means the switch did not
	// complete and the cluster stays on v1, which is worth asking again.
	SwitchWriteProtection(ctx context.Context, clusterID string) error

	// Endpoint is the base URL this call would currently reach the control
	// plane at, resolved the same way every other call resolves it (§3.3).
	// upsertCSICredentials carries it into the CSI driver's aggregate Secret,
	// since the CSI driver dials it directly rather than through this
	// reconciler, and a hardcoded in-cluster address is wrong the moment the
	// control plane is a ControlPlane.spec.source.managed one.
	Endpoint(ctx context.Context) string
}

// httpControlPlane is the ControlPlane the operator runs with: one method per
// endpoint of §9, over a client whose address comes from the ControlPlane object.
type httpControlPlane struct {
	// client is the startup client, built from the environment. It is what a
	// call uses until the ControlPlane publishes an endpoint.
	client *webapi.Client

	// resolve answers where the control plane is, per call. Nil means the
	// startup client is the only one.
	resolve controlplane.EndpointResolver

	// credential answers what a managed control plane's CreateCluster and
	// ClusterByName calls authenticate with (see adminContext). Nil, or a
	// resolver that answers false, means neither call adds a bearer token
	// beyond whatever webapi.Client already carries.
	credential controlplane.CredentialResolver

	// mu guards resolved, which is rebuilt when the published endpoint changes.
	mu       sync.Mutex
	resolved *webapi.Client
}

// NewControlPlane returns the HTTP-backed control-plane surface.
//
// Either resolver may be nil, which is what a test passes: calls then go to
// the startup client, unauthenticated beyond its own saToken, and nothing
// reads a ControlPlane object.
func NewControlPlane(
	resolve controlplane.EndpointResolver, credential controlplane.CredentialResolver,
) ControlPlane {
	return &httpControlPlane{client: webapi.NewClient(), resolve: resolve, credential: credential}
}

func (c *httpControlPlane) Endpoint(ctx context.Context) string { return c.clientFor(ctx).BaseURL }

func (c *httpControlPlane) Ready(ctx context.Context) error {
	_, err := c.call(ctx, http.MethodGet, "/api/v2/_meta/ready", nil)
	return err
}

// The cluster's own calls go through atlas-lib's generated client, which checks
// every body against the control plane's spec; the rest of this surface is
// still hand-written requests over webapi.Client.

func (c *httpControlPlane) CreateCluster(
	ctx context.Context, params atlascp.CreateClusterParams,
) (atlascp.Cluster, error) {
	api, err := c.atlasFor(c.adminContext(ctx))
	if err != nil {
		return atlascp.Cluster{}, err
	}
	return api.CreateCluster(ctx, params)
}

func (c *httpControlPlane) Cluster(
	ctx context.Context, clusterID string,
) (atlascp.Cluster, error) {
	api, err := c.atlasFor(ctx)
	if err != nil {
		return atlascp.Cluster{}, err
	}
	return api.GetCluster(ctx, clusterID)
}

func (c *httpControlPlane) RegisterArray(
	ctx context.Context, clusterID string, reg atlascp.ArrayRegistration,
) (atlascp.Array, error) {
	api, err := c.atlasFor(ctx)
	if err != nil {
		return atlascp.Array{}, err
	}
	return api.RegisterArray(ctx, clusterID, reg)
}

func (c *httpControlPlane) GrowLUNs(
	ctx context.Context, clusterID string, sizeBytes int64,
) (atlascp.LUNGrowth, error) {
	api, err := c.atlasFor(ctx)
	if err != nil {
		return atlascp.LUNGrowth{}, err
	}
	return api.GrowLUNs(ctx, clusterID, sizeBytes)
}

func (c *httpControlPlane) SetClusterBackupConfig(
	ctx context.Context, clusterID string, backup atlascp.ClusterBackup,
) (bool, error) {
	api, err := c.atlasFor(ctx)
	if err != nil {
		return false, err
	}
	return api.SetClusterBackupConfig(ctx, clusterID, backup)
}

func (c *httpControlPlane) Clusters(ctx context.Context) ([]atlascp.Cluster, error) {
	api, err := c.atlasFor(c.adminContext(ctx))
	if err != nil {
		return nil, err
	}
	return api.ListClusters(ctx)
}

func (c *httpControlPlane) ClusterByName(
	ctx context.Context, name string,
) (atlascp.Cluster, bool, error) {
	clusters, err := c.Clusters(ctx)
	if err != nil {
		return atlascp.Cluster{}, false, err
	}
	for _, cluster := range clusters {
		if cluster.Name == name {
			return cluster, true, nil
		}
	}
	return atlascp.Cluster{}, false, nil
}

// atlasFor is atlas-lib's client for one call: the endpoint and connection this
// call goes out on, and the credential the context carries, which is the
// cluster's secret where a caller attached one and the operator's own token
// otherwise.
func (c *httpControlPlane) atlasFor(ctx context.Context) (*atlascp.Client, error) {
	api, err := atlascp.New(c.clientFor(ctx).AtlasConfig(ctx))
	if err != nil {
		return nil, fmt.Errorf("build the control-plane client: %w", err)
	}
	return api, nil
}

// DeleteCluster sends the delete with force. Without it the control plane
// refuses a cluster that still has nodes or pools, and its node removal is an
// online drain onto the other nodes, which a cluster being deleted, and the
// one node of a single-node cluster, cannot do.
//
// A 404 is success: the cluster is gone. A forced delete can outlast the
// client's timeout while it shuts nodes down, and the retry that follows finds
// the cluster already deleted.
func (c *httpControlPlane) DeleteCluster(ctx context.Context, clusterID string) error {
	_, err := c.call(ctx, http.MethodDelete, "/api/v2/clusters/"+clusterID+"?force=true", nil)
	var refusal *ControlPlaneError
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return nil
	}
	return err
}

func (c *httpControlPlane) Activate(ctx context.Context, clusterID string) error {
	return c.post(ctx, fmt.Sprintf("/api/v2/clusters/%s/activate", clusterID), nil)
}

func (c *httpControlPlane) Expand(ctx context.Context, clusterID string) error {
	return c.post(ctx, fmt.Sprintf("/api/v2/clusters/%s/expand", clusterID), nil)
}

func (c *httpControlPlane) SwitchWriteProtection(ctx context.Context, clusterID string) error {
	return c.post(ctx, fmt.Sprintf("/api/v2/clusters/%s/switch-write-protection", clusterID), nil)
}

func (c *httpControlPlane) GrowDevices(
	ctx context.Context, clusterID string,
) (atlascp.ClusterDeviceGrowth, error) {
	body, err := c.call(ctx, http.MethodPost,
		fmt.Sprintf("/api/v2/clusters/%s/grow-devices", clusterID), nil)
	if err != nil {
		return atlascp.ClusterDeviceGrowth{}, err
	}
	var wire struct {
		Grown   bool    `json:"grown"`
		Factor  float64 `json:"factor"`
		Devices []struct {
			DeviceID      string `json:"device_id"`
			OldSize       int64  `json:"old_size"`
			NewSize       int64  `json:"new_size"`
			BackendSize   int64  `json:"backend_size"`
			UnusedSize    int64  `json:"unused_size"`
			PlacementSize int64  `json:"placement_size"`
		} `json:"devices"`
		Errors map[string]string `json:"errors"`
		Reason string            `json:"reason"`
		Shrunk []string          `json:"shrunk"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return atlascp.ClusterDeviceGrowth{}, fmt.Errorf("decode the device growth of cluster %s: %w",
			clusterID, err)
	}
	out := atlascp.ClusterDeviceGrowth{
		Grown: wire.Grown, Factor: wire.Factor, Errors: wire.Errors, Reason: wire.Reason, Shrunk: wire.Shrunk,
	}
	for _, d := range wire.Devices {
		out.Devices = append(out.Devices, atlascp.DeviceGrowth{
			DeviceID: d.DeviceID, OldSize: d.OldSize, NewSize: d.NewSize,
			BackendSize: d.BackendSize, UnusedSize: d.UnusedSize, PlacementSize: d.PlacementSize,
		})
	}
	return out, nil
}

func (c *httpControlPlane) Shutdown(ctx context.Context, clusterID string) error {
	return c.post(ctx, fmt.Sprintf("/api/v2/clusters/%s/shutdown", clusterID), nil)
}

func (c *httpControlPlane) Start(ctx context.Context, clusterID string) error {
	return c.post(ctx, fmt.Sprintf("/api/v2/clusters/%s/start", clusterID), nil)
}

func (c *httpControlPlane) StorageNodes(
	ctx context.Context, clusterID string,
) ([]utils.NodeStatusResponse, error) {
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/", clusterID), nil)
	if err != nil {
		return nil, err
	}
	var nodes []utils.NodeStatusResponse
	if err := json.Unmarshal(body, &nodes); err != nil {
		return nil, fmt.Errorf("read the storage node list: %w", err)
	}
	return nodes, nil
}

// ShutdownNode takes the node down for the walk, which starts it again in the
// next step. restart=true says so: the control plane then judges the shutdown
// without the resource floors, which keep a cluster from being shrunk, and
// keeps every other guard. A three-node 1+1 cluster sits exactly at its node
// floor, so a plain shutdown of any of its nodes is refused. A control plane
// that predates the parameter ignores it.
func (c *httpControlPlane) ShutdownNode(ctx context.Context, clusterID, nodeID string) error {
	return c.post(ctx,
		fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/shutdown?restart=true", clusterID, nodeID), nil)
}

// NodeImages are the images a restart starts a node on. An empty one keeps the
// image the control plane last started the node with.
type NodeImages struct {
	SpdkImage      string `json:"spdk_image,omitempty"`
	SpdkProxyImage string `json:"spdk_proxy_image,omitempty"`
}

// RestartNode forces the restart, which is what the walk means by it: the node
// was shut down by the step before, and a restart that declined because the
// node is not running would leave the walk holding forever. It carries the
// node's desired images, which is what moves the node onto them.
func (c *httpControlPlane) RestartNode(ctx context.Context, clusterID, nodeID string, images NodeImages) error {
	return c.post(ctx,
		fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/restart", clusterID, nodeID),
		struct {
			Force bool `json:"force"`
			NodeImages
		}{Force: true, NodeImages: images})
}

func (c *httpControlPlane) SetLeaderSite(ctx context.Context, clusterID, site string) error {
	_, err := c.call(ctx, http.MethodPut, fmt.Sprintf("/api/v2/clusters/%s/", clusterID),
		map[string]string{"leader_site": site})
	return err
}

// Reachability reads GET .../reachability?address=..., which answers one row
// per address. A control plane that predates the address parameter answers
// rows for its nodes instead, or nothing, and both read as no probe.
func (c *httpControlPlane) Reachability(
	ctx context.Context, clusterID string, addresses []string,
) ([]WorkerReachability, error) {
	query := url.Values{}
	for _, a := range addresses {
		query.Add("address", a)
	}
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/reachability?%s", clusterID, query.Encode()), nil)
	var refused *ControlPlaneError
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return nil, ErrReachabilityUnsupported
	}
	if err != nil {
		return nil, err
	}
	var rows []struct {
		MgmtIP    string `json:"mgmt_ip"`
		Reachable bool   `json:"reachable"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("decode the reachability read: %w", err)
	}
	reached := map[string]bool{}
	answered := map[string]bool{}
	for _, row := range rows {
		answered[row.MgmtIP], reached[row.MgmtIP] = true, row.Reachable
	}
	out := make([]WorkerReachability, 0, len(addresses))
	for _, a := range addresses {
		if !answered[a] {
			return nil, ErrReachabilityUnsupported
		}
		out = append(out, WorkerReachability{Address: a, Reachable: reached[a]})
	}
	return out, nil
}

// WorkerReachability is one management address and whether the control plane
// reached it.
type WorkerReachability struct {
	Address   string
	Reachable bool
}

// ErrReachabilityUnsupported is a control plane without the address probe.
var ErrReachabilityUnsupported = errors.New("the control plane has no reachability probe")

func (c *httpControlPlane) Tasks(
	ctx context.Context, clusterID string,
) ([]subscriptions.TaskDTO, error) {
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/tasks/", clusterID), nil)
	if err != nil {
		return nil, err
	}
	var tasks []subscriptions.TaskDTO
	if err := json.Unmarshal(body, &tasks); err != nil {
		return nil, fmt.Errorf("read the task list: %w", err)
	}
	return tasks, nil
}

// CancelTask reads a 404 as success. The task finished on its own between the
// operation being written and its Requesting step, which is the outcome the
// operation asked for reached by another route (§6.3).
//
// The endpoint is not provided by the v2 API yet, which is recorded in §9 as
// the one prerequisite the CancelTask action cannot ship without. Until it is,
// this call reports what the control plane reports, and the operation fails
// with the refusal in its message rather than pretending to have canceled
// anything.
func (c *httpControlPlane) CancelTask(ctx context.Context, clusterID, taskID string) error {
	err := c.post(ctx,
		fmt.Sprintf("/api/v2/clusters/%s/tasks/%s/cancel", clusterID, taskID), nil)
	var refusal *ControlPlaneError
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// post issues a call whose body is not read, which every action endpoint is.
func (c *httpControlPlane) post(ctx context.Context, path string, body any) error {
	_, err := c.call(ctx, http.MethodPost, path, body)
	return err
}

// call performs one request and turns a non-2xx into a ControlPlaneError
// carrying the status and the body, which is what makes a refusal visible in
// `kubectl describe` without reading the operator's log.
func (c *httpControlPlane) call(
	ctx context.Context, method, path string, body any,
) ([]byte, error) {
	response, status, err := c.clientFor(ctx).Do(ctx, method, path, body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if status >= 300 {
		return nil, &ControlPlaneError{Status: status, Body: string(response)}
	}
	return response, nil
}

// ControlPlaneError is a request the control plane refused. It carries the
// status and the whole body, because the body is where the control plane says
// why. Error carries only the control plane's message from it, through
// webapi.ErrorDetail, because the text reaches events and status.
type ControlPlaneError struct {
	Status int
	Body   string
}

func (e *ControlPlaneError) Error() string {
	return fmt.Sprintf("the control plane answered %d: %s", e.Status, webapi.ErrorDetail([]byte(e.Body)))
}

// clientFor is the client this call goes out on.
//
// The endpoint comes from ControlPlane.status.endpoint where the object has
// published one, which is what makes a remote control plane reachable: the
// client built at startup resolves SIMPLYBLOCK_WEBAPI_BASE_URL or the in-cluster
// default, and neither is where somebody else's control plane is
// (design-controlplane.md §3.3).
//
// With no resolver, or with one that answers nothing, the startup client is used
// unchanged. That is what keeps this additive: a deployment whose ControlPlane
// has not published an endpoint behaves as it did before.
func (c *httpControlPlane) clientFor(ctx context.Context) *webapi.Client {
	if c.resolve == nil {
		return c.client
	}
	endpoint := c.resolve(ctx)
	if endpoint == "" || endpoint == c.client.BaseURL {
		return c.client
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resolved == nil || c.resolved.BaseURL != endpoint {
		c.resolved = webapi.NewClient(endpoint)
	}
	return c.resolved
}

// adminContext is what CreateCluster and ClusterByName call with, instead of
// ctx directly.
//
// Both run before any cluster secret exists -- there is no cluster yet to
// have one, and no adoption has happened either -- so a managed control
// plane's admin credential is the only thing that can authenticate them, and
// nothing else in this package has a stronger claim to the context's bearer
// token slot. A ctx that already carries one (a caller more specific than
// this method wins, though none exists on this interface today) is left
// alone.
func (c *httpControlPlane) adminContext(ctx context.Context) context.Context {
	if c.credential == nil {
		return ctx
	}
	if _, ok := webapi.BearerTokenFromContext(ctx); ok {
		return ctx
	}
	token, ok := c.credential(ctx)
	if !ok {
		return ctx
	}
	return webapi.WithBearerToken(ctx, token)
}
