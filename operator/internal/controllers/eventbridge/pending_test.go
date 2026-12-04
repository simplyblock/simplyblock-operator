package eventbridge

// A device's entry is written by the control plane about a second before the
// operator creates its StorageDevice. The bridge holds such an entry for a
// while, so it lands on the device once that exists, and only then falls back
// to the node; and it does not move its mark past an entry it still holds, so
// a restart cannot lose it.

import (
	"context"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// withoutDevice is a bridge whose cluster has the node but not yet the device.
func withoutDevice(t *testing.T) (*Bridge, client.Client, *clock) {
	t.Helper()
	objects := world()
	c := newClient(t, []client.Object{&simplyblockv1alpha2.StorageCluster{}}, objects[0], objects[1], objects[3])
	clk := &clock{t: now}
	return &Bridge{Client: c, Source: &fakeSource{overflowed: map[string]bool{}}, Now: clk.now}, c, clk
}

func deviceCreated(n int) entry {
	e := at(id(n), 0)
	e.Date = now.Add(-time.Second)
	e.Level, e.Event, e.Code = levelInfo, "OBJ_CREATED", "device_create"
	e.ObjectKind, e.ObjectID, e.ObjectNodeID = "NVMeDevice", deviceUUID, nodeUUID
	return e
}

func TestADeviceEntryWaitsForItsDevice(t *testing.T) {
	b, c, clk := withoutDevice(t)

	b.process(context.Background(), batch(subscriptions.LogBatchCreated, deviceCreated(1)))
	if got := recorded(t, c); len(got) != 0 {
		t.Fatalf("%d events before the device exists, want the entry held", len(got))
	}

	if err := c.Create(context.Background(), world()[2]); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(2 * time.Second)
	b.retryHeld(context.Background())

	events := recorded(t, c)
	if len(events) != 1 || events[0].Regarding.Kind != "StorageDevice" || events[0].Related == nil ||
		events[0].Related.Name != nodeName {
		t.Fatalf("events %+v, want one on the device with its node related", events)
	}
	b.retryHeld(context.Background())
	if got := recorded(t, c); len(got) != 1 {
		t.Errorf("%d events after a second retry, want the entry recorded once", len(got))
	}
}

func TestADeviceThatNeverAppearsFallsBackToItsNode(t *testing.T) {
	b, c, clk := withoutDevice(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, deviceCreated(1)))

	clk.t = clk.t.Add(holdForDevice - time.Second)
	b.retryHeld(context.Background())
	if got := recorded(t, c); len(got) != 0 {
		t.Fatalf("%d events before the hold ran out", len(got))
	}
	clk.t = clk.t.Add(2 * time.Second)
	b.retryHeld(context.Background())

	events := recorded(t, c)
	if len(events) != 1 || events[0].Regarding.Kind != "StorageNode" {
		t.Fatalf("events %+v, want one on the node once the hold ran out", events)
	}
}

// The mark stays before an entry still held, so a restart reads it again.
func TestTheMarkIsNotWrittenPastAHeldEntry(t *testing.T) {
	b, c, clk := withoutDevice(t)
	b.process(context.Background(), batch(subscriptions.LogBatchCreated, deviceCreated(1)))

	b.flush(context.Background())
	if st := clusterStatus(t, c); st != nil && st.LastForwarded != nil {
		t.Fatalf("mark %+v written while an entry is held", st.LastForwarded)
	}

	clk.t = clk.t.Add(holdForDevice + time.Second)
	b.retryHeld(context.Background())
	b.flush(context.Background())
	if st := clusterStatus(t, c); st == nil || st.LastForwarded == nil || st.LastForwarded.ID != id(1) {
		t.Errorf("status %+v, want the mark written once nothing is held", st)
	}
}
