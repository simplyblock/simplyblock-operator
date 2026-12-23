// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The storage-node subscription: it streams a cluster's storage nodes, decodes
// and caches them, and enqueues a reconcile trigger naming the StorageNode
// object each one backs. It lives here rather than in the controller package
// because retrieval, decoding, and caching are the subscription's concerns.
// Writing Kubernetes objects is the reconciler's.
//
// Unlike devices, the stream is per cluster rather than per node: the control
// plane serves every node of a cluster from one route, so a scope is a cluster
// on its own and one stream covers all of its nodes.

package subscriptions

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/event"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
)

// NodeDTO is the operator's view of a control-plane storage node, matching the
// fields the StorageNode reconciler publishes and no others. Unknown fields are
// ignored on decode, so the rest of a node's wire schema costs nothing here.
//
// Every field below was verified present on the list stream's payload, which is
// the completeness requirement a subscription has to meet before a reconciler
// may read it instead of the detail endpoint: the reconciler previously fetched
// one node at a time, and a list DTO thinner than the detail one would have
// silently zeroed whatever it omitted.
type NodeDTO struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	ManagementIP  string `json:"mgmt_ip"`
	HealthCheck   bool   `json:"health_check"`
	Hostname      string `json:"hostname"`
	CPUCount      int32  `json:"cpu_spdk_count"`
	Volumes       int32  `json:"lvols"`
	RPCPort       int32  `json:"rpc_port"`
	LvolPort      int32  `json:"lvol_subsys_port"`
	NVMeOFPort    int32  `json:"nvmf_port"`
	FailureDomain int    `json:"failure_domain"`
	// Socket is the NUMA socket the node runs on, nil from a control plane that
	// does not report it. It is what tells a multi-socket worker's nodes apart.
	Socket *int32 `json:"socket,omitempty"`

	// SecondaryNodeID and TertiaryNodeID are the nodes holding this node's
	// lvstore replicas, empty when it has none.
	SecondaryNodeID string `json:"secondary_node_id"`
	TertiaryNodeID  string `json:"tertiary_node_id"`
	// SpdkImage and SpdkProxyImage are the images the control plane starts the
	// node with, empty from a control plane that does not report them.
	SpdkImage      string `json:"spdk_image"`
	SpdkProxyImage string `json:"spdk_proxy_image"`
	// LastSpdkTermination is the latest end of the node's SPDK process, nil when
	// none was recorded or the control plane does not report it.
	LastSpdkTermination *SpdkTermination `json:"last_spdk_termination,omitempty"`
	// RestartRefused is why the node is parked offline, its restart refused
	// for good, empty when it is not or the control plane does not report it.
	RestartRefused string `json:"restart_refused"`
	// LastRestartRefusal is the control plane's latest answer to a restart of
	// the node that nothing else carries on (sbcli#1924): a refusal for good,
	// of a node parked or handed back online, or a `not now` that says to call
	// again. LastRestartRefusalAt is when it was recorded; never cleared. Empty
	// and nil from a control plane that does not report them.
	LastRestartRefusal   string     `json:"last_restart_refusal"`
	LastRestartRefusalAt *time.Time `json:"last_restart_refusal_at,omitempty"`
	// CoreDumps says whether a crash of the node's SPDK leaves a core its host
	// keeps, nil when the control plane does not report it.
	CoreDumps *CoreDumps `json:"core_dumps,omitempty"`
}

// CoreDumps is what the SPDK launcher found of the host's core_pattern when
// SPDK started: whether a crash's core is kept, where, and why not
// (operator#1218).
type CoreDumps struct {
	Capturable bool `json:"capturable"`
	// Code is Captured, or why not: PipedElsewhere, HandlerUnreadable,
	// DirectoryMissing, PatternUnpredictable, PatternUnreadable, LimitZero.
	Code   string `json:"code"`
	Reason string `json:"reason"`
	// CorePattern is the host's kernel.core_pattern.
	CorePattern string `json:"core_pattern"`
	// Kind is pipe, path or cwd: where the pattern sends a core.
	Kind      string `json:"kind"`
	CoreLimit string `json:"core_limit"`
	// Location is where the host keeps the cores, "" when it keeps none.
	Location  string `json:"location"`
	CheckedAt string `json:"checked_at"`
}

// SpdkTermination is one end of a node's SPDK process as the control plane
// recorded and classified it (design-spdk-termination-capture.md §8.2).
type SpdkTermination struct {
	ID         string `json:"id"`
	EndedAt    string `json:"ended_at"`
	Category   string `json:"category"`
	Cause      string `json:"cause"`
	Detail     string `json:"detail"`
	Planned    bool   `json:"planned"`
	KillReason string `json:"kill_reason"`
	// ExitCode is -1 when the container's exit code was not read.
	ExitCode int32 `json:"exit_code"`
	// ImageID is the image the process ran, as the runtime reported it:
	// "<repository>@sha256:<digest>" from containerd, possibly with a
	// "docker-pullable://" prefix, or "sha256:<id>" alone.
	ImageID string `json:"image_id"`
	// Core is the core file the node agent found, as the agent sees it.
	Core string `json:"core"`
	// CoreAnalysis is what gdb read from the core, as the SPDK launcher ran it
	// when the process ended; nil when the end left none.
	CoreAnalysis *CoreAnalysis `json:"core_analysis,omitempty"`
}

