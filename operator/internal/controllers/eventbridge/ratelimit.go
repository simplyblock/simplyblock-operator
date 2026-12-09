package eventbridge

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// perObjectPerMinute is how many of the control plane's events one object
	// gets a minute (§10). A burst up to it is recorded at once; beyond it the
	// object earns one more every six seconds.
	perObjectPerMinute = 10

	// ReasonEventsSuppressed is the Normal event on an object that went over
	// its rate, once a minute, saying how many entries were left out and of
	// which reasons.
	ReasonEventsSuppressed = "ControlPlaneEventsSuppressed"
)

// bucket is one object's token bucket.
type bucket struct {
	tokens float64
	last   time.Time
}

// suppression is what an object lost to the rate limit since its last summary.
type suppression struct {
	object  client.Object
	since   time.Time
	count   int
	reasons map[string]int
}

// rateLimiter holds every object's bucket and suppression. Only the bridge's
// one goroutine uses it.
type rateLimiter struct {
	buckets    map[string]*bucket
	suppressed map[string]*suppression
}

func objectKey(obj client.Object) string {
	return fmt.Sprintf("%T/%s/%s", obj, obj.GetNamespace(), obj.GetName())
}

// allow takes a token from the object's bucket, refilled at
// perObjectPerMinute a minute up to that many, and reports whether there was
// one.
func (l *rateLimiter) allow(obj client.Object, now time.Time) bool {
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	key := objectKey(obj)
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: perObjectPerMinute, last: now}
		l.buckets[key] = b
	}
	b.tokens = min(perObjectPerMinute, b.tokens+now.Sub(b.last).Minutes()*perObjectPerMinute)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// suppress records an entry left out of the object's events.
func (l *rateLimiter) suppress(obj client.Object, reason string, now time.Time) {
	if l.suppressed == nil {
		l.suppressed = map[string]*suppression{}
	}
	key := objectKey(obj)
	s, ok := l.suppressed[key]
	if !ok {
		s = &suppression{object: obj, since: now, reasons: map[string]int{}}
		l.suppressed[key] = s
	}
	s.count++
	s.reasons[reason]++
}

// due takes the suppressions whose minute is up, so each object is told at
// most once a minute.
func (l *rateLimiter) due(now time.Time) []*suppression {
	var out []*suppression
	for key, s := range l.suppressed {
		if now.Sub(s.since) >= time.Minute {
			out = append(out, s)
			delete(l.suppressed, key)
		}
	}
	sort.Slice(out, func(i, j int) bool { return objectKey(out[i].object) < objectKey(out[j].object) })
	return out
}

// summary is the suppression's message: how many, and of which reasons, most
// frequent first.
func (s *suppression) summary() string {
	reasons := make([]string, 0, len(s.reasons))
	for r := range s.reasons {
		reasons = append(reasons, r)
	}
	sort.Slice(reasons, func(i, j int) bool {
		if s.reasons[reasons[i]] != s.reasons[reasons[j]] {
			return s.reasons[reasons[i]] > s.reasons[reasons[j]]
		}
		return reasons[i] < reasons[j]
	})
	parts := make([]string, len(reasons))
	for i, r := range reasons {
		parts[i] = fmt.Sprintf("%s ×%d", r, s.reasons[r])
	}
	return fmt.Sprintf("%d control-plane log entries about this object were not recorded as events, "+
		"over the limit of %d a minute: %s; see sbctl cluster get-logs", s.count, perObjectPerMinute,
		strings.Join(parts, ", "))
}
