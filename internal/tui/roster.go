package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dusto/tend/api"
)

// activity is the latest thing seen happen to a session.
type activity struct {
	text string
	at   time.Time
}

// Roster lists the workspace's live agent sessions, with selection and stop.
type Roster struct {
	linkState
	Workspace string
	Sessions  []api.SessionInfo
	Sel       int
	// ConfirmStop is the session awaiting a second "s" to be stopped.
	ConfirmStop api.SessionID
	Notice      string
	// Now is the clock for activity ages (injectable for tests).
	Now      func() time.Time
	activity map[api.SessionID]activity
	// top is the first visible session row on a short terminal.
	top int
}

// NewRoster returns a roster scoped to workspace ("" = all workspaces).
func NewRoster(workspace string) *Roster {
	return &Roster{Workspace: workspace, Now: time.Now, activity: map[api.SessionID]activity{}}
}

// Surface implements Panel.
func (r *Roster) Surface() string { return api.SurfaceRoster }

// Inline implements Panel.
func (r *Roster) Inline() bool { return false }

// Fetch implements Panel.
func (r *Roster) Fetch(ctx context.Context, c Caller) error {
	sessions, err := listSessions(ctx, c, r.Workspace)
	if err != nil {
		return fmt.Errorf("session.list: %w", err)
	}
	r.Set(sessions)
	return nil
}

// Set replaces the session list, keeping the selection on the same session.
func (r *Roster) Set(sessions []api.SessionInfo) {
	var keep api.SessionID
	if cur, ok := r.Selected(); ok {
		keep = cur.SessionID
	}
	r.Sessions, r.Sel = sessions, 0
	for i, s := range sessions {
		if s.SessionID == keep {
			r.Sel = i
		}
	}
	if _, ok := r.Selected(); !ok || r.ConfirmStop != keep {
		r.ConfirmStop = ""
	}
}

// Event implements Panel: approval traffic is the only session activity the
// workspace stream carries; it also flips a session's status, so re-fetch.
func (r *Roster) Event(ev api.Event) bool {
	switch ev.Type {
	case "approval_requested":
		var p api.ApprovalRequested
		if json.Unmarshal(ev.Payload, &p) == nil {
			r.note(p.SessionID, "approval requested: "+p.Kind, ev)
		}
		return true
	case "approval_resolved":
		var p api.ApprovalResolved
		if json.Unmarshal(ev.Payload, &p) == nil {
			verb := "approved"
			if !p.Approved {
				verb = "denied"
			}
			r.note(p.SessionID, "approval "+verb, ev)
		}
		return true
	}
	return false
}

func (r *Roster) note(id api.SessionID, text string, ev api.Event) {
	at := ev.TS
	if at.IsZero() {
		at = r.Now()
	}
	r.activity[id] = activity{text: text, at: at}
}

// Selected returns the highlighted session.
func (r *Roster) Selected() (api.SessionInfo, bool) {
	if r.Sel < 0 || r.Sel >= len(r.Sessions) {
		return api.SessionInfo{}, false
	}
	return r.Sessions[r.Sel], true
}

// Move shifts the selection by delta, wrapping.
func (r *Roster) Move(delta int) {
	if n := len(r.Sessions); n > 0 {
		r.Sel = ((r.Sel+delta)%n + n) % n
		r.ConfirmStop = ""
	}
}

// Key implements Panel.
func (r *Roster) Key(ctx context.Context, c Caller, k Key) bool {
	if k != "s" && k != "y" {
		r.ConfirmStop = "" // any other key disarms a pending stop
	}
	switch k {
	case "q", KeyCtrlC, KeyCtrlD:
		return true
	case "j", "n", KeyDown:
		r.Move(1)
	case "k", "p", KeyUp:
		r.Move(-1)
	case "r":
		r.refresh(ctx, c)
	case "s", "y":
		r.stop(ctx, c, k)
	}
	return false
}

func (r *Roster) refresh(ctx context.Context, c Caller) {
	if err := r.Fetch(ctx, c); err != nil {
		r.Notice = "refresh failed: " + err.Error()
		return
	}
	r.Notice = "refreshed"
}

