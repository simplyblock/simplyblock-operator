// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the takeover metrics, against the simulated cluster of sim_test.go.

package mdsfailover

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
)

// resetMetrics empties the package's metrics, which every test shares.
func resetMetrics(t *testing.T) {
	t.Helper()
	takeoversTotal.Reset()
	takeoverDurationSeconds.Reset()
	fenceFailuresTotal.Reset()
}

func takeovers(cause Cause) float64 {
	return testutil.ToFloat64(takeoversTotal.WithLabelValues(simCluster, string(cause)))
}

func TestATakeoverIsCountedOnceAndTimed(t *testing.T) {
	resetMetrics(t)
	s := lostActiveSim(t, 3)
	s.tick()
	s.clock.advance(21 * time.Second)
	runUntilQuiet(t, s, 10)
	for range 3 {
		s.tick()
	}
	if n := testutil.CollectAndCount(takeoverDurationSeconds); n != 1 {
		t.Errorf("%d duration series, want 1", n)
	}
	if got := takeovers(CauseLost); got != 1 {
		t.Errorf("%v takeovers with cause Lost, want 1", got)
	}
}

// A takeover the operator finds half done after a restart has neither its
// cause nor its start, so it is not counted as a loss that took no time.
func TestATakeoverFoundAfterARestartIsNotCounted(t *testing.T) {
	resetMetrics(t)
	s := lostActiveSim(t, 3)
	s.tick()
	s.clock.advance(21 * time.Second)
	s.fault(stepRebind, 2)
	s.tick()
	s.restart()
	runUntilQuiet(t, s, 10)
	if n := testutil.CollectAndCount(takeoversTotal); n != 0 {
		t.Errorf("%d series of takeovers, want none", n)
	}
}

// An export that is new, and still being assembled, is no takeover.
func TestANewExportIsNotCountedAsATakeover(t *testing.T) {
	resetMetrics(t)
	s := newSim(t)
	s.serving(pod0, 1)
	s.bind(1)
	runUntilQuiet(t, s, 5)
	s.exports[0].AssembledBy = ""
	runUntilQuiet(t, s, 5)
	if n := testutil.CollectAndCount(takeoversTotal); n != 0 {
		t.Errorf("%d series of takeovers, want none", n)
	}
}

func TestAFailedFenceIsCounted(t *testing.T) {
	resetMetrics(t)
	s := firstExportSim(t)
	s.promoteFn = func(*sim, string, nfsexportrpc.PromoteRequest) (nfsexportrpc.PromoteResult, error) {
		return nfsexportrpc.PromoteResult{Outcome: nfsexportrpc.PromoteFenceFailed, Device: "vol-3", Step: "register"}, nil
	}
	s.tick()
	if got := testutil.ToFloat64(fenceFailuresTotal.WithLabelValues(simCluster)); got != 1 {
		t.Errorf("%v fence failures, want 1", got)
	}
}
