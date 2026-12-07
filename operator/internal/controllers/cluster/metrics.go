// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The metrics the operator publishes about storage clusters and the operations
// performed against them.
//
// They exist because an operation that walks twenty nodes and holds the
// cluster's lock for an hour has to be measurable as more than a changing
// status.message. Three of them answer questions nothing else in the design
// can:
//
//   - operation_active_state is the alert for a leaked lock. The release paths
//     are idempotent and run from three places precisely because a lock held by
//     a terminal operation would block the cluster forever, and a gauge is how
//     that is noticed rather than reported.
//   - rolling_restart_peer_hold_seconds makes the peer hold a measurement
//     rather than an anecdote, which is what decides whether it should
//     eventually carry a timeout.
//   - operation_step_deadline_exceeded_total distinguishes an operation still
//     working from one that stopped.
//
// Every series carries `cluster`, matching the rebalancer's existing
// convention, so one dashboard covers a multi-cluster deployment.
//
// design-storagecluster.md §10.2 is the specification.

package cluster

import (
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// operationBuckets span the range a cluster operation actually takes: an
// activate that returns in seconds, a restart in minutes, and a rolling restart
// over a large fleet in hours. A linear set would put every interesting
// operation in one bucket.
var operationBuckets = prometheus.ExponentialBuckets(1, 3, 10)

var (
	operationDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "simplyblock_storagecluster_operation_duration_seconds",
			Help:    "How long an operation took, from acquiring the cluster's lock to a terminal phase.",
			Buckets: operationBuckets,
		},
		[]string{"cluster", "action", "result"},
	)

	operationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_storagecluster_operations_total",
			Help: "Operations that reached a terminal phase, by succeeded, failed, and aborted.",
		},
		[]string{"cluster", "action", "result"},
	)

	operationStepDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "simplyblock_storagecluster_operation_step_duration_seconds",
			Help:    "How long one step of an operation took, which is where a slow operation is actually slow.",
			Buckets: operationBuckets,
		},
		[]string{"cluster", "action", "step"},
	)

	operationStepDeadlineExceededTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_storagecluster_operation_step_deadline_exceeded_total",
			Help: "Steps that ran out of time, including those that expired while the operator was down.",
		},
		[]string{"cluster", "action", "step"},
	)

	operationLockWaitSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "simplyblock_storagecluster_operation_lock_wait_seconds",
			Help:    "How long an operation spent Pending behind another operation's lock.",
			Buckets: operationBuckets,
		},
		[]string{"cluster", "action"},
	)

	operationActiveState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_operation_active_state",
			Help: "1 while the cluster's status.activeOpsRef is set, so a lock held by a finished operation is visible.",
		},
		[]string{"cluster"},
	)

	rollingRestartPeerHoldSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "simplyblock_storagecluster_rolling_restart_peer_hold_seconds",
			Help:    "How long a rolling restart held before a node, waiting for its peers to come back online.",
			Buckets: operationBuckets,
		},
		[]string{"cluster"},
	)

	rollingRestartNodeIndex = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_rolling_restart_node_index_count",
			Help: "The walk's position in its node list, against rolling_restart_node_count, so progress is graphable.",
		},
		[]string{"cluster"},
	)

	rollingRestartNodesCurrentTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_storagecluster_rolling_restart_nodes_current_total",
			Help: "Nodes an OutOfDate rolling restart passed over because they already ran their desired images.",
		},
		[]string{"cluster"},
	)

	rollingRestartImageMismatchTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_storagecluster_rolling_restart_image_mismatch_total",
			Help: "Restarts after which a node came back on images other than its desired ones.",
		},
		[]string{"cluster"},
	)

	rollingRestartNodeCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_rolling_restart_node_count",
			Help: "How many nodes the running walk covers. Absent when no rolling restart is in flight.",
		},
		[]string{"cluster"},
	)

	// problemOpen is 1 for each problem open on a cluster or its objects
	// (design-control-plane-event-bridge.md §6.5), and has no series once it
	// closes. It is the operator's own view, for a Prometheus that scrapes the
	// operator but not the control plane.
	problemOpen = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_problem_state",
			Help: "1 while a problem is open on a StorageCluster or one of its objects; the series is removed once it is resolved.",
		},
		[]string{"namespace", "cluster", "kind", "name", "type", "severity"},
	)

	clusterPhaseState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_phase_state",
			Help: "1 for the cluster's current phase and 0 for the rest, so a cluster stuck in Creating is alertable.",
		},
		[]string{"cluster", "phase"},
	)

	// superclusterMembers counts a supercluster's members by whether
	// placement may choose them. The notServing series is the alert that a
	// supercluster runs on fewer members than it was built with.
	superclusterMembers = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_supercluster_member_count",
			Help: "Members of a supercluster by state: eligible, cordoned (placement disabled), or notServing.",
		},
		[]string{"namespace", "supercluster", "state"},
	)

	superclusterCapacityBytes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_supercluster_capacity_bytes",
			Help: "A supercluster's members' combined total, used, and provisioned bytes.",
		},
		[]string{"namespace", "supercluster", "kind"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		operationDurationSeconds,
		operationsTotal,
		operationStepDurationSeconds,
		operationStepDeadlineExceededTotal,
		operationLockWaitSeconds,
		operationActiveState,
		rollingRestartPeerHoldSeconds,
		rollingRestartNodeIndex,
		rollingRestartNodeCount,
		rollingRestartNodesCurrentTotal,
		rollingRestartImageMismatchTotal,
		clusterPhaseState,
		problemOpen,
		superclusterMembers,
		superclusterCapacityBytes,
	)
}

// observeSupercluster publishes a supercluster's member states and combined
// capacity. Every state is written on every pass, so a state that drops to
// zero reads as zero rather than as its last nonzero value, and a capacity the
// status no longer reports is removed rather than left at its last value.
func observeSupercluster(supercluster *simplyblockv1alpha2.StorageCluster, rollup superclusterRollup) {
	counts := map[string]float64{"eligible": 0, "cordoned": 0, "notServing": 0}
	for _, row := range rollup.Members {
		switch {
		case row.PlacementEligible:
			counts["eligible"]++
		case isServing(row.Phase):
			counts["cordoned"]++
		default:
			counts["notServing"]++
		}
	}
	for state, n := range counts {
		superclusterMembers.WithLabelValues(supercluster.Namespace, supercluster.Name, state).Set(n)
	}

	var total, used, provisioned *int64
	if c := rollup.Capacity; c != nil {
		total, used, provisioned = c.TotalBytes, c.UsedBytes, c.ProvisionedBytes
	}
	for kind, v := range map[string]*int64{"total": total, "used": used, "provisioned": provisioned} {
		if v == nil {
			superclusterCapacityBytes.DeleteLabelValues(supercluster.Namespace, supercluster.Name, kind)
			continue
		}
		superclusterCapacityBytes.WithLabelValues(supercluster.Namespace, supercluster.Name, kind).Set(float64(*v))
	}
}

// forgetSupercluster removes a deleted supercluster's series.
func forgetSupercluster(key types.NamespacedName) {
	labels := prometheus.Labels{"namespace": key.Namespace, "supercluster": key.Name}
	superclusterMembers.DeletePartialMatch(labels)
	superclusterCapacityBytes.DeletePartialMatch(labels)
}
