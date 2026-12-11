package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/rpc"
)

// The MCP editor-tools bridge (see docs/adr/0004) is a `tend mcp` process an ACP
// agent spawns from a session's mcpServers declaration. It lets an agent that
// ignores ACP's client fs (e.g. Kiro) still read and — supervised — write the
// editor's buffers by calling tend's tools. The daemon declares the bridge here,
// scoped to the session by a token the bridge resolves with mcp.resolve, since
// the provider only assigns the session id after session/new returns.

// mcpServerDecl is one entry of session/new.mcpServers: a stdio MCP server the
// agent launches as `command args...`. Field names match the ACP wire shape.
type mcpServerDecl struct {
	Name    string      `json:"name"`
	Command string      `json:"command"`
	Args    []string    `json:"args"`
	Env     []mcpEnvVar `json:"env"`
}

// mcpEnvVar is one ACP EnvVariable for an mcpServerDecl.
type mcpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// newBridgeToken returns a fresh, unguessable token correlating a spawned bridge
// to its session.
func newBridgeToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// BridgeCommand returns the tend CLI used to launch the MCP bridge: the tend
// binary shipped alongside the running tendd (GoReleaser ships both together),
// else "tend" resolved on the daemon's PATH, as an absolute path. Only when
// neither exists does it return the bare name "tend". Sandboxed providers must
// have the returned path's directory mounted, so the daemon uses this same
// function when wiring the sandbox.
func BridgeCommand() string {
	if exe, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exe), "tend")
		if info, err := os.Stat(sibling); err == nil && !info.IsDir() {
			return sibling
		}
	}
	if p, err := exec.LookPath("tend"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	return "tend"
}

// mcpBridgeDeclaration builds the mcpServers entry that spawns the bridge for a
// session: `tend mcp --socket <socket> --bridge <token>`. The bridge dials the
// same daemon on socket and resolves token to the session it serves.
func mcpBridgeDeclaration(command, socketPath, token string) (json.RawMessage, error) {
	decl := mcpServerDecl{
		Name:    "tend",
		Command: command,
		Args:    []string{"mcp", "--socket", socketPath, "--bridge", token},
		Env:     []mcpEnvVar{},
	}
	return json.Marshal(decl)
}

// registerBridge records that the bridge spawned with token serves session id,
// so mcp.resolve can answer the bridge when it dials back.
func (s *Service) registerBridge(token string, id api.SessionID) {
	s.bridgeMu.Lock()
	s.bridgeTokens[token] = id
	s.bridgeMu.Unlock()
}

// unbindBridge drops any bridge token pointing at id, called when the session
// ends so a stale token cannot resolve.
func (s *Service) unbindBridge(id api.SessionID) {
	s.bridgeMu.Lock()
	for token, sid := range s.bridgeTokens {
		if sid == id {
			delete(s.bridgeTokens, token)
		}
	}
	s.bridgeMu.Unlock()
}

// ResolveBridge answers mcp.resolve: it maps a bridge token to the session the
// bridge serves. It rejects an empty or unknown token, and a token whose session
// has already ended, so a bridge never silently binds to the wrong session.
func (s *Service) ResolveBridge(_ context.Context, p api.MCPResolveParams) (api.MCPResolveResult, error) {
	if p.Token == "" {
		return api.MCPResolveResult{}, invalidParams("token is required")
	}
	s.bridgeMu.Lock()
	id, ok := s.bridgeTokens[p.Token]
	s.bridgeMu.Unlock()
	if !ok {
		return api.MCPResolveResult{}, invalidParams("unknown bridge token")
	}
	if _, live := s.sessions.Get(id); !live {
		return api.MCPResolveResult{}, invalidParams("session for bridge token has ended")
	}
	return api.MCPResolveResult{SessionID: id}, nil
}

// SetBridgeSocket sets the Unix socket path declared to spawned MCP bridges
// (for example the daemon's scoped worker.sock). When empty (the default),
// Start falls back to the main daemon socket path. Set once at daemon wiring,
// before serving sessions.
func (s *Service) SetBridgeSocket(path string) {
	s.bridgeSocket = path
}

// SetBridgeSocketResolver overrides the bridge socket per provider, for
// providers that see the worker socket at a different path (for example inside
// a sandbox). A resolver returning "" falls back to the SetBridgeSocket path.
func (s *Service) SetBridgeSocketResolver(fn func(api.ProviderID) string) {
	s.bridgeSocketFor = fn
}

// SetBridgeCommandResolver overrides the tend command declared to the MCP bridge
// per provider, for providers whose bridge runs elsewhere (a remote runner's
// pod, where the daemon's absolute path does not exist). A resolver returning ""
// falls back to BridgeCommand.
func (s *Service) SetBridgeCommandResolver(fn func(api.ProviderID) string) {
	s.bridgeCommandFor = fn
}

// bridgeCommand returns the tend command embedded in mcpServers declarations.
func (s *Service) bridgeCommand(provider api.ProviderID) string {
	if s.bridgeCommandFor != nil {
		if c := s.bridgeCommandFor(provider); c != "" {
			return c
		}
	}
	return BridgeCommand()
}

// bridgeSocketPath returns the socket path embedded in mcpServers declarations
// for provider: a resolver override, else the configured worker socket when
// active, otherwise daemonSocketPath().
func (s *Service) bridgeSocketPath(provider api.ProviderID) string {
	if s.bridgeSocketFor != nil {
		if p := s.bridgeSocketFor(provider); p != "" {
			return p
		}
	}
	if s.bridgeSocket != "" {
		return s.bridgeSocket
	}
	return daemonSocketPath()
}

// daemonSocketPath is the socket the bridge dials back on when no worker socket
// is configured. It is the daemon's main listen path (rpc.SocketPath),
// overridable in tests.
var daemonSocketPath = rpc.SocketPath
