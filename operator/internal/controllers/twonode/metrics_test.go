// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package twonode

// The fencing state as gauges, so an alert fires for as long as a worker stays
// fenced, the arbiter cannot act, or a remediation is blocked, where the events
// that announce them expire within the hour. Each gauge follows the status the
// pass leaves, not the change, so it is right again after an operator restart.

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// resetGauges drops what an earlier test left in the package's gauges.
func resetGauges(t *testing.T) {
	t.Helper()
	nodeFencedState.Reset()
	arbitrationState.Reset()
	arbitrationBlockedState.Reset()
	remediationPhaseState.Reset()
	fencedByCluster.reset()
	t.Cleanup(func() {
		nodeFencedState.Reset()
		arbitrationState.Reset()
		arbitrationBlockedState.Reset()
		remediationPhaseState.Reset()
		fencedByCluster.reset()
	})
}

func gauge(t *testing.T, vec *prometheus.GaugeVec, labels ...string) float64 {
	t.Helper()
	return testutil.ToFloat64(vec.WithLabelValues(labels...))
}

func TestAFencedWorkerHasAGaugeUntilItIsLetGo(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{rec: &Record{State: "partitioned", Epoch: 8, FencedNodes: []string{"id-b"}}}
	r, _ := setup(t, api, nil)

	reconcile(t, r)
	if v := gauge(t, nodeFencedState, "edge", workerB); v != 1 {
		t.Fatalf("fenced %s: gauge %v, want 1", workerB, v)
	}
	if n := testutil.CollectAndCount(nodeFencedState); n != 1 {
		t.Fatalf("%d fenced series, want only %s", n, workerB)
	}

	api.rec = &Record{State: "steady", Epoch: 9}
	reconcile(t, r)
	if n := testutil.CollectAndCount(nodeFencedState); n != 0 {
		t.Fatalf("%d fenced series after the node was let go, want none", n)
	}
}

func TestTheFencedGaugeIsBackAfterAnOperatorRestart(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{rec: &Record{State: "partitioned", Epoch: 8, FencedNodes: []string{"id-b"}}}
	r, _ := setup(t, api, nil)
	reconcile(t, r)

	// A restarted operator starts with empty gauges and a status that already
	// says the node is fenced, so the pass writes nothing.
	nodeFencedState.Reset()
	arbitrationState.Reset()
	fencedByCluster.reset()
	reconcile(t, r)

	if v := gauge(t, nodeFencedState, "edge", workerB); v != 1 {
		t.Fatalf("after a restart the fenced gauge is %v, want 1", v)
	}
	if v := gauge(t, arbitrationState, "edge", "partitioned"); v != 1 {
		t.Fatalf("after a restart the partitioned state gauge is %v, want 1", v)
	}
}

func TestTheArbiterStateIsOneSeriesPerState(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{rec: &Record{State: "healing", Epoch: 9}}
	r, _ := setup(t, api, nil)
	reconcile(t, r)

	for _, s := range arbiterStates {
		want := 0.0
		if s == "healing" {
			want = 1
		}
		if v := gauge(t, arbitrationState, "edge", s); v != want {
			t.Errorf("state %s: %v, want %v", s, v, want)
		}
	}
}

func TestAnUnreadableRecordBlocksArbitrationUntilItReads(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{err: errors.New("connection refused")}
	r, _ := setup(t, api, nil)
	reconcile(t, r)

	if v := gauge(t, arbitrationBlockedState, "edge", blockedRecordUnreadable); v != 1 {
		t.Fatalf("unreadable record: %v, want 1", v)
	}
	if v := gauge(t, arbitrationBlockedState, "edge", blockedNeedsTwoNodes); v != 0 {
		t.Fatalf("needs two nodes while the record is unreadable: %v, want 0", v)
	}

	api.err = nil
	api.rec = &Record{State: "steady", Epoch: 9}
	reconcile(t, r)
	for _, reason := range blockedReasons {
		if v := gauge(t, arbitrationBlockedState, "edge", reason); v != 0 {
			t.Errorf("%s after the record reads again: %v, want 0", reason, v)
		}
	}
}

