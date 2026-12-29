// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the fabric layer has to guarantee.
//
// Two of these are the reason the layer exists rather than the connect being
// inline. Release is a detach and not a disconnect, because disconnecting a
// subsystem tears down every namespace on it and a simplyblock subsystem can
// hold several volumes. And Observe distinguishes a device that is present from
// one that can serve, because the second is what a stack above it depends on.

package layers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/nvme"
	"github.com/simplyblock/atlas/nvmeof"
	"github.com/simplyblock/atlas/volstack"
)

const (
	testNQN    = "nqn.2023-04.io.simplyblock:cluster:lvol:aaaaaaaa"
	testHandle = "11111111-1111-1111-1111-111111111111:22222222-2222-2222-2222-222222222222:33333333-3333-3333-3333-333333333333"
)

// fakeConnector records what the layer asked the fabric to do.
type fakeConnector struct {
	connected     [][]nvmeof.Target
	disconnected  []string
	connectErr    error
	disconnectErr error
}

func (f *fakeConnector) Connect(context.Context, nvmeof.Target) error { return f.connectErr }

func (f *fakeConnector) ConnectPaths(_ context.Context, ts []nvmeof.Target) ([]nvmeof.PathResult, error) {
	f.connected = append(f.connected, ts)
	if f.connectErr != nil {
		return nil, f.connectErr
	}
	out := make([]nvmeof.PathResult, 0, len(ts))
	for _, t := range ts {
		out = append(out, nvmeof.PathResult{Target: t})
	}
	return out, nil
}

func (f *fakeConnector) Disconnect(_ context.Context, nqn string) error {
	f.disconnected = append(f.disconnected, nqn)
	return f.disconnectErr
}

func (f *fakeConnector) DisconnectController(context.Context, nvme.Controller) error { return nil }

func (f *fakeConnector) IsConnected(context.Context, string) (bool, error) { return false, nil }

// fakeDevices answers device lookups from a fixed list.
type fakeDevices struct {
	devices []nvme.Device
	err     error

	// asked records every selector the layer looked up with, in order, so a
	// test can say which question was put first and how many were needed.
	asked []nvme.DeviceSelector
}

func (f *fakeDevices) List(context.Context) ([]nvme.Device, error) { return f.devices, f.err }

func (f *fakeDevices) ListWithSelector(_ context.Context, sel nvme.DeviceSelector) ([]nvme.Device, error) {
	f.asked = append(f.asked, sel)
	if f.err != nil {
		return nil, f.err
	}
	var out []nvme.Device
	for _, d := range f.devices {
		if sel.Matches(d) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fakeDevices) ByUUID(context.Context, string) (nvme.Device, error) {
	return nvme.Device{}, errors.New("not used")
}

func (f *fakeDevices) ByDevicePath(context.Context, string) (nvme.Device, error) {
	return nvme.Device{}, errors.New("not used")
}

func (f *fakeDevices) ByNamespace(context.Context, string, nvme.NamespaceID) (nvme.Device, error) {
	return nvme.Device{}, errors.New("not used")
}

// device builds an attached namespace as a resolver would report it.
//
// Serviceability is expressed through the ANA state of the namespace's paths,
// which is what nvme.Device.Accessible judges a namespace with an ANA view on:
// an inaccessible path is a device that is present in sysfs and cannot take I/O.
// testDevRoot is this test binary's /dev.
//
// Bringing a fabric layer up waits for the namespace to be openable, not merely
// listed, because a device path is synthesized from a sysfs entry's name and is
// no promise that the node behind it is there yet. A fake naming /dev/nvme0n1
// would send that open at whatever the machine running the tests has at that
// path. So the fakes hand out paths under here, and the file exists.
var testDevRoot string

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "layers-dev")
	if err != nil {
		panic(err)
	}
	testDevRoot = root
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

// devPath is where a namespace of this name lives for a test, as a file that
// opens.
func devPath(name string) string {
	path := filepath.Join(testDevRoot, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		panic(err)
	}
	return path
}

