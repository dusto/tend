package tui

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
)

func TestLinkReconnectsAndDedupes(t *testing.T) {
	f := newFakeDaemon(t)
	l := NewLink(client.Options{Socket: f.socket, ClientID: "link-test", Surfaces: []string{"roster"}, WorkspaceID: testWS})
	l.Backoff = 10 * time.Millisecond
	stream := api.WorkspaceStream(testWS)
	_ = l.Subscribe(context.Background(), stream) // recorded before the first connect

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	next := func(want MsgKind) Msg {
		t.Helper()
		select {
		case m := <-l.Msgs():
			if m.Kind != want {
				t.Fatalf("msg kind = %d, want %d", m.Kind, want)
			}
			return m
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for kind %d", want)
			return Msg{}
		}
	}

	next(MsgConnected)
	waitFor(t, "subscribed", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fc := range f.conns {
			if fc.subs[stream] {
				return true
			}
		}
		return false
	})
	f.push(stream, "task_created", map[string]string{"n": "1"})
	f.push(stream, "task_created", map[string]string{"n": "2"})
	if m := next(MsgEvent); m.Event.Seq != 1 {
		t.Errorf("first seq = %d", m.Event.Seq)
	}
	if m := next(MsgEvent); m.Event.Seq != 2 {
		t.Errorf("second seq = %d", m.Event.Seq)
	}

	// The daemon drops us: the link reports it, redials, and resumes from its
	// cursor — seq 1 and 2 are replay-able on the daemon but must not repeat.
	f.dropConns()
	next(MsgDisconnected)
	f.push(stream, "task_created", map[string]string{"n": "3"})
	for {
		m := <-l.Msgs()
		if m.Kind == MsgEvent {
			if m.Event.Seq != 3 {
				t.Fatalf("after reconnect got seq %d, want 3 (no replay of seen events)", m.Event.Seq)
			}
			break
		}
	}

	// Call works on the live connection and fails cleanly when there is none.
	f.on("ping", func(json.RawMessage) (any, error) { return map[string]bool{"ok": true}, nil })
	var res map[string]bool
	if err := l.Call(ctx, "ping", nil, &res); err != nil || !res["ok"] {
		t.Errorf("call = %v, %v", res, err)
	}
}

func TestLinkCallWhileDisconnected(t *testing.T) {
	l := NewLink(client.Options{Socket: "/nonexistent/tend.sock"})
	if err := l.Call(context.Background(), "x", nil, nil); !errors.Is(err, ErrDisconnected) {
		t.Errorf("err = %v, want ErrDisconnected", err)
	}
}

func TestLinkBacksOffWhileDaemonDown(t *testing.T) {
	l := NewLink(client.Options{Socket: "/nonexistent/tend.sock"})
	l.Backoff, l.MaxBackoff = 5*time.Millisecond, 10*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	for range 3 {
		select {
		case m := <-l.Msgs():
			if m.Kind != MsgDisconnected || m.Err == nil {
				t.Fatalf("msg = %+v", m)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no retry reports")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}
