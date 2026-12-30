package tui

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/daemon"
)

const testWS = "ws1"

// shell is a running Run* call under test, with its stdin/stdout.
type shell struct {
	in   *io.PipeWriter
	out  *lockedBuffer
	done chan error
	stop context.CancelFunc
}

func (s *shell) key(t *testing.T, keys string) {
	t.Helper()
	if _, err := io.WriteString(s.in, keys); err != nil {
		t.Fatalf("send keys: %v", err)
	}
}

// finish waits for the shell to return and reports its error.
func (s *shell) finish(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		s.stop()
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not exit")
		return nil
	}
}

func startShell(t *testing.T, run func(ctx context.Context, term Terminal) error) *shell {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	s := &shell{in: pw, out: &lockedBuffer{}, done: make(chan error, 1), stop: cancel}
	go func() { s.done <- run(ctx, Terminal{In: pr, Out: s.out}) }()
	t.Cleanup(func() { cancel(); _ = pw.Close() })
	return s
}

func panelShell(t *testing.T, cfg Config, p Panel) *shell {
	t.Helper()
	cfg.Poll, cfg.Backoff = time.Hour, 10*time.Millisecond
	return startShell(t, func(ctx context.Context, term Terminal) error { return RunPanel(ctx, cfg, term, p) })
}

func baseFake(t *testing.T) *fakeDaemon {
	f := newFakeDaemon(t)
	f.on("session.list", func(json.RawMessage) (any, error) {
		return api.SessionListResult{Sessions: []api.SessionInfo{
			sess("s1", "claude", api.StatusRunning), sess("s2", "codex", api.StatusIdle),
		}}, nil
	})
	return f
}

