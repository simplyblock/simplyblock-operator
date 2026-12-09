// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The vocabulary of a takeover: what a pass observes about the guests, and the
// small interfaces it acts through.
//
// The interfaces are narrow on purpose. The decisions in this package are
// tested with fakes of each, and the Kubernetes, csi-link, and EndpointSlice
// implementations live where those clients already are.

package mdsfailover

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/simplyblock/atlas/nfsexport"
	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
)

// Guest is one metadata server pod as a pass sees it.
type Guest struct {
	Pod     string
	Ordinal int
	Node    string
	UID     string
	// Instance names one boot of the guest, in the assembledBy format.
	Instance string
	PodIP    string
	// Revision is the pod's controller-revision-hash.
	Revision  string
	Ready     bool
	NodeReady bool
	// NodeSilent is a node whose silence was already measured: the node
	// controller marked it Unknown, its Lease went stale, or it is gone.
	NodeSilent bool
	Deleting   bool
	// HasSession is whether a csi-link session of the pod exists now.
	HasSession bool
	// SessionSince is when that session completed its handshake, zero
	// without one.
	SessionSince time.Time
	// Role and Epoch are the guest's answer to Describe, and zero when it has no
	// session or did not answer.
	Role  nfsexportrpc.Role
	Epoch uint64
}

// Observation is everything one pass decides from.
type Observation struct {
	// Cluster is the storage cluster the metadata server serves.
	Cluster string
	// StatefulSet is the workload's name, and StatefulSetUID seeds the keys.
	StatefulSet    string
	StatefulSetUID string
	// Version is the StatefulSet's resourceVersion, which the record write is
	// conditioned on.
	Version string
	Record  Record
	// StateVolume is the state volume's handle, empty until the workload has
	// recorded one.
	StateVolume    string
	Replicas       int
	UpdateRevision string
	Guests         []Guest
}

// guest returns the named guest.
func (o Observation) guest(pod string) (Guest, bool) {
	for _, g := range o.Guests {
		if g.Pod == pod {
			return g, true
		}
	}
	return Guest{}, false
}

// Observer reads the cluster. Every API read it makes is retried (§7.2), and an
// error it returns means the pass learned nothing.
type Observer interface {
	Observe(ctx context.Context) (Observation, error)
}

// Guests is the link to the guests' MDSService.
type Guests interface {
	Describe(ctx context.Context, pod string) (nfsexportrpc.Description, error)
	Promote(ctx context.Context, pod string, req nfsexportrpc.PromoteRequest) (nfsexportrpc.PromoteResult, error)
}

// Gateway moves the metadata server's one Service endpoint.
type Gateway interface {
	// Withdraw empties the EndpointSlice and has the nodes forget the flows to the
	// address it held. Idempotent: an empty slice asks for nothing. pod is a pod of
	// the StatefulSet, which names its Service.
	Withdraw(ctx context.Context, pod string) error
	// Serve points the EndpointSlice at the pod IP, and has the nodes forget the flows to
	// the address withdrawn or replaced. Idempotent.
	Serve(ctx context.Context, pod, ip string) error
}

// ExportState is the part of an export's status a takeover reads.
type ExportState struct {
	Key         types.NamespacedName
	Pod         string
	AssembledBy string
}

// Exports is the cluster's NFSExports.
type Exports interface {
	// List is every export of the storage cluster that is not being deleted.
	List(ctx context.Context) ([]ExportState, error)
	// Specs is the spec of every export the guest can assemble now, for the host
	// NQN given.
	Specs(ctx context.Context, hostNQN string) ([]nfsexport.Spec, error)
	// Rebind rewrites status.mdsPodName to pod, which hands the export to the
	// existing resync.
	Rebind(ctx context.Context, export types.NamespacedName, pod string) error
}

// Pods deletes a pod, for a demotion and for a planned switchover.
type Pods interface {
	Delete(ctx context.Context, pod string) error
}

// Events is where a takeover's events go.
type Events interface {
	// Driver emits on the SimplyblockDriver.
	Driver(eventType, reason, message string)
	// Exports emits on every NFSExport of the cluster.
	Exports(eventType, reason, message string)
}

// The timings of a pass.
const (
	// detectionWindow is how long the loss conditions hold before a takeover
	// starts, when nothing marked the active's node silent. Short, because the
	// readiness probe has already debounced Unready by 10 to 15 s.
	detectionWindow = 5 * time.Second
	// silentDetectionWindow replaces it when the active's node is silent and
	// its guest has no session: about 25 s after the node's last renewal.
	silentDetectionWindow = 3 * time.Second
	// linkLostWindow replaces it when the active's link was lost while a
	// standby's link, older than that loss, held.
	linkLostWindow = 2 * time.Second
	parallelism    = 8
	// A fence fails while its lvstore has no leader, as after a node reboot:
	// retry fast, and never wait long once the leader is back.
	fenceBackoff    = time.Second
	maxFenceBackoff = 15 * time.Second
)

// Cause is why a takeover started.
type Cause string

const (
	// CauseFirst is the first promotion of a storage cluster's metadata server.
	CauseFirst Cause = "First"
	// CauseDeleted is a pod with a deletion timestamp, the planned case.
	CauseDeleted Cause = "Deleted"
	// CauseLost is an active that vanished for the detection window.
	CauseLost Cause = "Lost"
)

// Result is what a pass asks of its caller: when to look again, and whether
// anything is in progress.
type Result struct {
	RequeueAfter time.Duration
	// Settled is a cluster whose active serves every export and has nothing
	// pending: no takeover, no rollout step, no wait.
	Settled bool
}
