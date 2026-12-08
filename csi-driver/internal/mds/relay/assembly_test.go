// Tests for the export assembly after a promotion: it reuses the connection
// the promotion resolved, so it does not wait on a control plane that may be
// failing over with the node the takeover is about.

package relay

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/simplyblock/atlas/lvol"
	export "github.com/simplyblock/atlas/nfsexport"
	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
)

var errControlPlaneDown = errors.New("control plane unreachable")

// promotedE1 is export e1 as the operator assembles it on the promoted pod.
func promotedE1() export.Spec {
	s := exportSpec("e1")
	s.HostNQN = podNQN
	return s
}

// Regression: on cluster 66 the CreateExport after a promotion asked the
// control plane again for a connection the promotion had resolved seconds
// earlier, and that call hung 87 s while a node of the control plane was down.
func TestTheFirstAssemblyAfterAPromotionReusesItsConnection(t *testing.T) {
	files, res := &guest{}, standardResolver()
	m, tr := newMDS(activeGuest(), files, res)
	if _, err := m.Promote(context.Background(), promoteRequest()); err != nil {
		t.Fatal(err)
	}
	res.fail = map[string]error{"e1": errControlPlaneDown}
	asked := len(res.asked)
	if err := tr.Create(context.Background(), promotedE1()); err != nil {
		t.Fatalf("Create after the promotion with the control plane down: %v", err)
	}
	if len(res.asked) != asked || len(files.created) != 1 || files.created[0].Connection == nil {
		t.Errorf("asked %d more times, created %+v; want the promotion's connection", len(res.asked)-asked, files.created)
	}
}

// Only the first assembly reuses it: a later Create asks again, as before.
func TestALaterAssemblyAsksTheControlPlane(t *testing.T) {
	files, res := &guest{}, standardResolver()
	m, tr := newMDS(activeGuest(), files, res)
	if _, err := m.Promote(context.Background(), promoteRequest()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := tr.Create(context.Background(), promotedE1()); err != nil {
			t.Fatal(err)
		}
	}
	if len(res.asked) != 4 {
		t.Errorf("asked %d times for 3 promoted volumes and a second Create, want 4", len(res.asked))
	}
}

// failingOnce is a guest whose first Create fails.
type failingOnce struct {
	guest
	failed bool
}

func (f *failingOnce) Create(ctx context.Context, s export.Spec) error {
	if !f.failed {
		f.failed = true
		return errors.New("connect: no path came up")
	}
	return f.guest.Create(ctx, s)
}

// A first assembly that fails does not keep the promotion's connection for
// the retry, which asks the control plane.
func TestARetryAfterAFailedAssemblyAsksTheControlPlane(t *testing.T) {
	files, res := &failingOnce{}, standardResolver()
	tr := &Tracker{Relay: Relay{Guest: files, Resolve: res.resolve}, Log: func(string, ...any) {}}
	m := MDS{Guest: activeGuest(), Tracker: tr}
	if _, err := m.Promote(context.Background(), promoteRequest()); err != nil {
		t.Fatal(err)
	}
	if err := tr.Create(context.Background(), promotedE1()); err == nil {
		t.Fatal("the failing Create succeeded")
	}
	res.conns["e1"] = connFor("e1", "10.10.1.17")
	if err := tr.Create(context.Background(), promotedE1()); err != nil {
		t.Fatal(err)
	}
	if got := files.created[0].Connection.Endpoints[0].Address; got != "10.10.1.17" {
		t.Errorf("the retry assembled at %s, want the control plane's answer 10.10.1.17", got)
	}
}

// A Create for another identity than the promotion's asks the control plane.
func TestAnAssemblyForAnotherIdentityAsksTheControlPlane(t *testing.T) {
	files, res := &guest{}, standardResolver()
	m, tr := newMDS(activeGuest(), files, res)
	if _, err := m.Promote(context.Background(), promoteRequest()); err != nil {
		t.Fatal(err)
	}
	asked := len(res.asked)
	if err := tr.Create(context.Background(), exportSpec("e1")); err != nil {
		t.Fatal(err)
	}
	if len(res.asked) != asked+1 {
		t.Errorf("asked %d more times for another identity, want 1", len(res.asked)-asked)
	}
}

// Regression: a lookup on a connection to a dead control-plane replica waited
// out the client's 120 s timeout. Each attempt gets a short deadline, and a new
// attempt dials a new connection.
func TestAHungLookupIsRetriedOnANewAttempt(t *testing.T) {
	calls := 0
	hangsOnce := func(ctx context.Context, s export.Spec, id string) (lvol.Connection, string, error) {
		calls++
		if calls == 1 {
			<-ctx.Done()
			return lvol.Connection{}, "", ctx.Err()
		}
		return connFor(s.VolumeUUID, "10.10.1.11"), "", nil
	}
	resolve := FailFast(hangsOnce, 50*time.Millisecond, 3)
	done := make(chan error, 1)
	go func() { _, _, err := resolve(context.Background(), exportSpec("e1"), podNQN); done <- err }()
	select {
	case err := <-done:
		if err != nil || calls != 2 {
			t.Errorf("resolve = %v after %d calls, want success on the second", err, calls)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a hung lookup was not abandoned")
	}
}

// An answer that comes back quickly, even an error, is final: only a hang is
// retried.
func TestAQuickFailureIsNotRetried(t *testing.T) {
	calls := 0
	refuses := func(context.Context, export.Spec, string) (lvol.Connection, string, error) {
		calls++
		return lvol.Connection{}, "", errControlPlaneDown
	}
	_, _, err := FailFast(refuses, time.Second, 3)(context.Background(), exportSpec("e1"), podNQN)
	if err == nil || calls != 1 {
		t.Errorf("resolve = %v after %d calls, want the first error and no retry", err, calls)
	}
}

// The runner keeps a guest being promoted alive, so the relay reports the
// start and the end of every promotion it relays.
func TestThePromotionIsReportedBeforeAndAfter(t *testing.T) {
	for _, outcome := range []nfsexportrpc.PromoteOutcome{nfsexportrpc.PromoteActive, nfsexportrpc.PromoteFenceFailed} {
		role := &roleGuest{result: nfsexportrpc.PromoteResult{Outcome: outcome}}
		m, _ := newMDS(role, &guest{}, standardResolver())
		var events []string
		m.OnPromoteStart = func() { events = append(events, "start", strconv.Itoa(len(role.promoted))) }
		m.OnPromoteEnd = func() { events = append(events, "end") }
		if _, err := m.Promote(context.Background(), promoteRequest()); err != nil {
			t.Fatal(err)
		}
		if len(events) != 3 || events[0] != "start" || events[1] != "0" || events[2] != "end" {
			t.Errorf("%s: events = %v, want start before the guest call, then end", outcome, events)
		}
	}
}