func device(name string, serving bool) nvme.Device {
	ana := nvme.ANAInaccessible
	if serving {
		ana = nvme.ANAOptimized
	}
	return nvme.Device{
		Namespace: nvme.Namespace{
			ID: 1, Name: name, DevicePath: devPath(name), Dev: "259:1",
			LogicalBlockSize: 512, Capacity: 1 << 21,
			Paths: []nvme.Path{{Controller: "nvme0", NSID: 1, ANAState: ana}},
		},
		Subsystem: nvme.Subsystem{NQN: testNQN},
	}
}

func testConnection() lvol.Connection {
	return lvol.Connection{
		NQN:  testNQN,
		NSID: 1,
		Endpoints: []lvol.Endpoint{
			{Address: "10.0.0.1", Port: 4420, Transport: "tcp"},
			{Address: "10.0.0.2", Port: 4420, Transport: "tcp"},
		},
	}
}

func newFabric(t *testing.T, conn *fakeConnector, devs *fakeDevices) *Fabric {
	t.Helper()
	return NewFabric(FabricConfig{
		Connection: testConnection(),
		Connector:  conn,
		Devices:    devs,
	})
}

// A namespace that is attached and serving is ready, and its device is what the
// layer hands upward.
func TestFabricObserveReady(t *testing.T) {
	f := newFabric(t, &fakeConnector{}, &fakeDevices{devices: []nvme.Device{device("nvme0n1", true)}})

	state, _, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if state != volstack.StateReady {
		t.Fatalf("state = %s, want Ready", state)
	}
}

// No namespace at all is absent, which is the one state that permits Ensure to
// connect.
func TestFabricObserveAbsent(t *testing.T) {
	f := newFabric(t, &fakeConnector{}, &fakeDevices{})

	state, _, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if state != volstack.StateAbsent {
		t.Fatalf("state = %s, want Absent", state)
	}
}

// A device that is present but cannot serve is partial, not ready. A stack above
// a device in that state would format or mount something that answers no I/O,
// which is the distinction this layer owes the layers above it.
func TestFabricObservePresentButNotServingIsPartial(t *testing.T) {
	f := newFabric(t, &fakeConnector{}, &fakeDevices{devices: []nvme.Device{device("nvme0n1", false)}})

	state, _, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if state == volstack.StateReady {
		t.Fatal("a device with no live controller was reported Ready")
	}
	if state != volstack.StatePartial {
		t.Fatalf("state = %s, want Partial", state)
	}
}

