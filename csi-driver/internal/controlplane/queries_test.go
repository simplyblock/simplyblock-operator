// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// fakeVolumeControlPlane answers the reads VolumeNodeInfo and LvolConnections
// make for one volume, which sits in the pool named by pool (none when
// empty), and counts each request by kind so a test can pin how much load a
// query puts on the control plane.
type fakeVolumeControlPlane struct {
	pools []StoragePool
	pool  string

	poolLists, volumeGets, connects int
}

func (f *fakeVolumeControlPlane) roundTrip(r *http.Request) (*http.Response, error) {
	respond := func(status int, body any) (*http.Response, error) {
		raw, _ := json.Marshal(body)
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
	}

	path := r.URL.Path
	if !strings.Contains(path, "/volumes/") {
		f.poolLists++
		return respond(http.StatusOK, f.pools)
	}
	if strings.HasSuffix(path, "/connect") {
		f.connects++
	} else {
		f.volumeGets++
	}
	if poolUUIDFromPath(path) != f.pool {
		return respond(http.StatusNotFound, map[string]string{"detail": "LVol " + testVolUUID + " not found"})
	}
	if strings.HasSuffix(path, "/connect") {
		return respond(http.StatusOK, []LvolConnectResp{{Nqn: "nqn.test", IP: "10.0.0.1", Port: 4420}})
	}
	return respond(http.StatusOK, map[string]any{
		"id":              testVolUUID,
		"storage_node_id": "node-a",
		"nodes":           []string{"/clusters/c/storage-nodes/node-a", "/clusters/c/storage-nodes/node-b"},
		"status":          "online",
	})
}

func newFakeVolumeControlPlane(pool string) (*fakeVolumeControlPlane, *ClusterClient) {
	f := &fakeVolumeControlPlane{
		pools: []StoragePool{
			{Name: testPool1Name, UUID: testPool1UUID},
			{Name: testPool2Name, UUID: testPool2UUID},
		},
		pool: pool,
	}
	return f, &ClusterClient{API: newTestClient(f.roundTrip)}
}

// TestVolumeNodeInfoReusesTheRecordThePoolScanFetched pins #273: on a client
// with no pool scope, the scan that finds the volume has already fetched its
// record, so VolumeNodeInfo reads it from there rather than asking again.
func TestVolumeNodeInfoReusesTheRecordThePoolScanFetched(t *testing.T) {
	f, cc := newFakeVolumeControlPlane(testPool2UUID)

	info, err := cc.VolumeNodeInfo(context.Background(), testVolUUID)
	if err != nil {
		t.Fatalf("VolumeNodeInfo: %v", err)
	}
	if info.NodeID != "node-a" || len(info.Nodes) != 2 || info.Nodes[1] != "node-b" || info.Status != "online" {
		t.Fatalf("VolumeNodeInfo = %+v, want node-a placed on [node-a node-b], online", info)
	}
	// One list, a 404 from the first pool, the hit in the second, and nothing more.
	if f.poolLists != 1 || f.volumeGets != 2 {
		t.Fatalf("requests: %d pool lists, %d volume GETs; want 1 and 2", f.poolLists, f.volumeGets)
	}
}

// TestVolumeQueriesShareOnePoolScan pins that the reconnect loop's pair of
// questions about one volume (placement, then connections) scans the pools
// once, not once per question.
func TestVolumeQueriesShareOnePoolScan(t *testing.T) {
	f, cc := newFakeVolumeControlPlane(testPool2UUID)

	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); err != nil {
		t.Fatalf("VolumeNodeInfo: %v", err)
	}
	conns, err := cc.LvolConnections(context.Background(), testVolUUID, "host-nqn")
	if err != nil {
		t.Fatalf("LvolConnections: %v", err)
	}
	if len(conns) != 1 {
		t.Fatalf("LvolConnections returned %d connections, want 1", len(conns))
	}
	if f.poolLists != 1 || f.volumeGets != 2 || f.connects != 1 {
		t.Fatalf("requests: %d pool lists, %d volume GETs, %d connects; want 1, 2 and 1",
			f.poolLists, f.volumeGets, f.connects)
	}
}

// TestRememberedPoolIsRelocatedWhenTheVolumeLeftIt pins that a volume moved to
// another pool of the same cluster after its pool was remembered is found
// again rather than reported as ErrVolumeNotFound, which would send the
// reconnect loop searching other clusters for a volume this one still holds.
func TestRememberedPoolIsRelocatedWhenTheVolumeLeftIt(t *testing.T) {
	f, cc := newFakeVolumeControlPlane(testPool1UUID)

	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); err != nil {
		t.Fatalf("VolumeNodeInfo: %v", err)
	}
	f.pool = testPool2UUID

	if _, err := cc.LvolConnections(context.Background(), testVolUUID, ""); err != nil {
		t.Fatalf("LvolConnections after a pool move: %v", err)
	}
	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); err != nil {
		t.Fatalf("VolumeNodeInfo after a pool move: %v", err)
	}
	if cc.volumePools[testVolUUID] != testPool2UUID {
		t.Fatalf("remembered pool = %q, want %q", cc.volumePools[testVolUUID], testPool2UUID)
	}
}

// TestRememberedPoolOfAVolumeNoPoolHoldsIsNotFound pins that a volume gone from
// every pool after its pool was remembered (deleted, or relocated to another
// member of its supercluster, which is another cluster) is ErrVolumeNotFound
// once the retry's scan finds it nowhere, exactly as on a client that never
// remembered it: the reconnect loop searches other clusters on that error and
// only on it.
func TestRememberedPoolOfAVolumeNoPoolHoldsIsNotFound(t *testing.T) {
	f, cc := newFakeVolumeControlPlane(testPool1UUID)

	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); err != nil {
		t.Fatalf("VolumeNodeInfo: %v", err)
	}
	f.pool = ""

	if _, err := cc.LvolConnections(context.Background(), testVolUUID, ""); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("LvolConnections: error = %v, want ErrVolumeNotFound", err)
	}
	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("VolumeNodeInfo: error = %v, want ErrVolumeNotFound", err)
	}
}

// TestScopedClientNeverScans pins that a client scoped to a pool asks that
// pool directly, as it did before pools were remembered.
func TestScopedClientNeverScans(t *testing.T) {
	f, cc := newFakeVolumeControlPlane(testPool1UUID)
	cc.ScopeToPool(testPool1UUID)

	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); err != nil {
		t.Fatalf("VolumeNodeInfo: %v", err)
	}
	if _, err := cc.LvolConnections(context.Background(), testVolUUID, ""); err != nil {
		t.Fatalf("LvolConnections: %v", err)
	}
	if f.poolLists != 0 || f.volumeGets != 1 || f.connects != 1 {
		t.Fatalf("requests: %d pool lists, %d volume GETs, %d connects; want 0, 1 and 1",
			f.poolLists, f.volumeGets, f.connects)
	}
}
