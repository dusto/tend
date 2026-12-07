// Package events implements the multiplexed per-stream event store: a durable
// append-only log that is the sequence authority, plus live notification so a
// subscriber can tail one stream — replaying history then following live
// appends — with ordering and contiguity guaranteed within a stream and nothing
// assumed across streams.
package events

import (
	"encoding/json"
	"sync"

	"github.com/dusto/tend/api"
)

// Store is the integrated event store. Publish appends an event to the durable
// log (assigning its per-stream seq) and wakes the stream's subscribers; a
// subscriber reads the log forward from its cursor, so replay and live delivery
// are a single path and live events are durable and seq-continuous. A Store is
// safe for concurrent use.
type Store struct {
	log       *Log
	retention uint64 // most-recent raw records kept uncompacted per stream

	mu   sync.Mutex
	subs map[api.StreamID]map[*Sub]struct{}
}

// DefaultRetention is how many most-recent raw records a stream keeps
// uncompacted by default, so recent turns replay exactly.
const DefaultRetention = 256

// NewStore returns a Store backed by log with the default compaction retention.
func NewStore(log *Log) *Store {
	return &Store{log: log, retention: DefaultRetention, subs: make(map[api.StreamID]map[*Sub]struct{})}
}

// SetRetention sets how many most-recent raw records a stream keeps uncompacted.
// It is meant to be called at construction, before traffic.
func (s *Store) SetRetention(n uint64) { s.retention = n }

// Compact summarizes a completed range [from, to] of a stream into a summary
// record, but only when the range is beyond the retention window. Replay then
// serves the summary at from in place of the subsumed raw records, then the
// records after to; a cursor inside the range yields cursor_compacted. seq is
// never reused.
func (s *Store) Compact(streamID api.StreamID, scope api.EventScope, from, to uint64, payload json.RawMessage) error {
	return s.log.Compact(streamID, scope, from, to, s.retention, payload)
}

// Publish appends ev to the log (stamping its seq, kind, cursor, and ts) and
// wakes the stream's subscribers. It returns the stamped event.
func (s *Store) Publish(ev api.Event) (api.Event, error) {
	stamped, err := s.log.Append(ev)
	if err != nil {
		return api.Event{}, err
	}
	s.mu.Lock()
	for sub := range s.subs[stamped.StreamID] {
		sub.signal()
	}
	s.mu.Unlock()
	return stamped, nil
}

// Read returns up to limit records for streamID after the cursor, honoring
// compaction (see Log.Read).
func (s *Store) Read(streamID api.StreamID, after uint64, limit int) ([]api.Event, uint64, error) {
	return s.log.Read(streamID, after, limit)
}

// HighWater returns streamID's current tail.
func (s *Store) HighWater(streamID api.StreamID) uint64 {
	return s.log.HighWater(streamID)
}

// WorkspaceIDs returns the workspaces that have a workspace stream.
func (s *Store) WorkspaceIDs() []api.WorkspaceID { return s.log.WorkspaceIDs() }

// CompactableRange returns the widest range [from, to] of streamID that may be
// compacted right now: it begins after the already-compacted prefix and ends at
// the retention boundary, so the most-recent retention records stay uncompacted
// for exact replay. ok is false when nothing beyond retention remains (or the
// prefix already covers it). A caller decides whether to compact; this only
// bounds the safe range.
func (s *Store) CompactableRange(streamID api.StreamID) (from, to uint64, ok bool) {
	tail := s.log.HighWater(streamID)
	if tail <= s.retention {
		return 0, 0, false
	}
	to = tail - s.retention
	from = s.log.LastSummaryEnd(streamID) + 1
	if from > to {
		return 0, 0, false
	}
	return from, to, true
}

// Subscribe registers a subscriber for streamID and returns a Sub whose Wake
// channel fires (coalescing) whenever the stream gains records. Close to
// unsubscribe. A subscriber reads the log itself; the Store holds no per-stream
// event buffer, so a slow subscriber never blocks a publisher.
func (s *Store) Subscribe(streamID api.StreamID) *Sub {
	sub := &Sub{
		store:    s,
		streamID: streamID,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
	}
	s.mu.Lock()
	set := s.subs[streamID]
	if set == nil {
		set = make(map[*Sub]struct{})
		s.subs[streamID] = set
	}
	set[sub] = struct{}{}
	s.mu.Unlock()
	return sub
}

// subscriberCount reports how many subscribers are registered for streamID.
func (s *Store) subscriberCount(streamID api.StreamID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs[streamID])
}

func (s *Store) remove(sub *Sub) {
	s.mu.Lock()
	if set := s.subs[sub.streamID]; set != nil {
		delete(set, sub)
		if len(set) == 0 {
			delete(s.subs, sub.streamID)
		}
	}
	s.mu.Unlock()
}

// Sub is a live subscription to one stream. It carries no events itself: Wake
// signals that new records are available, and the reader reads them from the
// Store. Wake is coalescing (a pending wake is not duplicated).
type Sub struct {
	store    *Store
	streamID api.StreamID
	wake     chan struct{}
	stop     chan struct{}
	once     sync.Once
}

// Wake fires when the stream may have new records. It is coalescing, so a single
// receive may cover several appends; always read up to the current tail.
func (sub *Sub) Wake() <-chan struct{} { return sub.wake }

// Stop is closed when the subscription is closed, unblocking a waiting reader.
func (sub *Sub) Stop() <-chan struct{} { return sub.stop }

// Close unsubscribes and unblocks any reader waiting on Wake. It is idempotent.
func (sub *Sub) Close() {
	sub.once.Do(func() {
		close(sub.stop)
		sub.store.remove(sub)
	})
}

// signal delivers a coalescing wake (non-blocking).
func (sub *Sub) signal() {
	select {
	case sub.wake <- struct{}{}:
	default:
	}
}
