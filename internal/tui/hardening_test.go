package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
	"github.com/dusto/tend/internal/rpc"
)

const esc = "\x1b"

func TestSanitizeTerminal(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "hello world", "hello world"},
		{"keeps newline and tab", "a\n\tb", "a\n\tb"},
		{"csi", esc + "[31mred" + esc + "[0m", `\x1b[31mred\x1b[0m`},
		{"osc title", esc + "]0;pwned\x07", `\x1b]0;pwned\x07`},
		{"cr overwrite", "safe\rEVIL", `safe\rEVIL`},
		{"nul and bs", "a\x00b\x08c", `a\x00b\x08c`},
		{"vt ff del", "\x0b\x0c\x7f", `\x0b\x0c\x7f`},
		{"c1 csi", "\u009b2J", `\u009b2J`[:0] + `\x9b2J`},
		{"c1 nel", "x\u0085y", `x\x85y`},
		{"bidi override", "a\u202eb", `a\u202eb`},
		{"unicode kept", "héllo → 世界", "héllo → 世界"},
		{"invalid utf8", "a\xffb", "a\ufffdb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeTerminal(tc.in); got != tc.want {
				t.Errorf("SanitizeTerminal(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	if got := cleanLine("a\nb\tc"); got != `a\nb\tc` {
		t.Errorf("cleanLine = %q", got)
	}
}

// noControl fails the test if out contains any control character other than a
// newline (or the SGR escapes Style adds, which tests avoid by using Style{}).
func noControl(t *testing.T, what, out string) {
	t.Helper()
	for _, r := range out {
		if r != '\n' && (r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)) {
			t.Errorf("%s contains raw control %U:\n%q", what, r, out)
			return
		}
	}
}