// CoreAnalysis is what the SPDK launcher's gdb read from a crash's core.
type CoreAnalysis struct {
	// State is "missing" for a crash that left no core the launcher could
	// read, and "analyzed" or "failed" otherwise.
	State string `json:"state"`
	// Signal is the signal the process died of, such as SIGSEGV.
	Signal string `json:"signal"`
	// Frames are the faulting thread's top frames, innermost first.
	Frames []string `json:"frames"`
	// File is the full gdb output on the worker.
	File string `json:"file"`
	// Message says why nothing was read, for a failed analysis, and why there
	// is no core, for a missing one.
	Message string `json:"message"`
}

// NodeSubscription streams a cluster's storage nodes, decodes them into an
// in-memory cache, and enqueues a reconcile trigger naming the affected
// StorageNode object. It performs no Kubernetes writes. A reconciler consumes
// its cache ([NodeSubscription.Lookup]) and trigger channel
// ([NodeSubscription.Triggers]).
//
// The control plane knows nothing of Kubernetes object names, so the
// subscription keeps the backend-node-id-to-object mapping that the StorageNode
// controller registers once it has adopted a backend node. That is what lets
// Ingest name an object without reading the API, which it must do without
// blocking: it runs on the stream goroutine.
type NodeSubscription struct {
	*Cache[NodeDTO]
	NodeRegistry

	ch chan event.GenericEvent
}

// NewNodeSubscription returns a storage-node subscription. It is told no
// namespace: a StorageNode object already exists before its backend node is
// adopted, so the object it belongs to is supplied by RegisterNode rather than
// derived from an id.
func NewNodeSubscription() *NodeSubscription {
	return &NodeSubscription{
		Cache:        NewCache(func(n NodeDTO) string { return n.ID }),
		NodeRegistry: newNodeRegistry(),
		ch:           make(chan event.GenericEvent, 1024),
	}
}

// Name implements cpinformer.Subscription.
func (s *NodeSubscription) Name() string { return "storagenode" }

// Path implements cpinformer.Subscription: nodes are scoped per cluster. One
// stream carries every node of the cluster, so the scope has a single element.
func (s *NodeSubscription) Path(scope cpinformer.Scope) string {
	return fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/", scope[0])
}

// Ingest implements cpinformer.Subscription: it decodes the event into the
// cache, then enqueues a reconcile trigger for each affected node's StorageNode
// object. It performs no API I/O, so it never stalls the stream loop.
func (s *NodeSubscription) Ingest(ctx context.Context, ev cpinformer.Event) error {
	return s.Cache.Ingest(ev, func(_ cpinformer.Scope, nodeID string, _ bool) {
		// A node that left the cluster still has a CR, and only a reconcile can
		// decide what that CR should now say, so its disappearance is triggered
		// as readily as its arrival.
		s.enqueue(ctx, nodeID)
	})
}

// enqueue pushes a reconcile trigger naming the node's StorageNode object,
// giving up only on shutdown rather than dropping it when the channel is full
// (see [cpinformer.Subscription] on why waiting is the right side to err on).
//
// A node with no registered object yields no trigger: the operator either has
// not adopted it yet, or it belongs to a cluster this operator does not manage.
// Adoption is followed by a reconcile of its own, so nothing is lost.
func (s *NodeSubscription) enqueue(ctx context.Context, nodeID string) {
	key, ok := s.node(nodeID)
	if !ok {
		return
	}
	sn := &simplyblockv1alpha2.StorageNode{}
	sn.SetNamespace(key.Namespace)
	sn.SetName(key.Name)
	select {
	case s.ch <- event.GenericEvent{Object: sn}:
	case <-ctx.Done():
	}
}

// Triggers is the reconcile-trigger channel, which the reconciler attaches via
// source.Channel. Each event names the StorageNode object to reconcile.
func (s *NodeSubscription) Triggers() <-chan event.GenericEvent { return s.ch }

// Lookup returns the cached node with the given backend id, or ok=false when
// the control plane no longer reports it. It takes the id rather than an object
// key because the reconciler holds the id in the CR's own status, so no reverse
// mapping is needed on the read path.
func (s *NodeSubscription) Lookup(nodeID string) (cpinformer.Scope, NodeDTO, bool) {
	return s.Find(nodeID)
}

var _ cpinformer.Subscription = (*NodeSubscription)(nil)
