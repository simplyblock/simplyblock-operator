// What the bridge does with each control-plane log entry, counted, and how
// often it could not read a stretch of a log (design-control-plane-event-bridge.md
// §10). Both are the StorageCluster's, whose log it is: the names follow the
// operator's rule, simplyblock_<entity>_<item>_<agg> (design-crd-model.md §7.12).
//
// They exist to judge the forwarding rules on a real cluster before any is
// loosened: how much is dropped by rule, how much a busy object loses to the
// rate limit, and how often an entry finds no object of its own.

package eventbridge

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The outcomes of an entry.
const (
	// outcomeForwarded is an event on the object the entry is about.
	outcomeForwarded = "forwarded"
	// outcomeToCluster is an event on the cluster for an entry about an
	// object the bridge could not find.
	outcomeToCluster = "forwarded_to_cluster"
	// outcomeDropped is an entry the rules do not forward.
	outcomeDropped = "dropped"
	// outcomeSuppressed is an entry over its object's rate, folded into the
	// object's ControlPlaneEventsSuppressed.
	outcomeSuppressed = "suppressed"
)

// The causes of a gap.
const (
	// gapQueue is a batch the subscription dropped for want of room.
	gapQueue = "queue"
	// gapTail is a stream tail, and a backfill, that did not reach back to the
	// last entry recorded.
	gapTail = "tail"
)

var (
	eventsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_storagecluster_controlplane_events_total",
			Help: "Control-plane log entries read by the event bridge, by what became of them.",
		},
		[]string{"namespace", "cluster", "outcome"},
	)

	gapsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_storagecluster_controlplane_event_gaps_total",
			Help: "Stretches of a control-plane log that may not have been recorded as events, by cause.",
		},
		[]string{"namespace", "cluster", "cause"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(eventsTotal, gapsTotal)
}
