// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The capacity formula, its boundaries, and the configuration that feeds it.
// Scenarios U-01 to U-04, U-06, U-07, and U-09 of
// test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	gib      = int64(1) << 30
	testNode = "worker-1"
)

// fakeFS reports a fixed size and free space for any path. A file occupies
// its length, less the bytes holes names for it by base name.
type fakeFS struct {
	size, free int64
	holes      map[string]int64
}

func (f fakeFS) Allocated(path string) (int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return st.Size() - f.holes[filepath.Base(path)], nil
}

// loopVolume records a LoopFile volume and creates its image, sparse, at
// its full length.
func loopVolume(t *testing.T, d *Driver, name string, size int64) {
	t.Helper()
	if err := d.writeMeta(volumeMeta{Name: name, Size: size, Backing: BackingLoopFile}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.imagePath(name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(d.imagePath(name), size); err != nil {
		t.Fatal(err)
	}
}

func (f fakeFS) Usage(string) (int64, int64, error) { return f.size, f.free, nil }

func (f fakeFS) Inodes(string) (int64, int64, error) { return 1000, 400, nil }

// newTestDriver returns a driver over a temporary root with a 15% reserve.
func newTestDriver(t *testing.T, fs FS) *Driver {
	t.Helper()
	return New(Config{
		Version: "test", NodeID: testNode, Root: t.TempDir(),
		AllowedNamespace: "simplyblock", ReservePercent: 15,
	}, Deps{FS: fs})
}

func mustAvailable(t *testing.T, d *Driver) int64 {
	t.Helper()
	got, err := d.available()
	if err != nil {
		t.Fatalf("available: %v", err)
	}
	return got
}

// A loop file's space is allocated when it is created, so it is already
// missing from free and is not subtracted again (U-01).
func TestAvailableDoesNotCountLoopFilesTwice(t *testing.T) {
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 60 * gib})
	for _, name := range []string{"pvc-a", "pvc-b"} {
		loopVolume(t, d, name, 10*gib)
	}
	if got, want := mustAvailable(t, d), 60*gib-15*gib; got != want {
		t.Fatalf("available = %d, want %d", got, want)
	}
}

// A trim through the loop mount punches holes in the image, which frees
// space the volume can fill again. That space stays promised to the volume
// and is not offered to another (U-124).
func TestHolesInALoopFileStayPromised(t *testing.T) {
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 60 * gib, holes: map[string]int64{"pvc-a.img": 7 * gib}})
	for _, name := range []string{"pvc-a", "pvc-b"} {
		loopVolume(t, d, name, 10*gib)
	}
	if got, want := mustAvailable(t, d), 60*gib-15*gib-7*gib; got != want {
		t.Fatalf("available = %d, want %d", got, want)
	}
}

// A directory volume's requested size is promised in full, whatever its data
// already takes (U-02).
func TestAvailableSubtractsDirectoryVolumesInFull(t *testing.T) {
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 60 * gib})
	for _, name := range []string{"pvc-a", "pvc-b"} {
		if err := d.writeMeta(volumeMeta{Name: name, Size: 10 * gib, Backing: BackingDirectory}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := mustAvailable(t, d), 60*gib-15*gib-20*gib; got != want {
		t.Fatalf("available = %d, want %d", got, want)
	}
}

func TestAvailableOnAnEmptyRootIsFreeLessTheReserve(t *testing.T) { // U-03
	d := newTestDriver(t, fakeFS{size: 200 * gib, free: 200 * gib})
	if got, want := mustAvailable(t, d), 170*gib; got != want {
		t.Fatalf("available = %d, want %d", got, want)
	}
}

func TestARequestExactlyEqualToAvailableIsAdmitted(t *testing.T) { // U-04
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 50 * gib})
	if err := d.admit(35 * gib); err != nil {
		t.Fatalf("admit(available) = %v, want nil", err)
	}
	if err := d.admit(35*gib + 1); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("admit(available+1) = %v, want ResourceExhausted", err)
	}
}

func TestFreeBelowTheReserveOffersNothing(t *testing.T) { // U-06
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 10 * gib})
	if got := mustAvailable(t, d); got != 0 {
		t.Fatalf("available = %d, want 0", got)
	}
	if err := d.admit(1); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("admit(1) = %v, want ResourceExhausted", err)
	}
}

