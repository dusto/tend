package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/approvals"
)

func sess(id, provider string, status api.SessionStatus) api.SessionInfo {
	return api.SessionInfo{SessionID: api.SessionID(id), ProviderID: api.ProviderID(provider), Status: status}
}

func TestFitAndAgo(t *testing.T) {
	if got := fit("hello world", 6); got != "hello…" {
		t.Errorf("fit = %q", got)
	}
	if got := fit("héllo", 5); got != "héllo" {
		t.Errorf("fit within budget = %q", got)
	}
	if got := fit("anything", 0); got != "anything" {
		t.Errorf("fit unbounded = %q", got)
	}
	now := time.Now()
	for d, want := range map[time.Duration]string{5 * time.Second: "5s", 3 * time.Minute: "3m", 2 * time.Hour: "2h"} {
		if got := ago(now, now.Add(-d)); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestStatusbarView(t *testing.T) {
	sb := NewStatusbar("ws1")
	if got, want := sb.View(0, 1, Style{}), "tend ○ ws1 │ offline"; got != want {
		t.Errorf("offline = %q, want %q", got, want)
	}
	sb.SetError(errors.New("connecting to tendd: refused\nsecond line"))
	if got := sb.View(0, 1, Style{}); !strings.Contains(got, "connecting to tendd: refused") || strings.Contains(got, "second") {
		t.Errorf("error line = %q", got)
	}

	sb.SetConnected(true)
	sb.Sessions = []api.SessionInfo{
		sess("a", "claude", api.StatusRunning), sess("b", "claude", api.StatusRunning), sess("c", "codex", api.StatusIdle),
	}
	sb.Approvals = 2
	want := "tend ● ws1 │ 3 sessions (2 running, 1 idle) │ ! 2 approvals"
	if got := sb.View(0, 1, Style{}); got != want {
		t.Errorf("view = %q, want %q", got, want)
	}

	sb.Approvals = 1
	if got := sb.View(0, 1, Style{}); !strings.HasSuffix(got, "! 1 approval") {
		t.Errorf("singular badge = %q", got)
	}
	sb.Approvals, sb.Sessions = 0, nil
	if got, want := sb.View(0, 1, Style{}), "tend ● ws1 │ no sessions │ 0 approvals"; got != want {
		t.Errorf("empty = %q, want %q", got, want)
	}

	sb.Workspace = ""
	if got := sb.View(0, 1, Style{}); !strings.Contains(got, "● all") {
		t.Errorf("unscoped = %q", got)
	}
}

func TestStatusbarWidthAndColor(t *testing.T) {
	sb := NewStatusbar("ws1")
	sb.SetConnected(true)
	sb.Sessions = []api.SessionInfo{sess("a", "claude", api.StatusRunning)}
	sb.Approvals = 3

	colored := sb.View(0, 1, Style{Color: true})
	if !strings.Contains(colored, "\x1b[") || stripANSI(colored) != sb.View(0, 1, Style{}) {
		t.Errorf("color view = %q", colored)
	}
	narrow := sb.View(20, 1, Style{Color: true})
	if strings.Contains(narrow, "\x1b") || visibleLen(narrow) != 20 {
		t.Errorf("narrow = %q (len %d)", narrow, visibleLen(narrow))
	}
}

func TestStatusbarFetchScopesApprovals(t *testing.T) {
	c := &fakeCaller{results: map[string]any{
		"session.list": api.SessionListResult{Sessions: []api.SessionInfo{
			sess("mine", "claude", api.StatusRunning), sess("gone", "claude", api.StatusEnded),
		}},
		"approval.list": api.ApprovalListResult{Approvals: []api.ApprovalSummary{
			{ApprovalID: "1", SessionID: "mine"}, {ApprovalID: "2", SessionID: "other-ws"},
		}},
	}}
	sb := NewStatusbar("ws1")
	if err := sb.Fetch(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if len(sb.Sessions) != 1 || sb.Approvals != 1 {
		t.Errorf("sessions=%d approvals=%d, want 1 and 1 (ended and foreign filtered)", len(sb.Sessions), sb.Approvals)
	}

	unscoped := NewStatusbar("")
	if err := unscoped.Fetch(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if unscoped.Approvals != 2 {
		t.Errorf("unscoped approvals = %d, want 2", unscoped.Approvals)
	}

	c.errs = map[string]error{"approval.list": errors.New("boom")}
	if err := sb.Fetch(context.Background(), c); err == nil || !strings.Contains(err.Error(), "approval.list") {
		t.Errorf("fetch error = %v", err)
	}
}

// approval builds a summary the way the daemon serves it: the console renders
// only the display, built here by the daemon's own builder.
func approval(id, session, kind string, detail api.ApprovalDetail, t *testing.T) api.ApprovalSummary {
	detail.Kind = kind
	raw := mustJSON(t, detail)
	disp := approvals.BuildDisplay(approvals.Pending{ID: api.ApprovalID(id), SessionID: api.SessionID(session), Kind: kind, Detail: raw}, "")
	return api.ApprovalSummary{ApprovalID: api.ApprovalID(id), SessionID: api.SessionID(session), Kind: kind, Display: disp, Detail: raw}
}

func TestApprovalsNavigationAndEvents(t *testing.T) {
	a := NewApprovals("")
	items := []api.ApprovalSummary{
		approval("a1", "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "make test", Cwd: "/repo"}}, t),
		approval("a2", "s1", api.ApprovalCodeAction, api.ApprovalDetail{CodeAction: &api.CodeActionApproval{Title: "rename", URI: "file:///x.go"}}, t),
		approval("a3", "s2", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{Cwd: "/tmp"}}, t),
	}
	a.Set(items)
	for _, tc := range []struct {
		key  Key
		want int
	}{{"n", 1}, {"j", 2}, {KeyDown, 0}, {"p", 2}, {"k", 1}, {KeyUp, 0}} {
		if a.Key(context.Background(), nil, tc.key) {
			t.Fatalf("key %q quit", tc.key)
		}
		if a.Sel != tc.want {
			t.Errorf("after %q sel = %d, want %d", tc.key, a.Sel, tc.want)
		}
	}

	// A resolution event drops the approval; a new request asks for a re-fetch.
	a.Move(1)
	ev := api.Event{Type: "approval_resolved", Payload: mustJSON(t, api.ApprovalResolved{ApprovalID: "a2", Approved: true})}
	if a.Event(ev) {
		t.Error("resolved should not need a re-fetch")
	}
	if len(a.Items) != 2 || a.Sel != 1 {
		t.Errorf("items=%d sel=%d after resolve", len(a.Items), a.Sel)
	}
	if !a.Event(api.Event{Type: "approval_requested", Payload: mustJSON(t, api.ApprovalRequested{ApprovalID: "a9"})}) {
		t.Error("requested should re-fetch")
	}
	if a.Event(api.Event{Type: "turn_end"}) {
		t.Error("unrelated event re-fetched")
	}

	// A refreshed list keeps the selection on the same approval.
	a.Set(append([]api.ApprovalSummary{approval("a0", "s0", api.ApprovalAgentTool, api.ApprovalDetail{AgentTool: &api.AgentToolApproval{Title: "Bash"}}, t)}, a.Items...))
	if cur, _ := a.Selected(); cur.ApprovalID != "a3" {
		t.Errorf("selection moved to %s", cur.ApprovalID)
	}

	if !a.Key(context.Background(), nil, "q") || !a.Key(context.Background(), nil, KeyCtrlC) {
		t.Error("q / ctrl-c should quit")
	}
}

func TestApprovalsDecide(t *testing.T) {
	for _, tc := range []struct {
		key      Key
		approved bool
		reason   string
	}{{"a", true, ""}, {"d", false, "denied from tend approvals"}} {
		t.Run(string(tc.key), func(t *testing.T) {
			a := NewApprovals("")
			a.Set([]api.ApprovalSummary{
				approval("a1", "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "ls"}}, t),
				approval("a2", "s1", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "pwd"}}, t),
			})
			c := &fakeCaller{}
			a.Key(context.Background(), c, tc.key)
			if len(c.calls) != 1 || c.calls[0].Method != "approval.respond" {
				t.Fatalf("calls = %+v", c.calls)
			}
			var p api.ApprovalRespondParams
			if err := jsonUnmarshal(c.calls[0].Params, &p); err != nil {
				t.Fatal(err)
			}
			if p.ApprovalID != "a1" || p.Approved != tc.approved || p.Reason != tc.reason {
				t.Errorf("params = %+v", p)
			}
			// A successful respond does not remove the approval: it leaves only on
			// approval_resolved (G-0015 R1).
			if len(a.Items) != 2 {
				t.Errorf("items after decide = %+v, want both still listed", a.Items)
			}
			if !strings.Contains(a.Notice, "a1") {
				t.Errorf("notice = %q", a.Notice)
			}
			a.Event(api.Event{Type: "approval_resolved", Payload: mustJSON(t, api.ApprovalResolved{ApprovalID: "a1"})})
			if len(a.Items) != 1 || a.Items[0].ApprovalID != "a2" {
				t.Errorf("items after approval_resolved = %+v", a.Items)
			}
		})
	}

	t.Run("error keeps the approval", func(t *testing.T) {
		a := NewApprovals("")
		a.Set([]api.ApprovalSummary{approval("a1", "s1", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{}}, t)})
		c := &fakeCaller{errs: map[string]error{"approval.respond": errors.New("observer cannot respond")}}
		a.Key(context.Background(), c, "a")
		if len(a.Items) != 1 || !strings.Contains(a.Failure, "observer cannot respond") {
			t.Errorf("items=%d failure=%q", len(a.Items), a.Failure)
		}
		// The failure renders as a banner (not the footer notice) until dismissed.
		if v := a.View(80, 20, Style{}); !strings.Contains(v, "✗ approved failed for a1") {
			t.Errorf("view lacks failure banner:\n%s", v)
		}
		a.Key(context.Background(), c, "j")
		if a.Failure != "" {
			t.Errorf("a key press should dismiss the banner, got %q", a.Failure)
		}
	})

	t.Run("failure clears when the approval resolves elsewhere", func(t *testing.T) {
		a := NewApprovals("")
		a.Set([]api.ApprovalSummary{approval("a1", "s1", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{}}, t)})
		c := &fakeCaller{errs: map[string]error{"approval.respond": errors.New("unknown approval")}}
		a.Key(context.Background(), c, "a")
		a.Event(api.Event{Type: "approval_resolved", Payload: mustJSON(t, api.ApprovalResolved{ApprovalID: "a1"})})
		if a.Failure != "" || len(a.Items) != 0 {
			t.Errorf("failure=%q items=%d after resolve", a.Failure, len(a.Items))
		}
	})

	t.Run("empty list", func(t *testing.T) {
		a := NewApprovals("")
		c := &fakeCaller{}
		a.Key(context.Background(), c, "a")
		if len(c.calls) != 0 || a.Notice != "nothing to decide" {
			t.Errorf("calls=%d notice=%q", len(c.calls), a.Notice)
		}
	})
}

func TestApprovalsView(t *testing.T) {
	a := NewApprovals("")
	a.Now = func() time.Time { return time.Unix(1000, 0) }
	a.SetConnected(true)
	if v := a.View(60, 12, Style{}); !strings.Contains(v, "Approvals (0 pending)") || !strings.Contains(v, "nothing pending") {
		t.Errorf("empty view:\n%s", v)
	}

	edit := approval("a1", "session-1234567", api.ApprovalFileEdit, api.ApprovalDetail{FileEdit: &api.FileEditApproval{Targets: []api.FileEditTarget{
		{URI: "file:///repo/main.go", Diff: "--- a\n+++ b\n-old\n+new\n"},
	}}}, t)
	edit.ExpiresAt = time.Unix(1090, 0)
	run := approval("a2", "s2", api.ApprovalPaneRun, api.ApprovalDetail{PaneRun: &api.PaneRunApproval{Command: "make test", Cwd: "/repo"}}, t)
	a.Set([]api.ApprovalSummary{edit, run})

	v := a.View(80, 14, Style{})
	for _, want := range []string{
		"Approvals (2 pending)", "● connected",
		"▸ file_edit  session-12  Edit /repo/main.go  expires in 1m", "  pane_run  s2  Run: make test",
		"── a1", "-old", "+new", "[a]pprove [d]eny",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("view missing %q:\n%s", want, v)
		}
	}
	if lines := strings.Count(v, "\n") + 1; lines != 14 {
		t.Errorf("view has %d lines, want 14 (pinned footer)", lines)
	}
	for _, l := range strings.Split(v, "\n") {
		if visibleLen(l) > 80 {
			t.Errorf("line over width: %q", l)
		}
	}

	a.Move(1)
	if v := a.View(80, 14, Style{}); !strings.Contains(v, "▸ pane_run") || !strings.Contains(v, "$ make test") {
		t.Errorf("second selected:\n%s", v)
	}

	// h <= 0 (the --once form) lists every approval with its detail.
	once := a.View(0, 0, Style{})
	if !strings.Contains(once, "-old") || !strings.Contains(once, "$ make test") || strings.Contains(once, "[a]pprove") {
		t.Errorf("once view:\n%s", once)
	}
	if colored := a.View(0, 0, Style{Color: true}); !strings.Contains(colored, "\x1b[31m-old") {
		t.Errorf("diff not tinted: %q", colored)
	}
}

