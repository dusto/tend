// Package client tracks connected-client identity and capabilities. Each
// connection registers a stable client id and declares whether it can serve
// editor-local operations (an editor) versus observe only, and whether it may
// respond to prompts. A daemon-wide Registry holds the currently connected
// clients so the daemon can route editor-local work to an editor, broadcast
// prompts, and capability-gate prompt responses; a per-connection Conn remembers
// the connection's own identity for caller checks.
package client

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/rpc"
)

// Method is the client-registration method name.
const Method = "client.register"

// Capabilities is what a connected client declared at registration.
type Capabilities struct {
	Role          api.ClientRole
	PromptCapable bool
	// Surfaces are the normalized UI surfaces the client owns (see
	// NormalizeSurfaces). They are scoped to WorkspaceID, or global (active in
	// every workspace) when WorkspaceID is empty.
	Surfaces    []string
	WorkspaceID api.WorkspaceID
}

// NormalizeSurfaces trims, validates and de-duplicates surface names, returning
// them sorted. A name must be non-empty lowercase [a-z0-9_-] starting with a
// letter. It returns nil for an empty list.
func NormalizeSurfaces(in []string) ([]string, error) {
	var out []string
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if !validSurface(name) {
			return nil, fmt.Errorf("invalid surface name %q", raw)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func validSurface(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// Emitter publishes events; *events.Store satisfies it.
type Emitter interface {
	Publish(api.Event) (api.Event, error)
}

// RegistryOption configures a Registry.
type RegistryOption func(*Registry)

// WithEmitter makes the registry publish client_surfaces_updated on a
// workspace's stream whenever that workspace's active surfaces change.
func WithEmitter(e Emitter) RegistryOption {
	return func(r *Registry) { r.emit = e }
}

// WithWorkspaces supplies the workspaces known to the daemon, so a change in a
// global client's surfaces (one registered without a workspace id) is announced
// on each of their streams. Workspaces referenced by a registered client are
// always known in addition to those the callback returns.
func WithWorkspaces(f func() []api.WorkspaceID) RegistryOption {
	return func(r *Registry) { r.workspaces = f }
}

// tailer is optionally implemented by an Emitter that can report a stream's
// current tail seq (*events.Store does).
type tailer interface {
	HighWater(api.StreamID) uint64
}

// Client is a connected client's identity and capabilities.
type Client struct {
	ID   api.ClientID
	Caps Capabilities
	// Caller reaches the client's connection for reverse-direction calls (e.g.
	// editor-local methods routed to a bound editor). It is nil when the identity
	// was registered without a connection (such as in unit tests).
	Caller rpc.Caller
}

// IsEditor reports whether the client can serve editor-local operations.
func (c *Client) IsEditor() bool { return c.Caps.Role == api.RoleEditor }

// CanRespondToPrompts reports whether the client may resolve approval and
// clarification prompts.
func (c *Client) CanRespondToPrompts() bool { return c.Caps.PromptCapable }

// ClientID returns the client's id (approvals use it to attribute a decision).
func (c *Client) ClientID() api.ClientID { return c.ID }

// Registry holds the currently connected clients, keyed by client id. It is safe
// for concurrent use.
type Registry struct {
	emit       Emitter
	workspaces func() []api.WorkspaceID
	// pubMu serializes each mutation with the publish of its resulting surface
	// snapshot, so the last event on a stream always reflects the latest state.
	// It is always taken before mu.
	pubMu   sync.Mutex
	mu      sync.Mutex
	clients map[api.ClientID]*Client
	// known are workspaces any client has registered into; global surface
	// changes are announced on these in addition to workspaces().
	known map[api.WorkspaceID]struct{}
}

// NewRegistry returns an empty Registry.
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{clients: make(map[api.ClientID]*Client), known: make(map[api.WorkspaceID]struct{})}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Register records id with caps and a reverse caller, replacing any previous
// entry for that id (a reconnecting client re-registers its identity), and
// returns the stored Client. caller may be nil when no connection backs the
// identity.
func (r *Registry) Register(id api.ClientID, caps Capabilities, caller rpc.Caller) *Client {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	c := &Client{ID: id, Caps: caps, Caller: caller}
	r.mu.Lock()
	if c.Caps.WorkspaceID != "" {
		r.known[c.Caps.WorkspaceID] = struct{}{}
	}
	prev := r.clients[id]
	before := r.snapshotsLocked(c, prev)
	r.clients[id] = c
	changed := r.changedLocked(before)
	r.mu.Unlock()
	r.publish(changed)
	return c
}

// Remove drops the client with id.
func (r *Registry) Remove(id api.ClientID) {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	r.mu.Lock()
	c := r.clients[id]
	before := r.snapshotsLocked(c)
	delete(r.clients, id)
	changed := r.changedLocked(before)
	r.mu.Unlock()
	r.publish(changed)
}

// RemoveIf drops the client with id only if the current entry is c, and reports
// whether it removed it. This makes removal ownership-aware: a stale connection
// closing after a reconnect already replaced the entry will not delete the live
// replacement (and learns it was not the owner).
func (r *Registry) RemoveIf(id api.ClientID, c *Client) bool {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	r.mu.Lock()
	if r.clients[id] != c {
		r.mu.Unlock()
		return false
	}
	before := r.snapshotsLocked(c)
	delete(r.clients, id)
	changed := r.changedLocked(before)
	r.mu.Unlock()
	r.publish(changed)
	return true
}

// ActiveSurfaces maps each surface owned by a connected client in workspace ws
// (its own and global ones) to the sorted ids of its owners. It returns an
// empty (non-nil) map when none.
func (r *Registry) ActiveSurfaces(ws api.WorkspaceID) map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeLocked(ws)
}

// SnapshotSurfaces returns ActiveSurfaces(ws) together with the tail seq of ws's
// event stream, captured atomically with respect to surface mutations: every
// client_surfaces_updated at or below seq is reflected in the snapshot and any
// later one arrives after it, so a client may replay the stream after seq
// without resurrecting stale ownership. seq is 0 when ws is empty or the
// emitter cannot report a tail.
func (r *Registry) SnapshotSurfaces(ws api.WorkspaceID) (map[string][]string, uint64) {
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	r.mu.Lock()
	active := r.activeLocked(ws)
	r.mu.Unlock()
	var seq uint64
	if t, ok := r.emit.(tailer); ok && ws != "" {
		seq = t.HighWater(api.WorkspaceStream(ws))
	}
	return active, seq
}

func (r *Registry) activeLocked(ws api.WorkspaceID) map[string][]string {
	out := make(map[string][]string)
	if ws == "" {
		return out
	}
	for id, c := range r.clients {
		if c.Caps.WorkspaceID != "" && c.Caps.WorkspaceID != ws {
			continue
		}
		for _, name := range c.Caps.Surfaces {
			out[name] = append(out[name], string(id))
		}
	}
	for _, ids := range out {
		slices.Sort(ids)
	}
	return out
}

// affectedLocked returns the workspaces whose active surfaces the clients can
// change: a scoped client's own workspace, or every known workspace for a global
// client.
func (r *Registry) affectedLocked(cs ...*Client) []api.WorkspaceID {
	set := make(map[api.WorkspaceID]struct{})
	for _, c := range cs {
		if c == nil {
			continue
		}
		if c.Caps.WorkspaceID != "" {
			set[c.Caps.WorkspaceID] = struct{}{}
			continue
		}
		if len(c.Caps.Surfaces) == 0 {
			continue
		}
		for ws := range r.known {
			set[ws] = struct{}{}
		}
		if r.workspaces != nil {
			for _, ws := range r.workspaces() {
				if ws != "" {
					set[ws] = struct{}{}
				}
			}
		}
	}
	return slices.Collect(maps.Keys(set))
}

// snapshotsLocked captures the active surfaces of every workspace touched by the
// given (possibly nil) clients, for comparison after a mutation.
func (r *Registry) snapshotsLocked(cs ...*Client) map[api.WorkspaceID]map[string][]string {
	snaps := make(map[api.WorkspaceID]map[string][]string)
	for _, ws := range r.affectedLocked(cs...) {
		snaps[ws] = r.activeLocked(ws)
	}
	return snaps
}

// changedLocked returns the current snapshot of each workspace in before whose
// active surfaces differ from it.
func (r *Registry) changedLocked(before map[api.WorkspaceID]map[string][]string) map[api.WorkspaceID]map[string][]string {
	changed := make(map[api.WorkspaceID]map[string][]string)
	for ws, old := range before {
		if now := r.activeLocked(ws); !maps.EqualFunc(old, now, slices.Equal) {
			changed[ws] = now
		}
	}
	return changed
}

// publish announces each changed workspace snapshot. Publishing is best-effort:
// a failed append must not fail registration or teardown.
func (r *Registry) publish(changed map[api.WorkspaceID]map[string][]string) {
	if r.emit == nil {
		return
	}
	for ws, snap := range changed {
		payload, _ := json.Marshal(api.ClientSurfacesUpdatedPayload{Surfaces: snap})
		_, _ = r.emit.Publish(api.Event{
			StreamID: api.WorkspaceStream(ws),
			Scope:    api.ScopeWorkspace,
			Type:     api.EventTypeClientSurfacesUpdated,
			Payload:  payload,
		})
	}
}

// Get returns the client with id, if present.
func (r *Registry) Get(id api.ClientID) (*Client, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.clients[id]
	return c, ok
}

// List returns the connected clients in unspecified order.
func (r *Registry) List() []*Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Client, 0, len(r.clients))
	for _, c := range r.clients {
		out = append(out, c)
	}
	return out
}

