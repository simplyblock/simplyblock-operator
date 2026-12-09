package eventbridge

// How the bridge turns log batches into events (design-control-plane-event-bridge.md
// §8, §9): one event per forwarded entry, never two for the same entry, nothing
// for an entry already recorded before a restart, a backfill when the stream's
// tail no longer reaches back to the last entry recorded, and a gap reported
// whenever entries may have been missed.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

var now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// fakeSource is the subscription as the bridge sees it.
type fakeSource struct{ overflowed map[string]bool }

func (f *fakeSource) Batches() <-chan subscriptions.LogBatch { return nil }
func (f *fakeSource) TakeOverflow(id string) bool {
	o := f.overflowed[id]
	delete(f.overflowed, id)
	return o
}

type backfill struct {
	entries []entry
	err     error
	asked   int
}

func (b *backfill) fetch(_ context.Context, clusterID string, limit int) ([]entry, error) {
	b.asked++
	if clusterID != clusterUUID || limit != backfillLimit {
		return nil, fmt.Errorf("asked for %s limit %d", clusterID, limit)
	}
	return b.entries, b.err
}

func newBridge(t *testing.T, mutate ...func(*simplyblockv1alpha2.StorageCluster)) (*Bridge, client.Client, *fakeSource, *backfill) {
	t.Helper()
	objects := world()
	for _, m := range mutate {
		m(objects[0].(*simplyblockv1alpha2.StorageCluster))
	}
	c := newClient(t, []client.Object{&simplyblockv1alpha2.StorageCluster{}}, objects...)
	src, bf := &fakeSource{overflowed: map[string]bool{}}, &backfill{}
	return &Bridge{Client: c, Source: src, Backfill: bf.fetch, Instance: "operator-0",
		Now: func() time.Time { return now }}, c, src, bf
}

// at is an entry about node-a written m minutes before now, warning level.
func at(id string, minutes int) entry {
	return entry{ID: id, ClusterID: clusterUUID, Date: now.Add(-time.Duration(minutes) * time.Minute),
		Level: "Warning", Event: "STATUS_CHANGE", Code: "snode_rpc_timeout", Domain: "cluster",
		CausedBy: "monitor", Count: 1, Message: "rpc timeout " + id,
		ObjectKind: "StorageNode", ObjectID: nodeUUID, ObjectNodeID: nodeUUID}
}

func id(n int) string { return fmt.Sprintf("%08x-0000-0000-0000-000000000000", n) }

func batch(kind subscriptions.LogBatchKind, entries ...entry) subscriptions.LogBatch {
	return subscriptions.LogBatch{ClusterID: clusterUUID, Kind: kind, Entries: entries}
}

func recorded(t *testing.T, c client.Client) []eventsv1.Event {
	t.Helper()
	var list eventsv1.EventList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func clusterStatus(t *testing.T, c client.Client) *simplyblockv1alpha2.ControlPlaneEventsStatus {
	t.Helper()
	var cluster simplyblockv1alpha2.StorageCluster
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: clusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	return cluster.Status.ControlPlaneEvents
}

func withMark(date time.Time, entryID string) func(*simplyblockv1alpha2.StorageCluster) {
	return func(c *simplyblockv1alpha2.StorageCluster) {
		c.Status.ControlPlaneEvents = &simplyblockv1alpha2.ControlPlaneEventsStatus{
			LastForwarded: &simplyblockv1alpha2.ControlPlaneLogPosition{Date: metav1.NewMicroTime(date), ID: entryID}}
	}
}

func TestAForwardedEntryIsOneEventOnItsObject(t *testing.T) {
	b, c, _, _ := newBridge(t)

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(1), 1)))

	events := recorded(t, c)
	if len(events) != 1 {
		t.Fatalf("%d events, want 1", len(events))
	}
	e := events[0]
	checks := map[string][2]string{
		"name":       {e.Name, "node-a.cp-" + strings.ReplaceAll(id(1), "-", "")[:16]},
		"namespace":  {e.Namespace, ns},
		"type":       {e.Type, corev1.EventTypeWarning},
		"reason":     {e.Reason, "ControlPlaneSnodeRpcTimeout"},
		"action":     {e.Action, "Cluster"},
		"controller": {e.ReportingController, ReportingController},
		"instance":   {e.ReportingInstance, "operator-0"},
		"regarding":  {e.Regarding.Kind + "/" + e.Regarding.Name, "StorageNode/node-a"},
	}
	for what, got := range checks {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", what, got[0], got[1])
		}
	}
	if !e.EventTime.Time.Equal(now.Add(-time.Minute)) {
		t.Errorf("eventTime %v, want the entry's date", e.EventTime)
	}
	if !strings.Contains(e.Note, "cp-event "+id(1)) {
		t.Errorf("note %q", e.Note)
	}
	if e.Series != nil {
		t.Errorf("series %+v on an entry seen once", e.Series)
	}
}