func TestDescribeApproval(t *testing.T) {
	for _, tc := range []struct {
		name        string
		a           api.ApprovalSummary
		summary     string
		bodyContain string
	}{
		{"fs", approval("1", "s", api.ApprovalFilesystemAccess, api.ApprovalDetail{FilesystemAccess: &api.FilesystemAccessApproval{Mode: "read", RequestedURI: "file:///l", ResolvedPath: "/etc/hosts", Tool: "read_buffer"}}, t), "Read /etc/hosts", riskPrefix + "outside the worktree"},
		{"tool", approval("1", "s", api.ApprovalAgentTool, api.ApprovalDetail{AgentTool: &api.AgentToolApproval{Title: "Bash", ToolKind: "execute", RawInput: []byte(`{"command":"ls"}`)}}, t), "Run: ls", "$ ls"},
		// Detail is never rendered (G-0013 R2): with no display, only the kind shows.
		{"no display", api.ApprovalSummary{Kind: "weird", Detail: []byte(`{"secret":"x"}`)}, "weird", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary, body := describeApproval(tc.a)
			if summary != tc.summary || !strings.Contains(strings.Join(body, "\n"), tc.bodyContain) {
				t.Errorf("summary=%q body=%q", summary, body)
			}
		})
	}
}

func TestRosterStopRequiresConfirmation(t *testing.T) {
	r := NewRoster("ws1")
	r.Set([]api.SessionInfo{sess("s1", "claude", api.StatusRunning), sess("s2", "codex", api.StatusIdle)})
	c := &fakeCaller{results: map[string]any{"session.list": api.SessionListResult{Sessions: []api.SessionInfo{sess("s2", "codex", api.StatusIdle)}}}}
	ctx := context.Background()

	r.Key(ctx, c, "s")
	if len(c.calls) != 0 || r.ConfirmStop != "s1" {
		t.Fatalf("first s armed=%q calls=%d", r.ConfirmStop, len(c.calls))
	}
	r.Key(ctx, c, "j") // any other key disarms
	if r.ConfirmStop != "" || r.Sel != 1 {
		t.Fatalf("armed=%q sel=%d after move", r.ConfirmStop, r.Sel)
	}
	r.Key(ctx, c, "k")
	r.Key(ctx, c, "s")
	r.Key(ctx, c, "s")
	if len(c.calls) != 2 || c.calls[0].Method != "agent.stop" || !strings.Contains(string(c.calls[0].Params), `"s1"`) || c.calls[1].Method != "session.list" {
		t.Fatalf("calls = %+v", c.calls)
	}
	if len(r.Sessions) != 1 || !strings.HasPrefix(r.Notice, "stopped s1") {
		t.Errorf("sessions=%d notice=%q", len(r.Sessions), r.Notice)
	}

	r.Key(ctx, c, "y") // y without arming is a no-op
	if len(c.calls) != 2 {
		t.Error("unarmed y stopped a session")
	}
	r.Key(ctx, c, "s")
	r.Key(ctx, c, "y") // y confirms
	if len(c.calls) != 4 || c.calls[2].Method != "agent.stop" {
		t.Errorf("y confirm calls = %+v", c.calls)
	}

	c.errs = map[string]error{"agent.stop": errors.New("nope")}
	r.Set([]api.SessionInfo{sess("s3", "x", api.StatusIdle)})
	r.Key(ctx, c, "s")
	r.Key(ctx, c, "s")
	if !strings.Contains(r.Notice, "failed") {
		t.Errorf("notice = %q", r.Notice)
	}
}

