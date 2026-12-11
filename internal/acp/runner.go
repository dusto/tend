package acp

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/dusto/tend/internal/rpc"
)

// ErrUnsupportedSandbox is returned by MultiRunner.Spawn when no Runner is
// registered for a provider's configured sandbox mode.
var ErrUnsupportedSandbox = errors.New("acp: unsupported sandbox mode")

// SpawnRequest carries the inputs a Runner needs to launch and initialize one
// ACP provider process for a pool key.
type SpawnRequest struct {
	Key          Key
	Provider     Provider
	WorktreeRoot string
	WorkerSocket string
	InitParams   InitializeParams
	Handler      rpc.Handler
}

// Runner spawns and initializes an ACP provider process behind Pool.
// Implementations return a ready *Client (local stdio via SpawnAndInitialize,
// or any bidirectional stream wrapped via NewClient), guaranteeing compile-time
// compatibility with Manager.Open.
type Runner interface {
	Spawn(ctx context.Context, req SpawnRequest) (*Client, error)
}

// RunnerFunc adapts a function to the Runner interface.
type RunnerFunc func(ctx context.Context, req SpawnRequest) (*Client, error)

// Spawn invokes f(ctx, req).
func (f RunnerFunc) Spawn(ctx context.Context, req SpawnRequest) (*Client, error) {
	return f(ctx, req)
}

// LocalRunner is the default Runner: it spawns the provider directly as a local
// child process via SpawnAndInitialize.
type LocalRunner struct{}

// Spawn launches req.Provider in req.WorktreeRoot and performs the ACP
// initialize handshake.
func (LocalRunner) Spawn(ctx context.Context, req SpawnRequest) (*Client, error) {
	cl, _, err := SpawnAndInitialize(ctx, req.Provider.LaunchCommand(req.WorktreeRoot), req.InitParams, req.Handler)
	if err != nil {
		return nil, err
	}
	return cl, nil
}

// MultiRunner dispatches Spawn requests to the Runner registered for
// req.Provider.EffectiveSandbox(). NewMultiRunner pre-registers LocalRunner for
// SandboxNone so additional sandbox modes (SandboxBwrap, SandboxRemote) can be
// plugged in via Register without changing daemon wiring. It is safe for
// concurrent use.
type MultiRunner struct {
	mu      sync.RWMutex
	runners map[SandboxMode]Runner
}

// NewMultiRunner returns a MultiRunner pre-populated with LocalRunner for
// SandboxNone.
func NewMultiRunner() *MultiRunner {
	return &MultiRunner{
		runners: map[SandboxMode]Runner{
			SandboxNone: LocalRunner{},
		},
	}
}

// Register binds mode to r. An empty mode registers under SandboxNone. Passing a
// nil runner removes any existing registration for mode.
func (m *MultiRunner) Register(mode SandboxMode, r Runner) {
	if mode == "" {
		mode = SandboxNone
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r == nil {
		delete(m.runners, mode)
		return
	}
	if m.runners == nil {
		m.runners = make(map[SandboxMode]Runner)
	}
	m.runners[mode] = r
}

// RunnerFor returns the Runner registered for mode (empty resolves to
// SandboxNone).
func (m *MultiRunner) RunnerFor(mode SandboxMode) (Runner, bool) {
	if mode == "" {
		mode = SandboxNone
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.runners[mode]
	return r, ok
}

// Spawn dispatches req to the runner registered for req.Provider.EffectiveSandbox().
// If no runner is registered for that mode, Spawn returns an error wrapping
// ErrUnsupportedSandbox rather than silently falling back to unsandboxed execution.
func (m *MultiRunner) Spawn(ctx context.Context, req SpawnRequest) (*Client, error) {
	mode := req.Provider.EffectiveSandbox()
	r, ok := m.RunnerFor(mode)
	if !ok || r == nil {
		return nil, fmt.Errorf("acp: provider %q: %w %q", req.Provider.ID, ErrUnsupportedSandbox, mode)
	}
	return r.Spawn(ctx, req)
}
