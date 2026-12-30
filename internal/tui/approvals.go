package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dusto/tend/api"
)

// Approvals is the pending-approval console: a list with one selected approval
// shown in detail, decided from the keyboard.
type Approvals struct {
	linkState
	Workspace string
	Items     []api.ApprovalSummary
	Sel       int
	// Notice is the last action result, shown in the footer.
	Notice string
	// Failure is the last failed approval.respond, shown as a red banner until the
	// next key press or until the failed approval leaves the list (G-0015 R2).
	Failure  string
	failedID api.ApprovalID
	// Expanded gives the selected approval's detail the whole screen.
	Expanded bool
	// scroll is the first visible wrapped detail line of the selected approval;
	// scrollFor is the approval it belongs to (a new selection starts at the top);
	// room is the detail height of the last render, used to size a page.
	scroll    int
	scrollFor api.ApprovalID
	room      int
	// Now is the clock used for expiry display (injectable for tests).
	Now func() time.Time
}

// NewApprovals returns an approvals console scoped to workspace ("" = all).
func NewApprovals(workspace string) *Approvals {
	return &Approvals{Workspace: workspace, Now: time.Now}
}

// Surface implements Panel. Owning "approvals" makes tend.nvim (external_surfaces
// = "auto") stand down its own popup while this console is connected.
func (a *Approvals) Surface() string { return api.SurfaceApprovals }

// Inline implements Panel.
func (a *Approvals) Inline() bool { return false }

// Fetch implements Panel.
func (a *Approvals) Fetch(ctx context.Context, c Caller) error {
	var scope map[api.SessionID]bool
	if a.Workspace != "" {
		sessions, err := listSessions(ctx, c, a.Workspace)
		if err != nil {
			return fmt.Errorf("session.list: %w", err)
		}
		scope = sessionIDs(sessions)
	}
	items, err := listApprovals(ctx, c, scope)
	if err != nil {
		return fmt.Errorf("approval.list: %w", err)
	}
	a.Set(items)
	return nil
}

// Set replaces the pending list, keeping the selection on the same approval when
// it is still pending.
func (a *Approvals) Set(items []api.ApprovalSummary) {
	var keep api.ApprovalID
	if cur, ok := a.Selected(); ok {
		keep = cur.ApprovalID
	}
	a.Items = items
	a.Sel = 0
	for i, it := range items {
		if it.ApprovalID == keep {
			a.Sel = i
		}
	}
	if !slices.ContainsFunc(items, func(it api.ApprovalSummary) bool { return it.ApprovalID == a.failedID }) {
		a.clearFailure()
	}
}

func (a *Approvals) clearFailure() { a.Failure, a.failedID = "", "" }

// Event implements Panel: a resolution drops the approval immediately; a new
// request needs its detail, so it asks for a re-fetch.
func (a *Approvals) Event(ev api.Event) bool {
	switch ev.Type {
	case "approval_resolved":
		var p api.ApprovalResolved
		if json.Unmarshal(ev.Payload, &p) == nil {
			a.Remove(p.ApprovalID)
		}
		return false
	case "approval_requested":
		return true
	}
	return false
}

// Remove drops an approval from the list. The selection stays on the same
// approval (by id) when it is still pending; if the selected one was removed, the
// neighbour that takes its place is selected.
func (a *Approvals) Remove(id api.ApprovalID) {
	if id == a.failedID {
		a.clearFailure()
	}
	var keep api.ApprovalID
	if cur, ok := a.Selected(); ok && cur.ApprovalID != id {
		keep = cur.ApprovalID
	}
	a.Items = slices.DeleteFunc(a.Items, func(it api.ApprovalSummary) bool { return it.ApprovalID == id })
	if keep != "" {
		if i := slices.IndexFunc(a.Items, func(it api.ApprovalSummary) bool { return it.ApprovalID == keep }); i >= 0 {
			a.Sel = i
			return
		}
	}
	a.clamp()
}

func (a *Approvals) clamp() { a.Sel = max(0, min(a.Sel, len(a.Items)-1)) }

// Selected returns the highlighted approval.
func (a *Approvals) Selected() (api.ApprovalSummary, bool) {
	if a.Sel < 0 || a.Sel >= len(a.Items) {
		return api.ApprovalSummary{}, false
	}
	return a.Items[a.Sel], true
}

// Move shifts the selection by delta, wrapping.
func (a *Approvals) Move(delta int) {
	if n := len(a.Items); n > 0 {
		a.Sel = ((a.Sel+delta)%n + n) % n
	}
}