func TestDaemonTextIsEscapedEverywhere(t *testing.T) {
	evil := esc + "[2J" + esc + "]0;owned\x07"
	want := `\x1b[2J\x1b]0;owned\x07`

	t.Run("approvals", func(t *testing.T) {
		a := NewApprovals("")
		a.SetConnected(true)
		a.Notice = "failed: " + evil
		a.Set([]api.ApprovalSummary{
			approval("a1", "s"+esc, "pane_run", api.ApprovalDetail{PaneRun: &api.PaneRunApproval{PaneID: "p" + esc, Command: "echo " + evil + "\nsecond\r", Cwd: "/x" + esc}}, t),
			approval("a2", "s2", "file_edit", api.ApprovalDetail{FileEdit: &api.FileEditApproval{Targets: []api.FileEditTarget{{URI: "file:///a" + esc, Diff: "-old\n+new " + evil + "\n"}}}}, t),
			approval("a3", "s3", "code_action", api.ApprovalDetail{CodeAction: &api.CodeActionApproval{Title: "T" + evil, URI: "u"}}, t),
			approval("a4", "s4", "agent_tool", api.ApprovalDetail{AgentTool: &api.AgentToolApproval{Title: "Bash" + evil, RawInput: json.RawMessage(`{"cmd":"x"}`)}}, t),
		})
		for _, size := range [][2]int{{0, 0}, {120, 40}} {
			out := a.View(size[0], size[1], Style{})
			noControl(t, "approvals view", out)
			if !strings.Contains(out, `\x1b`) {
				t.Errorf("view %v missing escaped ESC:\n%s", size, out)
			}
		}
		// The command itself is visible escaped in the detail.
		a.Sel = 0
		if out := a.View(200, 40, Style{}); !strings.Contains(out, "echo "+want) {
			t.Errorf("command not escaped in place:\n%s", out)
		}
		a.SetConnected(false)
		a.SetError(fmt.Errorf("dial: %s", evil))
		noControl(t, "approvals error", a.View(80, 20, Style{}))
	})

	t.Run("chat", func(t *testing.T) {
		v := NewChatView(Style{})
		var out strings.Builder
		for typ, payload := range map[string]any{
			"agent_message_chunk": api.AgentMessageChunk{Text: "hi " + evil},
			"agent_thought_chunk": api.AgentThoughtChunk{Text: "hmm " + evil},
			"tool_call":           api.ToolCall{ToolCallID: "t", Name: "Bash" + evil, RawInput: json.RawMessage(`{"c":"` + `\u001b[31m` + `"}`)},
			"artifact_written":    api.ArtifactWritten{URI: "file:///" + evil},
			"agent_error":         api.AgentError{Message: "boom " + evil},
			"user_prompt":         api.UserPrompt{Text: "p " + evil},
		} {
			out.WriteString(v.Event(api.Event{Type: typ, Payload: mustJSON(t, payload)}))
		}
		out.WriteString(v.Notice("notice " + evil))
		noControl(t, "chat", out.String())
		if !strings.Contains(out.String(), "hi "+want) || !strings.Contains(out.String(), "error: boom "+want) {
			t.Errorf("chat output not escaped:\n%s", out.String())
		}
	})

	t.Run("roster", func(t *testing.T) {
		r := NewRoster("ws" + esc)
		r.SetConnected(true)
		s := sess("s"+esc, "prov"+esc, api.SessionStatus("run"+esc))
		s.Label = "label " + evil
		r.Set([]api.SessionInfo{s})
		r.activity[s.SessionID] = activity{text: "act " + evil, at: time.Now()}
		r.Notice = evil
		noControl(t, "roster", r.View(0, 0, Style{}))
		noControl(t, "roster tty", r.View(200, 20, Style{}))
		r.SetConnected(false)
		r.SetError(fmt.Errorf("x %s", evil))
		noControl(t, "roster err", r.View(200, 20, Style{}))
	})

	t.Run("statusbar", func(t *testing.T) {
		sb := NewStatusbar("ws" + evil)
		sb.SetError(fmt.Errorf("connect: %s", evil))
		noControl(t, "statusbar offline", sb.View(0, 1, Style{}))
		sb.SetConnected(true)
		sb.Sessions = []api.SessionInfo{sess("a", "p", api.SessionStatus("x"+esc))}
		noControl(t, "statusbar", sb.View(0, 1, Style{}))
	})
}

