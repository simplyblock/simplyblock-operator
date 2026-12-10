// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The cached questions, with an injected clock (test plan U-74 to U-78).

package served

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

var snapshotV1 = schema.GroupVersion{Group: "snapshot.storage.k8s.io", Version: "v1"}

func newCache(resources map[string][]string) (*Cache, *countingDiscovery, *time.Time) {
	clock := time.Unix(1_800_000_000, 0)
	d := &countingDiscovery{FakeDiscovery: newDiscovery(resources)}
	return &Cache{Discovery: d, TTL: DefaultTTL, Now: func() time.Time { return clock }}, d, &clock
}

func TestCacheAnswersWithinTheTTLWithoutACall(t *testing.T) { // U-74
	c, d, clock := newCache(map[string][]string{snapshotV1.String(): nil})
	for range 3 {
		if got, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil || !got {
			t.Fatalf("GroupVersionServed = %v, %v", got, err)
		}
		*clock = clock.Add(DefaultTTL / 4)
	}
	if n := d.count(); n != 1 {
		t.Errorf("discovery called %d times within the TTL, want once", n)
	}
}

func TestCacheAsksAgainAtTheTTL(t *testing.T) { // U-75
	c, d, clock := newCache(map[string][]string{snapshotV1.String(): nil})
	if _, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(DefaultTTL)
	if _, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil {
		t.Fatal(err)
	}
	if n := d.count(); n != 2 {
		t.Errorf("discovery called %d times, want the question asked again exactly at the TTL", n)
	}
}

func TestCacheDoesNotCacheAnError(t *testing.T) { // U-76
	c, d, _ := newCache(map[string][]string{snapshotV1.String(): nil})
	d.err = errors.New("connection refused")
	if _, err := c.GroupVersionServed(t.Context(), snapshotV1); err == nil {
		t.Fatal("want the discovery error")
	}
	d.err = nil
	if got, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil || !got {
		t.Errorf("after the error: %v, %v; want the question asked again and answered", got, err)
	}
	if n := d.count(); n != 2 {
		t.Errorf("discovery called %d times, want 2", n)
	}
}

// Callers waiting on a question share the call that is answering it, its
// error included, so an API server that does not answer is asked once per
// wave of callers rather than once per caller, one timeout after another.
// The error is still not cached: the next question asks again.
func TestConcurrentCallersShareAFailure(t *testing.T) { // U-76
	c, d, _ := newCache(map[string][]string{snapshotV1.String(): nil})
	d.err, d.delay = errors.New("connection refused"), 100*time.Millisecond
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := c.GroupVersionServed(t.Context(), snapshotV1); err == nil {
				t.Error("a caller got no error from a failing server")
			}
		})
	}
	wg.Wait()
	if n := d.count(); n != 1 {
		t.Errorf("discovery called %d times by concurrent callers of one failing question, want once", n)
	}
	d.err, d.delay = nil, 0
	if got, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil || !got {
		t.Errorf("after the failure: %v, %v; want the question asked again", got, err)
	}
}

// A caller whose own context ended takes nobody else down with it: a waiter
// that joined its call asks again rather than returning the other caller's
// cancellation.
func TestAWaiterDoesNotInheritAnotherCallersCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	c2, _, _ := newCache(map[string][]string{snapshotV1.String(): nil})
	release := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := cached(canceled, c2, "q", func() (bool, error) { <-release; return false, canceled.Err() })
		first <- err
	}()
	time.Sleep(20 * time.Millisecond)
	second := make(chan error, 1)
	go func() {
		_, err := cached(t.Context(), c2, "q", func() (bool, error) { return true, nil })
		second <- err
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the canceled caller: %v", err)
	}
	if err := <-second; err != nil {
		t.Errorf("the waiter inherited the other caller's cancellation: %v", err)
	}
}

func TestCacheKeysEveryQuestionApart(t *testing.T) { // U-77
	c, d, _ := newCache(map[string][]string{snapshotV1.String(): nil, groupSnapshotGroup + "/v1beta2": nil})
	if got, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil || !got {
		t.Fatalf("GroupVersionServed = %v, %v", got, err)
	}
	before := d.count()
	got, err := c.NewestVersion(t.Context(), groupSnapshotGroup, groupSnapshotVersions...)
	if err != nil || got != "v1beta2" {
		t.Fatalf("NewestVersion = %q, %v; want v1beta2", got, err)
	}
	if d.count() == before {
		t.Error("NewestVersion was answered from the GroupVersionServed entry")
	}
	if got, err := c.GroupVersionServed(t.Context(), schema.GroupVersion{Group: groupSnapshotGroup, Version: "v1"}); err != nil || got {
		t.Errorf("GroupVersionServed of an unserved version = %v, %v; want false", got, err)
	}
}

func TestCacheUnderConcurrentQuestions(t *testing.T) { // U-78
	c, d, _ := newCache(map[string][]string{snapshotV1.String(): {"volumesnapshots"}})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if got, err := c.GroupVersionServed(t.Context(), snapshotV1); err != nil || !got {
				t.Errorf("GroupVersionServed = %v, %v", got, err)
			}
			if got, err := c.ResourceServed(t.Context(), snapshotV1.WithResource("volumesnapshots")); err != nil || !got {
				t.Errorf("ResourceServed = %v, %v", got, err)
			}
		})
	}
	wg.Wait()
	if n := d.count(); n != 2 {
		t.Errorf("discovery called %d times, want one per question in the window", n)
	}
}

func TestCacheGroupQuestions(t *testing.T) {
	c, d, _ := newCache(map[string][]string{"config.openshift.io/v1": nil})
	for range 2 {
		if got, err := c.GroupServed(t.Context(), "config.openshift.io"); err != nil || !got {
			t.Fatalf("GroupServed = %v, %v", got, err)
		}
		if got, err := c.Groups(t.Context()); err != nil || len(got) != 1 {
			t.Fatalf("Groups = %v, %v", got, err)
		}
	}
	if n := d.count(); n != 1 {
		t.Errorf("discovery called %d times, want the group list read once", n)
	}
}

// A cache without a client refuses every question, also when the client is a
// nil pointer stored in the interface, which is what a failed
// discovery.NewDiscoveryClientForConfig leaves behind.
func TestACacheWithoutAClientRefuses(t *testing.T) {
	var typedNil *discovery.DiscoveryClient
	for name, c := range map[string]*Cache{
		"nil":       {},
		"typed nil": {Discovery: typedNil},
	} {
		if _, err := c.GroupVersionServed(t.Context(), snapshotV1); err == nil {
			t.Errorf("%s client: a question was answered", name)
		}
	}
}