func TestGetCapacityReportsAvailableAsBothFields(t *testing.T) { // U-07
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 50 * gib})
	resp, err := d.Controller().GetCapacity(context.Background(), &csi.GetCapacityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.AvailableCapacity != 35*gib || resp.MaximumVolumeSize.GetValue() != 35*gib {
		t.Fatalf("GetCapacity = %d / %v, want %d for both", resp.AvailableCapacity, resp.MaximumVolumeSize, 35*gib)
	}
}

func TestReservePercentIsValidatedAtStartup(t *testing.T) { // U-09
	base := Config{NodeID: "n", Root: "/r", AllowedNamespace: "ns"}
	for pct, wantErr := range map[int]bool{0: false, 15: false, 99: false, 100: true, -1: true} {
		cfg := base
		cfg.ReservePercent = pct
		err := cfg.Validate()
		if wantErr != (err != nil) {
			t.Errorf("reserve %d: Validate = %v, want error %v", pct, err, wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "--reserve-percent") {
			t.Errorf("reserve %d: %v does not name the flag", pct, err)
		}
	}
}

func TestValidateRequiresTheNodeRootAndNamespace(t *testing.T) {
	for name, cfg := range map[string]Config{
		"--node-id":           {Root: "/r", AllowedNamespace: "ns"},
		"--root":              {NodeID: "n", AllowedNamespace: "ns"},
		"--allowed-namespace": {NodeID: "n", Root: "/r"},
	} {
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("without %s: Validate = %v", name, err)
		}
	}
}

// U-217: --key-store names a store the plugin runs, which the flags decide.
func TestKeyStoreFlagNamesARunningStore(t *testing.T) {
	for _, tc := range []struct {
		keyStore string
		running  []string
		wantErr  bool
	}{
		{"", []string{SecretKeyStoreName}, false},
		{SecretKeyStoreName, []string{SecretKeyStoreName}, false},
		{"KMIP", []string{SecretKeyStoreName, "KMIP"}, false},
		{"KMIP", []string{SecretKeyStoreName}, true},
		{"Vault", []string{SecretKeyStoreName, "KMIP"}, true},
	} {
		err := Config{KeyStore: tc.keyStore}.ValidateKeyStore(tc.running...)
		if tc.wantErr != (err != nil) {
			t.Errorf("--key-store=%q with %v: %v, want error %v", tc.keyStore, tc.running, err, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "--key-store") {
			t.Errorf("%v does not name the flag", err)
		}
	}
}

// Each node is its own topology segment, and the driver advertises the
// capabilities of design §5.7 and nothing more.
func TestTheDriverReportsItsNodeSegmentAndCapabilities(t *testing.T) {
	d := newTestDriver(t, fakeFS{})
	ctx := context.Background()

	info, err := d.Node().NodeGetInfo(ctx, &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.NodeId != testNode || info.AccessibleTopology.GetSegments()[TopologyKey] != testNode {
		t.Fatalf("NodeGetInfo = %v", info)
	}

	pi, _ := d.Identity().GetPluginInfo(ctx, &csi.GetPluginInfoRequest{})
	if pi.Name != DriverName {
		t.Fatalf("plugin name = %q", pi.Name)
	}

	cc, _ := d.Controller().ControllerGetCapabilities(ctx, &csi.ControllerGetCapabilitiesRequest{})
	ctrl := make([]csi.ControllerServiceCapability_RPC_Type, 0, len(cc.Capabilities))
	for _, c := range cc.Capabilities {
		ctrl = append(ctrl, c.GetRpc().GetType())
	}
	want := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_CAPACITY,
	}
	if len(ctrl) != len(want) || ctrl[0] != want[0] || ctrl[1] != want[1] {
		t.Fatalf("controller capabilities = %v, want %v", ctrl, want)
	}

	nc, _ := d.Node().NodeGetCapabilities(ctx, &csi.NodeGetCapabilitiesRequest{})
	node := make([]csi.NodeServiceCapability_RPC_Type, 0, len(nc.Capabilities))
	for _, c := range nc.Capabilities {
		node = append(node, c.GetRpc().GetType())
	}
	if len(node) != 2 || node[0] != csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME ||
		node[1] != csi.NodeServiceCapability_RPC_GET_VOLUME_STATS {
		t.Fatalf("node capabilities = %v", node)
	}
}