func manyLineApproval(t *testing.T, id string, cmd string) api.ApprovalSummary {
	return approval(id, "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{PaneID: "pane-7", Command: cmd, Cwd: "/repo"}}, t)
}

func TestApprovalsDetailWrapsScrollsAndShowsPane(t *testing.T) {
	cmd := strings.Repeat("0123456789", 12) // 120 chars: much wider than the screen
	a := NewApprovals("")
	a.SetConnected(true)
	a.Set([]api.ApprovalSummary{manyLineApproval(t, "a1", cmd)})
	const w, h = 24, 12

	view := func() []string { return strings.Split(a.View(w, h, Style{}), "\n") }
	if got := len(view()); got != h {
		t.Fatalf("view has %d rows, want %d", got, h)
	}
	first := strings.Join(view(), "\n")
	if !strings.Contains(first, "pane: pane-7") {
		t.Errorf("target pane not shown:\n%s", first)
	}
	if !strings.Contains(first, "lines 1-6/") {
		t.Errorf("no scroll indicator:\n%s", first)
	}
	total := 0
	_, after, _ := strings.Cut(first, "lines 1-6/")
	if _, err := fmt.Sscanf(after, "%d", &total); err != nil || total <= 6 {
		t.Fatalf("total lines = %d (%v)", total, err)
	}

	ctx := context.Background()
	a.Key(ctx, nil, "J")
	a.View(w, h, Style{})
	if got := strings.Join(view(), "\n"); !strings.Contains(got, "lines 2-7/") {
		t.Errorf("J did not scroll one line:\n%s", got)
	}
	a.Key(ctx, nil, "K")
	a.Key(ctx, nil, "K") // clamped at the top
	if got := strings.Join(view(), "\n"); !strings.Contains(got, "lines 1-6/") {
		t.Errorf("K did not return to the top:\n%s", got)
	}

	// Wrapping is lossless: the rows of the command line concatenate back to it.
	_, body := describeApproval(a.Items[0])
	var wrapped strings.Builder
	for _, row := range detailLines(body, w) {
		if len([]rune(row.text)) > w {
			t.Errorf("row wider than the screen: %q", row.text)
		}
		wrapped.WriteString(row.text)
	}
	if !strings.Contains(wrapped.String(), "$ "+cmd) {
		t.Errorf("wrapping lost characters: %q", wrapped.String())
	}
	for i := 0; i < 20; i++ { // page well past the end
		a.Key(ctx, nil, KeyPgDn)
		a.View(w, h, Style{})
	}
	end := strings.Join(view(), "\n")
	if want := fmt.Sprintf("lines %d-%d/%d", total-5, total, total); !strings.Contains(end, want) {
		t.Errorf("scroll did not clamp at end (want %q):\n%s", want, end)
	}
	a.Key(ctx, nil, KeyPgUp)
	if got := strings.Join(view(), "\n"); strings.Contains(got, fmt.Sprintf("-%d/%d", total, total)) {
		t.Errorf("PgUp did not move up:\n%s", got)
	}
	a.Key(ctx, nil, " ") // space pages down

	// Selecting another approval starts its detail at the top.
	a.Set([]api.ApprovalSummary{manyLineApproval(t, "a1", cmd), manyLineApproval(t, "a2", cmd)})
	a.Key(ctx, nil, "j")
	if got := strings.Join(view(), "\n"); !strings.Contains(got, "── a2  lines 1-") {
		t.Errorf("new selection should start at the top:\n%s", got)
	}

	// e expands the detail over the list.
	before := a.room
	a.Key(ctx, nil, "e")
	exp := strings.Join(view(), "\n")
	a.View(w, h, Style{})
	if a.room <= before || strings.Contains(exp, "pane_run  s1") && strings.Contains(exp, "▸") && strings.Count(exp, "pane_run") > 1 {
		t.Errorf("expanded view should hide the other approvals and grow the detail (room %d -> %d):\n%s", before, a.room, exp)
	}
}

func TestApprovalsUnboundedViewIsFull(t *testing.T) {
	cmd := strings.Repeat("x", 300)
	a := NewApprovals("")
	a.Set([]api.ApprovalSummary{manyLineApproval(t, "a1", cmd)})
	out := a.View(0, 0, Style{})
	if !strings.Contains(out, "$ "+cmd) || !strings.Contains(out, "pane: pane-7") {
		t.Errorf("--once output truncated:\n%s", out)
	}
}

func TestApprovalsKeepSelectionByIDWhenAnotherResolves(t *testing.T) {
	mk := func() *Approvals {
		a := NewApprovals("")
		a.Set([]api.ApprovalSummary{
			approval("a1", "s", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{Cwd: "/1"}}, t),
			approval("a2", "s", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{Cwd: "/2"}}, t),
			approval("a3", "s", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{Cwd: "/3"}}, t),
		})
		return a
	}
	resolve := func(a *Approvals, id string) {
		a.Event(api.Event{Type: "approval_resolved", Payload: mustJSON(t, api.ApprovalResolved{ApprovalID: api.ApprovalID(id)})})
	}
	sel := func(a *Approvals) api.ApprovalID { c, _ := a.Selected(); return c.ApprovalID }

	a := mk()
	a.Sel = 2 // a3
	resolve(a, "a1")
	if sel(a) != "a3" {
		t.Errorf("an earlier approval resolving moved the selection to %s, want a3", sel(a))
	}
	a = mk()
	a.Sel = 1 // a2
	resolve(a, "a3")
	if sel(a) != "a2" {
		t.Errorf("selection = %s, want a2", sel(a))
	}
	a = mk()
	a.Sel = 1
	resolve(a, "a2") // the selected one: the neighbour takes its place
	if sel(a) != "a3" || len(a.Items) != 2 {
		t.Errorf("selection = %s with %d items", sel(a), len(a.Items))
	}
	a = mk()
	a.Sel = 2
	resolve(a, "a3") // last one: clamp
	if sel(a) != "a2" {
		t.Errorf("selection = %s, want a2", sel(a))
	}
}

