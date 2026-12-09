// Tests for the hub's per-kind heartbeat: a peer that stops answering is
// dropped within the heartbeat's span, and nothing else changes.

package link

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

// freezableConn stops delivering what the hub sends once frozen, as a dead
// node does: reads block and writes vanish, and TCP stays open.
type freezableConn struct {
	net.Conn
	mu        sync.Mutex
	frozen    chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *freezableConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *freezableConn) freeze() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.frozen == nil {
		c.frozen = make(chan struct{})
	}
}

func (c *freezableConn) gate() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frozen
}

func (c *freezableConn) Read(b []byte) (int, error) {
	if g := c.gate(); g != nil {
		select {
		case <-g: // never closed: a frozen peer reads nothing again
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Read(b)
}

func (c *freezableConn) Write(b []byte) (int, error) {
	if c.gate() != nil {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// freezingDialer dials the hub and hands back the connection to freeze.
func freezingDialer(hub *Hub) (Dialer, func() *freezableConn) {
	var (
		mu   sync.Mutex
		last *freezableConn
	)
	dial := func(ctx context.Context) (net.Conn, error) {
		raw, err := InsecureDialer(hub.Addr().String())(ctx)
		if err != nil {
			return nil, err
		}
		c := &freezableConn{Conn: raw, closed: make(chan struct{})}
		mu.Lock()
		last = c
		mu.Unlock()
		return c, nil
	}
	return dial, func() *freezableConn {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

func startFreezableAgent(t *testing.T, hub *Hub, id PeerID) func() *freezableConn {
	t.Helper()
	dial, conn := freezingDialer(hub)
	startAgent(t, hub, func(cfg *AgentConfig) {
		cfg.Dial = dial
		cfg.ID = id
		cfg.MinBackoff, cfg.MaxBackoff = time.Hour, time.Hour
	})
	waitForPeer(t, hub, id)
	return conn
}

var testHeartbeat = Heartbeat{Interval: 50 * time.Millisecond, Misses: 3}

func TestHeartbeatDropsAPeerThatStopsAnswering(t *testing.T) {
	var (
		mu   sync.Mutex
		lost []PeerID
	)
	hub := startHub(t, func(cfg *HubConfig) {
		cfg.Heartbeats = map[PeerKind]Heartbeat{PeerKindMDS: testHeartbeat}
		cfg.OnDisconnect = func(id PeerID) {
			mu.Lock()
			defer mu.Unlock()
			lost = append(lost, id)
		}
	})
	conn := startFreezableAgent(t, hub, MDSPeer("mds-0"))

	start := time.Now()
	conn().freeze()
	waitFor(t, "the frozen peer to be dropped", func() bool { return hub.Registry().Len() == 0 })
	if took := time.Since(start); took > time.Second {
		t.Errorf("dropped after %s, want within about %s", took, 4*testHeartbeat.Interval)
	}
	waitFor(t, "OnDisconnect to name the peer", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(lost) == 1 && lost[0] == MDSPeer("mds-0")
	})
}

func TestHeartbeatKeepsAPeerThatAnswers(t *testing.T) {
	hub := startHub(t, func(cfg *HubConfig) {
		cfg.Heartbeats = map[PeerKind]Heartbeat{PeerKindMDS: testHeartbeat}
	})
	startFreezableAgent(t, hub, MDSPeer("mds-0"))
	neverWithin(t, 20*testHeartbeat.Interval, "an answering peer to be dropped", func() bool {
		return hub.Registry().Len() == 0
	})
}

func TestHeartbeatRunsOnlyForTheKindsConfigured(t *testing.T) {
	hub := startHub(t, func(cfg *HubConfig) {
		cfg.Heartbeats = map[PeerKind]Heartbeat{PeerKindMDS: testHeartbeat}
	})
	conn := startFreezableAgent(t, hub, NodePeer("worker-1"))
	conn().freeze()
	neverWithin(t, 20*testHeartbeat.Interval, "a node peer to be dropped by the MDS heartbeat", func() bool {
		return hub.Registry().Len() == 0
	})
}
