package twonode

// What the StorageCluster tells about the arbiter's verdicts: a node fenced and
// let go again, an arbitration record that cannot be read and can be again,
// and a cluster arbitration cannot run on. Each once, on the change.

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