// Key implements Panel.
func (a *Approvals) Key(ctx context.Context, c Caller, k Key) bool {
	a.syncScroll()
	a.clearFailure() // any key dismisses the failure banner
	switch k {
	case "q", KeyCtrlC, KeyCtrlD:
		return true
	case "n", "j", KeyDown:
		a.Move(1)
	case "p", "k", KeyUp:
		a.Move(-1)
	case "J":
		a.scroll++
	case "K":
		a.scroll = max(a.scroll-1, 0)
	case KeyPgDn, " ":
		a.scroll += a.page()
	case KeyPgUp:
		a.scroll = max(a.scroll-a.page(), 0)
	case "e":
		a.Expanded = !a.Expanded
	case "a":
		a.decide(ctx, c, true)
	case "d":
		a.decide(ctx, c, false)
	}
	return false
}

// page is how many detail lines a page key moves.
func (a *Approvals) page() int {
	if a.room <= 1 {
		return 10
	}
	return a.room - 1
}

// syncScroll resets the detail scroll when the selection moved to another approval.
func (a *Approvals) syncScroll() {
	var id api.ApprovalID
	if cur, ok := a.Selected(); ok {
		id = cur.ApprovalID
	}
	if id != a.scrollFor {
		a.scrollFor, a.scroll = id, 0
	}
}

func (a *Approvals) decide(ctx context.Context, c Caller, approved bool) {
	cur, ok := a.Selected()
	if !ok {
		a.Notice = "nothing to decide"
		return
	}
	params := api.ApprovalRespondParams{ApprovalID: cur.ApprovalID, Approved: approved}
	if !approved {
		params.Reason = "denied from tend approvals"
	}
	verb := "approved"
	if !approved {
		verb = "denied"
	}
	if err := c.Call(ctx, "approval.respond", params, &api.ApprovalRespondResult{}); err != nil {
		a.Failure = fmt.Sprintf("✗ %s failed for %s: %v", verb, cur.ApprovalID, err)
		a.failedID = cur.ApprovalID
		a.Notice = ""
		return
	}
	// The approval leaves the list only when approval_resolved arrives (or a
	// re-fetch drops it), never optimistically (G-0015 R1).
	a.Notice = fmt.Sprintf("%s %s ✓", verb, cur.ApprovalID)
}

// View implements Panel. With h <= 0 it lists every approval with its full
// detail. Otherwise the selected approval's detail is wrapped to the width and
// scrolls (J/K, PgUp/PgDn, space); e gives it the whole screen.
func (a *Approvals) View(w, h int, st Style) string {
	a.syncScroll()
	var out []string
	dot := st.Red("○ offline")
	if a.connected {
		dot = st.Green("● connected")
	}
	out = append(out, fit(st.Bold(fmt.Sprintf("Approvals (%d pending)", len(a.Items)))+"  "+dot, 0))
	if a.err != "" && !a.connected {
		out = append(out, st.Red(fit(cleanLine(firstLine(a.err)), w)))
	}
	if len(a.Items) == 0 {
		out = append(out, st.Dim("  nothing pending"))
	}
	expanded := a.Expanded && h > 0
	for i, it := range a.Items {
		if expanded && i != a.Sel {
			continue
		}
		if h > 0 && i >= max(3, h/3) && i != a.Sel {
			continue
		}
		summary, _ := describeApproval(it)
		line := fmt.Sprintf("%s %s  %s  %s", marker(i == a.Sel), cleanLine(it.Kind), cleanLine(shortID(string(it.SessionID))), summary)
		if exp := a.expiry(it); exp != "" {
			line += "  " + exp
		}
		line = fit(line, w)
		if i == a.Sel {
			line = st.Reverse(line)
		}
		out = append(out, line)
	}
	if h <= 0 {
		for _, it := range a.Items {
			_, body := describeApproval(it)
			out = append(out, "", st.Dim(fit("── "+cleanLine(string(it.ApprovalID)), w)))
			out = append(out, renderDetail(detailLines(body, 0), st)...)
		}
		return strings.Join(out, "\n")
	}
	a.room = 0
	if cur, ok := a.Selected(); ok {
		_, body := describeApproval(cur)
		lines := detailLines(body, w)
		room := max(h-len(out)-4, 0) // blank + divider above, footer (two lines) below
		a.room = room
		a.scroll = max(0, min(a.scroll, len(lines)-room))
		end := min(len(lines), a.scroll+room)
		title := "── " + cleanLine(string(cur.ApprovalID))
		if len(lines) > 0 {
			title += fmt.Sprintf("  lines %d-%d/%d", min(a.scroll+1, end), end, len(lines))
		}
		out = append(out, "", st.Dim(fit(title, w)))
		out = append(out, renderDetail(lines[a.scroll:end], st)...)
	}
	for len(out) < h-2 {
		out = append(out, "")
	}
	status := st.Yellow(fit(cleanLine(a.Notice), w))
	if a.Failure != "" {
		status = st.Bold(st.Red(st.Reverse(fit(cleanLine(a.Failure), w))))
	}
	out = append(out, status,
		st.Dim(fit("[a]pprove [d]eny [j/k] select [J/K PgUp/PgDn] scroll [e]xpand [q]uit", w)))
	return strings.Join(out, "\n")
}

