// Package daemon assembles the tend daemon's serving loop: it accepts
// connections on a listener and serves each as a bidirectional JSON-RPC peer.
// Each connection gets its own plugin->daemon dispatch.Mux with the connect
// handshake and workspace methods registered, so per-connection state (such as
// the active workspace) is isolated between clients.
package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/acp"
	"github.com/dusto/tend/internal/agent"
	"github.com/dusto/tend/internal/approvals"
	"github.com/dusto/tend/internal/client"
	"github.com/dusto/tend/internal/collab"
	"github.com/dusto/tend/internal/compaction"
	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/editor"
	"github.com/dusto/tend/internal/events"
	"github.com/dusto/tend/internal/files"
	"github.com/dusto/tend/internal/handshake"
	"github.com/dusto/tend/internal/lsp"
	"github.com/dusto/tend/internal/memory"
	"github.com/dusto/tend/internal/provider"
	"github.com/dusto/tend/internal/pty"
	"github.com/dusto/tend/internal/resource"
	"github.com/dusto/tend/internal/resume"
	"github.com/dusto/tend/internal/rpc"
	"github.com/dusto/tend/internal/session"
	"github.com/dusto/tend/internal/sessions"
	"github.com/dusto/tend/internal/slash"
	"github.com/dusto/tend/internal/summarize"
	"github.com/dusto/tend/internal/tasks"
	"github.com/dusto/tend/internal/workspace"
)

// maxProcsPerProvider bounds the provider processes the pool keeps per
// {workspace, provider}. Many task-scoped sessions may share one process, so a
// small cap is enough.
const maxProcsPerProvider = 8

// resourceSampleInterval is how often the daemon samples each session's
// agent-process CPU/RSS. It is a coarse, off-hot-path cadence: the estimate is
// approximate and a client reads the latest sample, never triggers one.
const resourceSampleInterval = 3 * time.Second

