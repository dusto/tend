package acp

import (
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/summarize"
)

// planExamples is a three-provider config covering Codex, Claude, and Kiro.
const planExamples = `
[[acp.providers]]
id = "codex"
command = "codex"
args = ["acp"]
env = []
cwd_mode = "workspace"
enabled = true

[[acp.providers]]
id = "claude"
command = "claude-agent-acp"
args = []
env = []
cwd_mode = "workspace"
enabled = true

[[acp.providers]]
id = "kiro"
command = "kiro-cli"
args = ["acp", "-a"]
env = []
cwd_mode = "workspace"
enabled = true
`

func TestParsePlanExamples(t *testing.T) {
	cfg, err := Parse([]byte(planExamples))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.ACP.Providers) != 3 {
		t.Fatalf("got %d providers, want 3", len(cfg.ACP.Providers))
	}
	kiro, ok := cfg.Provider("kiro")
	if !ok {
		t.Fatal("kiro provider not found")
	}
	if kiro.Command != "kiro-cli" || !slices.Equal(kiro.Args, []string{"acp", "-a"}) {
		t.Errorf("kiro = %+v", kiro)
	}
	if kiro.CwdMode != CwdWorkspace || !kiro.Enabled {
		t.Errorf("kiro cwd_mode/enabled = %q/%v", kiro.CwdMode, kiro.Enabled)
	}
}

func TestParseRoundTrips(t *testing.T) {
	cfg, err := Parse([]byte(planExamples))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, err := toml.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	got, err := Parse(out)
	if err != nil {
		t.Fatalf("re-Parse: %v", err)
	}
	if !reflect.DeepEqual(cfg, got) {
		t.Errorf("round-trip mismatch:\nfirst:  %+v\nsecond: %+v", cfg, got)
	}
}

func TestCwdModeDefaultsToWorkspace(t *testing.T) {
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.ACP.Providers[0].CwdMode != CwdWorkspace {
		t.Errorf("default cwd_mode = %q, want workspace", cfg.ACP.Providers[0].CwdMode)
	}
}

func TestParseTasksSection(t *testing.T) {
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"

[[tasks.sources]]
name = "tend"
type = "beads"
dir = "/planning"

[[tasks.rules]]
repos = ["/w/tend", "/w/tend.nvim"]
use = "tend"`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.Tasks.Sources) != 1 || cfg.Tasks.Sources[0].Name != "tend" || cfg.Tasks.Sources[0].Dir != "/planning" {
		t.Fatalf("parsed tasks sources = %+v, want one named tend dir=/planning", cfg.Tasks.Sources)
	}
	if len(cfg.Tasks.Rules) != 1 || cfg.Tasks.Rules[0].Use != "tend" || len(cfg.Tasks.Rules[0].Repos) != 2 {
		t.Fatalf("parsed tasks rule = %+v, want use=tend with two repos", cfg.Tasks.Rules)
	}
}

func TestParseMemorySection(t *testing.T) {
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"

[[memory.sources]]
name = "central"
type = "file"
dir = "/shared/mem"

[[memory.rules]]
under = ["/w"]
use = "central"`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.Memory.Sources) != 1 || cfg.Memory.Sources[0].Name != "central" || cfg.Memory.Sources[0].Dir != "/shared/mem" {
		t.Fatalf("parsed memory sources = %+v, want one named central dir=/shared/mem", cfg.Memory.Sources)
	}
	if len(cfg.Memory.Rules) != 1 || cfg.Memory.Rules[0].Use != "central" {
		t.Fatalf("parsed memory rule = %+v, want use=central", cfg.Memory.Rules)
	}
}

func TestParseMemorySectionInvalid(t *testing.T) {
	// An invalid memory-source section fails the whole config load, loudly.
	_, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"

[[memory.rules]]
under = ["/w"]
use = "ghost"`))
	if err == nil {
		t.Fatal("expected error for a memory rule referencing an undefined source")
	}
}

func TestParseTasksSectionInvalid(t *testing.T) {
	// An invalid task-source section fails the whole config load, loudly.
	_, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"

[[tasks.rules]]
repos = ["/w/tend"]
use = "ghost"`))
	if err == nil {
		t.Fatal("expected error for a rule referencing an undefined source")
	}
}

