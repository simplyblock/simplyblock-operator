// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control-plane surface this package needs, and the HTTP client that
// satisfies it.
//
// It is an interface so that a test can drive both controllers, including a
// whole drain and a whole relocation, without an HTTP server, and so that the
// one place a URL is spelled is the implementation below rather than scattered
// through the reconcilers. What it declares is the operator's question rather
// than the client's vocabulary: "suspend this node" rather than "POST this path."
//
// The endpoints are design-storagenode.md §12. Two of them are specified there as
// a `?watch=true` subscription, and the storage-node stream serves both: what
// remains here is the fallback each reader takes until its scope reports synced,
// plus the calls that have no streamed counterpart at all — the add, the delete,
// the five actions, and the volume list a drain classifies.
//
// A predicate over current state reads the same whether the state arrived by
// stream or by poll (design-crd-model.md §7.7), which is what lets a step's
// completion condition be written once.

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// NodeReading is one backend storage node as the control plane reports it. It is
// this package's own type rather than the client's, because every completion
// condition in the package is a predicate over it and the fields it needs are the
// ones named here.
type NodeReading struct {
	UUID         string `json:"id"`
	Status       string `json:"status"`
	ManagementIP string `json:"mgmt_ip"`

	// SystemUUID is the host's firmware identity, which Kubernetes reports for
	// the same machine as Node.status.nodeInfo.systemUUID. It is what says which
	// worker a reading is on: mgmt_ip is an address on the storage plane, and a
	// deployment whose storage traffic has its own network reports one the
	// Kubernetes node object never carries.
	SystemUUID string `json:"system_uuid"`

	Health             bool   `json:"health_check"`
	Hostname           string `json:"hostname"`
	Uptime             string `json:"uptime"`
	DevicesCount       int32  `json:"device_count"`
	OnlineDevicesCount int32  `json:"online_device_count"`
	CPUCount           int32  `json:"cpu_spdk_count"`
	Memory             int64  `json:"spdk_mem"`
	Volumes            int32  `json:"lvols"`
	RPCPort            int32  `json:"rpc_port"`
	LvolPort           int32  `json:"lvol_subsys_port"`
	NVMeOFPort         int32  `json:"nvmf_port"`

	// Socket is the NUMA socket the node runs on, nil from a control plane that
	// does not report it. It is what says which of a multi-socket worker's nodes
	// fills which slot.
	Socket *int32 `json:"socket,omitempty"`

	// FailureDomain is the group the control plane actually assigned. It is an
	// integer on the wire and a label on the object, so the status write renders
	// the digits: the control plane's own vocabulary is what it is, and the
	// operator does not invent a name the control plane never said (§3.3).
	FailureDomain int `json:"failure_domain"`

	// SecondaryNodeID and TertiaryNodeID are the nodes holding this node's
	// lvstore replicas, empty when it has none. A volume whose primary is this
	// node has its replicas there, and a volume created on this node is built
	// there as well.
	SecondaryNodeID string `json:"secondary_node_id"`
	TertiaryNodeID  string `json:"tertiary_node_id"`

	// SpdkImage and SpdkProxyImage are the images the control plane starts the
	// node with: those of its last add or restart. Empty from a control plane
	// that does not report them, which says nothing about what the node runs.
	SpdkImage      string `json:"spdk_image"`
	SpdkProxyImage string `json:"spdk_proxy_image"`

	// LastSpdkTermination is the latest end of the node's SPDK process, nil when
	// none was recorded or the control plane does not report it.
	LastSpdkTermination *subscriptions.SpdkTermination `json:"last_spdk_termination,omitempty"`

	// RestartRefused is why the node is parked: a restart of it was refused
	// for good (the host cannot run it, or what it was asked cannot be done),
	// and it is left offline with nothing to restart it by itself. Empty when
	// it is not, and from a control plane that does not report it.
	RestartRefused string `json:"restart_refused"`

	// LastRestartRefusal is the control plane's latest answer to a restart of
	// the node that it did not carry out, and LastRestartRefusalAt when. A
	// refusal for good is every one: a serving node whose restart is refused
	// is handed back online, not parked, and RestartRefused says nothing of
	// it. An answer that starts with restartAnswerNotNow is no refusal
	// (refusalForGood). Never cleared, so the time is what tells the answer to
	// a restart this operation made from an older one (restartAnswer); nil
	// from a control plane that does not report it.
	LastRestartRefusal   string     `json:"last_restart_refusal"`
	LastRestartRefusalAt *time.Time `json:"last_restart_refusal_at,omitempty"`

	// CoreDumps says whether a crash of the node's SPDK leaves a core its host
	// keeps, nil when the control plane does not report it.
	CoreDumps *subscriptions.CoreDumps `json:"core_dumps,omitempty"`
}

