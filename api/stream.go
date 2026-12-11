package api

import "strings"

// Stream-id prefixes for the logical stream taxonomy.
const (
	streamSession   = "session:"
	streamPane      = "pane:"
	streamWorkspace = "workspace:"
	streamWorktree  = "worktree:"
	streamDoc       = "doc:"
)

// SessionStream is the stream id for a session's events.
func SessionStream(id SessionID) StreamID { return StreamID(streamSession + string(id)) }

// PaneStream is the stream id for a pane's events.
func PaneStream(id PaneID) StreamID { return StreamID(streamPane + string(id)) }

// WorkspaceStream is the stream id for a repo-wide workspace stream. It is shared
// by all worktrees of the repo (task list changes, provider start/stop).
func WorkspaceStream(id WorkspaceID) StreamID { return StreamID(streamWorkspace + string(id)) }

// WorktreeStream is the stream id for worktree-local events. The worktree id is a
// stable short hash of the worktree root, so it is unambiguous within a workspace
// and stable across restarts.
func WorktreeStream(ws WorkspaceID, wt WorktreeID) StreamID {
	return StreamID(streamWorktree + string(ws) + ":" + string(wt))
}

// DocStream is the stream id for a collaborative document's events (agent
// status, staged proposals, applied sections, comments). docHash is a stable
// short hash of the document's canonical path, so the id is unambiguous within a
// workspace and stable across restarts; a peer client (e.g. a live preview)
// subscribes to it to follow one document.
func DocStream(ws WorkspaceID, docHash string) StreamID {
	return StreamID(streamDoc + string(ws) + ":" + docHash)
}

// Scope returns the event scope a stream id belongs to, and false if the id does
// not match a known stream form.
func (s StreamID) Scope() (EventScope, bool) {
	switch {
	case strings.HasPrefix(string(s), streamSession):
		return ScopeSession, true
	case strings.HasPrefix(string(s), streamPane):
		return ScopePane, true
	case strings.HasPrefix(string(s), streamWorktree):
		return ScopeWorktree, true
	case strings.HasPrefix(string(s), streamWorkspace):
		return ScopeWorkspace, true
	case strings.HasPrefix(string(s), streamDoc):
		return ScopeDoc, true
	}
	return "", false
}
