// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for RunWhileLeading: of several controller replicas, only the one
// holding the Lease runs the work, and a standby takes it over when the holder
// steps down.

package kubernetes

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

// testLease keeps the handover inside a test's patience: the defaults would
// make a takeover wait out a 15-second lease.
func testLease(identity string) LeaderConfig {
	return LeaderConfig{
		Namespace:     "simplyblock",
		Name:          "spdkcsi-test-lease",
		Identity:      identity,
		LeaseDuration: 2 * time.Second,
		RenewDeadline: time.Second,
		RetryPeriod:   100 * time.Millisecond,
	}
}

// candidate is one replica: it counts how often it started the work and
// whether the work is running now.
type candidate struct {
	started atomic.Int32
	running atomic.Bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func runCandidate(t *testing.T, cfg LeaderConfig) *candidate {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &candidate{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		RunWhileLeading(ctx, cfg, func(workCtx context.Context) {
			c.started.Add(1)
			c.running.Store(true)
			go func() {
				<-workCtx.Done()
				c.running.Store(false)
			}()
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-c.done
	})
	return c
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestOnlyTheLeaseHolderRunsTheWork(t *testing.T) {
	client := fake.NewClientset()

	a := testLease("controller-a")
	a.Client = client
	b := testLease("controller-b")
	b.Client = client

	first := runCandidate(t, a)
	second := runCandidate(t, b)

	eventually(t, "one replica to lead", func() bool {
		return first.running.Load() || second.running.Load()
	})
	// Several renew periods: long enough for a second leader to appear if the
	// lease did not exclude it.
	time.Sleep(time.Second)
	if first.running.Load() && second.running.Load() {
		t.Fatal("both replicas run the work at once")
	}

	leader, standby := first, second
	if second.running.Load() {
		leader, standby = second, first
	}
	if standby.started.Load() != 0 {
		t.Fatalf("the standby started the work %d times without holding the lease", standby.started.Load())
	}

	// The leader's pod goes away: its context is canceled, it releases the
	// lease, and the standby takes the work over.
	leader.cancel()
	<-leader.done
	// The work's own goroutine clears the flag once its context is done, so
	// it is waited for rather than read the moment the elector returns.
	eventually(t, "the former leader's work to stop", func() bool { return !leader.running.Load() })
	eventually(t, "the standby to take over", standby.running.Load)
}

// Without a client there is no lease to hold, so the work runs unguarded,
// which is what a single replica with leader election off has always done.
func TestNoClientRunsTheWorkDirectly(t *testing.T) {
	var ran sync.WaitGroup
	ran.Add(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		RunWhileLeading(ctx, testLease("controller-a"), func(context.Context) { ran.Done() })
	}()
	ran.Wait()
	cancel()
	<-done
}