func TestRosterViewportKeepsSelectionVisible(t *testing.T) {
	r := NewRoster("ws")
	r.SetConnected(true)
	var ss []api.SessionInfo
	for i := range 30 {
		ss = append(ss, sess(fmt.Sprintf("sess%02d", i), "claude", api.StatusRunning))
	}
	r.Set(ss)
	const w, h = 100, 10
	view := func() string { return r.View(w, h, Style{}) }

	out := view()
	rows := strings.Split(out, "\n")
	if len(rows) != h {
		t.Fatalf("view has %d rows, want %d:\n%s", len(rows), h, out)
	}
	if !strings.HasPrefix(rows[0], "Roster ws (30)") || !strings.Contains(rows[1], "SESSION") ||
		!strings.Contains(rows[h-1], "[q]uit") {
		t.Errorf("header/footer not reserved:\n%s", out)
	}
	if !strings.Contains(out, "▸ sess00") || strings.Contains(out, "sess07") {
		t.Errorf("window should start at the top:\n%s", out)
	}
	for range 20 { // walk the selection well past the bottom of the window
		r.Move(1)
	}
	out = view()
	if !strings.Contains(out, "▸ sess20") || strings.Contains(out, "sess00") || len(strings.Split(out, "\n")) != h {
		t.Errorf("selection scrolled out of view:\n%s", out)
	}
	r.Move(-3)
	if out = view(); !strings.Contains(out, "▸ sess17") {
		t.Errorf("selection lost moving up:\n%s", out)
	}
	r.Sel = 29
	if out = view(); !strings.Contains(out, "▸ sess29") || len(strings.Split(out, "\n")) != h {
		t.Errorf("last row not reachable:\n%s", out)
	}
	r.Move(1) // wraps to the top
	if out = view(); !strings.Contains(out, "▸ sess00") {
		t.Errorf("wrap to top not shown:\n%s", out)
	}
	// Tiny screens still show the selection.
	r.Sel = 12
	if out = r.View(w, 5, Style{}); !strings.Contains(out, "▸ sess12") {
		t.Errorf("tiny screen lost the selection:\n%s", out)
	}
}

// A burst of pushes far larger than the message queue, with nobody reading it,
// must not stall the RPC read loop: a reply still gets through, and every event
// is eventually delivered once, in order, via cursor-based recovery.
func TestLinkBurstDoesNotBlockRPCReplies(t *testing.T) {
	f := newFakeDaemon(t)
	l := NewLink(client.Options{Socket: f.socket, ClientID: "burst", Surfaces: []string{"roster"}, WorkspaceID: testWS})
	stream := api.WorkspaceStream(testWS)
	_ = l.Subscribe(context.Background(), stream)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	if m := <-l.Msgs(); m.Kind != MsgConnected {
		t.Fatalf("first msg = %+v", m)
	}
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
	f.on("ping", func(json.RawMessage) (any, error) { return map[string]bool{"ok": true}, nil })

	const n = queueSize*3 + 17
	for i := range n {
		f.push(stream, "task_created", map[string]int{"n": i})
	}
	// Nobody has read Msgs: the queue is full. An RPC must still complete.
	cctx, ccancel := context.WithTimeout(ctx, 3*time.Second)
	defer ccancel()
	var res map[string]bool
	if err := l.Call(cctx, "ping", nil, &res); err != nil || !res["ok"] {
		t.Fatalf("RPC during a burst: %v %v (read loop blocked)", res, err)
	}

	// Drain: every event arrives exactly once and in order.
	next := uint64(1)
	deadline := time.After(10 * time.Second)
	for next <= n {
		select {
		case m := <-l.Msgs():
			if m.Kind != MsgEvent {
				continue
			}
			if m.Event.Seq != next {
				t.Fatalf("got seq %d, want %d", m.Event.Seq, next)
			}
			next++
		case <-deadline:
			t.Fatalf("only %d/%d events delivered after overflow recovery", next-1, n)
		}
	}
}