func TestParseSummarizeSection(t *testing.T) {
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "claude"
command = "claude-agent-acp"
enabled = true

[summarize]
backend = "acp"
target_chars = 1500

[summarize.acp]
provider = "claude"
model = "opus"`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Summarize.Backend != summarize.BackendACP || cfg.Summarize.TargetChars != 1500 {
		t.Fatalf("parsed summarize = %+v", cfg.Summarize)
	}
	if cfg.Summarize.ACP.Provider != "claude" || cfg.Summarize.ACP.Model != "opus" {
		t.Fatalf("parsed summarize.acp = %+v", cfg.Summarize.ACP)
	}
}

func TestSummarizeDefaultsToNone(t *testing.T) {
	// With no [summarize] section the backend defaults to none, so the fallback
	// summarizer is always available.
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Summarize.Backend != summarize.BackendNone {
		t.Errorf("default backend = %q, want none", cfg.Summarize.Backend)
	}
}

func TestSummarizeACPProviderCrossCheck(t *testing.T) {
	// The acp summarizer backend must name an enabled, configured provider — a
	// cross-check the summarize package cannot do on its own.
	cases := map[string]string{
		"unknown provider": `[[acp.providers]]
id = "claude"
command = "claude-agent-acp"
enabled = true
[summarize]
backend = "acp"
[summarize.acp]
provider = "ghost"`,
		"disabled provider": `[[acp.providers]]
id = "codex"
command = "codex-acp"
enabled = false
[summarize]
backend = "acp"
[summarize.acp]
provider = "codex"`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}

func TestParseCompactSection(t *testing.T) {
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "claude"
command = "claude-agent-acp"
enabled = true

[compact]
enabled = true
threshold = 0.9
budget = 1200`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.Compact.Enabled || cfg.Compact.Threshold != 0.9 || cfg.Compact.Budget != 1200 {
		t.Fatalf("parsed compact = %+v", cfg.Compact)
	}
	if got := cfg.Compact.EffectiveThreshold(); got != 0.9 {
		t.Errorf("EffectiveThreshold = %v, want 0.9", got)
	}
}