// restartAnswerNotNow starts a LastRestartRefusal that is no refusal: the
// control plane did not carry the restart out now and says to call again, for
// example when the node's agent did not answer (StorageNode.RESTART_NOT_NOW_PREFIX,
// sbcli#1924). Every other answer is a refusal for good.
const restartAnswerNotNow = "not now: "

// refusalForGood is the node's latest restart refusal when it is one for good,
// and "" when there is none or the latest answer is a `not now`.
func (n NodeReading) refusalForGood() string {
	if strings.HasPrefix(n.LastRestartRefusal, restartAnswerNotNow) {
		return ""
	}
	return n.LastRestartRefusal
}

// The lifecycle values the control plane reports, in its own spelling. They are
// neither PascalCase nor an API enum for that reason: a backend status is the
// control plane's vocabulary rather than this group's (§7.3).
const (
	nodeStatusOnline     = "online"
	nodeStatusSuspended  = "suspended"
	nodeStatusOffline    = "offline"
	nodeStatusInCreation = simplyblockv1alpha2.StorageNodeStatusInCreation
	nodeStatusInRestart  = "in_restart"
	nodeStatusInShutdown = "in_shutdown"
	nodeStatusDown       = "down"
	nodeStatusActive     = "active"

	nodeStatusPendingRemoval   = "pending_removal"
	nodeStatusMigratingDevices = "migrating_devices"
	nodeStatusMigratingLvols   = "migrating_lvols"
	nodeStatusInRemoval        = "in_removal"
	nodeStatusRemoved          = "removed"
	nodeStatusRemovedFailed    = "removed_failed"
)

// RemovalProgress is the control plane's account of a removal's first step. Done
// is the one field that decides anything: the step is finished when it says so,
// and the counts are for reporting.
type RemovalProgress struct {
	Done       bool   `json:"done"`
	Total      int    `json:"total"`
	Completed  int    `json:"completed"`
	Failed     int    `json:"failed"`
	Message    string `json:"message"`
	NodeStatus string `json:"node_status"`
	// LiveDrain is set while the removal moves the node's data off it as it
	// serves, before the control plane shuts it down itself: pending, then
	// draining and drained. The node must not be shut down before
	// prepare-removal then, or the drain never runs. Empty for a removal
	// that rebuilds the node's data from parity, and on a control plane
	// without live drain.
	LiveDrain string `json:"live_drain"`
}

// RemovalAdmission is the control plane's answer to whether a node may be
// removed, asked without starting the removal.
type RemovalAdmission struct {
	Admitted bool   `json:"admitted"`
	Reason   string `json:"reason"`
}

// DrainVerification is whether the node still hosts anything, and what.
type DrainVerification struct {
	Drained   bool     `json:"drained"`
	Lvols     []string `json:"lvols"`
	Snapshots []string `json:"snapshots"`
}