// stop ends the selected session after confirmation: "s" arms it, "s" or "y" again
// confirms, anything else cancels.
func (r *Roster) stop(ctx context.Context, c Caller, k Key) {
	cur, ok := r.Selected()
	if !ok {
		return
	}
	if r.ConfirmStop != cur.SessionID {
		if k == "s" {
			r.ConfirmStop = cur.SessionID
			r.Notice = fmt.Sprintf("press s again to stop %s", shortID(string(cur.SessionID)))
		}
		return
	}
	r.ConfirmStop = ""
	if err := c.Call(ctx, "agent.stop", api.AgentStopParams{SessionID: cur.SessionID}, nil); err != nil {
		r.Notice = fmt.Sprintf("stop %s failed: %v", shortID(string(cur.SessionID)), err)
		return
	}
	r.Notice = "stopped " + shortID(string(cur.SessionID))
	if err := r.Fetch(ctx, c); err != nil {
		r.Notice += " (refresh failed: " + err.Error() + ")"
	}
}

// View implements Panel. With h <= 0 it prints every session without chrome.
func (r *Roster) View(w, h int, st Style) string {
	dot := st.Red("○ offline")
	if r.connected {
		dot = st.Green("● connected")
	}
	ws := cleanLine(r.Workspace)
	if ws == "" {
		ws = "all"
	}
	out := []string{st.Bold(fmt.Sprintf("Roster %s (%d)", ws, len(r.Sessions))) + "  " + dot}
	if r.err != "" && !r.connected {
		out = append(out, st.Red(fit(cleanLine(firstLine(r.err)), w)))
	}
	if len(r.Sessions) == 0 {
		out = append(out, st.Dim("  no active sessions"))
	} else {
		out = append(out, st.Dim(fit(fmt.Sprintf("  %-10s %-10s %-20s %-20s %s", "SESSION", "PROVIDER", "STATUS", "TASK", "ACTIVITY"), w)))
	}
	first, last := 0, len(r.Sessions)
	if h > 0 {
		// Reserve the rows already used (title, error, column header) and the two
		// footer rows; scroll a window of sessions that keeps the selection visible.
		room := max(h-len(out)-2, 1)
		if len(r.Sessions) > room {
			r.top = max(0, min(r.top, len(r.Sessions)-room))
			if r.Sel < r.top {
				r.top = r.Sel
			} else if r.Sel >= r.top+room {
				r.top = r.Sel - room + 1
			}
			first, last = r.top, r.top+room
			out[0] += st.Dim(fmt.Sprintf("  [%d-%d/%d]", first+1, last, len(r.Sessions)))
		}
	}
	for i := first; i < last; i++ {
		s := r.Sessions[i]
		line := fmt.Sprintf("%s %-10s %-10s %-20s %-20s %s", marker(i == r.Sel),
			cleanLine(shortID(string(s.SessionID))), fit(cleanLine(string(s.ProviderID)), 10), cleanLine(string(s.Status)), fit(sessionTitle(s), 20), r.activityText(s))
		line = fit(strings.TrimRight(line, " "), w)
		if i == r.Sel {
			line = st.Reverse(line)
		}
		out = append(out, line)
	}
	if h <= 0 {
		return strings.Join(out, "\n")
	}
	for len(out) < h-2 {
		out = append(out, "")
	}
	out = append(out, st.Yellow(fit(cleanLine(r.Notice), w)), st.Dim(fit("[j/n] next [k/p] prev [r]efresh [s]top [q]uit", w)))
	return strings.Join(out, "\n")
}

// sessionTitle is the session's label, else its task, else "-".
func sessionTitle(s api.SessionInfo) string {
	switch {
	case s.Label != "":
		return cleanLine(s.Label)
	case s.Task != nil && s.Task.ID != "":
		return cleanLine(s.Task.ID)
	}
	return "-"
}

func (r *Roster) activityText(s api.SessionInfo) string {
	if s.Pending != nil {
		return "awaiting " + cleanLine(string(s.Pending.Kind))
	}
	if a, ok := r.activity[s.SessionID]; ok {
		return cleanLine(a.text) + " (" + ago(r.Now(), a.at) + " ago)"
	}
	return "-"
}
