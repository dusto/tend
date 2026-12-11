package tui

import (
	"context"
	"fmt"
	"strings"

	"github.com/dusto/tend/api"
)

// Statusbar is the one-line status panel: workspace, session states, pending
// approval count and connection indicator.
type Statusbar struct {
	linkState
	Workspace string
	Sessions  []api.SessionInfo
	Approvals int
}

// NewStatusbar returns a statusbar scoped to workspace ("" = every workspace).
func NewStatusbar(workspace string) *Statusbar { return &Statusbar{Workspace: workspace} }

// Surface implements Panel.
func (s *Statusbar) Surface() string { return api.SurfaceStatusbar }

// Inline implements Panel.
func (s *Statusbar) Inline() bool { return true }

// Fetch implements Panel.
func (s *Statusbar) Fetch(ctx context.Context, c Caller) error {
	sessions, err := listSessions(ctx, c, s.Workspace)
	if err != nil {
		return fmt.Errorf("session.list: %w", err)
	}
	approvals, err := listApprovals(ctx, c, scopedSessionIDs(s.Workspace, sessions))
	if err != nil {
		return fmt.Errorf("approval.list: %w", err)
	}
	s.Sessions, s.Approvals = sessions, len(approvals)
	return nil
}

// Event implements Panel. Approval changes alter the badge; session state has no
// workspace event, so it is picked up by the runner's periodic refresh.
func (s *Statusbar) Event(ev api.Event) bool { return isApprovalEvent(ev) }

// Key implements Panel: the bar only quits.
func (s *Statusbar) Key(_ context.Context, _ Caller, k Key) bool { return isQuit(k) }

// View implements Panel.
func (s *Statusbar) View(w, _ int, st Style) string {
	ws := cleanLine(s.Workspace)
	if ws == "" {
		ws = "all"
	}
	dot := st.Red("○")
	if s.connected {
		dot = st.Green("●")
	}
	parts := []string{st.Bold("tend") + " " + dot + " " + ws}
	switch {
	case !s.connected && s.err != "":
		parts = append(parts, st.Red(cleanLine(firstLine(s.err))))
	case !s.connected:
		parts = append(parts, st.Dim("offline"))
	default:
		parts = append(parts, sessionSummary(s.Sessions))
		approvals := fmt.Sprintf("%d approvals", s.Approvals)
		if s.Approvals == 1 {
			approvals = "1 approval"
		}
		if s.Approvals > 0 {
			approvals = st.Yellow("! " + approvals)
		} else {
			approvals = st.Dim(approvals)
		}
		parts = append(parts, approvals)
	}
	line := strings.Join(parts, " │ ")
	if w > 0 && visibleLen(line) > w {
		// Over budget: re-render plain and cut, rather than slice through escapes.
		line = fit(strings.Join(plainParts(parts), " │ "), w)
	}
	return line
}

// sessionSummary renders "3 sessions (2 running, 1 idle)".
func sessionSummary(sessions []api.SessionInfo) string {
	if len(sessions) == 0 {
		return "no sessions"
	}
	counts := map[api.SessionStatus]int{}
	for _, s := range sessions {
		counts[s.Status]++
	}
	var states []string
	for _, status := range []api.SessionStatus{
		api.StatusRunning, api.StatusWaitingApproval, api.StatusWaitingClarification, api.StatusIdle, api.StatusError,
	} {
		if n := counts[status]; n > 0 {
			states = append(states, fmt.Sprintf("%d %s", n, cleanLine(strings.ReplaceAll(string(status), "_", " "))))
		}
	}
	noun := "sessions"
	if len(sessions) == 1 {
		noun = "session"
	}
	return fmt.Sprintf("%d %s (%s)", len(sessions), noun, strings.Join(states, ", "))
}

func isQuit(k Key) bool { return k == "q" || k == KeyCtrlC || k == KeyCtrlD }
