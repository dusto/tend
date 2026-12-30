package approvals

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dusto/tend/api"
)

// maxBodyLines caps the plain input lines in a display body, so a huge tool
// input (a long Write) cannot flood every surface; the diff carries the change.
const maxBodyLines = 40

// onceChoices are the answers for tend-native approval kinds: no standing rules
// (G-0014 R1).
var onceChoices = []api.ApprovalChoice{
	{Kind: api.ChoiceAllowOnce, Label: "Approve"},
	{Kind: api.ChoiceRejectOnce, Label: "Deny"},
}

// choiceOrder is the display order of choices, whatever order the agent sent.
var choiceOrder = []string{api.ChoiceAllowOnce, api.ChoiceAllowAlways, api.ChoiceRejectOnce, api.ChoiceRejectAlways}

// Choices returns the answers a client may offer for an approval: the ACP
// option kinds the agent offered (with the agent's labels) for agent_tool, and
// approve/deny once for every tend-native kind.
func Choices(kind string, detail json.RawMessage) []api.ApprovalChoice {
	if kind != api.ApprovalAgentTool {
		return onceChoices
	}
	var d api.ApprovalDetail
	if json.Unmarshal(detail, &d) != nil || d.AgentTool == nil {
		return onceChoices
	}
	var out []api.ApprovalChoice
	for _, k := range choiceOrder {
		for _, o := range d.AgentTool.Options {
			if o.Kind == k {
				out = append(out, o)
				break
			}
		}
	}
	if len(out) == 0 {
		return onceChoices
	}
	return out
}

// ResolveChoice validates a respond's choice against the offered choices and
// returns the kind to answer with. An absent choice means allow_once when
// approved, reject_once otherwise; it is returned as "" when the agent did not
// offer that once-variant, so the bridge falls back to the first offered option
// of the right class. An explicit choice must be offered and agree with
// approved (G-0014 R2).
func ResolveChoice(approved bool, choice string, offered []api.ApprovalChoice) (string, error) {
	isOffered := func(k string) bool {
		return slices.ContainsFunc(offered, func(c api.ApprovalChoice) bool { return c.Kind == k })
	}
	if choice == "" {
		choice = api.ChoiceRejectOnce
		if approved {
			choice = api.ChoiceAllowOnce
		}
		if !isOffered(choice) {
			return "", nil
		}
		return choice, nil
	}
	if !isOffered(choice) {
		return "", fmt.Errorf("choice %q was not offered for this approval", choice)
	}
	if strings.HasPrefix(choice, "allow_") != approved {
		return "", fmt.Errorf("choice %q contradicts approved=%v", choice, approved)
	}
	return choice, nil
}

// BuildDisplay renders a pending approval into the presentation every client
// shows (G-0013 R1). lastLine is the agent's most recent message line, if any.
func BuildDisplay(p Pending, lastLine string) api.ApprovalDisplay {
	var d api.ApprovalDetail
	_ = json.Unmarshal(p.Detail, &d)
	disp := api.ApprovalDisplay{
		Title:   p.Kind,
		Context: lastLine,
		Choices: Choices(p.Kind, p.Detail),
	}
	sub := []string{sessionName(p)}
	cwd := p.Root
	switch {
	case d.FileEdit != nil:
		paths := make([]string, 0, len(d.FileEdit.Targets))
		var diffs []string
		for _, t := range d.FileEdit.Targets {
			rel := relPath(uriPath(t.URI), p.Root)
			paths = append(paths, rel)
			diffs = append(diffs, "--- a/"+rel+"\n+++ b/"+rel+"\n"+strings.TrimSuffix(t.Diff, "\n"))
		}
		disp.Title = "Edit " + strings.Join(paths, ", ")
		disp.Diff = strings.Join(diffs, "\n")
		sub = append(sub, "file edit")
	case d.PaneRun != nil:
		disp.Title = "Run: " + d.PaneRun.Command
		disp.Command = d.PaneRun.Command
		if d.PaneRun.Cwd != "" {
			cwd = d.PaneRun.Cwd
		}
		if d.PaneRun.PaneID != "" {
			disp.Body = append(disp.Body, "pane: "+string(d.PaneRun.PaneID))
		}
		if len(d.PaneRun.Env) > 0 {
			disp.Body = append(disp.Body, "env: "+strings.Join(d.PaneRun.Env, " "))
		}
		sub = append(sub, "pane run")
	case d.PaneOpen != nil:
		disp.Title = "Open a terminal pane"
		if d.PaneOpen.Cwd != "" {
			cwd = d.PaneOpen.Cwd
		}
		sub = append(sub, "pane open")
	case d.CodeAction != nil:
		disp.Title = "Apply code action: " + d.CodeAction.Title
		disp.Body = []string{"file: " + relPath(uriPath(d.CodeAction.URI), p.Root)}
		sub = append(sub, "code action")
	case d.FilesystemAccess != nil:
		fa := d.FilesystemAccess
		disp.Title = "Read " + fa.ResolvedPath
		if fa.Mode == api.FilesystemModeDiagnostics {
			disp.Title = "Read diagnostics for " + fa.ResolvedPath
		}
		disp.Risk = []string{"outside the worktree"}
		if uriPath(fa.RequestedURI) != fa.ResolvedPath {
			disp.Body = append(disp.Body, "requested: "+fa.RequestedURI)
		}
		if fa.Tool != "" {
			disp.Body = append(disp.Body, "tool: "+fa.Tool)
		}
		sub = append(sub, "filesystem access")
	case d.AgentTool != nil:
		cwd = agentToolDisplay(&disp, d.AgentTool, p.Root)
		if d.AgentTool.ToolKind != "" {
			sub = append(sub, d.AgentTool.ToolKind)
		}
	}
	if cwd != "" {
		sub = append(sub, cwd)
	}
	disp.Subtitle = strings.Join(sub, " · ")
	return disp
}