// Server accepts connections on a listener and serves each over JSON-RPC. It is
// safe for concurrent use; Shutdown is idempotent.
type Server struct {
	ln         net.Listener
	workerLn   net.Listener
	workerPath string
	epoch      string
	validator  *dispatch.Validator
	store      *events.Store
	log        *events.Log

	// Agent stack: shared across connections because sessions are workspace-bound
	// and outlive any single client.
	sessions *session.Registry
	pool     *acp.Pool
	acpMgr   *acp.Manager
	agent    *agent.Service
	provider *provider.Service
	slash    *slash.Service
	// resources periodically samples per-session agent CPU/RSS onto session state.
	resources *resource.Monitor
	// clients tracks connected-client identity/capabilities daemon-wide.
	clients *client.Registry
	// binder owns editor-binding decisions across sessions; gate is the shared
	// approval gate; files serves repo-file tools (editor-aware reads and gated
	// mutations) over the editor reverse-RPC and the gate.
	binder *editor.Binder
	gate   *approvals.Gate
	files  *files.Service
	lsp    *lsp.Service
	// collab coordinates live multi-agent document editing (collab.*): section
	// leases, staged proposals, and the doc:* event streams.
	collab  *collab.Service
	sessSvc *sessions.Service
	tasks   *tasks.Service
	memory  *memory.Service
	resume  *resume.Service
	panes   *pty.Service
	ptyMgr  *pty.Manager

	mu     sync.Mutex
	conns  map[*rpc.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

// Option configures a Server at construction. The zero configuration uses the
// default ACP providers and the in-memory fake task provider; tests inject a
// fake ACP config and/or task factory.
type Option func(*options)

type options struct {
	acp                *acp.Config
	runner             acp.Runner
	workerLn           net.Listener
	workerPath         string
	taskFactory        tasks.Factory
	memoryFactory      memory.Factory
	retention          uint64
	extraReadableRoots []string
}

// WithACPConfig sets the ACP provider config the daemon spawns from (default:
// acp.DefaultConfig).
func WithACPConfig(c *acp.Config) Option { return func(o *options) { o.acp = c } }

// WithRunner sets the Runner used by the ACP process pool to spawn provider
// processes (default: acp.NewMultiRunner, which routes SandboxNone to
// acp.LocalRunner).
func WithRunner(r acp.Runner) Option { return func(o *options) { o.runner = r } }

// WithWorkerListener installs an additional listener for the scoped worker Unix
// socket (worker.sock). Connections accepted on ln are served through a
// restricted worker Mux exposing only agent/MCP-facing methods, and spawned MCP
// bridges are pointed at path (defaulting to ln.Addr().String() when empty).
func WithWorkerListener(ln net.Listener, path string) Option {
	return func(o *options) {
		o.workerLn = ln
		o.workerPath = path
	}
}

// WithTaskFactory sets the per-workspace task provider factory (default: an
// in-memory fake provider).
func WithTaskFactory(f tasks.Factory) Option { return func(o *options) { o.taskFactory = f } }

// WithMemoryFactory sets the per-workspace memory provider factory (default:
// memory.InRepoFactory, each workspace's own .tend/memory directory).
func WithMemoryFactory(f memory.Factory) Option {
	return func(o *options) { o.memoryFactory = f }
}

// WithEventRetention sets how many most-recent raw event records each stream
// keeps uncompacted (default: events.DefaultRetention).
func WithEventRetention(n uint64) Option { return func(o *options) { o.retention = n } }

// WithExtraReadableRoots sets directories outside the worktree that reads
// resolve as in-scope without prompting (e.g. the module cache). Conservative
// by default (empty); broad roots are opt-in. Writes ignore these.
func WithExtraReadableRoots(roots []string) Option {
	return func(o *options) { o.extraReadableRoots = roots }
}

// New builds a Server over ln with a fresh per-process epoch and the params
// validator available for the build. It opens the durable event log at logPath
// and validates handler registration up front so a registration bug fails at
// startup rather than per connection.
func New(ln net.Listener, logPath string, opts ...Option) (*Server, error) {
	o := options{
		acp:           acp.DefaultConfig(),
		taskFactory:   func(ws api.WorkspaceID) tasks.Provider { return tasks.NewFake(ws) },
		memoryFactory: memory.InRepoFactory,
		retention:     events.DefaultRetention,
	}
	for _, opt := range opts {
		opt(&o)
	}
	if o.workerLn != nil && o.workerPath == "" {
		o.workerPath = o.workerLn.Addr().String()
	}
	// Reverse tool calls from remote runners are served by a fresh scoped worker
	// handler per runner-side bridge connection. The server does not exist yet
	// when the runner is built; the factory only runs once a session is live.
	var self *Server
	remoteTools := func() (rpc.Handler, func(), error) {
		h, err := self.newWorkerMux()
		return h, func() {}, err
	}
	if o.runner == nil {
		mr, err := defaultRunner(o.acp, o.workerPath, ln.Addr().String(), remoteTools)
		if err != nil {
			return nil, err
		}
		o.runner = mr
	}

	log, err := events.OpenLog(logPath)
	if err != nil {
		return nil, err
	}
	store := events.NewStore(log)
	s := &Server{
		ln:         ln,
		workerLn:   o.workerLn,
		workerPath: o.workerPath,
		epoch:      rpc.NewEpoch(),
		validator:  newValidator(),
		store:      store,
		log:        log,
		sessions:   session.NewRegistry(),
		clients:    client.NewRegistry(client.WithEmitter(store), client.WithWorkspaces(store.WorkspaceIDs)),
		conns:      make(map[*rpc.Conn]struct{}),
	}
	self = s
	s.store.SetRetention(o.retention)
	s.binder = editor.NewBinder(s.sessions, s.clients)
	s.gate = approvals.NewGate(s.store, approvals.Options{})
	editors := editor.NewService(s.binder, s.clients)
	s.files = files.NewService(s.sessions, editors, s.gate, files.Options{
		ExtraReadableRoots: o.extraReadableRoots,
		PromptCapable:      s.clients.HasPromptCapable,
		Emitter:            s.store,
	})
	s.lsp = lsp.NewService(s.sessions, editors, s.gate, lsp.Options{
		ExtraReadableRoots: o.extraReadableRoots,
		PromptCapable:      s.clients.HasPromptCapable,
	})
	// Collaborative documents: section writes land in the live buffer through the
	// bound editor (editor.patch_buffer), staged as proposals or approval-gated per
	// the document's apply mode, with changes published on each doc stream. A
	// gated write's approval is bound to the writing session's turn (resolved
	// lazily, like the permission router below: the agent service is built later)
	// so agent.cancel/stop evicts it, and its snapshot is registered for file.diff.
	s.collab = collab.NewService(s.sessions, editors, s.gate, s.store, collab.Options{
		TurnContexts: acp.TurnContextFunc(func(id api.SessionID) (context.Context, bool) {
			if s.agent == nil {
				return nil, false
			}
			return s.agent.TurnContext(id)
		}),
		Snapshots: s.files,
	})
	s.sessSvc = sessions.NewService(s.sessions, s.binder, s.store)
	// Task provider per workspace. The default factory is the in-memory fake (for
	// tests and zero-config runs); tendd installs the config-resolved factory. The
	// task.* contract and event bridge are independent of the backend.
	s.tasks = tasks.NewService(o.taskFactory, s.store)
	// Memory tools: the default backend reads a workspace's in-tree markdown
	// memory directory; a config-driven factory can replace it, like task sources.
	// The summarizer condenses assembled context (memory.context) to a budget.
	s.memory = memory.NewService(o.memoryFactory, s.store, buildSummarizer(o.acp))
	// session.resume_seed reconstructs a resume seed from a prior session's durable
	// history (read from the store) plus its workspace memory, condensed by the
	// summarizer — daemon-side context reconstruction that survives a restart.
	s.resume = resume.NewService(s.store, s.memory, buildSummarizer(o.acp))
	s.ptyMgr = pty.NewManager()
	s.panes = pty.NewService(s.ptyMgr, s.sessions, s.gate, s.store, "")

	// Assemble the shared agent stack: a normalizer that streams turn output to
	// the event store, a process pool that spawns providers with that normalizer
	// installed, and the session manager/service over it.
	norm := acp.NewNormalizer(s.store, nil)
	// Agent-driven mode changes (current_mode_update) write back to the session
	// registry so session.list reports the current mode, not just the live event.
	norm.SetModeSink(s.sessions)
	// Agent-driven config-option changes (config_option_update) likewise write
	// back the current model/mode/thought-level so session.list stays accurate.
	norm.SetConfigSink(s.sessions)
	// Agent-reported context-window usage (usage_update) is recorded on the session
	// so the post-turn compaction trigger can read the latest fullness.
	norm.SetUsageSink(s.sessions)
	// The provider's own tools (Write/Edit/Bash) ask for approval over the ACP
	// session/request_permission request. Wrap the normalizer so that request is
	// bridged into the approval gate (raised on the workspace stream, answered by a
	// prompt-capable client) instead of being refused as an unhandled request;
	// every other inbound message still flows through the normalizer.
	// The turn-context lookup is resolved lazily: the agent service is constructed
	// below (it needs the pool that installs this handler), but a permission
	// request only arrives during a live turn, long after wiring completes.
	handler := acp.NewPermissionRouter(norm, s.gate, s.sessions,
		acp.TurnContextFunc(func(id api.SessionID) (context.Context, bool) { return s.agent.TurnContext(id) }),
		s.store)
	// Providers configured with concurrent_turns share processes across sessions
	// and overlap their turns; the rest get a process per session (up to Max) so
	// their turns run in parallel. Sandboxed providers are also partitioned by
	// worktree root so a process confined to one worktree is never reused for
	// another. A nil config has no concurrent or sandboxed providers.
	s.pool = acp.NewPool(spawnProvider(o.acp, o.runner, s.workerPath, handler), s.store, acp.Options{
		Max:             maxProcsPerProvider,
		ConcurrentTurns: o.acp.ConcurrentTurnsFor,
		PartitionByWorktree: func(id api.ProviderID) bool {
			if o.acp == nil {
				return false
			}
			prov, ok := o.acp.Provider(string(id))
			return ok && prov.EffectiveSandbox() != acp.SandboxNone
		},
		// A remote runner serves one session at a time: free it as soon as its
		// last session stops so another worktree can use the endpoint.
		CloseWhenSessionless: func(id api.ProviderID) bool {
			if o.acp == nil {
				return false
			}
			prov, ok := o.acp.Provider(string(id))
			return ok && prov.EffectiveSandbox() == acp.SandboxRemote
		},
	})
	s.acpMgr = acp.NewManager(s.pool)
	s.agent = agent.NewService(s.sessions, s.acpMgr, norm)
	if s.workerPath != "" {
		s.agent.SetBridgeSocket(s.workerPath)
	}
	// A bwrap-sandboxed provider sees the worker socket at a fixed in-sandbox
	// path, so its MCP bridge must dial that rather than the host path.
	s.agent.SetBridgeSocketResolver(func(id api.ProviderID) string {
		if o.acp == nil {
			return ""
		}
		// A remote provider's bridge dials the tend-runner's pod-local socket,
		// which tunnels calls back to tendd over gRPC.
		if prov, ok := o.acp.Provider(string(id)); ok {
			switch prov.EffectiveSandbox() {
			case acp.SandboxBwrap:
				return acp.SandboxWorkerSocket
			case acp.SandboxRemote:
				return prov.EffectiveRunnerWorkerSocket()
			}
		}
		return ""
	})
	// A remote provider's bridge runs in the runner's pod, so it must launch the
	// pod's tend, never the daemon host's absolute BridgeCommand path.
	s.agent.SetBridgeCommandResolver(func(id api.ProviderID) string {
		if o.acp == nil {
			return ""
		}
		if prov, ok := o.acp.Provider(string(id)); ok && prov.EffectiveSandbox() == acp.SandboxRemote {
			return prov.EffectiveRunnerTendCommand()
		}
		return ""
	})
	s.provider = provider.NewService(o.acp, s.pool)
	// Periodically sample each session's agent-process CPU/RSS off the hot path,
	// storing the latest on the session for session.list to report.
	s.resources = resource.NewMonitor(resourceSampleInterval, s.sessionPIDs, s.setSessionResource)
	s.resources.Start()
	// The agent's advertised commands (available_commands_update) are aggregated
	// with the daemon commands by the slash service, which emits the merged event;
	// it runs daemon task commands through s.tasks and forwards the rest to the
	// agent (s.agent), so it is built after both.
	s.slash = slash.NewService(s.sessions, s.tasks, s.agent, s.store)
	norm.SetCommandSink(s.slash)
	// Post-turn agent context-window compaction trigger (opt-in via [compact]).
	// When enabled, after a turn it reads the session's reported context fullness
	// and, past the threshold, forwards the provider /compact or falls back to
	// summarizing the transcript. It forwards through the agent service (a turn),
	// so it is wired after s.agent and set as the agent's trigger.
	if o.acp != nil && o.acp.Compact.Enabled {
		compactor := events.NewCompactor(s.store, buildSummarizer(o.acp))
		s.agent.SetCompactionTrigger(compaction.NewService(
			s.sessions, s.agent, compactor, s.store,
			o.acp.Compact.EffectiveThreshold(), o.acp.Compact.Budget,
		))
	}

	if _, _, err := s.newMux(); err != nil {
		s.resources.Close()
		_ = log.Close()
		_ = s.pool.Close()
		return nil, err
	}
	if _, err := s.newWorkerMux(); err != nil {
		s.resources.Close()
		_ = log.Close()
		_ = s.pool.Close()
		return nil, err
	}
	return s, nil
}

// sessionPIDs snapshots each live session's agent-process id for the resource
// monitor. A session whose process is not yet (or no longer) live is omitted.
func (s *Server) sessionPIDs() map[api.SessionID]int {
	sessions := s.sessions.List()
	pids := make(map[api.SessionID]int, len(sessions))
	for _, sess := range sessions {
		if pid, ok := s.acpMgr.PID(sess.ID); ok {
			pids[sess.ID] = pid
		}
	}
	return pids
}

// setSessionResource stores a session's latest resource sample; a session that
// has since ended is ignored.
func (s *Server) setSessionResource(id api.SessionID, u *api.SessionResourceUsage) {
	if sess, ok := s.sessions.Get(id); ok {
		sess.SetResourceUsage(u)
	}
}

// buildSummarizer constructs the memory-context summarizer from config. The ACP
// completer is not yet wired (tend-w1h.12), so an acp backend degrades to the
// deterministic fallback with a warning rather than failing startup; none/local
// build normally. A nil config (zero-config runs, tests) uses the fallback.
func buildSummarizer(cfg *acp.Config) summarize.Summarizer {
	if cfg == nil {
		return summarize.Fallback{}
	}
	sum, err := summarize.New(cfg.Summarize, nil)
	if err != nil {
		slog.Warn("tendd: summarizer backend unavailable; using fallback",
			"backend", cfg.Summarize.Backend, "err", err)
		return summarize.Fallback{TargetChars: cfg.Summarize.TargetChars}
	}
	return sum
}

// defaultRunner builds the MultiRunner used when no WithRunner is given:
// LocalRunner for unsandboxed providers, plus BwrapRunner when an enabled
// provider selects sandbox = "bwrap". Such a provider needs a worker socket
// (the sandbox never sees the main socket) and an available bwrap binary; both
// are checked here so a misconfiguration fails at startup, not at first spawn.
// An enabled provider with sandbox = "remote" registers a GRPCRunner whose
// reverse tool calls are served by tools.
func defaultRunner(cfg *acp.Config, workerPath, mainSocket string, tools acp.ToolHandlerFactory) (*acp.MultiRunner, error) {
	mr := acp.NewMultiRunner()
	if cfg == nil {
		return mr, nil
	}
	var bwrapIDs []string
	remote := false
	for _, p := range cfg.ACP.Providers {
		switch {
		case p.Enabled && p.EffectiveSandbox() == acp.SandboxBwrap:
			bwrapIDs = append(bwrapIDs, p.ID)
		case p.Enabled && p.EffectiveSandbox() == acp.SandboxRemote:
			remote = true
		}
	}
	if remote {
		mr.Register(acp.SandboxRemote, acp.NewGRPCRunner(tools))
	}
	if len(bwrapIDs) == 0 {
		return mr, nil
	}
	if workerPath == "" {
		return nil, fmt.Errorf("daemon: providers %v use sandbox = \"bwrap\" but no worker socket is configured", bwrapIDs)
	}
	var extra []string
	if bridge := agent.BridgeCommand(); filepath.IsAbs(bridge) {
		// The tend MCP bridge must be runnable inside the sandbox: mount the
		// directory of the exact binary the bridge declaration names, plus its
		// symlink target's directory.
		extra = append(extra, filepath.Dir(bridge))
		if real, err := filepath.EvalSymlinks(bridge); err == nil {
			extra = append(extra, filepath.Dir(real))
		}
	}
	br := acp.NewBwrapRunner("", mainSocket, extra...)
	if _, err := br.Check(); err != nil {
		return nil, fmt.Errorf("daemon: providers %v use sandbox = \"bwrap\": %w", bwrapIDs, err)
	}
	mr.Register(acp.SandboxBwrap, br)
	return mr, nil
}

// spawnProvider returns the pool's SpawnFunc: it resolves the configured
// provider for a key and delegates launch + ACP initialize to runner,
// installing h as the inbound handler so the agent's session/update
// notifications are normalized to events.
func spawnProvider(cfg *acp.Config, runner acp.Runner, workerSocket string, h rpc.Handler) acp.SpawnFunc {
	return func(ctx context.Context, key acp.Key) (acp.Process, error) {
		prov, ok := cfg.Provider(string(key.Provider))
		if !ok || !prov.Enabled {
			return nil, fmt.Errorf("daemon: unknown or disabled provider %q", key.Provider)
		}
		// CwdWorkspace providers run in the worktree root of the session that
		// triggered the spawn; the workspace id (the common git dir) is only a
		// fallback when no root was supplied.
		root := acp.WorktreeRootFromContext(ctx)
		if root == "" {
			root = key.WorktreeRoot
		}
		if root == "" {
			root = string(key.Workspace)
		}
		cl, err := runner.Spawn(ctx, acp.SpawnRequest{
			Key:          key,
			Provider:     prov,
			WorktreeRoot: root,
			WorkerSocket: workerSocket,
			InitParams:   initializeParams(),
			Handler:      h,
		})
		if err != nil {
			return nil, err
		}
		if cl == nil {
			return nil, fmt.Errorf("daemon: runner returned nil client for provider %q", key.Provider)
		}
		return cl, nil
	}
}

// initializeParams is the ACP initialize request tendd sends every provider. It
// advertises no client capabilities: tendd does not serve the client fs/*
// methods (fs/read_text_file, fs/write_text_file answer MethodNotFound), so
// claiming them would invite agents to call methods that fail. Editor access is
// offered uniformly through the session-scoped tend mcp bridge instead (ADR
// 0004), which every MCP-capable agent uses regardless of client fs support.
func initializeParams() acp.InitializeParams {
	return acp.InitializeParams{ProtocolVersion: acp.ProtocolVersion}
}

// newMux builds a fresh plugin->daemon Mux for one connection: it registers the
// connect handshake, the workspace methods (with a per-connection workspace
// Manager), the event subscription methods (with a per-connection Pusher over
// the shared event store), and the agent lifecycle methods (backed by the
// shared, daemon-wide agent service), and the client-registration method (with
// a per-connection identity handler over the shared client registry), and
// enables params validation when a validator is available. It returns a cleanup
// to run when the connection ends, which drops the connection's registered
// client identity.
func (s *Server) newMux() (*dispatch.Mux, func(), error) {
	mux := dispatch.NewMux(api.PluginToDaemon)
	if err := handshake.Register(mux, s.epoch); err != nil {
		return nil, nil, err
	}
	if err := workspace.Register(mux, workspace.NewManager(s.epoch)); err != nil {
		return nil, nil, err
	}
	if err := events.RegisterClient(mux, events.NewPusher(s.store)); err != nil {
		return nil, nil, err
	}
	// The per-connection client identity; agent.start and approval.respond both
	// resolve the calling client through cc.Self().
	cc := client.NewConn(s.clients)
	if err := cc.Register(mux); err != nil {
		return nil, nil, err
	}
	// agent.start binds the new session to its creating editor client, so
	// editor-local reverse calls (editor.*) route to it. A non-editor caller
	// fails Claim and the session stays headless.
	if err := agent.Register(mux, s.agent, func(sid api.SessionID) {
		if self, ok := cc.Self(); ok {
			_ = s.binder.Claim(sid, self.ID)
		}
	}); err != nil {
		return nil, nil, err
	}
	if err := files.Register(mux, s.files); err != nil {
		return nil, nil, err
	}
	if err := lsp.Register(mux, s.lsp); err != nil {
		return nil, nil, err
	}
	if err := collab.Register(mux, s.collab); err != nil {
		return nil, nil, err
	}
	// session.* methods resolve the calling client through this connection's
	// cc.Self() (empty when unregistered): list reports editor binding relative to
	// the caller, claim binds it, and attach/detach scope the caller's prompt
	// following.
	if err := sessions.Register(mux, s.sessSvc, func() api.ClientID {
		if self, ok := cc.Self(); ok {
			return self.ID
		}
		return ""
	}); err != nil {
		return nil, nil, err
	}
	if err := provider.Register(mux, s.provider); err != nil {
		return nil, nil, err
	}
	if err := slash.Register(mux, s.slash); err != nil {
		return nil, nil, err
	}
	if err := memory.Register(mux, s.memory); err != nil {
		return nil, nil, err
	}
	if err := resume.Register(mux, s.resume); err != nil {
		return nil, nil, err
	}
	if err := tasks.Register(mux, s.tasks); err != nil {
		return nil, nil, err
	}
	if err := pty.Register(mux, s.panes); err != nil {
		return nil, nil, err
	}
	// approval.respond is capability-gated on the calling connection's identity.
	if err := approvals.RegisterResponder(mux, s.gate, func() (approvals.Responder, bool) {
		if self, ok := cc.Self(); ok {
			return self, true
		}
		return nil, false
	}, s.lastAgentLine); err != nil {
		return nil, nil, err
	}
	if s.validator != nil {
		mux.UseValidator(s.validator)
	}
	// On disconnect, drop the identity (ownership-checked) and, only if this
	// connection was the live owner of its client id, release the editor bindings
	// it held (so those sessions go headless) and detach it from every session it
	// was following. A stale connection whose id already reconnected on another
	// connection removes nothing, releases nothing, and detaches nothing.
	cleanup := func() {
		self, _ := cc.Self()
		if cc.Close() {
			s.binder.ReleaseClient(self.ID)
			s.sessions.DetachClient(self.ID)
		}
	}
	return mux, cleanup, nil
}

// Epoch returns the daemon's process epoch.
func (s *Server) Epoch() string { return s.epoch }

// WorkerSocketPath returns the path of the scoped worker Unix socket when a
// worker listener is configured, or "" otherwise.
func (s *Server) WorkerSocketPath() string { return s.workerPath }

// EventStore returns the daemon's event store. It is exposed primarily for tests
// and administration (for example to drive compaction).
func (s *Server) EventStore() *events.Store { return s.store }

// Serve accepts connections on the main listener (and the scoped worker
// listener, when configured) until closed (for example by Shutdown), serving
// each as a JSON-RPC peer. It returns nil on a clean shutdown and the first
// accept error otherwise.
func (s *Server) Serve() error {
	mainBuild := func() (rpc.Handler, func(), error) {
		return s.newMux()
	}
	if s.workerLn == nil {
		return s.serveListener(s.ln, "main", mainBuild)
	}
	workerBuild := func() (rpc.Handler, func(), error) {
		h, err := s.newWorkerMux()
		return h, func() {}, err
	}

	errCh := make(chan error, 2)
	go func() { errCh <- s.serveListener(s.ln, "main", mainBuild) }()
	go func() { errCh <- s.serveListener(s.workerLn, "worker", workerBuild) }()

	err1 := <-errCh
	if err1 != nil && !s.isClosed() {
		// Unblock the sibling accept loop so Serve does not leak a goroutine on
		// unexpected listener failure.
		_ = s.ln.Close()
		_ = s.workerLn.Close()
	}
	err2 := <-errCh
	if err1 != nil {
		return err1
	}
	return err2
}

func (s *Server) serveListener(ln net.Listener, role string, build func() (rpc.Handler, func(), error)) error {
	for {
		nc, err := ln.Accept()
		if err != nil {
			if s.isClosed() {
				return nil
			}
			return err
		}
		handler, cleanup, err := build()
		if err != nil {
			_ = nc.Close()
			return err // deterministic registration failure
		}
		c := rpc.NewConn(nc, handler)
		if !s.add(c) {
			cleanup()
			_ = c.Close()
			return nil
		}
		slog.Debug("connection accepted", "listener", role)
		go func() {
			defer s.wg.Done()
			<-c.Done()
			cleanup()
			s.remove(c)
			slog.Debug("connection closed", "listener", role)
		}()
	}
}

// Shutdown stops accepting, closes the listener(s) and every open connection,
// and waits for their serving goroutines to finish. It is idempotent.
func (s *Server) Shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.ln.Close()
	if s.workerLn != nil {
		_ = s.workerLn.Close()
	}
	conns := make([]*rpc.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
	s.resources.Close()
	_ = s.pool.Close()
	s.tasks.Close()
	s.ptyMgr.Shutdown()
	_ = s.log.Close()
}

func (s *Server) add(c *rpc.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	// Increment under the same lock that publishes the conn so Shutdown, which
	// snapshots conns under this lock before Wait, can never miss it.
	s.wg.Add(1)
	return true
}

func (s *Server) remove(c *rpc.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Server) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// lastAgentTail bounds how many trailing session events are scanned for the
// agent's last message line (an approval's display context).
const lastAgentTail = 64

// lastAgentLine returns the agent's most recent message line in session id.
func (s *Server) lastAgentLine(id api.SessionID) string {
	stream := api.SessionStream(id)
	hw := s.store.HighWater(stream)
	after := uint64(0)
	if hw > lastAgentTail {
		after = hw - lastAgentTail
	}
	evs, _, err := s.store.Read(stream, after, lastAgentTail)
	if err != nil {
		return ""
	}
	return approvals.LastAgentLine(evs)
}
