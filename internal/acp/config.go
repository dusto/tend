package acp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/memory"
	"github.com/dusto/tend/internal/summarize"
	"github.com/dusto/tend/internal/tasks"
)

// CwdMode selects the working directory an ACP provider process runs in.
type CwdMode string

const (
	// CwdWorkspace runs the provider in the workspace's worktree root.
	CwdWorkspace CwdMode = "workspace"
	// CwdInherit runs the provider in the daemon's working directory.
	CwdInherit CwdMode = "inherit"
)

// SandboxMode selects how an ACP provider process is isolated.
type SandboxMode string

const (
	// SandboxNone runs the provider directly as a local child process.
	SandboxNone SandboxMode = "none"
	// SandboxBwrap runs the provider inside a local bubblewrap sandbox.
	SandboxBwrap SandboxMode = "bwrap"
	// SandboxRemote delegates provider execution to a remote tend-runner over gRPC.
	SandboxRemote SandboxMode = "remote"
)

// SandboxWriteMode controls whether a sandboxed provider can write directly to
// the worktree on disk.
type SandboxWriteMode string

const (
	// SandboxWriteRO mounts the worktree read-only so edits go through tend mcp.
	SandboxWriteRO SandboxWriteMode = "ro"
	// SandboxWriteRW mounts the worktree read-write.
	SandboxWriteRW SandboxWriteMode = "rw"
)

// SandboxNetwork controls a sandboxed provider's network access.
type SandboxNetwork string

const (
	// SandboxNetworkAllow shares the host network (the default), so providers
	// can reach their cloud LLM APIs.
	SandboxNetworkAllow SandboxNetwork = "allow"
	// SandboxNetworkNone gives the sandbox an empty network namespace.
	SandboxNetworkNone SandboxNetwork = "none"
)

// Config is the parsed TEND configuration file. It aggregates the daemon's
// configurable sections: the ACP providers and the task sources.
type Config struct {
	ACP       Settings             `toml:"acp"`
	Tasks     tasks.SourcesConfig  `toml:"tasks"`
	Memory    memory.SourcesConfig `toml:"memory"`
	Summarize summarize.Config     `toml:"summarize"`
	Compact   CompactConfig        `toml:"compact"`
}

// DefaultCompactThreshold is the context-window fullness fraction at which an
// enabled compaction trigger fires when none is configured.
const DefaultCompactThreshold = 0.85

// CompactConfig is the [compact] section: the post-turn agent context-window
// compaction trigger. When the agent's reported context fills past the
// threshold, the daemon forwards the provider's /compact command (when the
// provider advertises one) or falls back to summarizing the daemon transcript.
// It is opt-in: spending a turn on /compact and mutating provider-side context
// is a behavior a user chooses, not a silent default.
type CompactConfig struct {
	// Enabled turns on the post-turn compaction trigger.
	Enabled bool `toml:"enabled"`
	// Threshold is the context-window fullness fraction (0,1] at which a turn's
	// completion triggers compaction; 0 uses DefaultCompactThreshold.
	Threshold float64 `toml:"threshold"`
	// Budget is the character budget for the daemon-side summarizer fallback; 0
	// uses the summarizer's configured default.
	Budget int `toml:"budget"`
}

// EffectiveThreshold returns the configured fullness threshold, or the default
// when unset.
func (c CompactConfig) EffectiveThreshold() float64 {
	if c.Threshold <= 0 {
		return DefaultCompactThreshold
	}
	return c.Threshold
}

// Settings holds the ACP provider definitions.
type Settings struct {
	Providers []Provider `toml:"providers"`
}

// Provider is a generic ACP provider definition (one [[acp.providers]] entry):
// any ACP server is described by these fields without per-provider code.
type Provider struct {
	ID               string           `toml:"id"`
	Command          string           `toml:"command"`
	Args             []string         `toml:"args"`
	Env              []string         `toml:"env"`
	CwdMode          CwdMode          `toml:"cwd_mode"`
	Sandbox          SandboxMode      `toml:"sandbox"`
	SandboxWriteMode SandboxWriteMode `toml:"sandbox_write_mode"`
	// SandboxNetwork is "allow" (default) or "none"; only used by sandboxed modes.
	SandboxNetwork SandboxNetwork `toml:"sandbox_network"`
	// SandboxROBinds are extra absolute host paths mounted read-only at the same
	// path inside the sandbox (for example a node install or credentials dir).
	SandboxROBinds []string `toml:"sandbox_ro_binds"`
	// RunnerEndpoint is the tend-runner gRPC address (host:port) for
	// sandbox = "remote". The connection uses mTLS (RunnerCertFile +
	// RunnerKeyFile, trusting RunnerCAFile or the system roots) unless
	// RunnerInsecure explicitly opts into plaintext for local testing.
	RunnerEndpoint string `toml:"runner_endpoint"`
	RunnerCAFile   string `toml:"runner_ca_file"`
	RunnerCertFile string `toml:"runner_cert_file"`
	RunnerKeyFile  string `toml:"runner_key_file"`
	RunnerInsecure bool   `toml:"runner_insecure"`
	// RunnerTendCommand is the tend CLI the remote provider launches for its MCP
	// bridge, resolved on the runner (pod). Defaults to "tend" on the pod PATH;
	// the daemon's own absolute tend path is never used for remote providers.
	RunnerTendCommand string `toml:"runner_tend_command"`
	// RunnerWorkerSocket is the tend-runner's --worker-socket path, which the
	// pod's tend mcp bridge dials. Defaults to SandboxWorkerSocket.
	RunnerWorkerSocket string `toml:"runner_worker_socket"`
	Enabled            bool   `toml:"enabled"`
	// ConcurrentTurns declares that one provider process handles concurrent
	// session/prompt turns for different sessions (e.g. agy acp
	// --process-per-session). When set, the daemon packs sessions onto shared
	// processes and lets their turns overlap; when unset (the default) each
	// process runs one turn at a time and sessions are spread across processes
	// so their turns run in parallel.
	ConcurrentTurns bool `toml:"concurrent_turns"`
}