func TestCompactDefaults(t *testing.T) {
	// With no [compact] section the trigger is off and an unset threshold resolves
	// to the default when the section is later enabled.
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "x"
command = "x-cli"`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Compact.Enabled {
		t.Error("compact should be disabled by default")
	}
	if got := cfg.Compact.EffectiveThreshold(); got != DefaultCompactThreshold {
		t.Errorf("EffectiveThreshold = %v, want default %v", got, DefaultCompactThreshold)
	}
}

func TestParseCompactValidationErrors(t *testing.T) {
	cases := map[string]string{
		"threshold too high": `[[acp.providers]]
id = "x"
command = "a"
[compact]
threshold = 1.5`,
		"negative threshold": `[[acp.providers]]
id = "x"
command = "a"
[compact]
threshold = -0.2`,
		"negative budget": `[[acp.providers]]
id = "x"
command = "a"
[compact]
budget = -1`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := map[string]string{
		"missing id": `[[acp.providers]]
command = "x"`,
		"missing command": `[[acp.providers]]
id = "x"`,
		"duplicate id": `[[acp.providers]]
id = "x"
command = "a"
[[acp.providers]]
id = "x"
command = "b"`,
		"bad cwd_mode": `[[acp.providers]]
id = "x"
command = "a"
cwd_mode = "moon"`,
		"bad sandbox": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "docker"`,
		"bad sandbox_write_mode": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "bwrap"
sandbox_write_mode = "append"`,
		"remote without endpoint": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "remote"
runner_insecure = true`,
		"remote without mtls": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "remote"
runner_endpoint = "h:1"`,
		"remote cert without key": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "remote"
runner_endpoint = "h:1"
runner_cert_file = "/c.pem"`,
		"remote insecure with tls files": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "remote"
runner_endpoint = "h:1"
runner_insecure = true
runner_ca_file = "/ca.pem"`,
		"remote inherit cwd": `[[acp.providers]]
id = "x"
command = "a"
cwd_mode = "inherit"
sandbox = "remote"
runner_endpoint = "h:1"
runner_insecure = true`,
		"runner settings without remote": `[[acp.providers]]
id = "x"
command = "a"
runner_endpoint = "h:1"`,
		"runner worker socket relative": `[[acp.providers]]
id = "x"
command = "a"
sandbox = "remote"
runner_endpoint = "h:1"
runner_insecure = true
runner_worker_socket = "rel/w.sock"`,
		"runner tend command without remote": `[[acp.providers]]
id = "x"
command = "a"
runner_tend_command = "/usr/bin/tend"`,
		"unknown key": `[[acp.providers]]
id = "x"
command = "a"
bogus = 1`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}

func TestEnabledProviders(t *testing.T) {
	cfg, err := Parse([]byte(`[[acp.providers]]
id = "on"
command = "a"
enabled = true
[[acp.providers]]
id = "off"
command = "b"
enabled = false`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	enabled := cfg.EnabledProviders()
	if len(enabled) != 1 || enabled[0].ID != "on" {
		t.Errorf("EnabledProviders = %+v, want [on]", enabled)
	}
}

func TestProviderCommand(t *testing.T) {
	p := Provider{
		ID:      "codex",
		Command: "codex",
		Args:    []string{"acp"},
		Env:     []string{"TEND_TEST=1"},
		CwdMode: CwdWorkspace,
	}
	cmd := p.LaunchCommand("/repo")
	if cmd.Path != "codex" || !slices.Equal(cmd.Args, []string{"acp"}) {
		t.Errorf("cmd = %+v", cmd)
	}
	if cmd.Dir != "/repo" {
		t.Errorf("Dir = %q, want /repo", cmd.Dir)
	}
	if !slices.Contains(cmd.Env, "TEND_TEST=1") {
		t.Error("Env missing the provider's entry")
	}
	if len(cmd.Env) != len(os.Environ())+1 {
		t.Errorf("Env len = %d, want ambient+1 (%d)", len(cmd.Env), len(os.Environ())+1)
	}

	// inherit mode: no working directory override, no env override.
	inherit := Provider{ID: "x", Command: "x", CwdMode: CwdInherit}.LaunchCommand("/repo")
	if inherit.Dir != "" {
		t.Errorf("inherit Dir = %q, want empty", inherit.Dir)
	}
	if inherit.Env != nil {
		t.Errorf("inherit Env = %v, want nil (inherit ambient)", inherit.Env)
	}
}

// TestDefaultsIncludeAgy pins the built-in Antigravity provider: agy speaks ACP
// through its acp subcommand and, like the other defaults, runs one turn per
// process unless a user opts into concurrent_turns.
func TestDefaultsIncludeAgy(t *testing.T) {
	want := Provider{ID: "agy", Command: "agy", Args: []string{"acp"}, CwdMode: CwdWorkspace, Enabled: true}
	tests := []struct {
		name      string
		providers []Provider
	}{
		{name: "DefaultProviders", providers: DefaultProviders()},
		{name: "DefaultConfig", providers: DefaultConfig().ACP.Providers},
		{name: "DefaultConfig enabled", providers: DefaultConfig().EnabledProviders()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := slices.IndexFunc(tt.providers, func(p Provider) bool { return p.ID == "agy" })
			if i < 0 {
				t.Fatal("agy provider not present")
			}
			if got := tt.providers[i]; !reflect.DeepEqual(got, want) {
				t.Errorf("agy = %+v, want %+v", got, want)
			}
		})
	}
	if DefaultConfig().ConcurrentTurnsFor("agy") {
		t.Error("default agy should not take concurrent turns")
	}
}

// TestParseConcurrentTurns covers the concurrent_turns provider flag: it
// defaults to false, decodes when set, and ConcurrentTurnsFor reports it (false
// for unknown providers and a nil config).
func TestParseConcurrentTurns(t *testing.T) {
	cfg, err := Parse([]byte(`
[[acp.providers]]
id = "agy"
command = "agy"
args = ["acp", "--process-per-session"]
concurrent_turns = true

[[acp.providers]]
id = "claude"
command = "claude-agent-acp"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tests := []struct {
		cfg  *Config
		id   string
		want bool
	}{
		{cfg: cfg, id: "agy", want: true},
		{cfg: cfg, id: "claude", want: false},
		{cfg: cfg, id: "missing", want: false},
		{cfg: nil, id: "agy", want: false},
	}
	for _, tt := range tests {
		if got := tt.cfg.ConcurrentTurnsFor(api.ProviderID(tt.id)); got != tt.want {
			t.Errorf("ConcurrentTurnsFor(%q) nilcfg=%v = %v, want %v", tt.id, tt.cfg == nil, got, tt.want)
		}
	}
}