func TestEverySurfaceRegistersItsNameOnARealDaemon(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, "tend.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := daemon.New(ln, filepath.Join(dir, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	// owners reads the latest surface snapshot announced on the workspace stream.
	owners := func() map[string][]string {
		evs, _, err := srv.EventStore().Read(api.WorkspaceStream(testWS), 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		var last map[string][]string
		for _, ev := range evs {
			var p api.ClientSurfacesUpdatedPayload
			if ev.Type == api.EventTypeClientSurfacesUpdated && json.Unmarshal(ev.Payload, &p) == nil {
				last = p.Surfaces
			}
		}
		return last
	}

	for _, tc := range []struct {
		surface string
		panel   func() Panel
	}{
		{"statusbar", func() Panel { return NewStatusbar(testWS) }},
		{"approvals", func() Panel { return NewApprovals(testWS) }},
		{"roster", func() Panel { return NewRoster(testWS) }},
		{"chat", nil},
	} {
		t.Run(tc.surface, func(t *testing.T) {
			cfg := Config{Socket: filepath.Join(dir, "tend.sock"), Workspace: testWS, ClientID: "tend-" + tc.surface + "-test", Poll: time.Hour, Backoff: 10 * time.Millisecond}
			var s *shell
			if tc.panel != nil {
				s = startShell(t, func(ctx context.Context, term Terminal) error { return RunPanel(ctx, cfg, term, tc.panel()) })
			} else {
				cfg.Session = "s-none"
				s = startShell(t, func(ctx context.Context, term Terminal) error { return RunChat(ctx, cfg, term) })
			}
			want := map[string][]string{tc.surface: {cfg.ClientID}}
			waitFor(t, tc.surface+" surface owned", func() bool { return reflect.DeepEqual(owners(), want) })

			// Quitting closes the connection, so the daemon disowns the surface and
			// tend.nvim would take its native UI back.
			if tc.panel != nil {
				s.key(t, "q")
			} else {
				s.key(t, "/quit\n")
			}
			if err := s.finish(t); err != nil {
				t.Fatalf("shell: %v", err)
			}
			waitFor(t, tc.surface+" surface released", func() bool { return len(owners()) == 0 })
		})
	}
}

func TestApprovalsShellApprovesAndDenies(t *testing.T) {
	f := baseFake(t)
	pending := []api.ApprovalSummary{
		approval("a1", "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "make test", Cwd: "/repo"}}, t),
		approval("a2", "s2", api.ApprovalCodeAction, api.ApprovalDetail{CodeAction: &api.CodeActionApproval{Title: "rename", URI: "file:///x.go"}}, t),
	}
	f.on("approval.list", func(json.RawMessage) (any, error) { return api.ApprovalListResult{Approvals: pending}, nil })
	// Like the daemon, a respond resolves the approval and announces it on the
	// workspace stream; the console drops it only on that event (G-0015 R1).
	f.on("approval.respond", func(raw json.RawMessage) (any, error) {
		var p api.ApprovalRespondParams
		_ = json.Unmarshal(raw, &p)
		f.push(api.WorkspaceStream(testWS), "approval_resolved", api.ApprovalResolved{ApprovalID: p.ApprovalID, Approved: p.Approved})
		return api.ApprovalRespondResult{}, nil
	})

	s := panelShell(t, Config{Socket: f.socket, Workspace: testWS}, NewApprovals(testWS))
	waitFor(t, "pending list rendered", func() bool { return strings.Contains(s.out.String(), "Approvals (2 pending)") })
	waitFor(t, "approvals surface", func() bool { return reflect.DeepEqual(f.ownedSurfaces(), []string{"approvals"}) })
	if regs := f.registrations(); len(regs) != 1 || !regs[0].PromptCapable || regs[0].WorkspaceID != testWS {
		t.Fatalf("registration = %+v (approvals must be prompt-capable and workspace-scoped)", regs)
	}

	s.key(t, "a")
	waitFor(t, "approve sent", func() bool { return len(f.called("approval.respond")) == 1 })
	waitFor(t, "a1 resolved", func() bool { return strings.Contains(s.out.String(), "Approvals (1 pending)") })
	s.key(t, "d")
	waitFor(t, "deny sent", func() bool { return len(f.called("approval.respond")) == 2 })

	var first, second api.ApprovalRespondParams
	calls := f.called("approval.respond")
	_ = json.Unmarshal(calls[0], &first)
	_ = json.Unmarshal(calls[1], &second)
	if first.ApprovalID != "a1" || !first.Approved {
		t.Errorf("first = %+v, want approve a1", first)
	}
	if second.ApprovalID != "a2" || second.Approved || second.Reason == "" {
		t.Errorf("second = %+v, want deny a2 with a reason", second)
	}
	waitFor(t, "empty list", func() bool { return strings.Contains(s.out.String(), "nothing pending") })

	s.key(t, "q")
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "surface released on exit", func() bool { return len(f.ownedSurfaces()) == 0 })
}

func TestApprovalsShellFollowsLiveEvents(t *testing.T) {
	f := baseFake(t)
	var pending cell[[]api.ApprovalSummary]
	f.on("approval.list", func(json.RawMessage) (any, error) { return api.ApprovalListResult{Approvals: pending.get()}, nil })

	s := panelShell(t, Config{Socket: f.socket, Workspace: testWS}, NewApprovals(testWS))
	waitFor(t, "empty console", func() bool { return strings.Contains(s.out.String(), "nothing pending") })
	waitFor(t, "workspace subscribed", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fc := range f.conns {
			if fc.subs[api.WorkspaceStream(testWS)] {
				return true
			}
		}
		return false
	})

	pending.set([]api.ApprovalSummary{approval("live1", "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "rm -rf build"}}, t)})
	f.push(api.WorkspaceStream(testWS), "approval_requested", api.ApprovalRequested{SessionID: "s1", ApprovalID: "live1", Kind: api.ApprovalPaneRun})
	waitFor(t, "live approval shown", func() bool { return strings.Contains(s.out.String(), "$ rm -rf build") })

	pending.set(nil)
	f.push(api.WorkspaceStream(testWS), "approval_resolved", api.ApprovalResolved{SessionID: "s1", ApprovalID: "live1", Approved: true})
	waitFor(t, "resolved approval dropped", func() bool {
		out := s.out.String()
		return strings.LastIndex(out, "nothing pending") > strings.LastIndex(out, "$ rm -rf build")
	})
}

func TestOnceSnapshots(t *testing.T) {
	f := baseFake(t)
	f.on("approval.list", func(json.RawMessage) (any, error) {
		return api.ApprovalListResult{Approvals: []api.ApprovalSummary{
			approval("a1", "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "make"}}, t),
		}}, nil
	})
	cfg := Config{Socket: f.socket, Workspace: testWS}

	once := func(p Panel) string {
		var out lockedBuffer
		if err := RunOnce(context.Background(), cfg, Terminal{Out: &out, TTY: true}, p); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	if got, want := once(NewStatusbar(testWS)), "tend ● ws1 │ 2 sessions (1 running, 1 idle) │ ! 1 approval\n"; got != want {
		t.Errorf("statusbar = %q, want %q", got, want)
	}
	if got := once(NewRoster(testWS)); !strings.Contains(got, "Roster ws1 (2)") || !strings.Contains(got, "claude") || !strings.Contains(got, "codex") || strings.Contains(got, "\x1b") {
		t.Errorf("roster:\n%s", got)
	}
	if got := once(NewApprovals(testWS)); !strings.Contains(got, "Approvals (1 pending)") || !strings.Contains(got, "$ make") {
		t.Errorf("approvals:\n%s", got)
	}

	if owned := f.ownedSurfaces(); len(owned) != 0 {
		t.Errorf("--once left surfaces %v", owned)
	}
	waitFor(t, "--once to close its connection", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.conns) == 0
	})
}

func TestOnceFailsWithoutDaemon(t *testing.T) {
	cfg := Config{Socket: filepath.Join(t.TempDir(), "missing.sock")}
	var out lockedBuffer
	err := RunOnce(context.Background(), cfg, Terminal{Out: &out}, NewStatusbar(""))
	if err == nil || !strings.Contains(err.Error(), "is the daemon running") {
		t.Errorf("err = %v", err)
	}
}

func TestStatusbarShellReactsToEventsAndReconnects(t *testing.T) {
	f := baseFake(t)
	var approvals cell[int]
	f.on("approval.list", func(json.RawMessage) (any, error) {
		var list []api.ApprovalSummary
		for i := range approvals.get() {
			list = append(list, api.ApprovalSummary{ApprovalID: api.ApprovalID(string(rune('a' + i))), SessionID: "s1"})
		}
		return api.ApprovalListResult{Approvals: list}, nil
	})

	s := panelShell(t, Config{Socket: f.socket, Workspace: testWS}, NewStatusbar(testWS))
	waitFor(t, "first frame", func() bool {
		return strings.Contains(s.out.String(), "tend ● ws1 │ 2 sessions (1 running, 1 idle) │ 0 approvals")
	})
	if got := f.ownedSurfaces(); !reflect.DeepEqual(got, []string{"statusbar"}) {
		t.Errorf("surfaces = %v", got)
	}
	waitFor(t, "workspace subscribed", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fc := range f.conns {
			if fc.subs[api.WorkspaceStream(testWS)] {
				return true
			}
		}
		return false
	})

	approvals.set(1)
	f.push(api.WorkspaceStream(testWS), "approval_requested", api.ApprovalRequested{SessionID: "s1", ApprovalID: "a", Kind: "pane_run"})
	waitFor(t, "badge updated", func() bool { return strings.Contains(s.out.String(), "! 1 approval") })

	// The daemon restarts: the bar notes it, then recovers and re-registers.
	f.dropConns()
	waitFor(t, "offline frame", func() bool { return strings.Contains(s.out.String(), "tend ○ ws1 │ offline") })
	waitFor(t, "recovered and re-registered", func() bool { return reflect.DeepEqual(f.ownedSurfaces(), []string{"statusbar"}) })
	approvals.set(2)
	f.push(api.WorkspaceStream(testWS), "approval_requested", api.ApprovalRequested{SessionID: "s1", ApprovalID: "b", Kind: "pane_run"})
	waitFor(t, "badge after reconnect", func() bool { return strings.Contains(s.out.String(), "! 2 approvals") })

	s.stop()
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "released on cancel", func() bool { return len(f.ownedSurfaces()) == 0 })
}

func TestStatusbarTTYRedrawsInPlace(t *testing.T) {
	f := baseFake(t)
	f.on("approval.list", func(json.RawMessage) (any, error) { return api.ApprovalListResult{}, nil })
	out := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunPanel(ctx, Config{Socket: f.socket, Poll: time.Hour}, Terminal{Out: out, TTY: true, Size: func() (int, int) { return 60, 1 }}, NewStatusbar(""))
	}()
	waitFor(t, "connected frame", func() bool { return strings.Contains(out.String(), "2 sessions") })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "\r") || !strings.Contains(got, "\x1b[K") || strings.Contains(got, "\x1b[?1049h") {
		t.Errorf("inline redraw codes wrong: %q", got)
	}
}