// DefaultRunnerTendCommand is the bare tend command a remote provider runs for
// its MCP bridge when runner_tend_command is unset.
const DefaultRunnerTendCommand = "tend"

// EffectiveRunnerTendCommand returns the tend command to run on the runner.
func (p Provider) EffectiveRunnerTendCommand() string {
	if p.RunnerTendCommand == "" {
		return DefaultRunnerTendCommand
	}
	return p.RunnerTendCommand
}

// EffectiveRunnerWorkerSocket returns the runner's worker socket path.
func (p Provider) EffectiveRunnerWorkerSocket() string {
	if p.RunnerWorkerSocket == "" {
		return SandboxWorkerSocket
	}
	return p.RunnerWorkerSocket
}

// EffectiveSandboxWriteMode returns the worktree write mode, defaulting an
// unset value to SandboxWriteRO.
func (p Provider) EffectiveSandboxWriteMode() SandboxWriteMode {
	if p.SandboxWriteMode == "" {
		return SandboxWriteRO
	}
	return p.SandboxWriteMode
}

// EffectiveSandbox returns the provider's sandbox mode, defaulting an unset
// value to SandboxNone.
func (p Provider) EffectiveSandbox() SandboxMode {
	if p.Sandbox == "" {
		return SandboxNone
	}
	return p.Sandbox
}

// ConcurrentTurnsFor reports whether the provider with the given id is
// configured for concurrent turns. An unknown provider, or a nil Config, is
// not. It has the shape of Options.ConcurrentTurns.
func (c *Config) ConcurrentTurnsFor(id api.ProviderID) bool {
	if c == nil {
		return false
	}
	p, ok := c.Provider(string(id))
	return ok && p.ConcurrentTurns
}

// validateRunner checks the remote-runner settings: they are required for
// sandbox = "remote", forbidden otherwise, and the transport must be mTLS
// unless runner_insecure is explicitly set.
func (p Provider) validateRunner() error {
	set := p.RunnerEndpoint != "" || p.RunnerCAFile != "" || p.RunnerCertFile != "" || p.RunnerKeyFile != "" || p.RunnerInsecure ||
		p.RunnerTendCommand != "" || p.RunnerWorkerSocket != ""
	if p.Sandbox != SandboxRemote {
		if set {
			return fmt.Errorf("config: provider %q: runner_* settings require sandbox = %q", p.ID, SandboxRemote)
		}
		return nil
	}
	if p.RunnerEndpoint == "" {
		return fmt.Errorf("config: provider %q: runner_endpoint is required with sandbox = %q", p.ID, SandboxRemote)
	}
	if p.CwdMode == CwdInherit {
		return fmt.Errorf("config: provider %q: cwd_mode %q is not allowed with sandbox = %q (use %q)", p.ID, CwdInherit, SandboxRemote, CwdWorkspace)
	}
	if p.RunnerWorkerSocket != "" && !filepath.IsAbs(p.RunnerWorkerSocket) {
		return fmt.Errorf("config: provider %q: runner_worker_socket %q must be an absolute path", p.ID, p.RunnerWorkerSocket)
	}
	if p.RunnerInsecure {
		if p.RunnerCAFile != "" || p.RunnerCertFile != "" || p.RunnerKeyFile != "" {
			return fmt.Errorf("config: provider %q: runner_insecure cannot be combined with TLS files", p.ID)
		}
		return nil
	}
	if p.RunnerCertFile == "" || p.RunnerKeyFile == "" {
		return fmt.Errorf("config: provider %q: mTLS requires runner_cert_file and runner_key_file (or set runner_insecure = true for local testing)", p.ID)
	}
	return nil
}

// Parse decodes TEND configuration from TOML and validates the provider
// definitions. Unknown keys are rejected so typos surface early.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("config: unknown keys: %v", undecoded)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ParseFile reads and parses a TEND configuration file.
func ParseFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return Parse(data)
}

// ConfigPath resolves the TEND config file location: $TEND_CONFIG if set,
// otherwise config.toml under the TEND config dir ($XDG_CONFIG_HOME/tend, or
// ~/.config/tend when XDG_CONFIG_HOME is unset). The path need not exist.
func ConfigPath() string {
	if p := os.Getenv("TEND_CONFIG"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "config.toml"
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "tend", "config.toml")
}