func TestRosterKeysAndRefresh(t *testing.T) {
	r := NewRoster("")
	c := &fakeCaller{results: map[string]any{"session.list": api.SessionListResult{Sessions: []api.SessionInfo{
		sess("s1", "claude", api.StatusRunning), sess("s2", "claude", api.StatusEnded),
	}}}}
	r.Key(context.Background(), c, "r")
	if len(r.Sessions) != 1 || r.Notice != "refreshed" {
		t.Errorf("sessions=%d notice=%q", len(r.Sessions), r.Notice)
	}
	r.Set([]api.SessionInfo{sess("a", "p", api.StatusIdle), sess("b", "p", api.StatusIdle), sess("c", "p", api.StatusIdle)})
	r.Key(context.Background(), c, KeyUp)
	if r.Sel != 2 {
		t.Errorf("wrap up sel = %d", r.Sel)
	}
	if !r.Key(context.Background(), c, "q") {
		t.Error("q should quit")
	}
}

func TestRosterEventsAndView(t *testing.T) {
	now := time.Unix(1000, 0)
	r := NewRoster("ws1")
	r.Now = func() time.Time { return now }
	r.SetConnected(true)

	waiting := sess("s-waiting-long-id", "claude", api.StatusWaitingApproval)
	waiting.Pending = &api.SessionPending{Kind: api.PendingApproval, ID: "a1"}
	task := sess("s2", "codex", api.StatusRunning)
	task.Task = &api.TaskRef{ID: "tend-1zh.2"}
	labelled := sess("s3", "kiro", api.StatusIdle)
	labelled.Label = "docs pass"
	r.Set([]api.SessionInfo{waiting, task, labelled})

	if !r.Event(api.Event{Type: "approval_requested", TS: now.Add(-30 * time.Second), Payload: mustJSON(t, api.ApprovalRequested{SessionID: "s2", Kind: "pane_run"})}) {
		t.Error("approval_requested should re-fetch")
	}
	r.Event(api.Event{Type: "approval_resolved", TS: now.Add(-5 * time.Second), Payload: mustJSON(t, api.ApprovalResolved{SessionID: "s3", Approved: false})})
	if r.Event(api.Event{Type: "task_created"}) {
		t.Error("unrelated event re-fetched")
	}

	v := r.View(120, 10, Style{})
	for _, want := range []string{
		"Roster ws1 (3)", "SESSION", "▸ s-waiting-", "awaiting approval",
		"tend-1zh.2", "approval requested: pane_run (30s ago)", "docs pass", "approval denied (5s ago)",
		"[s]top",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("view missing %q:\n%s", want, v)
		}
	}
	if lines := strings.Count(v, "\n") + 1; lines != 10 {
		t.Errorf("view has %d lines, want 10", lines)
	}

	once := r.View(0, 0, Style{})
	if strings.Contains(once, "[s]top") || !strings.Contains(once, "docs pass") {
		t.Errorf("once view:\n%s", once)
	}
	r.Set(nil)
	if v := r.View(0, 0, Style{}); !strings.Contains(v, "no active sessions") {
		t.Errorf("empty:\n%s", v)
	}
}