// TestConfigExampleParses keeps the shipped config.example.toml valid and pins
// its documented agy entry.
func TestConfigExampleParses(t *testing.T) {
	cfg, err := ParseFile("../../config.example.toml")
	if err != nil {
		t.Fatalf("config.example.toml: %v", err)
	}
	agy, ok := cfg.Provider("agy")
	if !ok {
		t.Fatal("config.example.toml has no agy provider")
	}
	if agy.Command != "agy" || !slices.Equal(agy.Args, []string{"acp"}) || agy.ConcurrentTurns {
		t.Errorf("example agy = %+v", agy)
	}
}

func TestParseSandboxFields(t *testing.T) {
	cfg, err := Parse([]byte(`
[[acp.providers]]
id = "default"
command = "a"

[[acp.providers]]
id = "local-explicit"
command = "a"
sandbox = "none"

[[acp.providers]]
id = "bwrap-ro"
command = "a"
sandbox = "bwrap"
sandbox_write_mode = "ro"

[[acp.providers]]
id = "bwrap-rw"
command = "a"
sandbox = "bwrap"
sandbox_write_mode = "rw"

[[acp.providers]]
id = "remote"
command = "a"
sandbox = "remote"
runner_endpoint = "runner.example:7443"
runner_cert_file = "/c.pem"
runner_key_file = "/k.pem"
runner_ca_file = "/ca.pem"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	cases := []struct {
		id        string
		wantMode  SandboxMode
		wantWrite SandboxWriteMode
	}{
		{"default", SandboxNone, ""},
		{"local-explicit", SandboxNone, ""},
		{"bwrap-ro", SandboxBwrap, SandboxWriteRO},
		{"bwrap-rw", SandboxBwrap, SandboxWriteRW},
		{"remote", SandboxRemote, ""},
	}
	if p, _ := cfg.Provider("remote"); p.RunnerEndpoint != "runner.example:7443" || p.RunnerCAFile != "/ca.pem" || p.RunnerCertFile != "/c.pem" || p.RunnerKeyFile != "/k.pem" || p.RunnerInsecure {
		t.Errorf("remote runner fields = %+v", p)
	}
	for _, tc := range cases {
		p, ok := cfg.Provider(tc.id)
		if !ok {
			t.Fatalf("missing provider %q", tc.id)
		}
		if p.Sandbox != tc.wantMode {
			t.Errorf("%s: Sandbox = %q, want %q", tc.id, p.Sandbox, tc.wantMode)
		}
		if p.EffectiveSandbox() != tc.wantMode {
			t.Errorf("%s: EffectiveSandbox = %q, want %q", tc.id, p.EffectiveSandbox(), tc.wantMode)
		}
		if p.SandboxWriteMode != tc.wantWrite {
			t.Errorf("%s: SandboxWriteMode = %q, want %q", tc.id, p.SandboxWriteMode, tc.wantWrite)
		}
	}

	// Programmatic Provider with zero Sandbox resolves to SandboxNone.
	if got := (Provider{ID: "p"}).EffectiveSandbox(); got != SandboxNone {
		t.Errorf("zero Provider.EffectiveSandbox() = %q, want %q", got, SandboxNone)
	}
}

func TestRunnerTendCommandAndSocketDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
[[acp.providers]]
id = "dflt"
command = "a"
sandbox = "remote"
runner_endpoint = "h:1"
runner_insecure = true

[[acp.providers]]
id = "custom"
command = "a"
sandbox = "remote"
runner_endpoint = "h:1"
runner_insecure = true
runner_tend_command = "/opt/tend/bin/tend"
runner_worker_socket = "/var/run/tend/w.sock"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	d, _ := cfg.Provider("dflt")
	if d.EffectiveRunnerTendCommand() != "tend" || d.EffectiveRunnerWorkerSocket() != SandboxWorkerSocket {
		t.Errorf("defaults = %q, %q", d.EffectiveRunnerTendCommand(), d.EffectiveRunnerWorkerSocket())
	}
	c, _ := cfg.Provider("custom")
	if c.EffectiveRunnerTendCommand() != "/opt/tend/bin/tend" || c.EffectiveRunnerWorkerSocket() != "/var/run/tend/w.sock" {
		t.Errorf("custom = %q, %q", c.EffectiveRunnerTendCommand(), c.EffectiveRunnerWorkerSocket())
	}
}
