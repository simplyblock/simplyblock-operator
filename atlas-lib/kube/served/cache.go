// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The discovery questions of served.go, answered from a cache. One Cache is
// shared by every caller in a process, so one question is one request per
// window for the whole operator.

package served

import (
	"context"
	"fmt"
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
// concurrent askers of one question share one discovery call.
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

// answer is one question's cached result. Its own mutex serializes askers of
// the same question without holding up the others.
type answer struct {
	mu      sync.Mutex
	value   any
	askedAt time.Time
	valid   bool
}

// Groups is [Groups], cached.
func (c *Cache) Groups(ctx context.Context) ([]string, error) {
	groups, err := cached(c, "groups", func() ([]string, error) {
		return Groups(ctx, c.Discovery)
	})
	return slices.Clone(groups), err
}

// GroupServed is [GroupServed], answered from the cached group list.
func (c *Cache) GroupServed(ctx context.Context, group string) (bool, error) {
	groups, err := cached(c, "groups", func() ([]string, error) {
		return Groups(ctx, c.Discovery)
	})
	return slices.Contains(groups, group), err
}

// GroupVersionServed is [GroupVersionServed], cached.
func (c *Cache) GroupVersionServed(ctx context.Context, gv schema.GroupVersion) (bool, error) {
	return cached(c, "groupversion "+gv.String(), func() (bool, error) {
		return GroupVersionServed(ctx, c.Discovery, gv)
	})
}

// ResourceServed is [ResourceServed], cached.
func (c *Cache) ResourceServed(ctx context.Context, gvr schema.GroupVersionResource) (bool, error) {
	return cached(c, "resource "+gvr.String(), func() (bool, error) {
		return ResourceServed(ctx, c.Discovery, gvr)
	})
}

// NewestVersion is [NewestVersion], cached.
func (c *Cache) NewestVersion(ctx context.Context, group string, versions ...string) (string, error) {
	return cached(c, "newest "+group+" "+strings.Join(versions, ","), func() (string, error) {
		return NewestVersion(ctx, c.Discovery, group, versions...)
	})
}

// cached returns the answer to key when it is younger than the TTL, and asks
// otherwise.
func cached[T any](c *Cache, key string, ask func() (T, error)) (T, error) {
	var zero T
	if c.Discovery == nil {
		return zero, fmt.Errorf("no discovery client is configured")
	}
	a := c.entry(key)
	a.mu.Lock()
	defer a.mu.Unlock()

	now := c.now()
	if a.valid && now.Sub(a.askedAt) < c.ttl() {
		return a.value.(T), nil
	}
	value, err := ask()
	if err != nil {
		a.valid = false
		return zero, err
	}
	a.value, a.askedAt, a.valid = value, now, true
	return value, nil
}

func (c *Cache) entry(key string) *answer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.answers == nil {
		c.answers = map[string]*answer{}
	}
	a, ok := c.answers[key]
	if !ok {
		a = &answer{}
		c.answers[key] = a
	}
	return a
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