func TestLinkResumesAfterCursorCompacted(t *testing.T) {
	f := newFakeDaemon(t)
	stream := api.SessionStream("s1")
	for i := range 6 {
		f.push(stream, "agent_message_chunk", map[string]int{"n": i + 1})
	}
	// Events 1..4 were compacted away; the summary boundary is seq 3.
	f.compact = map[api.StreamID]compaction{stream: {cutoff: 4, boundary: 3}}

	l := NewLink(client.Options{Socket: f.socket, ClientID: "compact", Surfaces: []string{"chat"}})
	l.Backoff = 10 * time.Millisecond
	_ = l.Subscribe(context.Background(), stream) // cursor 0: inside the compacted range
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	var got []uint64
	timeout := time.After(5 * time.Second)
	for len(got) < 3 {
		select {
		case m := <-l.Msgs():
			if m.Kind == MsgEvent {
				got = append(got, m.Event.Seq)
			}
		case <-timeout:
			t.Fatalf("link never resumed after cursor_compacted; events = %v, subscribes = %v", got, f.subscribeCalls())
		}
	}
	if fmt := fmt.Sprint(got); fmt != "[4 5 6]" {
		t.Errorf("events after resume = %v, want [4 5 6]", got)
	}
	calls := f.subscribeCalls()
	if len(calls) < 2 || calls[0].Last != 0 || calls[1].Last != 3 {
		t.Errorf("subscribes = %v, want retry from boundary 3", calls)
	}

	// The same recovery applies when the daemon later closes the subscription.
	f.compact = map[api.StreamID]compaction{stream: {cutoff: 100, boundary: 6}}
	f.push(stream, "agent_message_chunk", map[string]int{"n": 7})
	waitFor(t, "seq 7", func() bool {
		select {
		case m := <-l.Msgs():
			return m.Kind == MsgEvent && m.Event.Seq == 7
		default:
			return false
		}
	})
	before := len(f.subscribeCalls())
	f.mu.Lock()
	var conns []*rpc.Conn
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Notify(context.Background(), "event.subscription_closed", api.SubscriptionClosedParams{StreamID: stream, Reason: "overflow"})
	}
	waitFor(t, "resume after close", func() bool { return len(f.subscribeCalls()) >= before+2 })
	calls = f.subscribeCalls()[before:]
	if calls[0].Last != 7 || calls[1].Last != 6 {
		t.Errorf("close recovery subscribes = %v, want last_seq 7 then boundary 6", calls)
	}
}

func TestChatShellQueuesStdinUntilAttached(t *testing.T) {
	f := newFakeDaemon(t)
	f.on("session.list", func(json.RawMessage) (any, error) {
		time.Sleep(150 * time.Millisecond) // attach completes well after stdin is ready
		return api.SessionListResult{Sessions: []api.SessionInfo{sess("s1", "claude", api.StatusIdle)}}, nil
	})
	f.on("agent.prompt", func(raw json.RawMessage) (any, error) {
		var p api.AgentPromptParams
		_ = json.Unmarshal(raw, &p)
		f.push(api.SessionStream(p.SessionID), "turn_end", api.TurnEnd{SessionID: p.SessionID})
		return api.AgentPromptResult{}, nil
	})
	s := chatShellFor(t, f, Config{Workspace: testWS})
	go func() { _, _ = io.WriteString(s.in, "piped prompt\n"); _ = s.in.Close() }()
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.out.String(), "no session attached") {
		t.Errorf("prompt discarded before attach:\n%s", s.out.String())
	}
	prompts := f.called("agent.prompt")
	if len(prompts) != 1 || !strings.Contains(string(prompts[0]), "piped prompt") {
		t.Errorf("prompts = %s", prompts)
	}
}

