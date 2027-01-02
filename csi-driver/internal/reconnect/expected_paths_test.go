// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package reconnect

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/simplyblock/csi-driver/internal/controlplane"
)

const (
	pathsNQN  = "nqn.2023-02.io.simplyblock:aaaaaaaa-0000-4000-8000-000000000000:lvol:e5555555-5555-4555-8555-555555555555"
	pathsLvol = "e5555555-5555-4555-8555-555555555555"
)

// connsClient answers LvolConnections with conns entries, or with err.
type connsClient struct {
	conns   *int
	err     *error
	queries *int
}

func (c connsClient) VolumeNodeInfo(context.Context, string) (*controlplane.NodeInfo, error) {
	return &controlplane.NodeInfo{}, nil
}

func (c connsClient) LvolConnections(context.Context, string, string) ([]*controlplane.LvolConnectResp, error) {
	*c.queries++
	if *c.err != nil {
		return nil, *c.err
	}
	out := make([]*controlplane.LvolConnectResp, *c.conns)
	for i := range out {
		out[i] = &controlplane.LvolConnectResp{}
	}
	return out, nil
}

func (c connsClient) StorageNodeStatus(context.Context, string) (string, error) {
	return "online", nil
}

// pathsFixture points the reconnect loop at one fake cluster whose answer and
// clock the test moves, and restores everything afterwards.
type pathsFixture struct {
	conns   int
	err     error
	queries int
	now     time.Time
}

func newPathsFixture(t *testing.T, conns int) *pathsFixture {
	t.Helper()
	f := &pathsFixture{conns: conns, now: time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)}

	savedResolver, savedClock := volumeClusters, clock
	expectedPathsMu.Lock()
	savedMap := expectedPathsMap
	expectedPathsMap = map[string]expectedPaths{}
	expectedPathsMu.Unlock()
	t.Cleanup(func() {
		volumeClusters, clock = savedResolver, savedClock
		expectedPathsMu.Lock()
		expectedPathsMap = savedMap
		expectedPathsMu.Unlock()
	})

	clock = func() time.Time { return f.now }
	volumeClusters = &clusterResolver{
		resolved: map[string]string{},
		newClient: func(context.Context, string) (volumeClient, error) {
			return connsClient{conns: &f.conns, err: &f.err, queries: &f.queries}, nil
		},
		list: func() ([]string, error) { return []string{clusterA}, nil },
	}
	return f
}

func (f *pathsFixture) expected(active int) int {
	return resolveExpectedPathCount(pathsNQN, clusterA, pathsLvol, active, "host")
}

// A volume attached while its cluster was a single-node seed has one path.
// When the cluster grows and the volume gains a secondary, the monitor has to
// learn the new count, or the kernel never connects the secondary and the
// volume loses all I/O when the seed node fails.
//
// Regression: 1p1k8 seed ladder, 2026-12-17.
func TestExpectedPathsFollowAVolumeThatGainsASecondary(t *testing.T) {
	f := newPathsFixture(t, 1)
	if got := f.expected(1); got != 1 {
		t.Fatalf("seed volume: expected %d paths, want 1", got)
	}

	f.conns = 2
	f.now = f.now.Add(expectedPathsRefresh)
	if got := f.expected(1); got != 2 {
		t.Fatalf("after the volume gained a secondary: expected %d paths, want 2", got)
	}
}

// Between refreshes the count comes from the cache, so a tick does not query
// the control plane for every attached volume.
func TestExpectedPathsAreCachedBetweenRefreshes(t *testing.T) {
	f := newPathsFixture(t, 2)
	f.expected(2)
	f.conns = 3
	f.now = f.now.Add(expectedPathsRefresh - time.Second)
	if got := f.expected(2); got != 2 {
		t.Fatalf("inside the refresh window: expected %d paths, want the cached 2", got)
	}
	if f.queries != 1 {
		t.Fatalf("control plane asked %d times inside the refresh window, want 1", f.queries)
	}
}

// A path that drops between refreshes is still seen as missing: the cache
// keeps the count, it does not follow the active paths down.
func TestALostPathIsSeenAsMissing(t *testing.T) {
	f := newPathsFixture(t, 2)
	f.expected(2)
	if got := f.expected(1); got != 2 {
		t.Fatalf("after losing a path: expected %d paths, want 2", got)
	}
}

// A volume whose secondary was removed from the cluster expects fewer paths
// once the control plane says so, instead of chasing a node that is gone.
func TestExpectedPathsFollowARemovedSecondary(t *testing.T) {
	f := newPathsFixture(t, 2)
	f.expected(2)
	f.conns = 1
	f.now = f.now.Add(expectedPathsRefresh)
	if got := f.expected(1); got != 1 {
		t.Fatalf("after its secondary was removed: expected %d paths, want 1", got)
	}
}

// A control plane that cannot answer keeps the cached count, and is not asked
// again until the next refresh.
func TestAFailedRefreshKeepsTheCountAndWaits(t *testing.T) {
	f := newPathsFixture(t, 2)
	f.expected(2)

	f.err = errors.New("connection refused")
	f.now = f.now.Add(expectedPathsRefresh)
	if got := f.expected(1); got != 2 {
		t.Fatalf("refresh failed: expected %d paths, want the cached 2", got)
	}
	f.now = f.now.Add(time.Second)
	f.expected(1)
	if f.queries != 2 {
		t.Fatalf("control plane asked %d times, want 2 (no retry inside the window)", f.queries)
	}
}

// The first time a subsystem is seen with the control plane unreachable, the
// active paths are the best count there is.
func TestFirstSightingWithoutControlPlaneUsesActivePaths(t *testing.T) {
	f := newPathsFixture(t, 0)
	f.err = errors.New("connection refused")
	if got := f.expected(2); got != 2 {
		t.Fatalf("expected %d paths, want the 2 active", got)
	}
}