// RestartParams are what the control plane's restart endpoint takes. Three
// actions use it and each fills a different subset: a plain Restart passes only
// the two flags, a Migrate passes the target's address and any drives being
// bound on it, and a HostMaintenance passes neither address nor drives because
// the node is coming back on the host it left.
type RestartParams struct {
	// NodeAddress is the per-pod DNS name the control plane resolves itself. A
	// name that does not resolve makes the restart fail inside the control plane,
	// whose response is to reset the node to offline, which is why the migration
	// blocks on the EndpointSlice before this is sent (§5.4).
	NodeAddress    string   `json:"node_address,omitempty"`
	Force          bool     `json:"force,omitempty"`
	ReattachVolume bool     `json:"reattach_volume,omitempty"`
	NewSsdPcie     []string `json:"new_ssd_pcie,omitempty"`

	// SpdkImage and SpdkProxyImage are the images to start the node on, the
	// node's desired ones (design-release-upgrade.md §5.2). Empty keeps the
	// images the control plane last started it with.
	SpdkImage      string `json:"spdk_image,omitempty"`
	SpdkProxyImage string `json:"spdk_proxy_image,omitempty"`
}

// TaskReading is a control-plane task as far as a node reads it.
type TaskReading struct {
	Status string `json:"status"`
	Retry  int32  `json:"retry"`
	Result string `json:"function_result"`
}

// ControlPlane is everything the two reconcilers in this package ask of the
// simplyblock control plane.
type ControlPlane interface {
	// AddNode adds every storage node of one worker at once and is not
	// idempotent, which is why the provisioning machine claims its slot in
	// Kubernetes before calling it (§4.2). It returns the ID of the task doing the
	// add, which is the existing task while one for the worker is still alive.
	AddNode(ctx context.Context, clusterID string, params utils.StorageNodeSetAddParams) (string, error)

	// Task reads one control-plane task by its ID.
	Task(ctx context.Context, clusterID, taskID string) (TaskReading, error)

	// StorageNodes are the cluster's nodes as the control plane reports them,
	// which is what adoption matches against and what the fallback of every
	// completion condition reads. It is the poll behind the storage-node stream.
	StorageNodes(ctx context.Context, clusterID string) ([]NodeReading, error)

	// StorageNode reads one node by its UUID. A node the control plane no longer
	// knows about reports false rather than an error, because a stored UUID that
	// has gone is the ordinary answer after a cluster was reset.
	StorageNode(ctx context.Context, clusterID, nodeID string) (NodeReading, bool, error)

	// The five node actions. Each must tolerate a repeat, because a step
	// recorded without its call having fired re-issues it (§7.2).
	Suspend(ctx context.Context, clusterID, nodeID string) error
	Resume(ctx context.Context, clusterID, nodeID string) error
	//
	// ShutdownNode's force lets the shutdown past the control plane's resource
	// floors and shutdown preconditions, which it otherwise refuses with 409.
	ShutdownNode(ctx context.Context, clusterID, nodeID string, force bool) error
	// ShutdownNodeForRemoval is the shutdown of a removal. acceptFloorLoss lets
	// it past the resource floors only: every other precondition still refuses
	// it with 409, unlike ShutdownNode's force.
	ShutdownNodeForRemoval(ctx context.Context, clusterID, nodeID string, acceptFloorLoss bool) error
	RestartNode(ctx context.Context, clusterID, nodeID string, params RestartParams) error

	// Promote is the migration's last control-plane call and the one that cannot
	// be undone: it activates the target host's devices, fails and migrates the
	// origin host's, starts a rebalance, and re-homes the logical volumes (§9).
	Promote(ctx context.Context, clusterID, nodeID string) error

	// PrepareRemoval is the removal's first step: the control plane admits the
	// node, marks it pending_removal, shuts it down if it is still running, and
	// rebuilds its devices onto the peers. A refused admission is a 4xx and
	// changes nothing, and from pending_removal on there is no way back. A
	// repeat is a no-op while the step runs. force lets the admission past the
	// control plane's resource floors, as ShutdownNode's does: the cluster loses
	// fault tolerance until it grows again.
	PrepareRemoval(ctx context.Context, clusterID, nodeID string, force bool) error

	// RemovalAdmission asks the removal's admission (fault-tolerance headroom,
	// failure-domain balance, replica relocation, active tasks) without
	// starting the removal, which is what lets the drain ask it while the
	// node still serves. offered is false on a control plane that has no such
	// check, which answers the request 404.
	RemovalAdmission(ctx context.Context, clusterID, nodeID string) (answer RemovalAdmission, offered bool, err error)

	// RemovalProgress is how far PrepareRemoval's device rebuild has got.
	RemovalProgress(ctx context.Context, clusterID, nodeID string) (RemovalProgress, error)

	// VerifyDrained is the control plane's own answer to whether the node still
	// hosts a volume or a snapshot. It moves nothing.
	VerifyDrained(ctx context.Context, clusterID, nodeID string) (DrainVerification, error)

	// RemoveNode is the drain's last step. A 404 is success: a node the control
	// plane no longer knows about is a node that has been removed, and a retry
	// after a lost response is the common way to arrive there (§8.2). force is
	// PrepareRemoval's: the DELETE applies the same admission, so a removal
	// forced past the floors on one call has to be forced on the other.
	RemoveNode(ctx context.Context, clusterID, nodeID string, force bool) error

	// StoragePools are the cluster's pools, which is the list a drain walks to
	// find the volumes on one node.
	StoragePools(ctx context.Context, clusterID string) ([]webapi.StoragePoolInfo, error)

	// PoolVolumes are the volumes of one pool. The control plane offers no
	// per-node volume list, so a drain reads every pool and keeps the volumes
	// whose node is the one being removed.
	PoolVolumes(ctx context.Context, clusterID, poolID string) ([]webapi.VolumeInfo, error)

	// DeleteVolume removes one volume, which verification does to the system
	// volumes a drain skipped. A 404 is success, for the reason RemoveNode's is.
	DeleteVolume(ctx context.Context, clusterID, poolID, volumeID string) error
}