func TestChatShellDrainsFinalEventsAtEOF(t *testing.T) {
	f := baseFake(t)
	f.on("agent.prompt", func(raw json.RawMessage) (any, error) {
		var p api.AgentPromptParams
		_ = json.Unmarshal(raw, &p)
		stream := api.SessionStream(p.SessionID)
		// The RPC returns before the tail of the streamed answer is delivered.
		go func() {
			time.Sleep(150 * time.Millisecond)
			f.push(stream, "agent_message_chunk", api.AgentMessageChunk{SessionID: p.SessionID, Text: "the full answer"})
			f.push(stream, "turn_end", api.TurnEnd{SessionID: p.SessionID})
		}()
		return api.AgentPromptResult{}, nil
	})
	s := chatShellFor(t, f, Config{Workspace: testWS, Session: "s1"})
	waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached") })
	s.key(t, "question\n")
	_ = s.in.Close()
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.out.String(), "the full answer") || !strings.Contains(s.out.String(), "turn complete") {
		t.Errorf("exited before the streamed response was printed:\n%s", s.out.String())
	}
}

func TestChatShellDrainHasSafeguardTimeout(t *testing.T) {
	f := baseFake(t)
	f.on("agent.prompt", func(json.RawMessage) (any, error) {
		return nil, &rpc.Error{Code: rpc.CodeInternalError, Message: "provider died"}
	})
	s := chatShellFor(t, f, Config{Workspace: testWS, Session: "s1", Drain: 100 * time.Millisecond})
	waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached") })
	s.key(t, "doomed\n")
	_ = s.in.Close()
	start := time.Now()
	if err := s.finish(t); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 3*time.Second || !strings.Contains(s.out.String(), "prompt failed") {
		t.Errorf("failed turn must not hang at EOF (took %v):\n%s", time.Since(start), s.out.String())
	}
}

func TestChatShellResolvesWorkspaceForProvider(t *testing.T) {
	newF := func() *fakeDaemon {
		f := newFakeDaemon(t)
		f.on("session.list", func(json.RawMessage) (any, error) { return api.SessionListResult{}, nil })
		f.on("agent.start", func(json.RawMessage) (any, error) {
			return api.AgentStartResult{SessionID: "new1", StreamID: api.SessionStream("new1")}, nil
		})
		return f
	}
	t.Run("opens the working directory's workspace", func(t *testing.T) {
		f := newF()
		f.on("workspace.open", func(raw json.RawMessage) (any, error) {
			var p api.WorkspaceOpenParams
			_ = json.Unmarshal(raw, &p)
			if p.Dir != "/repo/sub" {
				return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "bad dir " + p.Dir}
			}
			return api.WorkspaceInfo{WorkspaceID: "wsX", WorktreeRoot: "/repo"}, nil
		})
		s := chatShellFor(t, f, Config{Provider: "claude", Cwd: "/repo/sub"})
		waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached to session new1") })
		var p api.AgentStartParams
		_ = json.Unmarshal(f.called("agent.start")[0], &p)
		if p.WorkspaceID != "wsX" || p.WorktreeRoot != "/repo" || p.ProviderID != "claude" {
			t.Errorf("agent.start = %+v", p)
		}
	})
	t.Run("clear error when none resolves", func(t *testing.T) {
		f := newF()
		f.on("workspace.open", func(json.RawMessage) (any, error) {
			return nil, &rpc.Error{Code: rpc.CodeInternalError, Message: "nope"}
		})
		s := chatShellFor(t, f, Config{Provider: "claude", Cwd: "/tmp/x"})
		err := s.finish(t)
		if err == nil || !strings.Contains(err.Error(), "--workspace") {
			t.Errorf("err = %v", err)
		}
		if len(f.called("agent.start")) != 0 {
			t.Error("agent.start must not run without a workspace")
		}
	})
	t.Run("explicit --workspace skips resolution", func(t *testing.T) {
		f := newF()
		s := chatShellFor(t, f, Config{Workspace: "given", Provider: "claude", Cwd: "/repo"})
		waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached to session new1") })
		if len(f.called("workspace.open")) != 0 {
			t.Error("workspace.open called despite --workspace")
		}
	})
}

