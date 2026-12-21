// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The fencing state as gauges. The events of arbitration_events.go and the
// remediation announce each change once, and expire within the hour; a worker
// can stay fenced, an arbiter unable to act, or a remediation blocked, for much
// longer. These gauges hold that state for as long as it lasts, so the
// install's Prometheus can alert on it (controlplane/prometheus_state_rules.go)
// and stop once it is over.
//
// Each is set from the status a pass leaves, on every pass, not from the
// change: a restarted operator starts with empty gauges and a status that
// needs no write, and must still report what is fenced.

package twonode

import (
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The arbiter's states (ArbitrationStatus.State), each its own series.
var arbiterStates = []string{"steady", "deciding", "partitioned", "degraded", "healing"}

// Why arbitration cannot act, each its own series.
const (
	// blockedRecordUnreadable: the control plane's arbitration record cannot
	// be read, so no fence follows a verdict.
	blockedRecordUnreadable = "record_unreadable"
	// blockedNoRecord: the control plane holds no record yet.
	blockedNoRecord = "no_record"
	// blockedNeedsTwoNodes: the cluster does not have exactly two storage
	// nodes.
	blockedNeedsTwoNodes = "needs_two_nodes"
)

var blockedReasons = []string{blockedRecordUnreadable, blockedNoRecord, blockedNeedsTwoNodes}

// The remediation phases, each its own series.
var remediationPhases = []simplyblockv1alpha2.StorageFenceRemediationPhase{
	simplyblockv1alpha2.StorageFenceRemediationPending,
	simplyblockv1alpha2.StorageFenceRemediationBlocked,
	simplyblockv1alpha2.StorageFenceRemediationTainted,
}

var (
	nodeFencedState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_node_fenced_state",
			Help: "1 while the two-node arbiter keeps the worker fenced (the storage-fenced taint); the series is removed once it is let go.",
		},
		[]string{"cluster", "worker"},
	)

	arbitrationState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_arbitration_state",
			Help: "1 for the two-node arbiter's current state (steady, deciding, partitioned, degraded, healing), 0 for the others.",
		},
		[]string{"cluster", "state"},
	)

	arbitrationBlockedState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagecluster_arbitration_blocked_state",
			Help: "1 while two-node arbitration cannot act, by reason (record_unreadable, no_record, needs_two_nodes), 0 otherwise.",
		},
		[]string{"cluster", "reason"},
	)

	remediationPhaseState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "simplyblock_storagefenceremediation_phase_state",
			Help: "1 for the phase the StorageFenceRemediation is in (Pending, Blocked, Tainted), 0 for the others; removed with the remediation.",
		},
		[]string{"remediation", "worker", "phase"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(nodeFencedState, arbitrationState, arbitrationBlockedState, remediationPhaseState)
}

// fencedSet remembers the workers each cluster's gauge has a series for, so a
// worker let go loses its series without the others blinking out first.
type fencedSet struct {
	mu   sync.Mutex
	byCl map[string]map[string]bool
}

var fencedByCluster = &fencedSet{byCl: map[string]map[string]bool{}}

func (f *fencedSet) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byCl = map[string]map[string]bool{}
}

// set makes the cluster's fenced series exactly workers.
func (f *fencedSet) set(cluster string, workers []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := make(map[string]bool, len(workers))
	for _, w := range workers {
		next[w] = true
		nodeFencedState.WithLabelValues(cluster, w).Set(1)
	}
	for w := range f.byCl[cluster] {
		if !next[w] {
			nodeFencedState.DeleteLabelValues(cluster, w)
		}
	}
	if len(next) == 0 {
		delete(f.byCl, cluster)
		return
	}
	f.byCl[cluster] = next
}

// recordArbitration sets the cluster's gauges from the arbitration status. A
// nil status, arbitration off, removes them.
func recordArbitration(cluster string, st *simplyblockv1alpha2.ArbitrationStatus) {
	if st == nil {
		forgetArbitration(cluster)
		return
	}
	fencedByCluster.set(cluster, st.FencedNodes)

	if st.State == "" {
		arbitrationState.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
	} else {
		known := false
		for _, s := range arbiterStates {
			v := 0.0
			if s == st.State {
				v, known = 1, true
			}
			arbitrationState.WithLabelValues(cluster, s).Set(v)
		}
		// A state this operator does not know still shows, as its own series.
		if !known {
			arbitrationState.WithLabelValues(cluster, st.State).Set(1)
		}
	}

	blocked := blockedReason(st.Message)
	for _, reason := range blockedReasons {
		v := 0.0
		if reason == blocked {
			v = 1
		}
		arbitrationBlockedState.WithLabelValues(cluster, reason).Set(v)
	}
}

// blockedReason is why arbitration cannot act, from the status message, or ""
// when it can.
func blockedReason(message string) string {
	switch {
	case strings.HasPrefix(message, msgRecordUnreadable):
		return blockedRecordUnreadable
	case message == msgNoRecord:
		return blockedNoRecord
	case message == msgNeedsTwoNodes:
		return blockedNeedsTwoNodes
	}
	return ""
}

// forgetArbitration removes every arbitration series of the cluster.
func forgetArbitration(cluster string) {
	fencedByCluster.set(cluster, nil)
	arbitrationState.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
	arbitrationBlockedState.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
}

// recordRemediation sets the remediation's phase series.
func recordRemediation(name, worker string, phase simplyblockv1alpha2.StorageFenceRemediationPhase) {
	for _, p := range remediationPhases {
		v := 0.0
		if p == phase {
			v = 1
		}
		remediationPhaseState.WithLabelValues(name, worker, string(p)).Set(v)
	}
}

// forgetRemediation removes the remediation's series.
func forgetRemediation(name string) {
	remediationPhaseState.DeletePartialMatch(prometheus.Labels{"remediation": name})
}