func TestRosterShellStopsSelectedSession(t *testing.T) {
	f := baseFake(t)
	var stopped cell[bool]
	f.on("session.list", func(json.RawMessage) (any, error) {
		list := []api.SessionInfo{sess("s1", "claude", api.StatusRunning), sess("s2", "codex", api.StatusIdle)}
		if stopped.get() {
			list = list[1:]
		}
		return api.SessionListResult{Sessions: list}, nil
	})
	f.on("agent.stop", func(json.RawMessage) (any, error) { stopped.set(true); return nil, nil })

	s := panelShell(t, Config{Socket: f.socket, Workspace: testWS}, NewRoster(testWS))
	waitFor(t, "roster rendered", func() bool { return strings.Contains(s.out.String(), "Roster ws1 (2)") })
	if got := f.ownedSurfaces(); !reflect.DeepEqual(got, []string{"roster"}) {
		t.Errorf("surfaces = %v", got)
	}

	s.key(t, "ss")
	waitFor(t, "stop sent", func() bool { return len(f.called("agent.stop")) == 1 })
	if !strings.Contains(string(f.called("agent.stop")[0]), `"s1"`) {
		t.Errorf("stop params = %s", f.called("agent.stop")[0])
	}
	waitFor(t, "roster refreshed", func() bool { return strings.Contains(s.out.String(), "Roster ws1 (1)") })

	// An approval event updates the activity column live.
	f.push(api.WorkspaceStream(testWS), "approval_requested", api.ApprovalRequested{SessionID: "s2", ApprovalID: "a", Kind: "pane_run"})
	waitFor(t, "activity shown", func() bool { return strings.Contains(s.out.String(), "approval requested: pane_run") })

	s.key(t, "q")
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
}

