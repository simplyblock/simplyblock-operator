// Tests for the event-log subscription: each cluster's log stream is decoded
// into batches for the event bridge, a snapshot is told from a new or a
// repeated entry, an entry aging out of the stream's tail is no news, and a
// batch the bridge has no room for is dropped and remembered as a gap rather
// than stalling the stream (design-control-plane-event-bridge.md §5).

package subscriptions

import (
	"context"
	"testing"
	"time"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
)

const elCluster = "11111111-1111-1111-1111-111111111111"

const elEntry = `{"id":"aeaeaeae-aeae-aeae-aeae-aeaeaeaeaeae","cluster_id":"` + elCluster + `",
"date":"2026-12-03T10:04:11.412000Z","node_id":"n1","event":"STATUS_CHANGE","level":"Warning",
"message":"rpc timeout","storage_id":null,"vuid":null,"status":"new","domain":"cluster",
"caused_by":"monitor","count":2,"code":"snode_rpc_timeout","object_kind":"StorageNode",
"object_id":"n1","object_node_id":"n1","object_pool_id":null}`

func ingestLog(t *testing.T, sub *EventLogSubscription, kind, data string) {
	t.Helper()
	if err := sub.Ingest(context.Background(), cpinformer.Event{
		Kind: kind, Scope: cpinformer.Scope{elCluster}, Data: []byte(data),
	}); err != nil {
		t.Fatalf("ingest %s: %v", kind, err)
	}
}

func nextBatch(t *testing.T, sub *EventLogSubscription) LogBatch {
	t.Helper()
	select {
	case b := <-sub.Batches():
		return b
	case <-time.After(time.Second):
		t.Fatal("no batch queued")
		return LogBatch{}
	}
}

func TestTheLogStreamIsScopedPerCluster(t *testing.T) {
	if got := NewEventLogSubscription(4).Path(cpinformer.Scope{elCluster}); got != "/api/v2/clusters/"+elCluster+"/logs" {
		t.Errorf("path %q", got)
	}
}

func TestAnEntryIsDecodedWithEverythingTheBridgeMapsBy(t *testing.T) {
	sub := NewEventLogSubscription(4)

	ingestLog(t, sub, cpinformer.EventCreated, elEntry)

	b := nextBatch(t, sub)
	if b.ClusterID != elCluster || b.Kind != LogBatchCreated || len(b.Entries) != 1 {
		t.Fatalf("batch %+v", b)
	}
	e := b.Entries[0]
	want := LogEntry{ID: "aeaeaeae-aeae-aeae-aeae-aeaeaeaeaeae", ClusterID: elCluster, NodeID: "n1",
		Event: "STATUS_CHANGE", Level: "Warning", Message: "rpc timeout", Status: "new", Domain: "cluster",
		CausedBy: "monitor", Count: 2, Code: "snode_rpc_timeout", ObjectKind: "StorageNode",
		ObjectID: "n1", ObjectNodeID: "n1", Date: e.Date}
	if e != want {
		t.Errorf("entry\n got %+v\nwant %+v", e, want)
	}
	if !e.Date.Equal(time.Date(2026, 12, 3, 10, 4, 11, 412000000, time.UTC)) {
		t.Errorf("date %v", e.Date)
	}
}

func TestASnapshotAndARepetitionAreToldApart(t *testing.T) {
	sub := NewEventLogSubscription(4)

	ingestLog(t, sub, cpinformer.EventSnapshot, "["+elEntry+","+elEntry+"]")
	ingestLog(t, sub, cpinformer.EventUpdated, elEntry)

	if b := nextBatch(t, sub); b.Kind != LogBatchSnapshot || len(b.Entries) != 2 {
		t.Errorf("first batch %v with %d entries, want a snapshot of 2", b.Kind, len(b.Entries))
	}
	if b := nextBatch(t, sub); b.Kind != LogBatchUpdated {
		t.Errorf("second batch %v, want an update", b.Kind)
	}
}

// The tail drops its oldest entry as each new one arrives; that is not news.
func TestAnEntryAgingOutOfTheTailIsNotQueued(t *testing.T) {
	sub := NewEventLogSubscription(4)

	ingestLog(t, sub, cpinformer.EventDeleted, "{}")

	select {
	case b := <-sub.Batches():
		t.Errorf("queued %+v for an entry leaving the tail", b)
	default:
	}
}

func TestABatchWithNoRoomIsDroppedAndRememberedAsAGap(t *testing.T) {
	sub := NewEventLogSubscription(1)
	ingestLog(t, sub, cpinformer.EventCreated, elEntry)

	start := time.Now()
	ingestLog(t, sub, cpinformer.EventCreated, elEntry) // no room
	if waited := time.Since(start); waited > 100*time.Millisecond {
		t.Errorf("Ingest waited %v for room; the stream would stall", waited)
	}

	if !sub.TakeOverflow(elCluster) {
		t.Error("the dropped batch was not remembered")
	}
	if sub.TakeOverflow(elCluster) {
		t.Error("the overflow was reported twice")
	}
}