func TestChatViewRendersStream(t *testing.T) {
	v := NewChatView(Style{})
	ev := func(typ string, payload any) api.Event { return api.Event{Type: typ, Payload: mustJSON(t, payload)} }
	var out strings.Builder
	for _, e := range []api.Event{
		ev("agent_message_chunk", api.AgentMessageChunk{Text: "Looking at "}),
		ev("agent_message_chunk", api.AgentMessageChunk{Text: "the code."}),
		ev("tool_call", api.ToolCall{ToolCallID: "t1", Name: "read_buffer", RawInput: []byte(`{"uri":  "file:///a.go"}`)}),
		ev("tool_call_update", api.ToolCallUpdate{ToolCallID: "t1", Status: "in_progress"}),
		ev("tool_call_update", api.ToolCallUpdate{ToolCallID: "t1", Status: "completed"}),
		ev("artifact_written", api.ArtifactWritten{URI: "file:///a.go"}),
		ev("agent_message_chunk", api.AgentMessageChunk{Text: "Done.\n"}),
		ev("agent_error", api.AgentError{Message: "provider exited"}),
		ev("turn_end", api.TurnEnd{}),
		ev("agent_token_usage", api.AgentTokenUsage{}), // not shown
	} {
		out.WriteString(v.Event(e))
	}
	want := "Looking at the code.\n" +
		"▸ read_buffer {\"uri\":\"file:///a.go\"}\n" +
		"  ✓ read_buffer\n" +
		"✎ wrote file:///a.go\n" +
		"Done.\n" +
		"error: provider exited\n" +
		"── turn complete ──\n"
	if out.String() != want {
		t.Errorf("rendered:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestChatViewUserPromptEcho(t *testing.T) {
	v := NewChatView(Style{})
	echo := api.Event{Type: "user_prompt", Payload: mustJSON(t, api.UserPrompt{Text: "hi"})}
	v.Sent()
	if got := v.Event(echo); got != "" {
		t.Errorf("own prompt echoed: %q", got)
	}
	if got := v.Event(echo); got != "> hi\n" {
		t.Errorf("foreign prompt = %q", got)
	}
	if got := v.Notice("attached"); got != "· attached\n" {
		t.Errorf("notice = %q", got)
	}
	if got := v.Event(api.Event{Type: "tool_call_update", Payload: mustJSON(t, api.ToolCallUpdate{ToolCallID: "x", Status: "failed", Name: "Bash"})}); got != "  ✗ Bash\n" {
		t.Errorf("failed update = %q", got)
	}
}

func TestParseChatLine(t *testing.T) {
	for in, want := range map[string]ChatCommand{
		"hello there":      {Arg: "hello there"},
		"  spaced  ":       {Arg: "spaced"},
		"/quit":            {Name: "quit"},
		"/Attach  abc-123": {Name: "attach", Arg: "abc-123"},
		"//etc/hosts":      {Arg: "/etc/hosts"},
		"":                 {},
	} {
		if got := ParseChatLine(in); got != want {
			t.Errorf("ParseChatLine(%q) = %+v, want %+v", in, got, want)
		}
	}
}

// A/D answer with the always choices, only when the approval offers them.
func TestApprovalsAlwaysKeys(t *testing.T) {
	tool := approval("a1", "s1", api.ApprovalAgentTool, api.ApprovalDetail{AgentTool: &api.AgentToolApproval{
		Title: "Bash", RawInput: []byte(`{"command":"go test ./..."}`),
		Options: []api.ApprovalChoice{
			{Kind: api.ChoiceAllowOnce, Label: "Allow"},
			{Kind: api.ChoiceAllowAlways, Label: "Always allow Bash(go test:*)"},
			{Kind: api.ChoiceRejectOnce, Label: "Reject"},
		},
	}}, t)
	a := NewApprovals("")
	a.Set([]api.ApprovalSummary{tool})
	if v := a.View(120, 12, Style{}); !strings.Contains(v, "[A]lways allow") || strings.Contains(v, "[D] always deny") {
		t.Errorf("footer should offer A only:\n%s", v)
	}

	c := &fakeCaller{}
	a.Key(context.Background(), c, "D")
	if len(c.calls) != 0 || !strings.Contains(a.Notice, "not offered") {
		t.Fatalf("D without reject_always: calls=%+v notice=%q", c.calls, a.Notice)
	}
	a.Key(context.Background(), c, "A")
	if len(c.calls) != 1 {
		t.Fatalf("calls = %+v", c.calls)
	}
	var p api.ApprovalRespondParams
	if err := jsonUnmarshal(c.calls[0].Params, &p); err != nil {
		t.Fatal(err)
	}
	if p.ApprovalID != "a1" || !p.Approved || p.Choice != api.ChoiceAllowAlways {
		t.Errorf("params = %+v", p)
	}

	// Native kinds offer no always choices.
	native := NewApprovals("")
	native.Set([]api.ApprovalSummary{approval("a2", "s1", api.ApprovalPaneOpen, api.ApprovalDetail{PaneOpen: &api.PaneOpenApproval{}}, t)})
	if v := native.View(120, 12, Style{}); strings.Contains(v, "[A]") {
		t.Errorf("native approval should not offer always:\n%s", v)
	}
}