// HasPromptCapable reports whether any connected client can respond to prompts
// (approvals/clarifications). A consent-gated action with no prompt-capable
// client to answer would block indefinitely, so callers use this to hard-deny
// instead of raising an unanswerable prompt.
func (r *Registry) HasPromptCapable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clients {
		if c.CanRespondToPrompts() {
			return true
		}
	}
	return false
}

// Conn is the per-connection client-identity handler: it serves client.register
// for one connection, recording the registered identity in the shared registry
// and remembering it so other handlers on the connection can check the caller's
// capabilities. Close drops the identity from the registry when the connection
// ends.
type Conn struct {
	registry *Registry

	mu   sync.Mutex
	self *Client
}

// NewConn returns a per-connection handler backed by the shared registry.
func NewConn(registry *Registry) *Conn {
	return &Conn{registry: registry}
}

// Register installs client.register on m.
func (c *Conn) Register(m *dispatch.Mux) error {
	return dispatch.Handle(m, Method, c.register)
}

func (c *Conn) register(ctx context.Context, p api.ClientRegisterParams) (api.ClientRegisterResult, error) {
	if p.ClientID == "" {
		return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "client: client_id is required"}
	}
	if !p.Role.Valid() {
		return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "client: invalid role " + string(p.Role)}
	}
	surfaces, err := NormalizeSurfaces(p.Surfaces)
	if err != nil {
		return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "client: " + err.Error()}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.self
	// Capture the connection serving this request as the client's reverse caller,
	// so editor-local methods can later be routed back to it.
	cl := c.registry.Register(p.ClientID, Capabilities{
		Role:          p.Role,
		PromptCapable: p.PromptCapable,
		Surfaces:      surfaces,
		WorkspaceID:   p.WorkspaceID,
	}, rpc.ConnFromContext(ctx))
	c.self = cl
	// If this connection previously registered a different id, release it so the
	// old identity does not linger in the registry.
	if prev != nil && prev.ID != cl.ID {
		c.registry.RemoveIf(prev.ID, prev)
	}
	res := api.ClientRegisterResult{ClientID: cl.ID}
	active, seq := c.registry.SnapshotSurfaces(p.WorkspaceID)
	if len(active) > 0 {
		res.ActiveSurfaces = active
	}
	res.ActiveSurfacesSeq = seq
	return res, nil
}

// Self returns the identity registered on this connection, if any.
func (c *Conn) Self() (*Client, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self, c.self != nil
}

// Close removes this connection's registered identity from the shared registry,
// but only if the registry still holds the exact entry this connection
// registered: a stale connection closing after the same id reconnected on
// another connection must not delete the live replacement. It reports whether it
// removed the entry (i.e. this connection was the live owner), so callers can
// gate owner-only teardown such as releasing editor bindings. It is the
// connection-teardown hook and is safe to call when nothing was registered.
func (c *Conn) Close() bool {
	c.mu.Lock()
	self := c.self
	c.self = nil
	c.mu.Unlock()
	if self == nil {
		return false
	}
	return c.registry.RemoveIf(self.ID, self)
}
