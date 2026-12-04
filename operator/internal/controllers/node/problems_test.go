package node

// A fence loop keeps a node's client port for an lvstore fenced for as long as
// SPDK keeps fencing it again, so it is a condition on the StorageNode rather
// than an event that expires within the hour (design-control-plane-event-bridge
// §6.3, §6.4). It is read from the cluster the control plane reports.

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
)

// clusterReading is a synced cluster stream holding one cluster.
type clusterReading struct{ dto subscriptions.ClusterDTO }

func (c *clusterReading) SyncedRoot() bool { return true }

func (c *clusterReading) Lookup(id string) (subscriptions.ClusterDTO, bool) {
	return c.dto, id == c.dto.ID
}

func fencing(loops ...subscriptions.FenceLoop) *clusterReading {
	return &clusterReading{dto: subscriptions.ClusterDTO{ID: opsClusterID, FenceLoops: &loops}}
}

func loopOn(until time.Time, nodeIDs ...string) subscriptions.FenceLoop {
	return subscriptions.FenceLoop{LVStore: "LVS_4033", NodeIDs: nodeIDs, Until: until}
}

func fenceEvents(r *StorageNodeReconciler) []string {
	var out []string
	for _, e := range phaseEvents(r) {
		if strings.Contains(e, problems.PortFenceLoop) {
			out = append(out, e)
		}
	}
	return out
}

func TestANodeInAFenceLoopHasAnOpenConditionAndOneWarning(t *testing.T) {
	r, _ := onlineNode(t)
	r.Clusters = fencing(loopOn(time.Now().Add(10*time.Minute), opsNodeID, opsPeerID))

	settle(t, r)
	settle(t, r)

	c := meta.FindStatusCondition(nodeRead(t, r.Client).Status.Conditions, problems.PortFenceLoop)
	if c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "LVS_4033") {
		t.Fatalf("condition %+v", c)
	}
	got := fenceEvents(r)
	if len(got) != 1 || !strings.HasPrefix(got[0], "Warning "+problems.PortFenceLoop+" ") {
		t.Errorf("events %q, want one warning", got)
	}
}

func TestAFenceLoopOnOtherNodesIsNotThisNodes(t *testing.T) {
	r, _ := onlineNode(t)
	r.Clusters = fencing(loopOn(time.Now().Add(10*time.Minute), opsPeerID))

	settle(t, r)

	if c := meta.FindStatusCondition(nodeRead(t, r.Client).Status.Conditions, problems.PortFenceLoop); c != nil {
		t.Errorf("condition %+v for another node's loop", c)
	}
}

// Nothing reports a loop stopping: its end passing is what resolves it.
func TestAFenceLoopWhoseEndPassedIsResolved(t *testing.T) {
	r, _ := onlineNode(t)
	r.Clusters = fencing(loopOn(time.Now().Add(10*time.Minute), opsNodeID))
	settle(t, r)
	phaseEvents(r)
	r.Clusters = fencing(loopOn(time.Now().Add(-time.Second), opsNodeID))

	settle(t, r)

	c := meta.FindStatusCondition(nodeRead(t, r.Client).Status.Conditions, problems.PortFenceLoop)
	if c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("condition %+v, want resolved", c)
	}
	got := fenceEvents(r)
	if len(got) != 1 || !strings.HasPrefix(got[0], "Normal "+problems.PortFenceLoop+"Resolved ") {
		t.Errorf("events %q, want one resolve", got)
	}
}

// No cluster reading, or one from a control plane that does not report fence
// loops, says nothing about them: an open condition stays.
func TestNoFenceLoopReadingLeavesTheConditionAlone(t *testing.T) {
	r, _ := onlineNode(t)
	r.Clusters = fencing(loopOn(time.Now().Add(10*time.Minute), opsNodeID))
	settle(t, r)
	phaseEvents(r)
	r.Clusters = &clusterReading{dto: subscriptions.ClusterDTO{ID: opsClusterID}}

	settle(t, r)

	c := meta.FindStatusCondition(nodeRead(t, r.Client).Status.Conditions, problems.PortFenceLoop)
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("condition %+v, want still open", c)
	}
	if got := fenceEvents(r); len(got) != 0 {
		t.Errorf("events %q, want none", got)
	}
}