// Load returns the configuration at path, or DefaultConfig() when no file is
// there. It reports whether a file was loaded. A file that exists but is
// malformed or invalid is an error — a typo in the config must fail loudly
// rather than silently fall back to defaults.
func Load(path string) (*Config, bool, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return DefaultConfig(), false, nil
		}
		return nil, false, fmt.Errorf("config: %w", err)
	}
	cfg, err := ParseFile(path)
	if err != nil {
		return nil, false, err
	}
	return cfg, true, nil
}

// validate normalizes defaults and checks the provider definitions.
func (c *Config) validate() error {
	seen := make(map[string]struct{}, len(c.ACP.Providers))
	for i := range c.ACP.Providers {
		p := &c.ACP.Providers[i]
		if p.ID == "" {
			return fmt.Errorf("config: acp.providers[%d]: id is required", i)
		}
		if _, dup := seen[p.ID]; dup {
			return fmt.Errorf("config: duplicate provider id %q", p.ID)
		}
		seen[p.ID] = struct{}{}
		if p.Command == "" {
			return fmt.Errorf("config: provider %q: command is required", p.ID)
		}
		if p.CwdMode == "" {
			p.CwdMode = CwdWorkspace
		}
		if p.CwdMode != CwdWorkspace && p.CwdMode != CwdInherit {
			return fmt.Errorf("config: provider %q: invalid cwd_mode %q", p.ID, p.CwdMode)
		}
		if p.Sandbox == "" {
			p.Sandbox = SandboxNone
		}
		switch p.Sandbox {
		case SandboxNone, SandboxBwrap, SandboxRemote:
		default:
			return fmt.Errorf("config: provider %q: invalid sandbox %q", p.ID, p.Sandbox)
		}
		if p.Sandbox == SandboxBwrap && p.CwdMode == CwdInherit {
			return fmt.Errorf("config: provider %q: cwd_mode %q is not allowed with sandbox = %q (use %q)", p.ID, CwdInherit, SandboxBwrap, CwdWorkspace)
		}
		switch p.SandboxWriteMode {
		case "", SandboxWriteRO, SandboxWriteRW:
		default:
			return fmt.Errorf("config: provider %q: invalid sandbox_write_mode %q", p.ID, p.SandboxWriteMode)
		}
		switch p.SandboxNetwork {
		case "", SandboxNetworkAllow, SandboxNetworkNone:
		default:
			return fmt.Errorf("config: provider %q: invalid sandbox_network %q", p.ID, p.SandboxNetwork)
		}
		if err := p.validateRunner(); err != nil {
			return err
		}
		for _, b := range p.SandboxROBinds {
			if !filepath.IsAbs(b) {
				return fmt.Errorf("config: provider %q: sandbox_ro_binds entry %q must be an absolute path", p.ID, b)
			}
		}
	}
	if err := c.Tasks.Validate(); err != nil {
		return err
	}
	if err := c.Memory.Validate(); err != nil {
		return err
	}
	if err := c.Summarize.Validate(); err != nil {
		return err
	}
	if c.Compact.Threshold < 0 || c.Compact.Threshold > 1 {
		return fmt.Errorf("config: compact.threshold must be in (0,1] (or 0 for the default)")
	}
	if c.Compact.Budget < 0 {
		return fmt.Errorf("config: compact.budget must be >= 0")
	}
	// Cross-check the summarizer's ACP backend against the provider list here,
	// where it is visible (the summarize package cannot see it): the named
	// provider must exist and be enabled, since a disabled provider cannot spawn.
	if c.Summarize.Backend == summarize.BackendACP {
		prov, ok := c.Provider(c.Summarize.ACP.Provider)
		if !ok {
			return fmt.Errorf("config: summarize.acp.provider %q is not a configured provider", c.Summarize.ACP.Provider)
		}
		if !prov.Enabled {
			return fmt.Errorf("config: summarize.acp.provider %q is disabled", c.Summarize.ACP.Provider)
		}
	}
	return nil
}

// EnabledProviders returns the providers with enabled = true, in definition
// order.
func (c *Config) EnabledProviders() []Provider {
	out := make([]Provider, 0, len(c.ACP.Providers))
	for _, p := range c.ACP.Providers {
		if p.Enabled {
			out = append(out, p)
		}
	}
	return out
}

// Provider returns the definition with the given id.
func (c *Config) Provider(id string) (Provider, bool) {
	for _, p := range c.ACP.Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// LaunchCommand builds the launch Command for this provider in the given
// workspace root. The process inherits the daemon's environment with the
// provider's Env entries appended (config adds to, rather than replaces, the
// ambient environment). The working directory follows CwdMode.
func (p Provider) LaunchCommand(workspaceRoot string) Command {
	cmd := Command{Path: p.Command, Args: p.Args}
	if len(p.Env) > 0 {
		cmd.Env = append(os.Environ(), p.Env...)
	}
	if p.CwdMode == CwdWorkspace {
		cmd.Dir = workspaceRoot
	}
	return cmd
}
