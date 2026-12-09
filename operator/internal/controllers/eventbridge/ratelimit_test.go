package eventbridge

// Phase 3 (design-control-plane-event-bridge.md §10): no object gets more than
// ten of the control plane's events a minute; what goes over is folded into one
// ControlPlaneEventsSuppressed a minute naming how many and which reasons, and
// what the bridge does with every entry is counted, so whether the rules are
// right can be read off a real cluster.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// clock is a settable now for the bridge.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newLimitedBridge(t *testing.T) (*Bridge, client.Client, *clock) {
	t.Helper()
	b, c, _, _ := newBridge(t)
	clk := &clock{t: now}
	b.Now = clk.now
	return b, c, clk
}

// burst is n warning entries about node-a, written in the last minute.
func burst(first, n int) []entry {
	out := make([]entry, n)
	for i := range out {
		out[i] = at(id(first+i), 0)
		out[i].Date = now.Add(-time.Duration(n-i) * time.Second)
	}
	return out
}

func byReason(events []eventsv1.Event, reason string) []eventsv1.Event {
	var out []eventsv1.Event
	for _, e := range events {
		if e.Reason == reason {
			out = append(out, e)
		}
	}
	return out
}

func outcome(o string) float64 {
	return testutil.ToFloat64(eventsTotal.WithLabelValues(ns, clusterName, o))
}

func TestNoObjectGetsMoreThanTenEventsAMinute(t *testing.T) {
	b, c, _ := newLimitedBridge(t)

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, burst(1, 12)...))

	if got := len(byReason(recorded(t, c), "ControlPlaneSnodeRpcTimeout")); got != perObjectPerMinute {
		t.Errorf("%d events on node-a, want %d", got, perObjectPerMinute)
	}
}

func TestWhatWentOverIsFoldedIntoOneSummary(t *testing.T) {
	b, c, clk := newLimitedBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, burst(1, 13)...))

	b.flush(context.Background()) // within the minute: nothing yet
	if got := byReason(recorded(t, c), ReasonEventsSuppressed); len(got) != 0 {
		t.Fatalf("summary %+v before its minute was up", got)
	}
	clk.t = clk.t.Add(time.Minute)
	b.flush(context.Background())
	b.flush(context.Background()) // and only once

	got := byReason(recorded(t, c), ReasonEventsSuppressed)
	if len(got) != 1 {
		t.Fatalf("%d summaries, want one", len(got))
	}
	s := got[0]
	if s.Type != corev1.EventTypeNormal || s.Regarding.Name != nodeName ||
		!strings.Contains(s.Note, "3 ") || !strings.Contains(s.Note, "ControlPlaneSnodeRpcTimeout") {
		t.Errorf("summary %s/%s on %s: %q", s.Type, s.Reason, s.Regarding.Name, s.Note)
	}
}

func TestTheLimitIsPerObject(t *testing.T) {
	b, c, _ := newLimitedBridge(t)
	onCluster := burst(100, 10)
	for i := range onCluster {
		onCluster[i].ObjectKind, onCluster[i].ObjectID = "Cluster", clusterUUID
	}

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, append(burst(1, 10), onCluster...)...))

	if got := len(recorded(t, c)); got != 20 {
		t.Errorf("%d events, want ten on each object", got)
	}
}

func TestTheLimitRefillsWithTime(t *testing.T) {
	b, c, clk := newLimitedBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, burst(1, 10)...))
	clk.t = clk.t.Add(time.Minute)
	later := burst(50, 5)
	for i := range later {
		later[i].Date = clk.t.Add(-time.Duration(5-i) * time.Second)
	}

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, later...))

	if got := len(byReason(recorded(t, c), "ControlPlaneSnodeRpcTimeout")); got != 15 {
		t.Errorf("%d events, want the next minute's five too", got)
	}
}

// A gap is never the rate limit's to hide.
func TestAGapIsReportedWhateverTheRate(t *testing.T) {
	b, c, src, _ := newBridge(t, withMark(now.Add(-5*time.Minute), id(1)))
	clusterWide := burst(100, 12)
	for i := range clusterWide {
		clusterWide[i].ObjectKind, clusterWide[i].ObjectID = "Cluster", clusterUUID
	}
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, clusterWide...))
	src.overflowed[clusterUUID] = true

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(200), 0)))

	if got := byReason(recorded(t, c), ReasonEventsMissed); len(got) != 1 {
		t.Errorf("%d gap events, want one even with the cluster over its rate", len(got))
	}
}

func TestEveryEntryIsCountedByWhatBecameOfIt(t *testing.T) {
	b, _, _ := newLimitedBridge(t)
	before := map[string]float64{}
	for _, o := range []string{outcomeForwarded, outcomeToCluster, outcomeDropped, outcomeSuppressed} {
		before[o] = outcome(o)
	}
	dropped := at(id(500), 0)
	dropped.Level = levelInfo
	unmapped := at(id(501), 0)
	unmapped.ObjectKind, unmapped.ObjectID = "JobSchedule", "j1"

	b.process(context.Background(), batch(subscriptions.LogBatchCreated,
		append(burst(1, 11), dropped, unmapped)...))

	for o, want := range map[string]float64{outcomeForwarded: 10, outcomeSuppressed: 1, outcomeDropped: 1, outcomeToCluster: 1} {
		if got := outcome(o) - before[o]; got != want {
			t.Errorf("%s counted %v, want %v", o, got, want)
		}
	}
}

func TestGapsAreCountedByCause(t *testing.T) {
	gaps := func(cause string) float64 {
		return testutil.ToFloat64(gapsTotal.WithLabelValues(ns, clusterName, cause))
	}
	queueBefore, tailBefore := gaps(gapQueue), gaps(gapTail)

	// Each from a mark of its own: a tail is a gap only past the mark.
	queued, _, src, _ := newBridge(t, withMark(now.Add(-58*time.Minute), id(1)))
	src.overflowed[clusterUUID] = true
	queued.process(context.Background(), batch(subscriptions.LogBatchCreated, at(id(2), 1)))
	tailed, _, _, bf := newBridge(t, withMark(now.Add(-58*time.Minute), id(1)))
	bf.entries = fullSnapshot()
	tailed.process(context.Background(), batch(subscriptions.LogBatchSnapshot, fullSnapshot()...))

	if q, tl := gaps(gapQueue)-queueBefore, gaps(gapTail)-tailBefore; q != 1 || tl != 1 {
		t.Errorf("gaps counted queue %v tail %v, want one each", q, tl)
	}
}

// Each minute's summary is that minute's: what was left out after one is
// reported in the next, with its own count.
func TestTheNextMinutesLossIsItsOwnSummary(t *testing.T) {
	b, c, clk := newLimitedBridge(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, burst(1, 13)...))
	clk.t = clk.t.Add(time.Minute)
	b.flush(context.Background())

	later := burst(100, 15) // a full bucket again, and five over
	for i := range later {
		later[i].Date = clk.t.Add(-time.Duration(15-i) * time.Second)
	}
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, later...))
	clk.t = clk.t.Add(time.Minute)
	b.flush(context.Background())

	got := byReason(recorded(t, c), ReasonEventsSuppressed)
	if len(got) != 2 {
		t.Fatalf("%d summaries, want one per minute", len(got))
	}
	notes := got[0].Note + " | " + got[1].Note
	if !strings.Contains(notes, "3 control-plane") || !strings.Contains(notes, "5 control-plane") {
		t.Errorf("summaries %q, want one of 3 and one of 5", notes)
	}
}
