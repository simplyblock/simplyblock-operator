package twonode

// What the StorageCluster tells about the arbiter's verdicts: a node fenced and
// let go again, an arbitration record that cannot be read and can be again,
// and a cluster arbitration cannot run on. Each once, on the change.

import (
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// fencedStorageNode is the storage node on workerB, the one the verdicts fence.
const fencedStorageNode = "sn-b"

func withArbitrationRecorder(r *ArbitrationReconciler) *capturingRecorder {
	rec := &capturingRecorder{}
	r.Recorder = rec
	return rec
}

func TestAFencedNodeIsAnnouncedOnTheClusterOnce(t *testing.T) {
	api := &fakeAPI{rec: &Record{State: "partitioned", Epoch: 8, FencedNodes: []string{"id-b"}}}
	r, _ := setup(t, api, nil)
	rec := withArbitrationRecorder(r)

	reconcile(t, r)
	reconcile(t, r)
	// The arbiter moves on while the node stays fenced: that is no new fence.
	api.rec = &Record{State: "healing", Epoch: 9, FencedNodes: []string{"id-b"}}
	reconcile(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeWarning || e.reason != EventNodeFenced || e.action != "Fence" {
		t.Errorf("got %s/%s/%s, want Warning/%s/Fence", e.kind, e.reason, e.action, EventNodeFenced)
	}
	if e.regarding != "edge" || e.related != fencedStorageNode {
		t.Errorf("on %q related %q, want cluster edge and storage node sn-b", e.regarding, e.related)
	}
	mentions(t, e, "id-b", workerB, "epoch 8", "partitioned")
}

func TestANodeLetGoIsAnnouncedAsUnfenced(t *testing.T) {
	api := &fakeAPI{rec: &Record{State: "healing", Epoch: 9, FencedNodes: []string{"id-b"}}}
	r, _ := setup(t, api, nil)
	reconcile(t, r)
	rec := withArbitrationRecorder(r)
	api.rec = &Record{State: "steady", Epoch: 9}

	reconcile(t, r)
	reconcile(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeNormal || e.reason != EventNodeUnfenced || e.related != fencedStorageNode {
		t.Errorf("got %+v, want a Normal %s related to sn-b", e, EventNodeUnfenced)
	}
	mentions(t, e, workerB)
}

func TestAnUnreadableRecordIsAnnouncedOnceAndItsReturnToo(t *testing.T) {
	api := &fakeAPI{err: errors.New("connection refused")}
	r, _ := setup(t, api, nil)
	rec := withArbitrationRecorder(r)

	reconcile(t, r)
	reconcile(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeWarning || e.reason != EventArbitrationRecordUnreadable || e.action != "ReadArbitration" {
		t.Errorf("got %s/%s/%s, want Warning/%s/ReadArbitration", e.kind, e.reason, e.action, EventArbitrationRecordUnreadable)
	}
	mentions(t, e, "connection refused", "unchanged")

	rec.got = nil
	api.err, api.rec = nil, &Record{State: "steady", Epoch: 3}
	reconcile(t, r)
	if e := only(t, rec); e.kind != corev1.EventTypeNormal || e.reason != EventArbitrationRecordReadable {
		t.Errorf("got %+v, want a Normal %s once the record reads again", e, EventArbitrationRecordReadable)
	}
}

func TestAClusterWithoutTwoNodesIsAnnouncedOnce(t *testing.T) {
	r, c := setup(t, &fakeAPI{rec: &Record{State: "steady"}}, nil)
	sn := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fencedStorageNode}}
	if err := c.Delete(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	rec := withArbitrationRecorder(r)

	reconcile(t, r)
	reconcile(t, r)

	if e := only(t, rec); e.kind != corev1.EventTypeWarning || e.reason != EventArbitrationNeedsTwoNodes {
		t.Errorf("got %+v, want a Warning %s", e, EventArbitrationNeedsTwoNodes)
	}
}

// loseStorageNode deletes the StorageNode named name, as a cluster that loses
// or replaces one does.
func loseStorageNode(t *testing.T, c client.Client, name string) *simplyblockv1alpha2.StorageNode {
	t.Helper()
	sn := &simplyblockv1alpha2.StorageNode{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: name}, sn); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	sn.ResourceVersion = ""
	return sn
}

// Without two StorageNodes the pass stops before any taint is touched, so a
// fenced node stays fenced: the status keeps saying so, and nothing announces
// it let go (review of #1042: the needs-two-nodes status dropped fencedNodes,
// and every fenced node was announced unfenced with its taint still on).
func TestAFencedClusterLosingANodeDoesNotAnnounceTheFenceOver(t *testing.T) {
	api := &fakeAPI{rec: &Record{State: "partitioned", Epoch: 8, FencedNodes: []string{"id-b"}}}
	r, c := setup(t, api, nil)
	reconcile(t, r)
	rec := withArbitrationRecorder(r)
	lost := loseStorageNode(t, c, "sn-a")

	reconcile(t, r)
	reconcile(t, r)

	if e := only(t, rec); e.reason != EventArbitrationNeedsTwoNodes {
		t.Errorf("got %+v, want only %s", e, EventArbitrationNeedsTwoNodes)
	}
	if fencedTaint(t, c, workerB) == nil {
		t.Fatal("the fenced node lost its taint, want it left on")
	}
	var cluster simplyblockv1alpha2.StorageCluster
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "edge"}, &cluster); err != nil {
		t.Fatal(err)
	}
	if st := cluster.Status.Arbitration; st == nil || !slices.Equal(st.FencedNodes, []string{workerB}) ||
		st.Epoch != 8 || st.Message != msgNeedsTwoNodes {
		t.Errorf("arbitration status %+v, want %s still fenced at epoch 8 and the needs-two-nodes message", st, workerB)
	}

	// The node back and the arbiter steady again: now the fence is over.
	rec.got = nil
	if err := c.Create(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	api.rec = &Record{State: "steady", Epoch: 9}
	reconcile(t, r)
	if e := only(t, rec); e.reason != EventNodeUnfenced || e.related != fencedStorageNode {
		t.Errorf("got %+v, want %s for sn-b", e, EventNodeUnfenced)
	}
}

// A record that went unreadable and then a node lost is not a record that reads
// again: the pass never read it.
func TestAnUnreadableRecordIsNotReadableAgainBecauseANodeWasLost(t *testing.T) {
	api := &fakeAPI{rec: &Record{State: "steady", Epoch: 3}}
	r, c := setup(t, api, nil)
	reconcile(t, r)
	api.err = errors.New("connection refused")
	reconcile(t, r)
	rec := withArbitrationRecorder(r)
	loseStorageNode(t, c, "sn-a")

	reconcile(t, r)

	if e := only(t, rec); e.reason != EventArbitrationNeedsTwoNodes {
		t.Errorf("got %+v, want only %s", e, EventArbitrationNeedsTwoNodes)
	}
}