func TestChatShellRejectsAttachWhileTurnInFlight(t *testing.T) {
	f := baseFake(t)
	release := make(chan struct{})
	f.on("agent.prompt", func(json.RawMessage) (any, error) {
		<-release
		return api.AgentPromptResult{}, nil
	})
	f.on("agent.cancel", func(json.RawMessage) (any, error) { return nil, nil })
	s := chatShellFor(t, f, Config{Workspace: testWS, Session: "s1"})
	waitFor(t, "attached", func() bool { return strings.Contains(s.out.String(), "attached to session s1") })
	s.key(t, "long task\n")
	waitFor(t, "turn running", func() bool { return len(f.called("agent.prompt")) == 1 })
	s.key(t, "/attach s2\n")
	waitFor(t, "rejection", func() bool {
		return strings.Contains(s.out.String(), "turn in flight; /cancel before switching sessions")
	})
	if strings.Contains(s.out.String(), "attached to session s2") {
		t.Error("switched sessions mid-turn")
	}
	s.key(t, "/cancel\n")
	waitFor(t, "cancel", func() bool { return len(f.called("agent.cancel")) == 1 })
	var c api.AgentCancelParams
	_ = json.Unmarshal(f.called("agent.cancel")[0], &c)
	if c.SessionID != "s1" {
		t.Errorf("cancel targeted %s, want s1", c.SessionID)
	}
	close(release)
	// Once the turn has ended, switching is allowed again (retry until the shell
	// has noticed the turn finished).
	waitFor(t, "switch after turn", func() bool {
		if strings.Contains(s.out.String(), "attached to session s2") {
			return true
		}
		s.key(t, "/attach s2\n")
		return false
	})
}

func TestChatShellIgnoresStaleSessionEvents(t *testing.T) {
	var out strings.Builder
	c := &chatShell{out: &out, view: NewChatView(Style{}), stream: api.SessionStream("s2")}
	chunk := func(stream api.StreamID, text string) Msg {
		return Msg{Kind: MsgEvent, Event: api.Event{
			StreamID: stream, Seq: 1, CursorSeq: 1, Type: "agent_message_chunk",
			Payload: mustJSON(t, api.AgentMessageChunk{Text: text}),
		}}
	}
	_ = c.onMsg(context.Background(), chunk(api.SessionStream("s1"), "from the old session"))
	_ = c.onMsg(context.Background(), chunk(api.SessionStream("s2"), "from the current one"))
	if got := out.String(); got != "from the current one" {
		t.Errorf("output = %q, want only the current session's event", got)
	}

	// History replayed at subscribe time does not satisfy a pending turn.
	c.tail, c.awaitingEnd = 5, true
	_ = c.onMsg(context.Background(), Msg{Kind: MsgEvent, Event: api.Event{StreamID: c.stream, Seq: 4, Type: "turn_end"}})
	if !c.awaitingEnd {
		t.Error("a historical turn_end cleared the pending turn")
	}
	_ = c.onMsg(context.Background(), Msg{Kind: MsgEvent, Event: api.Event{StreamID: c.stream, Seq: 6, Type: "turn_end"}})
	if c.awaitingEnd {
		t.Error("the live turn_end did not clear the pending turn")
	}
}
