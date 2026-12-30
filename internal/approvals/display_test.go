package approvals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/diff"
	"github.com/dusto/tend/internal/rpc"
)

var update = flag.Bool("update", false, "rewrite the golden approval fixtures")

// goldenDir is the shared golden approval.list fixture set (G-0013 R4): one
// approval.list result per case, produced by the real display builder. Clients
// vendor these files and test that they render every populated display field.
const goldenDir = "../../testdata/approval-fixtures"

func detailJSON(t *testing.T, d api.ApprovalDetail) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func agentInput(t *testing.T, in map[string]any) json.RawMessage {
	t.Helper()
	raw, _ := json.Marshal(in)
	return raw
}

var (
	onceOnly = []api.ApprovalChoice{
		{Kind: api.ChoiceAllowOnce, Label: "Yes"},
		{Kind: api.ChoiceRejectOnce, Label: "No"},
	}
	withAlways = []api.ApprovalChoice{
		{Kind: api.ChoiceAllowAlways, Label: "Always allow Bash(go test:*)"},
		{Kind: api.ChoiceAllowOnce, Label: "Allow"},
		{Kind: api.ChoiceRejectOnce, Label: "Reject"},
		{Kind: api.ChoiceRejectAlways, Label: "Always reject"},
	}
)

// goldenCases is one pending approval per kind, including agent_tool
// Write/Edit/Bash/Read, with and without "always" choices.
func goldenCases(t *testing.T) map[string]Pending {
	base := func(id, kind string, d api.ApprovalDetail) Pending {
		return Pending{ID: api.ApprovalID(id), SessionID: "ses-0123456789", Kind: kind, Detail: detailJSON(t, d), Label: "refactor auth", Root: "/repo"}
	}
	writeDiff := diff.Unified("", "package foo\n\nfunc A() {}\n")
	editDiff := diff.Unified("package foo\n\nfunc A() {}\n", "package foo\n\nfunc A() int { return 1 }\n")
	return map[string]Pending{
		"file_edit": base("ap-file-edit", api.ApprovalFileEdit, api.ApprovalDetail{Kind: api.ApprovalFileEdit, FileEdit: &api.FileEditApproval{
			ChangeSetID: "cs-1",
			Targets:     []api.FileEditTarget{{URI: "file:///repo/src/foo.go", Diff: editDiff}},
		}}),
		"pane_run": base("ap-pane-run", api.ApprovalPaneRun, api.ApprovalDetail{Kind: api.ApprovalPaneRun, PaneRun: &api.PaneRunApproval{
			PaneID: "pn-1", Command: "make test", Cwd: "/repo", Env: []string{"GOFLAGS=-race"},
		}}),
		"pane_open": base("ap-pane-open", api.ApprovalPaneOpen, api.ApprovalDetail{Kind: api.ApprovalPaneOpen, PaneOpen: &api.PaneOpenApproval{
			WorkspaceID: "ws-1", Cwd: "/repo/sub",
		}}),
		"code_action": base("ap-code-action", api.ApprovalCodeAction, api.ApprovalDetail{Kind: api.ApprovalCodeAction, CodeAction: &api.CodeActionApproval{
			Title: "Extract function", URI: "file:///repo/src/foo.go",
		}}),
		"filesystem_access": base("ap-fs-access", api.ApprovalFilesystemAccess, api.ApprovalDetail{Kind: api.ApprovalFilesystemAccess, FilesystemAccess: &api.FilesystemAccessApproval{
			RequestedURI: "file:///repo/link.txt", ResolvedPath: "/etc/hosts", Mode: api.FilesystemModeRead, Tool: "file.read",
		}}),
		"agent_tool_write": base("ap-agent-write", api.ApprovalAgentTool, api.ApprovalDetail{Kind: api.ApprovalAgentTool, AgentTool: &api.AgentToolApproval{
			ToolCallID: "tc-1", Title: "Write src/foo.go", ToolKind: "edit",
			RawInput: agentInput(t, map[string]any{"file_path": "/repo/src/foo.go", "content": "package foo\n\nfunc A() {}\n"}),
			Options:  onceOnly, Path: "/repo/src/foo.go", Diff: writeDiff,
		}}),
		"agent_tool_edit": base("ap-agent-edit", api.ApprovalAgentTool, api.ApprovalDetail{Kind: api.ApprovalAgentTool, AgentTool: &api.AgentToolApproval{
			ToolCallID: "tc-2", Title: "Edit src/foo.go", ToolKind: "edit",
			RawInput: agentInput(t, map[string]any{"file_path": "/repo/src/foo.go", "old_string": "func A() {}", "new_string": "func A() int { return 1 }"}),
			Options:  withAlways, Path: "/repo/src/foo.go", Diff: editDiff,
		}}),
		"agent_tool_bash": base("ap-agent-bash", api.ApprovalAgentTool, api.ApprovalDetail{Kind: api.ApprovalAgentTool, AgentTool: &api.AgentToolApproval{
			ToolCallID: "tc-3", Title: "`go test ./...`", ToolKind: "execute",
			RawInput: agentInput(t, map[string]any{"command": "go test ./...", "description": "Run the unit tests"}),
			Options:  withAlways,
		}}),
		"agent_tool_read": base("ap-agent-read", api.ApprovalAgentTool, api.ApprovalDetail{Kind: api.ApprovalAgentTool, AgentTool: &api.AgentToolApproval{
			ToolCallID: "tc-4", Title: "Read README.md", ToolKind: "read",
			RawInput: agentInput(t, map[string]any{"file_path": "/repo/README.md", "limit": 50}),
			Options:  onceOnly,
		}}),
		"agent_tool_write_outside": base("ap-agent-outside", api.ApprovalAgentTool, api.ApprovalDetail{Kind: api.ApprovalAgentTool, AgentTool: &api.AgentToolApproval{
			ToolCallID: "tc-5", Title: "Write /etc/motd", ToolKind: "edit",
			RawInput:        agentInput(t, map[string]any{"file_path": "/etc/motd", "content": "hi"}),
			Options:         onceOnly,
			OutsideWorktree: true,
		}}),
	}
}