func TestADeviceEventNamesItsNodeAsRelated(t *testing.T) {
	b, c, _, _ := newBridge(t)
	e := at(id(1), 1)
	e.ObjectKind, e.ObjectID = "NVMeDevice", deviceUUID

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, e))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Related == nil || events[0].Related.Name != nodeName ||
		events[0].Related.Kind != "StorageNode" {
		t.Fatalf("events %+v, want one related to node-a", events)
	}
}

func TestADroppedEntryIsNoEvent(t *testing.T) {
	b, c, _, _ := newBridge(t)
	e := at(id(1), 1)
	e.Level = levelInfo

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, e))

	if events := recorded(t, c); len(events) != 0 {
		t.Errorf("%d events for an Info status change", len(events))
	}
}

// A reconnect's snapshot repeats entries already recorded.
func TestTheSameEntrySeenTwiceIsOneEvent(t *testing.T) {
	b, c, _, _ := newBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(1), 2)))
	b.marks = map[string]position{} // as after a restart that lost the in-memory mark

	b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, at(id(1), 2), at(id(2), 1)))

	if events := recorded(t, c); len(events) != 2 {
		t.Errorf("%d events, want one per entry", len(events))
	}
}

// After a restart the events of an hour ago have expired; the mark, not the
// event, is what keeps them from being recorded again.
func TestEntriesUpToTheMarkAreNotRecordedAgain(t *testing.T) {
	b, c, _, _ := newBridge(t, withMark(now.Add(-2*time.Minute), id(2)))

	b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, at(id(1), 3), at(id(2), 2), at(id(3), 1)))

	events := recorded(t, c)
	if len(events) != 1 || !strings.Contains(events[0].Note, id(3)) {
		t.Errorf("events %d, want only the entry after the mark", len(events))
	}
}

// Entries in the mark's own millisecond are told apart by id, not ordered by it.
func TestAnotherEntryInTheMarksMillisecondIsRecorded(t *testing.T) {
	b, c, _, _ := newBridge(t, withMark(now.Add(-time.Minute), id(9)))

	b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, at(id(9), 1), at(id(1), 1)))

	events := recorded(t, c)
	if len(events) != 1 || !strings.Contains(events[0].Note, id(1)) {
		t.Errorf("events %+v, want only the other entry of that millisecond", events)
	}
}

func TestOnFirstStartOnlyTheLastHourIsRecorded(t *testing.T) {
	b, c, _, _ := newBridge(t)

	b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, at(id(1), 90), at(id(2), 30)))

	events := recorded(t, c)
	if len(events) != 1 || !strings.Contains(events[0].Note, id(2)) {
		t.Errorf("%d events, want only the entry of the last hour", len(events))
	}
}

func TestTheMarkIsWrittenToTheClusterWhenFlushed(t *testing.T) {
	b, c, _, _ := newBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(1), 2), at(id(2), 1)))

	b.flush(context.Background())

	st := clusterStatus(t, c)
	if st == nil || st.LastForwarded == nil || st.LastForwarded.ID != id(2) ||
		!st.LastForwarded.Date.Time.Equal(now.Add(-time.Minute)) {
		t.Fatalf("status %+v, want the newest entry", st)
	}
}