func TestAClusterWithoutItsSecondNodeBlocksArbitration(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{rec: &Record{State: "steady", Epoch: 9}}
	r, c := setup(t, api, nil)
	if err := c.Delete(context.Background(), &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: "sn-a", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)

	if v := gauge(t, arbitrationBlockedState, "edge", blockedNeedsTwoNodes); v != 1 {
		t.Fatalf("one storage node: %v, want 1", v)
	}
}

func TestTurningArbitrationOffRemovesItsSeries(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{rec: &Record{State: "partitioned", Epoch: 8, FencedNodes: []string{"id-b"}}}
	r, c := setup(t, api, nil)
	reconcile(t, r)

	var cluster simplyblockv1alpha2.StorageCluster
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge"}, &cluster); err != nil {
		t.Fatal(err)
	}
	off := false
	cluster.Spec.EnableArbitration = &off
	if err := c.Update(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)

	for name, vec := range map[string]*prometheus.GaugeVec{
		"fenced": nodeFencedState, "state": arbitrationState, "blocked": arbitrationBlockedState,
	} {
		if n := testutil.CollectAndCount(vec); n != 0 {
			t.Errorf("%d %s series with arbitration off, want none", n, name)
		}
	}
}

func TestADeletedClusterLeavesNoArbitrationSeries(t *testing.T) {
	resetGauges(t)
	api := &fakeAPI{rec: &Record{State: "partitioned", Epoch: 8, FencedNodes: []string{"id-b"}}}
	r, c := setup(t, api, nil)
	reconcile(t, r)

	if err := c.Delete(context.Background(), &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)

	for name, vec := range map[string]*prometheus.GaugeVec{
		"fenced": nodeFencedState, "state": arbitrationState, "blocked": arbitrationBlockedState,
	} {
		if n := testutil.CollectAndCount(vec); n != 0 {
			t.Errorf("%d %s series for a deleted cluster, want none", n, name)
		}
	}
}

func TestARemediationPhaseIsOneSeriesPerPhase(t *testing.T) {
	resetGauges(t)
	r, _ := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	reconcileRemediation(t, r)

	for _, p := range remediationPhases {
		want := 0.0
		if p == simplyblockv1alpha2.StorageFenceRemediationTainted {
			want = 1
		}
		if v := gauge(t, remediationPhaseState, workerB, workerB, string(p)); v != want {
			t.Errorf("phase %s: %v, want %v", p, v, want)
		}
	}
}

func TestABlockedRemediationHasAGauge(t *testing.T) {
	resetGauges(t)
	foreign := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va-ebs"},
		Spec: storagev1.VolumeAttachmentSpec{Attacher: "ebs.csi.aws.com", NodeName: workerB}}
	r, _ := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)},
		remSetup{fenced: true, hostFencing: true, extra: []client.Object{foreign}})
	reconcileRemediation(t, r)

	if v := gauge(t, remediationPhaseState, workerB, workerB,
		string(simplyblockv1alpha2.StorageFenceRemediationBlocked)); v != 1 {
		t.Fatalf("blocked remediation: %v, want 1", v)
	}
}

func TestARemediationPhaseIsBackAfterAnOperatorRestart(t *testing.T) {
	resetGauges(t)
	r, _ := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	reconcileRemediation(t, r)
	remediationPhaseState.Reset()

	reconcileRemediation(t, r)
	if v := gauge(t, remediationPhaseState, workerB, workerB,
		string(simplyblockv1alpha2.StorageFenceRemediationTainted)); v != 1 {
		t.Fatalf("after a restart the tainted gauge is %v, want 1", v)
	}
}

func TestADeletedRemediationLeavesNoSeries(t *testing.T) {
	resetGauges(t)
	r, c := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	reconcileRemediation(t, r)

	rem := remediation(t, c)
	if err := c.Delete(context.Background(), &rem); err != nil {
		t.Fatal(err)
	}
	// The first pass removes the taint and the finalizer; the next finds it gone.
	for range 2 {
		if _, err := r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: workerB}}); err != nil {
			t.Fatal(err)
		}
	}
	if n := testutil.CollectAndCount(remediationPhaseState); n != 0 {
		t.Fatalf("%d remediation series after it was deleted, want none", n)
	}
}
