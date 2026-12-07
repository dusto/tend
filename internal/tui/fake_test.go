package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/handshake"
	"github.com/dusto/tend/internal/rpc"
)

// fakeDaemon is an in-process JSON-RPC daemon for shell tests: it answers the
// handshake and client.register (recording the surfaces each live connection
// owns), serves registered handlers, and pushes events to subscribers.
type fakeDaemon struct {
	t      *testing.T
	socket string

	mu       sync.Mutex
	handlers map[string]func(json.RawMessage) (any, error)
	conns    map[*rpc.Conn]*fakeConn
	log      map[api.StreamID][]api.Event
	calls    []fakeCall
	// compact makes events.subscribe fail with cursor_compacted for a stream when
	// last_seq < cutoff (and is not the boundary itself), naming boundary as the resume point.
	compact map[api.StreamID]compaction
	// subscribes records every events.subscribe (stream, last_seq) in order.
	subscribes []subscribeCall
}

type compaction struct{ cutoff, boundary uint64 }

type subscribeCall struct {
	Stream api.StreamID
	Last   uint64
}

type fakeConn struct {
	reg  *api.ClientRegisterParams
	subs map[api.StreamID]bool
}

type fakeCall struct {
	Method string
	Params json.RawMessage
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "tend.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeDaemon{
		t: t, socket: socket,
		handlers: map[string]func(json.RawMessage) (any, error){},
		conns:    map[*rpc.Conn]*fakeConn{},
		log:      map[api.StreamID][]api.Event{},
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			var conn *rpc.Conn
			ready := make(chan struct{})
			conn = rpc.NewConn(nc, rpc.HandlerFunc(func(_ context.Context, req *rpc.Request) (any, error) {
				<-ready
				return f.handle(conn, req)
			}))
			f.mu.Lock()
			f.conns[conn] = &fakeConn{subs: map[api.StreamID]bool{}}
			f.mu.Unlock()
			close(ready)
			t.Cleanup(func() { _ = conn.Close() })
			go func() {
				<-conn.Done()
				f.mu.Lock()
				delete(f.conns, conn)
				f.mu.Unlock()
			}()
		}
	}()
	return f
}

func (f *fakeDaemon) handle(conn *rpc.Conn, req *rpc.Request) (any, error) {
	switch req.Method {
	case handshake.Method:
		return api.HelloResult{Versions: api.CurrentVersions(), DaemonEpoch: "fake"}, nil
	case "client.register":
		var p api.ClientRegisterParams
		_ = json.Unmarshal(req.Params, &p)
		f.mu.Lock()
		if fc := f.conns[conn]; fc != nil {
			fc.reg = &p
		}
		f.mu.Unlock()
		return api.ClientRegisterResult{ClientID: p.ClientID}, nil
	case "events.subscribe":
		var p api.EventsSubscribeParams
		_ = json.Unmarshal(req.Params, &p)
		f.mu.Lock()
		f.subscribes = append(f.subscribes, subscribeCall{p.StreamID, p.LastSeq})
		if c, ok := f.compact[p.StreamID]; ok && p.LastSeq < c.cutoff && p.LastSeq != c.boundary {
			f.mu.Unlock()
			data, _ := json.Marshal(api.CursorCompactedData{StreamID: p.StreamID, BoundarySeq: c.boundary})
			return nil, &rpc.Error{Code: api.ErrCursorCompacted, Message: "compacted", Data: data}
		}
		var replay []api.Event
		if fc := f.conns[conn]; fc != nil {
			fc.subs[p.StreamID] = true
			for _, ev := range f.log[p.StreamID] {
				if ev.Seq > p.LastSeq {
					replay = append(replay, ev)
				}
			}
		}
		f.mu.Unlock()
		for _, ev := range replay {
			_ = conn.Notify(context.Background(), "event.push", api.EventPushParams{Event: ev})
		}
		return api.EventsSubscribeResult{Tail: uint64(len(replay))}, nil
	case "events.unsubscribe":
		var p api.EventsUnsubscribeParams
		_ = json.Unmarshal(req.Params, &p)
		f.mu.Lock()
		if fc := f.conns[conn]; fc != nil {
			delete(fc.subs, p.StreamID)
		}
		f.mu.Unlock()
		return nil, nil
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{req.Method, slices.Clone(req.Params)})
	fn := f.handlers[req.Method]
	f.mu.Unlock()
	if fn == nil {
		return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: "method not found: " + req.Method}
	}
	return fn(req.Params)
}

// subscribeCalls returns a copy of the recorded events.subscribe calls.
func (f *fakeDaemon) subscribeCalls() []subscribeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.subscribes)
}

// handle registers a method handler.
func (f *fakeDaemon) on(method string, fn func(json.RawMessage) (any, error)) {
	f.mu.Lock()
	f.handlers[method] = fn
	f.mu.Unlock()
}

// push appends an event to stream's log and delivers it to subscribers.
func (f *fakeDaemon) push(stream api.StreamID, typ string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("marshal: %v", err)
	}
	f.mu.Lock()
	seq := uint64(len(f.log[stream]) + 1)
	ev := api.Event{StreamID: stream, Kind: api.KindEvent, Seq: seq, CursorSeq: seq, Type: typ, TS: time.Now(), Payload: raw}
	f.log[stream] = append(f.log[stream], ev)
	var targets []*rpc.Conn
	for c, fc := range f.conns {
		if fc.subs[stream] {
			targets = append(targets, c)
		}
	}
	f.mu.Unlock()
	for _, c := range targets {
		_ = c.Notify(context.Background(), "event.push", api.EventPushParams{Event: ev})
	}
}

// dropConns severs every client connection (the daemon "restarting").
func (f *fakeDaemon) dropConns() {
	f.mu.Lock()
	conns := make([]*rpc.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// registrations returns every register call seen, in connection order is not
// guaranteed; callers filter by content.
func (f *fakeDaemon) registrations() []api.ClientRegisterParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []api.ClientRegisterParams
	for _, fc := range f.conns {
		if fc.reg != nil {
			out = append(out, *fc.reg)
		}
	}
	return out
}

// ownedSurfaces lists the surfaces owned by currently connected clients.
func (f *fakeDaemon) ownedSurfaces() []string {
	var out []string
	for _, r := range f.registrations() {
		out = append(out, r.Surfaces...)
	}
	sort.Strings(out)
	return out
}

// called returns the params of every call to method.
func (f *fakeDaemon) called(method string) []json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []json.RawMessage
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c.Params)
		}
	}
	return out
}

// lockedBuffer is a bytes.Buffer safe for a shell to write while a test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// waitFor polls cond until it holds or the test times out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// fakeCaller is an in-memory Caller for pure panel tests.
type fakeCaller struct {
	calls   []fakeCall
	results map[string]any
	errs    map[string]error
}

func (f *fakeCaller) Call(_ context.Context, method string, params, result any) error {
	raw, _ := json.Marshal(params)
	f.calls = append(f.calls, fakeCall{method, raw})
	if err := f.errs[method]; err != nil {
		return err
	}
	if res, ok := f.results[method]; ok && result != nil {
		b, _ := json.Marshal(res)
		return json.Unmarshal(b, result)
	}
	return nil
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// cell is a mutex-guarded value shared between a test and a fake handler.
type cell[T any] struct {
	mu sync.Mutex
	v  T
}

func (c *cell[T]) get() T {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v
}

func (c *cell[T]) set(v T) {
	c.mu.Lock()
	c.v = v
	c.mu.Unlock()
}