// httpControlPlane is the ControlPlane the operator runs with: one method per
// endpoint of §12, over a client whose address comes from the ControlPlane object.
type httpControlPlane struct {
	// client is the startup client, built from the environment. It is what a
	// call uses until the ControlPlane publishes an endpoint.
	client *webapi.Client

	// resolve answers where the control plane is, per call. Nil means the
	// startup client is the only one.
	resolve controlplane.EndpointResolver

	// mu guards resolved, which is rebuilt when the published endpoint changes.
	mu       sync.Mutex
	resolved *webapi.Client
}

// NewControlPlane returns the HTTP-backed control-plane surface.
//
// The resolver may be nil, which is what a test passes: calls then go to the
// startup client and nothing reads a ControlPlane object.
func NewControlPlane(resolve controlplane.EndpointResolver) ControlPlane {
	return &httpControlPlane{client: webapi.NewClient(), resolve: resolve}
}

func (c *httpControlPlane) AddNode(
	ctx context.Context, clusterID string, params utils.StorageNodeSetAddParams,
) (string, error) {
	body, err := c.call(ctx, http.MethodPost,
		fmt.Sprintf("/api/v2/clusters/%s/storage-nodes", clusterID), params)
	if err != nil {
		return "", err
	}
	var taskID string
	if err := json.Unmarshal(body, &taskID); err != nil {
		return "", fmt.Errorf("read the add's task id: %w", err)
	}
	return taskID, nil
}

func (c *httpControlPlane) Task(
	ctx context.Context, clusterID, taskID string,
) (TaskReading, error) {
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/tasks/%s", clusterID, taskID), nil)
	if err != nil {
		return TaskReading{}, err
	}
	var task TaskReading
	if err := json.Unmarshal(body, &task); err != nil {
		return TaskReading{}, fmt.Errorf("read task %s: %w", taskID, err)
	}
	return task, nil
}

func (c *httpControlPlane) StorageNodes(
	ctx context.Context, clusterID string,
) ([]NodeReading, error) {
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/", clusterID), nil)
	if err != nil {
		return nil, err
	}
	var nodes []NodeReading
	if err := json.Unmarshal(body, &nodes); err != nil {
		return nil, fmt.Errorf("read the storage node list: %w", err)
	}
	return nodes, nil
}

