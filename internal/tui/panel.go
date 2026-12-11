package tui

import (
	"context"

	"github.com/dusto/tend/api"
)

// Panel is a snapshot-driven shell (statusbar, approvals, roster). The runner
// calls it from a single goroutine, so implementations need no locking. State
// changes in Fetch/Event/Key; View is a pure function of that state.
type Panel interface {
	// Surface is the UI surface this panel registers with the daemon.
	Surface() string
	// Inline reports a one-line panel redrawn in place, as opposed to a
	// full-screen one.
	Inline() bool
	// Fetch refreshes the panel's snapshot from the daemon.
	Fetch(ctx context.Context, c Caller) error
	// Event applies a workspace event and reports whether the snapshot should be
	// re-fetched.
	Event(ev api.Event) (refetch bool)
	// SetConnected and SetError record the link state for display.
	SetConnected(bool)
	SetError(error)
	// Key handles a key press, reporting whether the shell should quit.
	Key(ctx context.Context, c Caller, k Key) (quit bool)
	// View renders the panel for a w x h screen; w or h <= 0 means unbounded.
	View(w, h int, st Style) string
}

// linkState is the connection indicator shared by every panel.
type linkState struct {
	connected bool
	err       string
}

func (l *linkState) SetConnected(up bool) {
	l.connected = up
	if up {
		l.err = ""
	}
}

func (l *linkState) SetError(err error) {
	if err == nil {
		l.err = ""
		return
	}
	l.err = err.Error()
}

// sessionIDs indexes sessions by id.
func sessionIDs(sessions []api.SessionInfo) map[api.SessionID]bool {
	ids := make(map[api.SessionID]bool, len(sessions))
	for _, s := range sessions {
		ids[s.SessionID] = true
	}
	return ids
}

// listSessions fetches the live (not ended) sessions, scoped to workspace when set.
func listSessions(ctx context.Context, c Caller, workspace string) ([]api.SessionInfo, error) {
	var res api.SessionListResult
	if err := c.Call(ctx, "session.list", api.SessionListParams{WorkspaceID: api.WorkspaceID(workspace)}, &res); err != nil {
		return nil, err
	}
	live := res.Sessions[:0:0]
	for _, s := range res.Sessions {
		if s.Status != api.StatusEnded {
			live = append(live, s)
		}
	}
	return live, nil
}

// listApprovals fetches pending approvals. When sessions is non-nil the result
// is limited to those sessions (approval.list has no workspace filter).
func listApprovals(ctx context.Context, c Caller, sessions map[api.SessionID]bool) ([]api.ApprovalSummary, error) {
	var res api.ApprovalListResult
	if err := c.Call(ctx, "approval.list", api.ApprovalListParams{}, &res); err != nil {
		return nil, err
	}
	if sessions == nil {
		return res.Approvals, nil
	}
	var out []api.ApprovalSummary
	for _, a := range res.Approvals {
		if sessions[a.SessionID] {
			out = append(out, a)
		}
	}
	return out, nil
}

// scopedSessionIDs returns the session filter for approval lists: the workspace's
// sessions when a workspace is set, nil (no filter) otherwise.
func scopedSessionIDs(workspace string, sessions []api.SessionInfo) map[api.SessionID]bool {
	if workspace == "" {
		return nil
	}
	return sessionIDs(sessions)
}

// isApprovalEvent reports whether ev changes the pending-approval set.
func isApprovalEvent(ev api.Event) bool {
	return ev.Type == "approval_requested" || ev.Type == "approval_resolved"
}
