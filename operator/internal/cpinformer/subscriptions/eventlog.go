// The event-log subscription: it streams each cluster's control-plane event
// log and hands the entries to the event bridge, which records the relevant
// ones as Kubernetes events (design-control-plane-event-bridge.md §5).
//
// Unlike the other subscriptions here it keeps no cache and triggers no
// reconcile. A log is not state to mirror: an entry is news once, and what the
// bridge needs is the entry itself, in order, told apart by whether it arrived
// in a reconnect's snapshot (which repeats entries already seen), as a new
// entry, or as a repetition folded into an existing one.
//
// The stream is a tailed scope: the snapshot is the last 50 entries, and an
// entry pushed out of that window arrives as deleted. That is not news, so it
// is not passed on.
package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
)

// LogEntry is one entry of a cluster's event log, matching the control
// plane's v2 ClusterLogEntryDTO. The object fields name what the entry is
// about; on a device entry NodeID is the device's own id, so ObjectNodeID is
// the one that names a node.
type LogEntry struct {
	ID        string    `json:"id"`
	ClusterID string    `json:"cluster_id"`
	Date      time.Time `json:"date"`
	NodeID    string    `json:"node_id"`
	Event     string    `json:"event"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	StorageID *int      `json:"storage_id"`
	VUID      *int      `json:"vuid"`
	Status    string    `json:"status"`
	Domain    string    `json:"domain"`
	CausedBy  string    `json:"caused_by"`
	Count     int       `json:"count"`
	// Code is the situation the entry reports, empty on an entry written
	// before the control plane recorded one.
	Code         string `json:"code"`
	ObjectKind   string `json:"object_kind"`
	ObjectID     string `json:"object_id"`
	ObjectNodeID string `json:"object_node_id"`
	ObjectPoolID string `json:"object_pool_id"`
}

// LogBatchKind says how a batch of entries arrived.
type LogBatchKind string

const (
	// LogBatchSnapshot is the stream's tail as it stood when it (re)connected:
	// entries the bridge may have recorded already.
	LogBatchSnapshot LogBatchKind = "snapshot"
	// LogBatchCreated is an entry written since.
	LogBatchCreated LogBatchKind = "created"
	// LogBatchUpdated is an existing entry whose count went up: the same
	// occurrence repeated.
	LogBatchUpdated LogBatchKind = "updated"
)

// LogBatch is what one stream event carried for one cluster.
type LogBatch struct {
	ClusterID string
	Kind      LogBatchKind
	Entries   []LogEntry
}

// EventLogSubscription streams the event log of every cluster whose scope is
// open and queues its entries for the bridge. Its scope is the cluster id.
type EventLogSubscription struct {
	ch chan LogBatch

	mu       sync.Mutex
	overflow map[string]bool
}

// NewEventLogSubscription returns a subscription whose queue holds capacity
// batches.
func NewEventLogSubscription(capacity int) *EventLogSubscription {
	return &EventLogSubscription{ch: make(chan LogBatch, capacity), overflow: map[string]bool{}}
}

// Name implements cpinformer.Subscription.
func (s *EventLogSubscription) Name() string { return "eventlog" }

// Path implements cpinformer.Subscription.
func (s *EventLogSubscription) Path(scope cpinformer.Scope) string {
	return fmt.Sprintf("/api/v2/clusters/%s/logs", scope[0])
}

// Ingest implements cpinformer.Subscription. It decodes the event and queues
// it without ever waiting: a full queue would otherwise stall the stream, and
// the log keeps being written while it does. A batch with no room is dropped
// and the cluster is marked, so the bridge reports the stretch it may have
// missed instead of skipping it unnoticed.
func (s *EventLogSubscription) Ingest(_ context.Context, ev cpinformer.Event) error {
	batch := LogBatch{ClusterID: ev.Scope[0]}
	switch ev.Kind {
	case cpinformer.EventSnapshot:
		batch.Kind = LogBatchSnapshot
		if err := json.Unmarshal(ev.Data, &batch.Entries); err != nil {
			return fmt.Errorf("decode the event log snapshot of cluster %s: %w", batch.ClusterID, err)
		}
	case cpinformer.EventCreated, cpinformer.EventUpdated:
		batch.Kind = LogBatchCreated
		if ev.Kind == cpinformer.EventUpdated {
			batch.Kind = LogBatchUpdated
		}
		var entry LogEntry
		if err := json.Unmarshal(ev.Data, &entry); err != nil {
			return fmt.Errorf("decode an event log entry of cluster %s: %w", batch.ClusterID, err)
		}
		batch.Entries = []LogEntry{entry}
	default:
		// An entry leaving the tail, or a kind this subscription has no use for.
		return nil
	}
	select {
	case s.ch <- batch:
	default:
		s.mu.Lock()
		s.overflow[batch.ClusterID] = true
		s.mu.Unlock()
	}
	return nil
}

// Batches is the queue the bridge drains.
func (s *EventLogSubscription) Batches() <-chan LogBatch { return s.ch }

// TakeOverflow reports whether a batch of the cluster was dropped since the
// last call, and clears the mark.
func (s *EventLogSubscription) TakeOverflow(clusterID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := s.overflow[clusterID]
	delete(s.overflow, clusterID)
	return dropped
}