// An entry not forwarded still moves the mark: it was read.
func TestTheMarkPassesDroppedEntriesToo(t *testing.T) {
	b, c, _, _ := newBridge(t)
	dropped := at(id(1), 1)
	dropped.Level = levelInfo
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, dropped))

	b.flush(context.Background())

	if st := clusterStatus(t, c); st == nil || st.LastForwarded == nil || st.LastForwarded.ID != id(1) {
		t.Errorf("status %+v", st)
	}
}

// tailStart is how many minutes ago a full tail's oldest entry was written:
// after the mark the tests set, at 58.
const tailStart = 55

// fullSnapshot is a stream tail of entries 100.. from tailStart minutes ago.
func fullSnapshot() []entry {
	out := make([]entry, snapshotTail)
	for i := range out {
		out[i] = at(id(100+i), tailStart-i)
		out[i].Level = levelInfo // dropped, so only the backfill's entries become events
	}
	return out
}

func TestAFullTailPastTheMarkIsBackfilled(t *testing.T) {
	b, c, _, bf := newBridge(t, withMark(now.Add(-58*time.Minute), id(1)))
	bf.entries = append([]entry{at(id(1), 58), at(id(2), 57)}, fullSnapshot()...)

	b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, fullSnapshot()...))

	if bf.asked != 1 {
		t.Fatalf("backfill asked %d times, want once", bf.asked)
	}
	events := recorded(t, c)
	if len(events) != 1 || !strings.Contains(events[0].Note, id(2)) {
		t.Errorf("%d events, want the one entry between the mark and the tail", len(events))
	}
	if st := clusterStatus(t, c); st != nil && st.LastGap != nil {
		t.Errorf("gap %+v reported though the backfill reached the mark", st.LastGap)
	}
}

func TestABackfillThatDoesNotReachTheMarkIsAGap(t *testing.T) {
	for name, bf := range map[string]*backfill{
		"short":  {entries: fullSnapshot()},
		"failed": {err: errors.New("connection refused")},
	} {
		t.Run(name, func(t *testing.T) {
			b, c, _, _ := newBridge(t, withMark(now.Add(-58*time.Minute), id(1)))
			b.Backfill = bf.fetch

			b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, fullSnapshot()...))

			assertGap(t, c, now.Add(-58*time.Minute))
		})
	}
}

func assertGap(t *testing.T, c client.Client, from time.Time) {
	t.Helper()
	var missed []eventsv1.Event
	for _, e := range recorded(t, c) {
		if e.Reason == ReasonEventsMissed {
			missed = append(missed, e)
		}
	}
	if len(missed) != 1 || missed[0].Type != corev1.EventTypeWarning || missed[0].Regarding.Name != clusterName ||
		!strings.Contains(missed[0].Note, "sbctl cluster get-logs "+clusterUUID) {
		t.Fatalf("missed events %+v, want one Warning on the cluster", missed)
	}
	st := clusterStatus(t, c)
	if st == nil || st.LastGap == nil || st.LastGap.From == nil || !st.LastGap.From.Time.Equal(from) {
		t.Errorf("status gap %+v, want one from %v", st, from)
	}
}

// A tail that is not full holds everything since it began.
func TestATailThatIsNotFullIsNoGap(t *testing.T) {
	b, c, _, bf := newBridge(t, withMark(now.Add(-58*time.Minute), id(1)))

	b.process(context.Background(), batch(subscriptions.LogBatchSnapshot, at(id(2), 10)))

	if bf.asked != 0 {
		t.Errorf("backfill asked %d times", bf.asked)
	}
	if events := recorded(t, c); len(events) != 1 {
		t.Errorf("%d events, want the one new entry", len(events))
	}
}

func TestABatchTheQueueDroppedIsAGap(t *testing.T) {
	b, c, src, _ := newBridge(t, withMark(now.Add(-5*time.Minute), id(1)))
	src.overflowed[clusterUUID] = true

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(2), 1)))

	assertGap(t, c, now.Add(-5*time.Minute))
}

func TestARepeatedEntryCountsOnItsEvent(t *testing.T) {
	b, c, _, _ := newBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(1), 1)))
	repeated := at(id(1), 1)
	repeated.Count = 4

	b.process(context.Background(), batch(subscriptions.LogBatchUpdated, repeated))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Series == nil || events[0].Series.Count != 4 ||
		!events[0].Series.LastObservedTime.Time.Equal(now) {
		t.Fatalf("events %+v, want one with a series of 4", events)
	}
}

