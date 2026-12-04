package cluster

// A cluster below a resource floor is a problem that lasts, so it is a
// condition that stays until the floors are met again, with one event when it
// opens and one when it is resolved (design-control-plane-event-bridge.md
// §6.3, §6.4). It is read from the control plane's state, never from its log.

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
)

func belowFloor(violations ...string) func(*subscriptions.ClusterDTO) {
	return func(dto *subscriptions.ClusterDTO) {
		v := append([]string{}, violations...)
		dto.FloorViolations = &v
	}
}

func problemEvents(rec *recorder, problemType string) []recordedEvent {
	var out []recordedEvent
	for _, e := range rec.events {
		if e.Reason == problemType || e.Reason == problemType+"Resolved" {
			out = append(out, e)
		}
	}
	return out
}

func TestAClusterBelowAFloorHasAnOpenConditionAndOneWarning(t *testing.T) {
	r, rec := anActiveCluster(t)
	r.Clusters = streamedCluster(belowFloor("nodes online 3 < floor 4 (n+2k)"))

	cluster := reconcileCluster(t, r, 2)

	c := corev1.FindStatusCondition(cluster.Status.Conditions, problems.BelowFloor)
	if c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "nodes online 3 < floor 4") {
		t.Fatalf("condition %+v", c)
	}
	got := problemEvents(rec, problems.BelowFloor)
	if len(got) != 1 || got[0].Reason != problems.BelowFloor {
		t.Errorf("events %+v, want one %s", got, problems.BelowFloor)
	}
}

func TestMeetingTheFloorsAgainResolvesTheCondition(t *testing.T) {
	r, rec := anActiveCluster(t)
	r.Clusters = streamedCluster(belowFloor("nodes online 3 < floor 4 (n+2k)"))
	reconcileCluster(t, r, 1)
	rec.events = nil
	r.Clusters = streamedCluster(belowFloor())

	cluster := reconcileCluster(t, r, 1)

	c := corev1.FindStatusCondition(cluster.Status.Conditions, problems.BelowFloor)
	if c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("condition %+v, want resolved", c)
	}
	got := problemEvents(rec, problems.BelowFloor)
	if len(got) != 1 || got[0].Reason != problems.BelowFloor+"Resolved" {
		t.Errorf("events %+v, want one resolve", got)
	}
}

// A control plane that does not report the floors says nothing about them,
// which is not the same as saying they are met: an open condition stays.
func TestAControlPlaneThatDoesNotReportTheFloorsLeavesTheConditionAlone(t *testing.T) {
	r, rec := anActiveCluster(t)
	r.Clusters = streamedCluster(belowFloor("nodes online 3 < floor 4 (n+2k)"))
	reconcileCluster(t, r, 1)
	rec.events = nil
	r.Clusters = streamedCluster()

	cluster := reconcileCluster(t, r, 1)

	c := corev1.FindStatusCondition(cluster.Status.Conditions, problems.BelowFloor)
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("condition %+v, want still open", c)
	}
	if got := problemEvents(rec, problems.BelowFloor); len(got) != 0 {
		t.Errorf("events %+v, want none", got)
	}
}

func TestAHealthyClusterHasNoFloorCondition(t *testing.T) {
	r, _ := anActiveCluster(t)
	r.Clusters = streamedCluster(belowFloor())

	cluster := reconcileCluster(t, r, 1)

	if c := corev1.FindStatusCondition(cluster.Status.Conditions, problems.BelowFloor); c != nil {
		t.Errorf("condition %+v on a cluster that never was below a floor", c)
	}
}

// fencedNode is a StorageNode of the test cluster with a fence loop open.
func fencedNode(name string) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       simplyblockv1alpha2.StorageNodeSpec{ClusterRef: testClusterName},
		Status: simplyblockv1alpha2.StorageNodeStatus{Conditions: []metav1.Condition{{
			Type: problems.PortFenceLoop, Status: metav1.ConditionTrue, Reason: "SPDKRefencesThePort",
			Message: "LVS_4033 fenced", LastTransitionTime: metav1.Now(),
		}}},
	}
}

// The cluster lists every open problem of its own and of its nodes (§6.5).
func TestTheClusterListsItsOwnAndItsNodesOpenProblems(t *testing.T) {
	rec := &recorder{}
	other := fencedNode("elsewhere")
	other.Spec.ClusterRef = "another-cluster"
	r := newClusterReconciler(t, &fakeControlPlane{}, rec, newTestCluster(), fencedNode("node-a"), other)
	r.Clusters = streamedCluster(belowFloor("nodes online 3 < floor 4 (n+2k)"))

	cluster := reconcileCluster(t, r, 2)

	open := cluster.Status.OpenProblems
	if open == nil || open.Count != 2 || open.Critical != 2 {
		t.Fatalf("open problems %+v, want the floor and node-a's fence loop", open)
	}
	seen := map[string]bool{}
	for _, item := range open.Items {
		seen[item.Kind+"/"+item.Name+"/"+item.Type] = true
	}
	if !seen["StorageCluster/"+testClusterName+"/"+problems.BelowFloor] || !seen["StorageNode/node-a/"+problems.PortFenceLoop] {
		t.Errorf("items %+v", open.Items)
	}
	if got := testutil.ToFloat64(problemOpen.WithLabelValues(
		testNamespace, testClusterName, "StorageNode", "node-a", problems.PortFenceLoop, "Critical")); got != 1 {
		t.Errorf("problem gauge %v, want 1", got)
	}
}

func TestAClusterWithNothingOpenSaysSo(t *testing.T) {
	r, _ := anActiveCluster(t)
	r.Clusters = streamedCluster(belowFloor())

	cluster := reconcileCluster(t, r, 1)

	if open := cluster.Status.OpenProblems; open == nil || open.Count != 0 || len(open.Items) != 0 {
		t.Errorf("open problems %+v, want a count of zero", open)
	}
}

// A problem that closed leaves the gauge, as a deleted object's series does.
func TestAResolvedProblemLeavesTheGauge(t *testing.T) {
	r, _ := anActiveCluster(t)
	r.Clusters = streamedCluster(belowFloor("nodes online 3 < floor 4 (n+2k)"))
	reconcileCluster(t, r, 1)
	r.Clusters = streamedCluster(belowFloor())

	reconcileCluster(t, r, 1)

	if n := testutil.CollectAndCount(problemOpen); n != 0 {
		t.Errorf("%d problem series after the problem resolved", n)
	}
}
