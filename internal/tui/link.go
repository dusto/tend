package tui

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
)

// ErrDisconnected is returned by Link.Call while no daemon connection is up.
var ErrDisconnected = errors.New("not connected to tendd")

// Caller issues daemon RPCs. *client.Conn and *Link both satisfy it, which lets
// panels and tests run against either.
type Caller interface {
	Call(ctx context.Context, method string, params, result any) error
}

// MsgKind classifies a Link message.
type MsgKind int

// Link message kinds.
const (
	// MsgConnected: a connection was established and its streams re-subscribed.
	MsgConnected MsgKind = iota + 1
	// MsgDisconnected: the connection dropped or a dial failed (Err is set for
	// a failed dial). The link keeps retrying.
	MsgDisconnected
	// MsgEvent: a stream event arrived (Event is set).
	MsgEvent
)

// Msg is one message from a Link to its consumer.
type Msg struct {
	Kind  MsgKind
	Event api.Event
	Err   error
}

// Link is a reconnecting daemon connection that follows a set of event streams.
// It re-dials with backoff after a drop, re-subscribes every stream from its last
// processed cursor, and drops duplicate deliveries, so a consumer sees each event
// once and only has to react to MsgConnected by refreshing its snapshot.
type Link struct {
	opts client.Options
	// Backoff and MaxBackoff bound the re-dial delay (defaults 250ms and 5s).
	Backoff, MaxBackoff time.Duration

	msgs chan Msg
	ctx  context.Context // set by Run before any connection exists

	mu      sync.Mutex
	conn    *client.Conn
	streams map[api.StreamID]uint64 // followed stream -> last delivered cursor
	// resync marks streams whose events overflowed the message queue: later
	// events are dropped (the cursor stays at the last delivered one) until the
	// stream is re-subscribed from that cursor.
	resync map[api.StreamID]bool
}

// callTimeout bounds the Link's own subscribe calls so a wedged daemon cannot
// hang reconnection or recovery.
const callTimeout = 10 * time.Second

// queueSize is the Msgs buffer. Overflow never blocks the RPC read loop: it
// triggers a cursor-based resubscribe instead.
const queueSize = 256

// NewLink returns a Link that dials with opts. opts.OnNotify is owned by the Link.
func NewLink(opts client.Options) *Link {
	l := &Link{
		opts:       opts,
		Backoff:    250 * time.Millisecond,
		MaxBackoff: 5 * time.Second,
		msgs:       make(chan Msg, queueSize),
		streams:    map[api.StreamID]uint64{},
		resync:     map[api.StreamID]bool{},
	}
	l.opts.OnNotify = l.notify
	return l
}

// Msgs is the consumer's message feed. It is never closed; stop reading when the
// context given to Run ends.
func (l *Link) Msgs() <-chan Msg { return l.msgs }

// Call invokes a daemon method on the current connection.
func (l *Link) Call(ctx context.Context, method string, params, result any) error {
	l.mu.Lock()
	c := l.conn
	l.mu.Unlock()
	if c == nil {
		return ErrDisconnected
	}
	return c.Call(ctx, method, params, result)
}

// Subscribe follows stream from now on, replaying from the start of its retained
// log the first time. Before the link connects it only records the stream; the
// subscription is made on connect.
func (l *Link) Subscribe(ctx context.Context, stream api.StreamID) error {
	_, err := l.SubscribeTail(ctx, stream)
	return err
}

// SubscribeTail is Subscribe that also reports the stream's high-water seq at
// subscribe time (0 when nothing was subscribed): events with Seq <= tail are
// history, later ones are live.
func (l *Link) SubscribeTail(ctx context.Context, stream api.StreamID) (uint64, error) {
	l.mu.Lock()
	last, followed := l.streams[stream]
	if !followed {
		l.streams[stream] = 0
	}
	c := l.conn
	l.mu.Unlock()
	if c == nil || followed {
		return 0, nil
	}
	return l.subscribeCall(ctx, c, stream, last)
}

// subscribeCall subscribes stream after last. If the daemon answers
// cursor_compacted it retries once from the boundary it names (the summary
// record), so the stream resumes instead of staying dead.
func (l *Link) subscribeCall(ctx context.Context, c *client.Conn, stream api.StreamID, last uint64) (uint64, error) {
	call := func(from uint64) (uint64, error) {
		var res api.EventsSubscribeResult
		err := c.Call(ctx, "events.subscribe", api.EventsSubscribeParams{StreamID: stream, LastSeq: from}, &res)
		return res.Tail, err
	}
	tail, err := call(last)
	e, ok := client.AsError(err)
	if !ok || e.Code != api.ErrCursorCompacted {
		return tail, err
	}
	var data api.CursorCompactedData
	if json.Unmarshal(e.Data, &data) != nil {
		return 0, err
	}
	l.mu.Lock()
	if cur, followed := l.streams[stream]; followed && cur < data.BoundarySeq {
		l.streams[stream] = data.BoundarySeq
	}
	l.mu.Unlock()
	return call(data.BoundarySeq)
}

