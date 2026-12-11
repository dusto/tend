package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/agent"
	"github.com/dusto/tend/internal/client"
	"github.com/dusto/tend/internal/collab"
	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/files"
	"github.com/dusto/tend/internal/handshake"
	"github.com/dusto/tend/internal/lsp"
	"github.com/dusto/tend/internal/memory"
	"github.com/dusto/tend/internal/rpc"
	"github.com/dusto/tend/internal/session"
)

// workerAllowedExact is the explicit allowlist of non-prefixed methods
// reachable over the scoped worker Unix socket (worker.sock). Control-plane and
// privilege-bearing methods (provider.*, approval.*, agent.*, session.*,
// pane.*, workspace.*, events.*, task.*, slash.*, and human/editor-only
// collab.* methods such as collab.resolve_proposal / collab.set_mode) are
// excluded.
var workerAllowedExact = map[string]struct{}{
	handshake.Method:           {},
	client.Method:              {},
	agent.MethodMCPResolve:     {},
	files.MethodRead:           {},
	files.MethodOpen:           {},
	files.MethodPatch:          {},
	files.MethodWrite:          {},
	files.MethodApplyChangeSet: {},
	files.MethodDiff:           {},
	memory.MethodSearch:        {},
	memory.MethodGet:           {},
	memory.MethodWrite:         {},
	memory.MethodSteering:      {},
	memory.MethodContext:       {},
	collab.MethodStatus:        {},
	collab.MethodWriteSection:  {},
	collab.MethodPostComment:   {},
	collab.MethodSetStatus:     {},
}

// workerAllowedPrefixes are method namespaces allowed on the worker socket.
var workerAllowedPrefixes = []string{
	"lsp.",
}

// workerMethodAllowed reports whether method may be invoked on the scoped
// worker socket.
func workerMethodAllowed(method string) bool {
	if _, ok := workerAllowedExact[method]; ok {
		return true
	}
	for _, prefix := range workerAllowedPrefixes {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	return false
}

// workerSession tracks the single live session instance that a worker
// connection has proved ownership of via mcp.resolve. All tool methods on the
// worker socket are rejected until bound and are scoped exclusively to that
// exact session instance (and its workspace), so reusing a SessionID across
// stop/start can never revive an older worker connection.
type workerSession struct {
	mu   sync.RWMutex
	sess *session.Session
}

// tryBind records sess for this worker connection. It is idempotent for the
// exact same session instance and returns false if the connection is already
// bound to a different session instance.
func (ws *workerSession) tryBind(sess *session.Session) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.sess != nil && (ws.sess != sess || ws.sess.InstanceID != sess.InstanceID) {
		return false
	}
	ws.sess = sess
	return true
}

func (ws *workerSession) bound() (*session.Session, bool) {
	ws.mu.RLock()
	sess := ws.sess
	ws.mu.RUnlock()
	return sess, sess != nil
}

// workerHandler wraps the worker dispatch.Mux with both the method allowlist
// and per-connection session/workspace authorization checks.
type workerHandler struct {
	inner    rpc.Handler
	bound    *workerSession
	sessions *session.Registry
	files    *files.Service
}

func (h workerHandler) Handle(ctx context.Context, req *rpc.Request) (any, error) {
	if !workerMethodAllowed(req.Method) {
		return nil, &rpc.Error{
			Code:    rpc.CodeMethodNotFound,
			Message: "method not allowed on worker socket: " + req.Method,
		}
	}
	// Handshake, observer registration, and token resolution are allowed before
	// the connection has bound a session.
	switch req.Method {
	case handshake.Method, client.Method, agent.MethodMCPResolve:
		return h.inner.Handle(ctx, req)
	}
	if err := h.authorize(req.Method, req.Params); err != nil {
		return nil, err
	}
	return h.inner.Handle(ctx, req)
}