func chatShellFor(t *testing.T, f *fakeDaemon, cfg Config) *shell {
	t.Helper()
	cfg.Socket, cfg.Backoff = f.socket, 10*time.Millisecond
	return startShell(t, func(ctx context.Context, term Terminal) error { return RunChat(ctx, cfg, term) })
}

func TestChatShellPromptsAndStreams(t *testing.T) {
	f := baseFake(t)
	f.on("agent.prompt", func(raw json.RawMessage) (any, error) {
		var p api.AgentPromptParams
		_ = json.Unmarshal(raw, &p)
		stream := api.SessionStream(p.SessionID)
		f.push(stream, "user_prompt", api.UserPrompt{SessionID: p.SessionID, Text: p.Text})
		f.push(stream, "agent_message_chunk", api.AgentMessageChunk{SessionID: p.SessionID, Text: "On it. "})
		f.push(stream, "tool_call", api.ToolCall{SessionID: p.SessionID, ToolCallID: "t1", Name: "read_buffer"})
		f.push(stream, "turn_end", api.TurnEnd{SessionID: p.SessionID})
		return api.AgentPromptResult{StopReason: "end_turn", Status: api.StatusIdle}, nil
	})
	f.on("agent.stop", func(json.RawMessage) (any, error) { return nil, nil })

	s := chatShellFor(t, f, Config{Workspace: testWS, Session: "s1"})
	waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached to session s1") })
	if got := f.ownedSurfaces(); !reflect.DeepEqual(got, []string{"chat"}) {
		t.Errorf("surfaces = %v", got)
	}

	s.key(t, "fix the bug\n")
	waitFor(t, "stream rendered", func() bool {
		return strings.Contains(s.out.String(), "On it. \n▸ read_buffer\n── turn complete ──")
	})
	prompts := f.called("agent.prompt")
	if len(prompts) != 1 {
		t.Fatalf("prompts = %d", len(prompts))
	}
	var p api.AgentPromptParams
	_ = json.Unmarshal(prompts[0], &p)
	if p.SessionID != "s1" || p.Text != "fix the bug" {
		t.Errorf("prompt = %+v", p)
	}
	if strings.Contains(s.out.String(), "> fix the bug") {
		t.Error("own prompt echoed back from user_prompt event")
	}

	s.key(t, "/sessions\n/stop\n/bogus\n/quit\n")
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	out := s.out.String()
	for _, want := range []string{"* s1  claude  running", "  s2  codex  idle", "session stopped", "unknown command /bogus"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if len(f.called("agent.stop")) != 1 {
		t.Error("/stop did not call agent.stop")
	}
	waitFor(t, "released", func() bool { return len(f.ownedSurfaces()) == 0 })
}

func TestChatShellSessionSelection(t *testing.T) {
	t.Run("defaults to the workspace's first session", func(t *testing.T) {
		f := baseFake(t)
		s := chatShellFor(t, f, Config{Workspace: testWS})
		waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached to session s1") })
		s.key(t, "/attach s2\n")
		waitFor(t, "switched", func() bool { return strings.Contains(s.out.String(), "attached to session s2") })
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fc := range f.conns {
			if fc.subs[api.SessionStream("s1")] || (len(fc.subs) > 0 && !fc.subs[api.SessionStream("s2")]) {
				t.Errorf("subscriptions after /attach = %v", fc.subs)
			}
		}
	})

	t.Run("starts a session on --provider when none is active", func(t *testing.T) {
		f := newFakeDaemon(t)
		f.on("session.list", func(json.RawMessage) (any, error) { return api.SessionListResult{}, nil })
		f.on("agent.start", func(json.RawMessage) (any, error) {
			return api.AgentStartResult{SessionID: "new1", StreamID: api.SessionStream("new1"), Status: api.StatusIdle}, nil
		})
		s := chatShellFor(t, f, Config{Workspace: testWS, Provider: "claude", Cwd: "/repo"})
		waitFor(t, "attached to new session", func() bool { return strings.Contains(s.out.String(), "attached to session new1") })
		var p api.AgentStartParams
		_ = json.Unmarshal(f.called("agent.start")[0], &p)
		if p.ProviderID != "claude" || p.WorkspaceID != testWS || p.WorktreeRoot != "/repo" {
			t.Errorf("agent.start = %+v", p)
		}
	})

	t.Run("errors with no session and no provider", func(t *testing.T) {
		f := newFakeDaemon(t)
		f.on("session.list", func(json.RawMessage) (any, error) { return api.SessionListResult{}, nil })
		s := chatShellFor(t, f, Config{Workspace: testWS})
		if err := s.finish(t); err == nil || !strings.Contains(err.Error(), "--provider") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestChatShellExitsAfterInputEnds(t *testing.T) {
	f := baseFake(t)
	f.on("agent.prompt", func(json.RawMessage) (any, error) {
		time.Sleep(50 * time.Millisecond)
		return api.AgentPromptResult{}, nil
	})
	s := chatShellFor(t, f, Config{Workspace: testWS, Session: "s1", Drain: 50 * time.Millisecond})
	waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached") })
	s.key(t, "one shot\n")
	_ = s.in.Close() // EOF: finish the running turn, then exit
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	if len(f.called("agent.prompt")) != 1 {
		t.Error("prompt was not sent before exit")
	}
}
