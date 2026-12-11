package api

// ClientRole distinguishes a client that can serve editor-local operations (an
// editor) from one that can only observe. Editor-local operations are buffer
// reads/writes, selection, and editor-fresh LSP; only an editor can serve them,
// so a session's editor binding must name an editor client.
type ClientRole string

// ClientRole values.
const (
	// RoleEditor: the client can serve editor-local operations.
	RoleEditor ClientRole = "editor"
	// RoleObserver: the client observes only (e.g. the CLI or a read-only UI).
	RoleObserver ClientRole = "observer"
)

// Valid reports whether r is a known role.
func (r ClientRole) Valid() bool {
	return r == RoleEditor || r == RoleObserver
}

// ClientRegisterParams registers a connection's stable identity and declared
// capabilities. A client sends it once after the handshake, before issuing other
// calls that depend on identity (editor binding, prompt responses).
type ClientRegisterParams struct {
	// ClientID is a stable id the client chooses; a reconnecting client reuses it
	// to keep its identity.
	ClientID ClientID `json:"client_id"`
	// Role is whether the client can serve editor-local operations.
	Role ClientRole `json:"role"`
	// PromptCapable declares the client may respond to approval/clarification
	// prompts. Only prompt-capable clients can resolve a prompt; observers may see
	// it but not answer.
	PromptCapable bool `json:"prompt_capable"`
	// Surfaces names the UI surfaces this client actively owns (e.g. "approvals",
	// "statusbar"; see the Surface* constants), so other clients can avoid
	// presenting a duplicate. Names are trimmed and de-duplicated; each must be
	// non-empty lowercase [a-z0-9_-] starting with a letter. Optional: omitting it
	// registers a client that owns no surface. Without workspace_id the
	// surfaces are global: active in every workspace.
	Surfaces []string `json:"surfaces,omitempty"`
	// WorkspaceID scopes the client's surfaces: they are visible to (and
	// announced on the event stream of) this workspace only. Optional: when
	// empty, declared surfaces are global (active in all workspaces). When set,
	// the result reports the workspace's active surfaces.
	WorkspaceID WorkspaceID `json:"workspace_id,omitempty"`
}

// Well-known UI surface names a client may register. The set is open: any
// well-formed name is accepted, so a new surface needs no daemon change.
const (
	SurfaceEditor    = "editor"
	SurfaceChat      = "chat"
	SurfaceApprovals = "approvals"
	SurfaceStatusbar = "statusbar"
	SurfaceRoster    = "roster"
)

// ClientRegisterResult confirms the registered identity.
type ClientRegisterResult struct {
	ClientID ClientID `json:"client_id"`
	// ActiveSurfaces maps each surface owned by a live client in the registered
	// workspace to the sorted ids of its owners. It is a snapshot at registration
	// (including this client); later changes arrive as client_surfaces_updated on
	// the workspace stream. Omitted when no workspace_id was given or nothing is
	// active.
	ActiveSurfaces map[string][]string `json:"active_surfaces,omitempty"`
	// ActiveSurfacesSeq is the workspace stream's tail seq at the moment
	// ActiveSurfaces was captured (atomically with it). Subscribe to the
	// workspace stream from this seq to receive only client_surfaces_updated
	// events newer than the snapshot; replaying earlier ones could resurrect
	// ownership that has since ended. Omitted when no workspace_id was given or
	// the stream is empty.
	ActiveSurfacesSeq uint64 `json:"active_surfaces_seq,omitempty"`
}