func (c *httpControlPlane) StorageNode(
	ctx context.Context, clusterID, nodeID string,
) (NodeReading, bool, error) {
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s", clusterID, nodeID), nil)
	var refusal *ControlPlaneError
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return NodeReading{}, false, nil
	}
	if err != nil {
		return NodeReading{}, false, err
	}
	var node NodeReading
	if err := json.Unmarshal(body, &node); err != nil {
		return NodeReading{}, false, fmt.Errorf("read storage node %s: %w", nodeID, err)
	}
	return node, true, nil
}

func (c *httpControlPlane) Suspend(ctx context.Context, clusterID, nodeID string) error {
	return c.post(ctx, c.nodePath(clusterID, nodeID, "suspend"), nil)
}

func (c *httpControlPlane) Resume(ctx context.Context, clusterID, nodeID string) error {
	return c.post(ctx, c.nodePath(clusterID, nodeID, "resume"), nil)
}

// ShutdownNode sends force as a query parameter, which is where the control
// plane's shutdown endpoint reads it; it takes no body.
func (c *httpControlPlane) ShutdownNode(ctx context.Context, clusterID, nodeID string, force bool) error {
	path := c.nodePath(clusterID, nodeID, "shutdown")
	if force {
		path += "?force=true"
	}
	return c.post(ctx, path, nil)
}

// ShutdownNodeForRemoval sends acceptFloorLoss as accept_floor_loss in the
// query, which is where the control plane's shutdown endpoint reads it. A
// control plane older than that parameter ignores it and judges the shutdown
// as an unforced one, floors included.
func (c *httpControlPlane) ShutdownNodeForRemoval(
	ctx context.Context, clusterID, nodeID string, acceptFloorLoss bool,
) error {
	path := c.nodePath(clusterID, nodeID, "shutdown")
	if acceptFloorLoss {
		path += "?accept_floor_loss=true"
	}
	return c.post(ctx, path, nil)
}

func (c *httpControlPlane) RestartNode(
	ctx context.Context, clusterID, nodeID string, params RestartParams,
) error {
	return c.post(ctx, c.nodePath(clusterID, nodeID, "restart"), params)
}

// PrepareRemoval sends force as force_remove in the query, which is where the
// control plane reads it, and states it either way: false is what the control
// plane defaults to, so an unforced removal reads the same as before.
func (c *httpControlPlane) PrepareRemoval(ctx context.Context, clusterID, nodeID string, force bool) error {
	return c.post(ctx, c.nodePath(clusterID, nodeID, "prepare-removal")+forceRemoveQuery(force), nil)
}

// forceRemoveQuery is the query the two removal calls carry their force in.
func forceRemoveQuery(force bool) string {
	return fmt.Sprintf("?force_remove=%t", force)
}

func (c *httpControlPlane) RemovalAdmission(
	ctx context.Context, clusterID, nodeID string,
) (RemovalAdmission, bool, error) {
	body, err := c.call(ctx, http.MethodGet, c.nodePath(clusterID, nodeID, "removal-admission"), nil)
	var refusal *ControlPlaneError
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return RemovalAdmission{}, false, nil
	}
	if err != nil {
		return RemovalAdmission{}, false, err
	}
	var answer RemovalAdmission
	if err := json.Unmarshal(body, &answer); err != nil {
		return RemovalAdmission{}, false, fmt.Errorf("read the removal admission of node %s: %w", nodeID, err)
	}
	return answer, true, nil
}

func (c *httpControlPlane) RemovalProgress(
	ctx context.Context, clusterID, nodeID string,
) (RemovalProgress, error) {
	body, err := c.call(ctx, http.MethodGet, c.nodePath(clusterID, nodeID, "prepare-removal"), nil)
	if err != nil {
		return RemovalProgress{}, err
	}
	var progress RemovalProgress
	if err := json.Unmarshal(body, &progress); err != nil {
		return RemovalProgress{}, fmt.Errorf("read the removal progress of node %s: %w", nodeID, err)
	}
	return progress, nil
}

