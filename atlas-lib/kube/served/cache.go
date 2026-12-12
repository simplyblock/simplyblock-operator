// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The discovery questions of served.go, answered from a cache. One Cache is
// shared by every caller in a process, so one question is one request per
// window for the whole operator.

package served

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

// DefaultTTL is how long an answer is trusted: shorter than the driver's
// resync, so a cluster that gains an API is noticed on the next reconcile, and
// long enough that a fleet of reconciles does not turn one question into a
// poll.
const DefaultTTL = 2 * time.Minute

// Cache answers the discovery questions of this package from answers at most
// TTL old. An error is never cached. It is safe for concurrent use, and
// concurrent askers of one question share one discovery call and its outcome,
// an error included, so a server that does not answer is asked once per wave
// of callers.
type Cache struct {
	// Discovery is the client the questions go to.
	Discovery discovery.DiscoveryInterface
	// TTL is how long an answer is trusted. Zero is DefaultTTL.
	TTL time.Duration
	// The clock is Now, or time.Now when nil. A test replaces it to age
	// answers.
	Now func() time.Time

	mu      sync.Mutex
	answers map[string]*answer
}

// answer is one question's cached result, and the call answering it now.
type answer struct {
	value   any
	askedAt time.Time
	valid   bool
	flight  *flight
}

// flight is one discovery call in progress. done closes when value and err
// are set.
type flight struct {
	done  chan struct{}
	value any
	err   error
}

// Groups is [Groups], cached.
func (c *Cache) Groups(ctx context.Context) ([]string, error) {
	groups, err := cached(ctx, c, "groups", func() ([]string, error) {
		return Groups(ctx, c.Discovery)
	})
	return slices.Clone(groups), err
}

// GroupServed is [GroupServed], answered from the cached group list.
func (c *Cache) GroupServed(ctx context.Context, group string) (bool, error) {
	groups, err := cached(ctx, c, "groups", func() ([]string, error) {
		return Groups(ctx, c.Discovery)
	})
	return slices.Contains(groups, group), err
}

// GroupVersionServed is [GroupVersionServed], cached.
func (c *Cache) GroupVersionServed(ctx context.Context, gv schema.GroupVersion) (bool, error) {
	return cached(ctx, c, "groupversion "+gv.String(), func() (bool, error) {
		return GroupVersionServed(ctx, c.Discovery, gv)
	})
}

// ResourceServed is [ResourceServed], cached.
func (c *Cache) ResourceServed(ctx context.Context, gvr schema.GroupVersionResource) (bool, error) {
	return cached(ctx, c, "resource "+gvr.String(), func() (bool, error) {
		return ResourceServed(ctx, c.Discovery, gvr)
	})
}

// NewestVersion is [NewestVersion], cached.
func (c *Cache) NewestVersion(ctx context.Context, group string, versions ...string) (string, error) {
	return cached(ctx, c, "newest "+group+" "+strings.Join(versions, ","), func() (string, error) {
		return NewestVersion(ctx, c.Discovery, group, versions...)
	})
}

// cached returns the answer to key when it is younger than the TTL. Otherwise
// it joins the call already asking, or asks, and caches a success.
func cached[T any](ctx context.Context, c *Cache, key string, ask func() (T, error)) (T, error) {
	var zero T
	if isNil(c.Discovery) {
		return zero, fmt.Errorf("no discovery client is configured")
	}
	for {
		value, err, retry := c.once(ctx, key, func() (any, error) { return ask() })
		if retry {
			continue
		}
		if err != nil {
			return zero, err
		}
		return value.(T), nil
	}
}

// once answers key from the cache, from the call in progress, or by asking.
// retry is set when the call this caller joined failed for its own caller's
// canceled context, which says nothing about this caller's question.
func (c *Cache) once(ctx context.Context, key string, ask func() (any, error)) (value any, err error, retry bool) {
	c.mu.Lock()
	if c.answers == nil {
		c.answers = map[string]*answer{}
	}
	a, ok := c.answers[key]
	if !ok {
		a = &answer{}
		c.answers[key] = a
	}
	now := c.now()
	if a.valid && now.Sub(a.askedAt) < c.ttl() {
		value = a.value
		c.mu.Unlock()
		return value, nil, false
	}
	if f := a.flight; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return nil, ctx.Err(), false
		}
		if isContextError(f.err) && ctx.Err() == nil {
			return nil, nil, true
		}
		return f.value, f.err, false
	}
	f := &flight{done: make(chan struct{})}
	a.flight = f
	c.mu.Unlock()

	f.value, f.err = ask()
	c.mu.Lock()
	a.flight = nil
	if f.err == nil {
		a.value, a.askedAt, a.valid = f.value, now, true
	}
	c.mu.Unlock()
	close(f.done)
	return f.value, f.err, false
}

// isNil reports whether d is nil, or a nil pointer stored in the interface.
func isNil(d discovery.DiscoveryInterface) bool {
	if d == nil {
		return true
	}
	v := reflect.ValueOf(d)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (c *Cache) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultTTL
}

func (c *Cache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// NewestVersionServing is [NewestVersionServing], cached.
func (c *Cache) NewestVersionServing(
	ctx context.Context, group string, resources []string, versions ...string,
) (string, error) {
	key := "newest-serving " + group + " " + strings.Join(resources, ",") + " " + strings.Join(versions, ",")
	return cached(ctx, c, key, func() (string, error) {
		return NewestVersionServing(ctx, c.Discovery, group, resources, versions...)
	})
}
