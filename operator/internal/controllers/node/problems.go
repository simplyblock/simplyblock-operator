package node

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
)

// ClusterReading is the part of the cluster stream's cache a node reads.
type ClusterReading interface {
	// SyncedRoot reports whether the stream has delivered its snapshot, so an
	// absent cluster is the control plane's answer rather than a cold cache.
	SyncedRoot() bool
	Lookup(clusterID string) (subscriptions.ClusterDTO, bool)
}

// fenceLoops is what the control plane reports about the cluster's fence
// loops, or nil when there is no reading: no cluster stream, a stream not yet
// synced, or a control plane that does not report them. Nil says nothing about
// the loops, and leaves the condition as it is.
func (r *StorageNodeReconciler) fenceLoops(clusterID string) *[]subscriptions.FenceLoop {
	if r.Clusters == nil || !r.Clusters.SyncedRoot() {
		return nil
	}
	dto, ok := r.Clusters.Lookup(clusterID)
	if !ok {
		return nil
	}
	return dto.FenceLoops
}

// setFenceLoopProblem keeps the PortFenceLoop condition in step with the fence
// loops that keep this node's client ports fenced (design-control-plane-event-
// bridge §6.3). A loop whose reported end has passed is over: nothing reports
// a loop stopping, and a loop still going is reported again before its end.
func setFenceLoopProblem(
	status *simplyblockv1alpha2.StorageNodeStatus, generation int64,
	loops *[]subscriptions.FenceLoop, nodeID string, now time.Time,
) problems.Change {
	if loops == nil || nodeID == "" {
		return problems.Change{}
	}
	var mine []string
	for _, loop := range *loops {
		if loop.Until.After(now) && slices.Contains(loop.NodeIDs, nodeID) {
			mine = append(mine, fmt.Sprintf("%s (until %s)", loop.LVStore, loop.Until.UTC().Format(time.RFC3339)))
		}
	}
	p := problems.Problem{Type: problems.PortFenceLoop, Open: len(mine) > 0}
	if p.Open {
		p.Reason = "SPDKRefencesThePort"
		p.Message = "SPDK fenced this node's client port again after every release, so it is left fenced: " +
			strings.Join(mine, ", ") + ". An I/O on the lvstore keeps failing; look for distrib I/O error events"
	} else {
		p.Message = "no fence loop keeps this node's client ports fenced any more"
	}
	return problems.Set(&status.Conditions, generation, p, metav1.NewTime(now))
}

// conditionReason is a condition's reason: CamelCase letters, digits and
// underscores, as the API validates it.
var conditionReason = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`)

// setCoreDumpsProblem keeps the CoreDumpsNotKept condition in step with what
// the SPDK launcher found of the host's core_pattern as SPDK started
// (operator#1218): open while a crash of SPDK would leave no core its host
// keeps. A reading without it says nothing, and leaves the condition as it
// is.
func setCoreDumpsProblem(
	status *simplyblockv1alpha2.StorageNodeStatus, generation int64, d *subscriptions.CoreDumps, now time.Time,
) problems.Change {
	if d == nil {
		return problems.Change{}
	}
	p := problems.Problem{Type: problems.CoreDumpsNotKept, Open: !d.Capturable}
	if p.Open {
		p.Reason = d.Code
		if !conditionReason.MatchString(p.Reason) {
			p.Reason = "CoresNotKept"
		}
		p.Message = fmt.Sprintf("%s (core_pattern %q): a crash of SPDK on this node leaves no core to read",
			firstNonEmpty(d.Reason, "the SPDK launcher found no place to keep a core"), d.CorePattern)
	} else {
		p.Message = "a crash of SPDK on this node leaves its core on the host at " +
			firstNonEmpty(d.Location, "the host's core directory")
	}
	return problems.Set(&status.Conditions, generation, p, metav1.NewTime(now))
}