func (c *httpControlPlane) VerifyDrained(
	ctx context.Context, clusterID, nodeID string,
) (DrainVerification, error) {
	body, err := c.call(ctx, http.MethodPost, c.nodePath(clusterID, nodeID, "verify-drained"), nil)
	if err != nil {
		return DrainVerification{}, err
	}
	var verification DrainVerification
	if err := json.Unmarshal(body, &verification); err != nil {
		return DrainVerification{}, fmt.Errorf("read the drain verification of node %s: %w",
			nodeID, err)
	}
	return verification, nil
}

func (c *httpControlPlane) Promote(ctx context.Context, clusterID, nodeID string) error {
	return c.post(ctx, c.nodePath(clusterID, nodeID, "promote"), nil)
}

// RemoveNode forces the removal only when asked to. The drain has already moved
// every volume off the node and verified there are none left, so a removal the
// control plane refuses is one of its own admission checks saying the cluster
// cannot afford to lose this node, which is an answer to report rather than to
// override (§8.2), unless the operation's spec.force says the loss is accepted.
func (c *httpControlPlane) RemoveNode(ctx context.Context, clusterID, nodeID string, force bool) error {
	err := c.delete(ctx, fmt.Sprintf(
		"/api/v2/clusters/%s/storage-nodes/%s%s", clusterID, nodeID, forceRemoveQuery(force)))
	return ignoreGone(err)
}

func (c *httpControlPlane) StoragePools(
	ctx context.Context, clusterID string,
) ([]webapi.StoragePoolInfo, error) {
	body, err := c.call(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s/storage-pools/", clusterID), nil)
	if err != nil {
		return nil, err
	}
	var pools []webapi.StoragePoolInfo
	if err := json.Unmarshal(body, &pools); err != nil {
		return nil, fmt.Errorf("read the storage pool list: %w", err)
	}
	return pools, nil
}

func (c *httpControlPlane) PoolVolumes(
	ctx context.Context, clusterID, poolID string,
) ([]webapi.VolumeInfo, error) {
	body, err := c.call(ctx, http.MethodGet, fmt.Sprintf(
		"/api/v2/clusters/%s/storage-pools/%s/volumes/", clusterID, poolID), nil)
	if err != nil {
		return nil, err
	}
	var volumes []webapi.VolumeInfo
	if err := json.Unmarshal(body, &volumes); err != nil {
		return nil, fmt.Errorf("read the volumes of pool %s: %w", poolID, err)
	}
	return volumes, nil
}

func (c *httpControlPlane) DeleteVolume(
	ctx context.Context, clusterID, poolID, volumeID string,
) error {
	err := c.delete(ctx, fmt.Sprintf(
		"/api/v2/clusters/%s/storage-pools/%s/volumes/%s/", clusterID, poolID, volumeID))
	return ignoreGone(err)
}

// nodePath is the action endpoint of one node. The segments keep the control
// plane's own lowercase spelling, because a URL is its vocabulary rather than
// this group's.
func (c *httpControlPlane) nodePath(clusterID, nodeID, action string) string {
	return fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/%s", clusterID, nodeID, action)
}

// post issues a call whose body is not read, which every action endpoint is.
func (c *httpControlPlane) post(ctx context.Context, path string, body any) error {
	_, err := c.call(ctx, http.MethodPost, path, body)
	return err
}

func (c *httpControlPlane) delete(ctx context.Context, path string) error {
	_, err := c.call(ctx, http.MethodDelete, path, nil)
	return err
}

// call performs one request and turns a non-2xx into a ControlPlaneError carrying
// the status and the body, which is what makes a refusal visible in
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

// ignoreGone reads a 404 as success. A thing the control plane no longer knows
// about is the outcome the delete asked for, reached either by this call's own
// lost response or by somebody else (§8.2).
func ignoreGone(err error) error {
	var refusal *ControlPlaneError
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// ControlPlaneError is a request the control plane refused. It carries the status
// and the whole body, because the body is where the control plane says why, and
// refusalReason reads it whole. Error carries only the control plane's message
// from it, through webapi.ErrorDetail, because the text reaches events and status.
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