// authorize verifies the worker connection is bound to a live session instance
// via mcp.resolve and that req targets only that session instance (or its
// workspace for memory.*).
func (h workerHandler) authorize(method string, raw json.RawMessage) error {
	boundSess, ok := h.bound.bound()
	if !ok {
		return &rpc.Error{
			Code:    rpc.CodeInvalidRequest,
			Message: "worker socket: unauthorized: connection must bind a session via mcp.resolve",
		}
	}
	live, exists := h.sessions.Get(boundSess.ID)
	if !exists || live != boundSess || live.InstanceID != boundSess.InstanceID {
		return &rpc.Error{
			Code:    rpc.CodeInvalidRequest,
			Message: "worker socket: unauthorized: bound session is no longer active",
		}
	}
	sid := boundSess.ID
	wid := boundSess.WorkspaceID

	switch {
	case method == files.MethodDiff:
		var p struct {
			ChangeSetID api.ChangeSetID `json:"change_set_id"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return &rpc.Error{Code: rpc.CodeInvalidParams, Message: "invalid params: " + err.Error()}
			}
		}
		if p.ChangeSetID == "" {
			return &rpc.Error{Code: rpc.CodeInvalidParams, Message: "worker socket: change_set_id is required"}
		}
		if ownerID, ownerInst, exists := h.files.ChangeSetSession(p.ChangeSetID); exists && (ownerID != sid || ownerInst != boundSess.InstanceID) {
			return &rpc.Error{
				Code:    rpc.CodeInvalidRequest,
				Message: "worker socket: unauthorized: change_set_id does not belong to bound session",
			}
		}
		return nil

	case strings.HasPrefix(method, "memory."):
		var p struct {
			WorkspaceID api.WorkspaceID `json:"workspace_id"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return &rpc.Error{Code: rpc.CodeInvalidParams, Message: "invalid params: " + err.Error()}
			}
		}
		if p.WorkspaceID == "" || p.WorkspaceID != wid {
			return &rpc.Error{
				Code:    rpc.CodeInvalidRequest,
				Message: "worker socket: unauthorized: workspace_id does not match bound session workspace",
			}
		}
		return nil

	case strings.HasPrefix(method, "file."), strings.HasPrefix(method, "lsp."), strings.HasPrefix(method, "collab."):
		var p struct {
			SessionID api.SessionID `json:"session_id"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return &rpc.Error{Code: rpc.CodeInvalidParams, Message: "invalid params: " + err.Error()}
			}
		}
		if p.SessionID == "" || p.SessionID != sid {
			return &rpc.Error{
				Code:    rpc.CodeInvalidRequest,
				Message: "worker socket: unauthorized: session_id does not match bound session",
			}
		}
		return nil

	default:
		return &rpc.Error{
			Code:    rpc.CodeInvalidRequest,
			Message: "worker socket: unauthorized: unscoped method " + method,
		}
	}
}

// newWorkerMux builds the restricted JSON-RPC handler for one connection on the
// scoped worker socket (worker.sock). It exposes only agent/MCP-facing methods,
// enforces observer-only non-prompt-capable client registration without writing
// to the daemon's main client registry, and binds every tool call on the
// connection to the session authorized by mcp.resolve.
func (s *Server) newWorkerMux() (rpc.Handler, error) {
	mux := dispatch.NewMux(api.PluginToDaemon)
	bound := &workerSession{}
	if err := handshake.Register(mux, s.epoch); err != nil {
		return nil, err
	}
	if err := registerWorkerClient(mux); err != nil {
		return nil, err
	}
	if err := dispatch.Handle(mux, agent.MethodMCPResolve, func(ctx context.Context, p api.MCPResolveParams) (api.MCPResolveResult, error) {
		res, err := s.agent.ResolveBridge(ctx, p)
		if err != nil {
			return api.MCPResolveResult{}, err
		}
		sess, live := s.sessions.Get(res.SessionID)
		if !live {
			return api.MCPResolveResult{}, &rpc.Error{
				Code:    rpc.CodeInvalidParams,
				Message: "session for bridge token has ended",
			}
		}
		if !bound.tryBind(sess) {
			return api.MCPResolveResult{}, &rpc.Error{
				Code:    rpc.CodeInvalidRequest,
				Message: "worker socket: unauthorized: connection already bound to another session",
			}
		}
		return res, nil
	}); err != nil {
		return nil, err
	}
	if err := files.Register(mux, s.files); err != nil {
		return nil, err
	}
	if err := memory.Register(mux, s.memory); err != nil {
		return nil, err
	}
	if err := lsp.Register(mux, s.lsp); err != nil {
		return nil, err
	}
	if err := collab.RegisterWorker(mux, s.collab); err != nil {
		return nil, err
	}
	if s.validator != nil {
		mux.UseValidator(s.validator)
	}
	return workerHandler{
		inner:    mux,
		bound:    bound,
		sessions: s.sessions,
		files:    s.files,
	}, nil
}

// registerWorkerClient installs a restricted client.register handler on the
// worker socket: callers must register as a non-prompt-capable observer. It
// deliberately does not mutate the daemon's main client.Registry so a sandboxed
// process can never claim editor bindings, satisfy HasPromptCapable, or
// overwrite an editor client's live registration by guessing its ClientID.
func registerWorkerClient(m *dispatch.Mux) error {
	return dispatch.Handle(m, client.Method, func(_ context.Context, p api.ClientRegisterParams) (api.ClientRegisterResult, error) {
		if p.ClientID == "" {
			return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "client: client_id is required"}
		}
		if !p.Role.Valid() {
			return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "client: invalid role " + string(p.Role)}
		}
		if p.Role != api.RoleObserver {
			return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "worker socket: only observer role is permitted"}
		}
		if p.PromptCapable {
			return api.ClientRegisterResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "worker socket: prompt_capable clients are not permitted"}
		}
		return api.ClientRegisterResult{ClientID: p.ClientID}, nil
	})
}