func (a *Approvals) expiry(it api.ApprovalSummary) string {
	if it.ExpiresAt.IsZero() || a.Now == nil {
		return ""
	}
	left := it.ExpiresAt.Sub(a.Now())
	if left <= 0 {
		return "expired"
	}
	return "expires in " + humanDur(left)
}

func marker(selected bool) string {
	if selected {
		return "▸"
	}
	return " "
}

// detailLine is one wrapped screen row of an approval's detail; add/del tint
// unified-diff lines (every wrapped row of a logical line keeps its tint).
type detailLine struct {
	text     string
	add, del bool
}

// detailLines hard-wraps each body line to w columns (w <= 0: no wrapping), so a
// long command, diff line or tool input is fully reachable by scrolling rather
// than truncated.
func detailLines(body []string, w int) []detailLine {
	var out []detailLine
	for _, l := range body {
		l = strings.ReplaceAll(l, "\t", "    ")
		add := strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++")
		del := strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---")
		r := []rune(l)
		if w <= 0 || len(r) <= w {
			out = append(out, detailLine{string(r), add, del})
			continue
		}
		for len(r) > 0 {
			n := min(w, len(r))
			out = append(out, detailLine{string(r[:n]), add, del})
			r = r[n:]
		}
	}
	return out
}

// renderDetail styles wrapped detail rows (diff tint only; wrapping is done).
func renderDetail(lines []detailLine, st Style) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		switch {
		case l.add:
			out[i] = st.Green(l.text)
		case l.del:
			out[i] = st.Red(l.text)
		default:
			out[i] = l.text
		}
	}
	return out
}

// describeApproval returns a one-line summary and the detail body lines for an
// approval, decoded from its kind-specific detail. Both are sanitized for the
// terminal and the body is split into single lines.
func describeApproval(a api.ApprovalSummary) (summary string, body []string) {
	summary, raw := rawApproval(a)
	if summary == "" {
		summary = a.Kind
	}
	summary = cleanLine(firstLine(summary))
	if len(raw) == 0 {
		return summary, nil
	}
	return summary, strings.Split(SanitizeTerminal(strings.Join(raw, "\n")), "\n")
}

func rawApproval(a api.ApprovalSummary) (summary string, body []string) {
	var d api.ApprovalDetail
	if err := json.Unmarshal(a.Detail, &d); err != nil || d.Kind == "" {
		return a.Kind, []string{string(a.Detail)}
	}
	switch {
	case d.FileEdit != nil:
		for _, t := range d.FileEdit.Targets {
			if summary != "" {
				summary += ", "
			}
			summary += t.URI
			body = append(body, "file: "+t.URI)
			if t.Diff != "" {
				body = append(body, strings.TrimRight(t.Diff, "\n"))
			}
		}
	case d.PaneRun != nil:
		pane := string(d.PaneRun.PaneID)
		summary = "$ " + firstLine(d.PaneRun.Command)
		if pane != "" {
			summary = "[pane " + pane + "] " + summary
		} else {
			pane = "(unspecified)"
		}
		body = []string{"pane: " + pane, "$ " + d.PaneRun.Command, "cwd: " + d.PaneRun.Cwd}
		if len(d.PaneRun.Env) > 0 {
			body = append(body, "env: "+strings.Join(d.PaneRun.Env, " "))
		}
	case d.PaneOpen != nil:
		summary = "open pane " + d.PaneOpen.Cwd
		body = []string{"open a pane", "cwd: " + d.PaneOpen.Cwd}
	case d.CodeAction != nil:
		summary = d.CodeAction.Title
		body = []string{"code action: " + d.CodeAction.Title, "file: " + d.CodeAction.URI}
	case d.FilesystemAccess != nil:
		f := d.FilesystemAccess
		summary = f.Mode + " " + f.ResolvedPath
		body = []string{"mode: " + f.Mode, "requested: " + f.RequestedURI, "resolved: " + f.ResolvedPath}
		if f.Tool != "" {
			body = append(body, "tool: "+f.Tool)
		}
	case d.AgentTool != nil:
		t := d.AgentTool
		summary = t.Title
		body = []string{t.Title}
		if t.ToolKind != "" {
			body[0] += " (" + t.ToolKind + ")"
		}
		if len(t.RawInput) > 0 {
			var buf bytes.Buffer
			if json.Indent(&buf, t.RawInput, "", "  ") == nil {
				body = append(body, buf.String())
			}
		}
	}
	return summary, body
}