// The repetition may be the first the bridge sees of the entry.
func TestARepeatedEntryNotRecordedYetIsRecordedWithItsCount(t *testing.T) {
	b, c, _, _ := newBridge(t)
	repeated := at(id(1), 1)
	repeated.Count = 3

	b.process(context.Background(), batch(subscriptions.LogBatchUpdated, repeated))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Series == nil || events[0].Series.Count != 3 {
		t.Fatalf("events %+v, want one with a series of 3", events)
	}
}

// An update that is not a repetition (the control plane rewrote the entry, its
// count still one) is no series: the events API refuses a series count under
// two, which cluster_61's live run hit on every such update.
func TestAnUpdateThatIsNoRepetitionLeavesTheEventAlone(t *testing.T) {
	b, c, _, _ := newBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(1), 1)))
	rewritten := at(id(1), 1)
	rewritten.Count = 1

	b.process(context.Background(), batch(subscriptions.LogBatchUpdated, rewritten))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Series != nil {
		t.Fatalf("events %+v, want the one event, without a series", events)
	}
}

func TestAnUpdateThatIsNoRepetitionOfAnEntryNotRecordedYetRecordsIt(t *testing.T) {
	b, c, _, _ := newBridge(t)
	rewritten := at(id(1), 1)
	rewritten.Count = 1

	b.process(context.Background(), batch(subscriptions.LogBatchUpdated, rewritten))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Series != nil {
		t.Fatalf("events %+v, want one event without a series", events)
	}
}

func TestALogOfAClusterWithNoObjectIsSkipped(t *testing.T) {
	b, c, _, _ := newBridge(t)
	stray := batch(subscriptions.LogBatchCreated, at(id(1), 1))
	stray.ClusterID = "99999999-9999-9999-9999-999999999999"

	b.process(context.Background(), stray)

	if events := recorded(t, c); len(events) != 0 {
		t.Errorf("%d events for a cluster with no StorageCluster", len(events))
	}
}

func TestTheBridgeRunsOnTheLeaderOnly(t *testing.T) {
	if !(&Bridge{}).NeedLeaderElection() {
		t.Error("two replicas would record every entry twice")
	}
}

// An event about a cluster-scoped object (a PersistentVolume no claim holds)
// has no namespace of its object's to live in; it goes in default.
func TestAnEventAboutAClusterScopedObjectGoesInDefault(t *testing.T) {
	objects := append(world(), volume(false)...)
	c := newClient(t, []client.Object{&simplyblockv1alpha2.StorageCluster{}}, objects...)
	b := &Bridge{Client: c, Source: &fakeSource{overflowed: map[string]bool{}}, Now: func() time.Time { return now }}
	e := at(id(1), 1)
	e.ObjectKind, e.ObjectID, e.ObjectPoolID = "LVol", volumeUUID, poolUUID

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, e))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Namespace != metav1.NamespaceDefault ||
		events[0].Regarding.Kind != "PersistentVolume" || events[0].Regarding.Namespace != "" {
		t.Fatalf("events %+v, want one in default about the PersistentVolume", events)
	}
}

// A volume's event is on the claim its user reads, in the claim's namespace.
func TestAVolumeEventIsOnItsClaim(t *testing.T) {
	objects := append(world(), volume(true)...)
	c := newClient(t, []client.Object{&simplyblockv1alpha2.StorageCluster{}}, objects...)
	b := &Bridge{Client: c, Source: &fakeSource{overflowed: map[string]bool{}}, Now: func() time.Time { return now }}
	e := at(id(1), 1)
	e.ObjectKind, e.ObjectID, e.ObjectPoolID = "LVol", volumeUUID, poolUUID

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, e))

	events := recorded(t, c)
	if len(events) != 1 || events[0].Namespace != appNamespace || events[0].Regarding.Kind != "PersistentVolumeClaim" ||
		events[0].Related == nil || events[0].Related.Kind != "PersistentVolume" {
		t.Fatalf("events %+v, want one on app/data related to its volume", events)
	}
}