// Unsubscribe stops following stream.
func (l *Link) Unsubscribe(ctx context.Context, stream api.StreamID) error {
	l.mu.Lock()
	_, followed := l.streams[stream]
	delete(l.streams, stream)
	c := l.conn
	l.mu.Unlock()
	if c == nil || !followed {
		return nil
	}
	return c.Call(ctx, "events.unsubscribe", api.EventsUnsubscribeParams{StreamID: stream}, nil)
}

// Run connects and keeps the link up until ctx ends, then closes the connection
// (so the daemon sees the surfaces disown) and returns.
func (l *Link) Run(ctx context.Context) {
	l.ctx = ctx
	backoff := l.Backoff
	for ctx.Err() == nil {
		conn, err := client.Dial(ctx, l.opts)
		if err == nil {
			l.setConn(conn)
			if err = l.resubscribeAll(ctx, conn); err != nil {
				l.setConn(nil)
				_ = conn.Close()
			}
		}
		if err != nil {
			l.send(Msg{Kind: MsgDisconnected, Err: err})
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, l.MaxBackoff)
			continue
		}
		backoff = l.Backoff
		l.send(Msg{Kind: MsgConnected})
		select {
		case <-conn.Done():
		case <-ctx.Done():
		}
		l.setConn(nil)
		_ = conn.Close()
		l.send(Msg{Kind: MsgDisconnected})
	}
}

func (l *Link) setConn(c *client.Conn) {
	l.mu.Lock()
	l.conn = c
	l.mu.Unlock()
}

func (l *Link) resubscribeAll(ctx context.Context, conn *client.Conn) error {
	l.mu.Lock()
	cursors := make(map[api.StreamID]uint64, len(l.streams))
	for s, last := range l.streams {
		cursors[s] = last
	}
	l.mu.Unlock()
	for s, last := range cursors {
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		_, err := l.subscribeCall(cctx, conn, s, last)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

// notify handles daemon->client pushes on the connection's read goroutine, so
// it must never block: a blocked read loop cannot deliver RPC replies.
func (l *Link) notify(method string, params json.RawMessage) {
	switch method {
	case "event.push":
		var p api.EventPushParams
		if json.Unmarshal(params, &p) != nil {
			return
		}
		l.deliver(p.Event)
	case "event.subscription_closed":
		var p api.SubscriptionClosedParams
		if json.Unmarshal(params, &p) != nil {
			return
		}
		// Resume from our own cursor; off the read goroutine so its Call can return.
		go l.resubscribe(p.StreamID)
	}
}

// deliver hands ev to the consumer without ever blocking. It advances the stream
// cursor only for an event actually queued, so when the queue is full the stream
// is marked for recovery and re-subscribed from the last delivered cursor.
func (l *Link) deliver(ev api.Event) {
	l.mu.Lock()
	last, followed := l.streams[ev.StreamID]
	if !followed || ev.CursorSeq <= last || l.resync[ev.StreamID] {
		l.mu.Unlock()
		return
	}
	select {
	case l.msgs <- Msg{Kind: MsgEvent, Event: ev}:
		l.streams[ev.StreamID] = ev.CursorSeq
		l.mu.Unlock()
	default:
		l.resync[ev.StreamID] = true
		l.mu.Unlock()
		go l.recoverOverflow(ev.StreamID)
	}
}

// recoverOverflow waits for the consumer to drain the queue, then re-subscribes
// the stream from the last delivered cursor.
func (l *Link) recoverOverflow(stream api.StreamID) {
	ctx := l.ctx
	for len(l.msgs) > cap(l.msgs)/2 {
		if !sleep(ctx, 5*time.Millisecond) {
			return
		}
	}
	// The daemon still holds the subscription (and rejects a duplicate), so drop
	// it first. The reply is read after every push already in flight; those stay
	// dropped because the stream is still flagged, keeping the cursor contiguous.
	l.mu.Lock()
	c := l.conn
	l.mu.Unlock()
	if c != nil {
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		_ = c.Call(ctx, "events.unsubscribe", api.EventsUnsubscribeParams{StreamID: stream}, nil)
		cancel()
	}
	l.mu.Lock()
	delete(l.resync, stream)
	l.mu.Unlock()
	l.resubscribe(stream)
}

func (l *Link) resubscribe(stream api.StreamID) {
	l.mu.Lock()
	last, followed := l.streams[stream]
	c := l.conn
	l.mu.Unlock()
	if c == nil || !followed {
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, callTimeout)
	defer cancel()
	_, _ = l.subscribeCall(ctx, c, stream, last)
}

// send queues a connection-state message. It runs on Run's goroutine, never the
// RPC read loop, so waiting for the consumer here is safe.
func (l *Link) send(m Msg) {
	select {
	case l.msgs <- m:
	case <-l.ctx.Done():
	}
}

// sleep waits d or until ctx ends, reporting whether the full wait elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