// agentToolDisplay fills disp for a provider-native tool and returns the
// working directory to show. A shell tool leads with its command; a file write
// with its diff; anything else lists its input compactly.
func agentToolDisplay(disp *api.ApprovalDisplay, t *api.AgentToolApproval, root string) string {
	disp.Title = t.Title
	var in map[string]any
	_ = json.Unmarshal(t.RawInput, &in)
	cwd := root
	if cmd, ok := in["command"].(string); ok && cmd != "" {
		disp.Title = "Run: " + firstLine(cmd)
		disp.Command = cmd
		if c, ok := in["cwd"].(string); ok && c != "" {
			cwd = c
		}
		if desc, ok := in["description"].(string); ok && desc != "" {
			disp.Body = append(disp.Body, desc)
		}
		return cwd
	}
	if t.Path != "" && t.Diff != "" {
		rel := relPath(t.Path, root)
		disp.Diff = "--- a/" + rel + "\n+++ b/" + rel + "\n" + strings.TrimSuffix(t.Diff, "\n")
		if disp.Title == "" {
			disp.Title = "Write " + rel
		}
	} else {
		disp.Body = inputLines(in)
	}
	if t.OutsideWorktree {
		disp.Risk = append(disp.Risk, "outside the worktree")
	}
	if disp.Title == "" {
		disp.Title = "Allow tool call?"
	}
	return cwd
}

// inputLines lists a tool input as "key: value" lines in key order, multi-line
// strings indented beneath their key, capped at maxBodyLines.
func inputLines(in map[string]any) []string {
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		switch v := in[k].(type) {
		case string:
			if strings.Contains(v, "\n") {
				out = append(out, k+":")
				for l := range strings.SplitSeq(strings.TrimSuffix(v, "\n"), "\n") {
					out = append(out, "  "+l)
				}
				continue
			}
			out = append(out, k+": "+v)
		default:
			raw, _ := json.Marshal(v)
			out = append(out, k+": "+string(raw))
		}
	}
	if len(out) > maxBodyLines {
		n := len(out) - maxBodyLines
		out = append(out[:maxBodyLines], fmt.Sprintf("… %d more lines", n))
	}
	return out
}

// sessionName is the session's user-assigned label, else its short id.
func sessionName(p Pending) string {
	if p.Label != "" {
		return p.Label
	}
	id := string(p.SessionID)
	if len(id) > 8 {
		id = id[:8]
	}
	return "session " + id
}

func uriPath(uri string) string { return strings.TrimPrefix(uri, "file://") }

// relPath shows path relative to root when it is inside it, else as given.
func relPath(path, root string) string {
	if root == "" {
		return path
	}
	if rel, err := filepath.Rel(root, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

// maxContext caps the display context line.
const maxContext = 200

// LastAgentLine returns the last non-empty line of the agent's most recent
// message in evs (a session stream's tail, oldest first): the trailing run of
// agent_message_chunk events, so text from an earlier message is not glued on.
func LastAgentLine(evs []api.Event) string {
	var msg strings.Builder
	inRun := false
	for _, ev := range evs {
		if ev.Type != "agent_message_chunk" {
			inRun = false
			continue
		}
		if !inRun {
			msg.Reset()
			inRun = true
		}
		var c api.AgentMessageChunk
		if json.Unmarshal(ev.Payload, &c) == nil {
			msg.WriteString(c.Text)
		}
	}
	lines := strings.Split(msg.String(), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			if r := []rune(l); len(r) > maxContext {
				l = string(r[:maxContext]) + "…"
			}
			return l
		}
	}
	return ""
}