// Ensure connects every endpoint the control plane published, in the order it
// published them, because connecting out of order hands I/O to the wrong node
// until the kernel has the full ANA picture.
func TestFabricEnsureConnectsEveryEndpointInOrder(t *testing.T) {
	conn := &fakeConnector{}
	f := newFabric(t, conn, &fakeDevices{devices: []nvme.Device{device("nvme0n1", true)}})

	art, err := f.Ensure(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(conn.connected) != 1 {
		t.Fatalf("ConnectPaths was called %d times, want once", len(conn.connected))
	}
	got := conn.connected[0]
	if len(got) != 2 || got[0].Address != "10.0.0.1" || got[1].Address != "10.0.0.2" {
		t.Fatalf("connected %v, want the published endpoints in their published order", got)
	}
	dev, ok := art.Device()
	if !ok || dev.Path != devPath("nvme0n1") {
		t.Fatalf("artifact = %+v, want the namespace device", art.Devices)
	}
}

// The namespace belongs to the control plane, so this layer has nothing to
// destroy. A verb with nothing to do returns without error rather than refusing.
func TestFabricDestroyDoesNothing(t *testing.T) {
	conn := &fakeConnector{}
	f := newFabric(t, conn, &fakeDevices{devices: []nvme.Device{device("nvme0n1", true)}})

	if err := f.Destroy(context.Background(), volstack.Artifact{}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(conn.disconnected) != 0 {
		t.Fatal("Destroy tore the fabric down; the namespace is the control plane's to remove")
	}
}

// A subsystem that can hold other volumes is never torn down on one volume's
// unstage. This is the property the layer exists for: disconnecting takes every
// namespace on the subsystem with it, and on a namespaced pool those are other
// tenants' volumes on the same node.
func TestFabricReleaseLeavesASharedSubsystemConnected(t *testing.T) {
	conn := &fakeConnector{}
	// A namespace at an NSID above one is conclusive from sysfs alone: the
	// subsystem hosts more than a single namespace.
	dev := device("nvme0n1", true)
	dev.Namespace.ID = 2
	dev.Subsystem.Namespaces = []nvme.Namespace{dev.Namespace}

	f := NewFabric(FabricConfig{
		Connection: lvol.Connection{NQN: testNQN, NSID: 2, Endpoints: testConnection().Endpoints},
		Connector:  conn,
		Devices:    &fakeDevices{devices: []nvme.Device{dev}},
	})

	if err := f.Release(context.Background(), volstack.Artifact{}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if len(conn.disconnected) != 0 {
		t.Fatalf("a shared subsystem was disconnected: %v", conn.disconnected)
	}
}

// When whether the subsystem is shared cannot be determined, Release fails and
// disconnects nothing.
//
// A single namespace at NSID 1 is byte-for-byte identical in sysfs to a private
// subsystem, so the answer comes from an Identify the kernel can only give for a
// live controller. Failing there is the safe direction: an unstage that errors is
// retried, and one that guessed wrong takes a co-tenant's device away.
func TestFabricReleaseFailsClosedWhenSharingIsUndecidable(t *testing.T) {
	conn := &fakeConnector{}
	f := newFabric(t, conn, &fakeDevices{devices: []nvme.Device{device("nvme0n1", true)}})

	err := f.Release(context.Background(), volstack.Artifact{})
	if err == nil {
		t.Fatal("Release succeeded although it could not tell whether the subsystem is shared")
	}
	if len(conn.disconnected) != 0 {
		t.Fatalf("it disconnected anyway: %v", conn.disconnected)
	}
}

// Release has to succeed when the device is already gone, which is the normal
// case after total path loss rather than an edge case.
func TestFabricReleaseToleratesAnAbsentDevice(t *testing.T) {
	conn := &fakeConnector{}
	f := newFabric(t, conn, &fakeDevices{})

	if err := f.Release(context.Background(), volstack.Artifact{}); err != nil {
		t.Fatalf("Release with no device: %v", err)
	}
	if len(conn.disconnected) != 0 {
		t.Error("Release disconnected a subsystem whose device was already gone")
	}
}

// Healthy is the read a heal dispatches on: a device that cannot serve is not
// healthy, and one that can is.
func TestFabricHealthy(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
		want bool
	}{
		{"a serving namespace", true, true},
		{"a namespace with no live controller", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFabric(t, &fakeConnector{}, &fakeDevices{devices: []nvme.Device{device("nvme0n1", tc.live)}})
			got, err := f.Healthy(context.Background(), volstack.Artifact{})
			if err != nil {
				t.Fatalf("Healthy: %v", err)
			}
			if got != tc.want {
				t.Errorf("Healthy = %v, want %v", got, tc.want)
			}
		})
	}
}

// A heal reconnects rather than recreating, because the namespace is the control
// plane's and the data behind it already exists.
func TestFabricHealReconnects(t *testing.T) {
	conn := &fakeConnector{}
	f := newFabric(t, conn, &fakeDevices{devices: []nvme.Device{device("nvme0n1", true)}})

	if err := f.Heal(context.Background(), volstack.Artifact{}, volstack.Artifact{}); err != nil {
		t.Fatalf("Heal: %v", err)
	}
	if len(conn.connected) != 1 {
		t.Fatalf("Heal issued %d connects, want one", len(conn.connected))
	}
}

// The layer records where to read its secret rather than the secret itself: the
// record outlives the pod and a credential in it would sit in cleartext on every
// node that ever staged the volume.
func TestFabricParamsCarryNoSecret(t *testing.T) {
	f := NewFabric(FabricConfig{
		Connection:   testConnection(),
		Connector:    &fakeConnector{},
		Devices:      &fakeDevices{},
		DHCHAPSecret: "s3cret-key-material",
	})

	params := f.Params()
	p, ok := params.(FabricParams)
	if !ok {
		t.Fatalf("Params returned %T", params)
	}
	if p.NQN != testNQN {
		t.Errorf("NQN = %q, want the subsystem", p.NQN)
	}
	for _, field := range []string{p.NQN, p.HostNQN} {
		if field == "s3cret-key-material" {
			t.Fatal("the recorded parameters carry the DHCHAP secret itself")
		}
	}
}

// The layer's name is in the record and a teardown after an upgrade replays a
// record an earlier version wrote, so it is stable rather than derived.
func TestFabricNameIsStable(t *testing.T) {
	f := newFabric(t, &fakeConnector{}, &fakeDevices{})
	if got := f.Name(); got != "fabric" {
		t.Errorf("Name = %q, want fabric", got)
	}
}

// movedDevice is the namespace as it comes back after a failover: the volume's
// data is in a clone, exported by another subsystem and holding whatever
// namespace id that subsystem gave it, and the one thing that did not change is
// the namespace UUID the control plane knows the volume by.
func movedDevice(uuid string) nvme.Device {
	d := device("nvme3n7", true)
	d.Namespace.ID = 7
	d.Namespace.UUID = uuid
	d.Subsystem.NQN = testNQN + "-clone"
	return d
}

// TestFabricFindsTheNamespaceByItsIdentityWhenTheCoordinatesMiss is the failover
// case. A volume is addressed by subsystem and namespace id, and neither
// survives being served out of a clone, so a layer that could only ask that
// question would report a volume that is attached and serving as absent, and
// stage would go on to build a second stack over nothing.
func TestFabricFindsTheNamespaceByItsIdentityWhenTheCoordinatesMiss(t *testing.T) {
	const uuid = "3f2b1c00-0000-4000-8000-00000000beef"
	devs := &fakeDevices{devices: []nvme.Device{movedDevice(uuid)}}

	conn := testConnection()
	conn.UUID = uuid
	f := NewFabric(FabricConfig{Connection: conn, Connector: &fakeConnector{}, Devices: devs})

	state, art, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if state != volstack.StateReady {
		t.Fatalf("state: got %v, want ready for a namespace that is attached and serving", state)
	}
	if len(art.Devices) != 1 || art.Devices[0].Name != "nvme3n7" {
		t.Fatalf("artifact: got %+v, want the namespace the volume actually lives on", art.Devices)
	}
}

// TestFabricAsksForTheIdentityFirst. Every simplyblock namespace carries the
// volume's UUID, and it is the only one of the three that survives the volume
// being served out of a clone, so it is the question to ask. The subsystem and
// namespace id are where the volume was published, which is a weaker statement
// about where it is.
func TestFabricAsksForTheIdentityFirst(t *testing.T) {
	const uuid = "3f2b1c00-0000-4000-8000-00000000beef"
	present := device("nvme0n1", true)
	present.Namespace.UUID = uuid
	devs := &fakeDevices{devices: []nvme.Device{present}}

	conn := testConnection()
	conn.UUID = uuid
	f := NewFabric(FabricConfig{Connection: conn, Connector: &fakeConnector{}, Devices: devs})

	if _, _, err := f.Observe(context.Background(), volstack.Artifact{}); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if len(devs.asked) != 1 {
		t.Fatalf("asked %d questions, want one: %+v", len(devs.asked), devs.asked)
	}
	if devs.asked[0].UUID != uuid {
		t.Errorf("asked %+v first, want the namespace identity", devs.asked[0])
	}
}

// TestFabricFallsBackToTheSubsystemCoordinates. A namespace whose target sets no
// UUID reports none through sysfs, and the volume is still attached and still
// has to be found, so the published coordinates remain the second question.
func TestFabricFallsBackToTheSubsystemCoordinates(t *testing.T) {
	devs := &fakeDevices{devices: []nvme.Device{device("nvme0n1", true)}} // no UUID on it

	conn := testConnection()
	conn.UUID = "3f2b1c00-0000-4000-8000-00000000beef"
	f := NewFabric(FabricConfig{Connection: conn, Connector: &fakeConnector{}, Devices: devs})

	state, art, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if state != volstack.StateReady {
		t.Fatalf("state: got %v, want ready", state)
	}
	if len(art.Devices) != 1 || art.Devices[0].Name != "nvme0n1" {
		t.Fatalf("artifact: got %+v", art.Devices)
	}
	if len(devs.asked) != 2 || devs.asked[1].NQN != testNQN {
		t.Errorf("asked %+v, want the identity then the coordinates", devs.asked)
	}
}

// TestFabricStillPrefersTheServiceablePathOfSeveral. Looking a volume up by
// identity must not lose what looking it up by coordinates knows: a stale
// controller leaves two namespaces carrying one volume, and only one of them can
// take I/O. This is why the identity is a selector and not a lookup of its own.
func TestFabricStillPrefersTheServiceablePathOfSeveral(t *testing.T) {
	const uuid = "3f2b1c00-0000-4000-8000-00000000beef"
	stale := device("nvme0n1", false)
	stale.Namespace.UUID = uuid
	live := device("nvme1n1", true)
	live.Namespace.UUID = uuid
	devs := &fakeDevices{devices: []nvme.Device{stale, live}}

	conn := testConnection()
	conn.UUID = uuid
	f := NewFabric(FabricConfig{Connection: conn, Connector: &fakeConnector{}, Devices: devs})

	_, art, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if len(art.Devices) != 1 || art.Devices[0].Name != "nvme1n1" {
		t.Fatalf("artifact: got %+v, want the namespace that can serve I/O", art.Devices)
	}
}

// TestFabricEnsureFallsBackToTheNamespaceIdentity is the same fallback on the
// bring-up path, where its absence costs more: the wait for a device that is
// already attached under another number ends in a timeout, and the stage fails
// on a volume that is sitting there serving.
func TestFabricEnsureFallsBackToTheNamespaceIdentity(t *testing.T) {
	const uuid = "3f2b1c00-0000-4000-8000-00000000beef"
	devs := &fakeDevices{devices: []nvme.Device{movedDevice(uuid)}}

	conn := testConnection()
	conn.UUID = uuid
	f := NewFabric(FabricConfig{Connection: conn, Connector: &fakeConnector{}, Devices: devs})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	art, err := f.Ensure(ctx, volstack.Artifact{})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(art.Devices) != 1 || art.Devices[0].Name != "nvme3n7" {
		t.Fatalf("artifact: got %+v, want the namespace the volume actually lives on", art.Devices)
	}
}

// A connection that names a namespace by its UUID alone has no coordinates, and
// a selector built from none matches every NVMe device on the host. So a
// volume whose namespace is gone must be found absent, and its release must
// leave another volume's subsystem connected.
//
// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach): an
// unstage of a pNFS volume staged by the previous release builds a UUID-only
// connection, and with the namespace gone it detached an unrelated subsystem.
func TestFabricWithoutCoordinatesNeverMatchesAnotherVolume(t *testing.T) {
	other := movedDevice("aaaaaaaa-0000-4000-8000-000000000001")
	other.Subsystem.NQN = "nqn.2023-02.io.simplyblock:other"
	conn := &fakeConnector{}
	f := NewFabric(FabricConfig{
		Connection: lvol.Connection{UUID: "bbbbbbbb-0000-4000-8000-000000000002"},
		Connector:  conn,
		Devices:    &fakeDevices{devices: []nvme.Device{other}},
	})

	state, _, err := f.Observe(context.Background(), volstack.Artifact{})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if state != volstack.StateAbsent {
		t.Errorf("state: got %v, want absent for a namespace that is gone", state)
	}
	if err := f.Release(context.Background(), volstack.Artifact{}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if len(conn.disconnected) != 0 {
		t.Errorf("Release disconnected %v, which belongs to another volume", conn.disconnected)
	}
}