// TestGoldenApprovalFixtures pins the display for every kind and writes the
// shared fixture set (go test ./internal/approvals -run Golden -update).
func TestGoldenApprovalFixtures(t *testing.T) {
	for name, p := range goldenCases(t) {
		t.Run(name, func(t *testing.T) {
			res := api.ApprovalListResult{Approvals: []api.ApprovalSummary{{
				ApprovalID: p.ID, SessionID: p.SessionID, Kind: p.Kind,
				Display: BuildDisplay(p, "I'll update foo.go and run the tests."),
				Detail:  p.Detail,
			}}}
			got, err := json.MarshalIndent(res, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join(goldenDir, name+".json")
			if *update {
				if err := os.MkdirAll(goldenDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden (run with -update): %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s drifted from the display builder (run with -update):\n%s", path, got)
			}
		})
	}
}

func TestDisplayShapes(t *testing.T) {
	c := goldenCases(t)
	for name, check := range map[string]func(api.ApprovalDisplay) bool{
		"agent_tool_write": func(d api.ApprovalDisplay) bool {
			return d.Title == "Write src/foo.go" && strings.HasPrefix(d.Diff, "--- a/src/foo.go\n+++ b/src/foo.go\n@@") && len(d.Body) == 0
		},
		"agent_tool_bash": func(d api.ApprovalDisplay) bool {
			return d.Title == "Run: go test ./..." && d.Command == "go test ./..." && d.Body[0] == "Run the unit tests" && len(d.Choices) == 4
		},
		"agent_tool_read": func(d api.ApprovalDisplay) bool {
			return d.Title == "Read README.md" && strings.Join(d.Body, "|") == "file_path: /repo/README.md|limit: 50"
		},
		"agent_tool_write_outside": func(d api.ApprovalDisplay) bool {
			return len(d.Risk) == 1 && d.Risk[0] == "outside the worktree"
		},
		"pane_run": func(d api.ApprovalDisplay) bool {
			return d.Command == "make test" && d.Subtitle == "refactor auth · pane run · /repo"
		},
		"filesystem_access": func(d api.ApprovalDisplay) bool {
			return d.Title == "Read /etc/hosts" && len(d.Risk) == 1 && len(d.Choices) == 2
		},
	} {
		if d := BuildDisplay(c[name], ""); !check(d) {
			t.Errorf("%s display = %+v", name, d)
		}
	}
	// Without a label the session is named by its short id.
	p := c["pane_open"]
	p.Label = ""
	if d := BuildDisplay(p, ""); !strings.HasPrefix(d.Subtitle, "session ses-0123 · ") {
		t.Errorf("subtitle = %q", d.Subtitle)
	}
}

func TestChoicesFilterAndOrder(t *testing.T) {
	// Native kinds: once only (G-0014 R1).
	if got := Choices(api.ApprovalPaneRun, nil); len(got) != 2 || got[0].Kind != api.ChoiceAllowOnce || got[1].Kind != api.ChoiceRejectOnce {
		t.Errorf("native choices = %+v", got)
	}
	// agent_tool: only offered, known kinds, in display order, with the agent's labels.
	d := detailJSON(t, api.ApprovalDetail{Kind: api.ApprovalAgentTool, AgentTool: &api.AgentToolApproval{Options: []api.ApprovalChoice{
		{Kind: "reject_once", Label: "No"}, {Kind: "bogus", Label: "?"}, {Kind: "allow_always", Label: "Always"}, {Kind: "allow_once", Label: "Yes"},
	}}})
	got := Choices(api.ApprovalAgentTool, d)
	want := []api.ApprovalChoice{{Kind: "allow_once", Label: "Yes"}, {Kind: "allow_always", Label: "Always"}, {Kind: "reject_once", Label: "No"}}
	if len(got) != len(want) {
		t.Fatalf("choices = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("choices[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestResolveChoice(t *testing.T) {
	for _, tc := range []struct {
		approved bool
		choice   string
		offered  []api.ApprovalChoice
		want     string
		wantErr  bool
	}{
		{true, "", withAlways, api.ChoiceAllowOnce, false},
		{false, "", withAlways, api.ChoiceRejectOnce, false},
		{true, api.ChoiceAllowAlways, withAlways, api.ChoiceAllowAlways, false},
		{false, api.ChoiceRejectAlways, withAlways, api.ChoiceRejectAlways, false},
		{true, api.ChoiceAllowAlways, onceOnly, "", true},                          // not offered
		{true, api.ChoiceRejectOnce, withAlways, "", true},                         // contradicts approved
		{false, api.ChoiceAllowOnce, withAlways, "", true},                         // contradicts approved
		{true, "", []api.ApprovalChoice{{Kind: api.ChoiceAllowAlways}}, "", false}, // default not offered: fallback
	} {
		got, err := ResolveChoice(tc.approved, tc.choice, tc.offered)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("ResolveChoice(%v, %q) = %q, %v; want %q, err=%v", tc.approved, tc.choice, got, err, tc.want, tc.wantErr)
		}
	}
}

// A choice the approval did not offer is rejected with InvalidParams and the
// approval stays pending; an offered one resolves with that choice.
func TestResponderValidatesChoice(t *testing.T) {
	g := fixedGate()
	out := startPending(t, g, nil) // file_edit: once choices only
	h := &responder{gate: g, self: selfFn(true, true)}
	_, err := h.respond(context.Background(), api.ApprovalRespondParams{ApprovalID: "appr-1", Approved: true, Choice: api.ChoiceAllowAlways})
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != rpc.CodeInvalidParams {
		t.Fatalf("err = %v, want invalid params", err)
	}
	if _, ok := g.Get("appr-1"); !ok {
		t.Fatal("approval should stay pending after an invalid choice")
	}
	if _, err := h.respond(context.Background(), api.ApprovalRespondParams{ApprovalID: "appr-1", Approved: false, Choice: api.ChoiceRejectOnce}); err != nil {
		t.Fatalf("respond: %v", err)
	}
	if o := <-out; o.Approved || o.Choice != api.ChoiceRejectOnce {
		t.Errorf("outcome = %+v", o)
	}
}

func TestLastAgentLine(t *testing.T) {
	chunk := func(text string) api.Event {
		raw, _ := json.Marshal(api.AgentMessageChunk{Text: text})
		return api.Event{Type: "agent_message_chunk", Payload: raw}
	}
	evs := []api.Event{
		chunk("earlier message"),
		{Type: "tool_call"},
		chunk("Looking at the tests.\nI'll upd"),
		chunk("ate foo.go now.\n\n"),
		{Type: "tool_call"},
	}
	if got := LastAgentLine(evs); got != "I'll update foo.go now." {
		t.Errorf("LastAgentLine = %q", got)
	}
	if got := LastAgentLine(nil); got != "" {
		t.Errorf("empty = %q", got)
	}
}
