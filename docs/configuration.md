# Configuration (`config.toml`)

`tendd` reads a single TOML configuration file from the first path that exists:

1. `$TEND_CONFIG`
2. `$XDG_CONFIG_HOME/tend/config.toml`
3. `~/.config/tend/config.toml`

If no file is present, `tendd` uses built-in defaults (`claude`, `codex`, `kiro`,
`agy`). **Providing a config file replaces the built-in defaults**—list every provider
you want available. A malformed or invalid config causes `tendd` to exit with an error
instead of silently falling back.

Start from the annotated [`config.example.toml`](../config.example.toml) in the repo
root.

## ACP providers (`[[acp.providers]]`)

Any ACP-compatible agent is configured declaratively without per-provider code:

```toml
[[acp.providers]]
id = "claude"
command = "claude-agent-acp"
cwd_mode = "workspace"      # "workspace" (worktree root) | "inherit"
enabled = true
```

Common options:

- `args` — extra CLI arguments (for example `args = ["acp"]` or
  `args = ["acp", "--process-per-session"]` for `agy`).
- `env` — `KEY=value` entries appended to the daemon environment (for sandboxed
  providers, the environment is scrubbed to a safe allowlist plus these entries).
- `concurrent_turns = true` — enable only for providers that isolate concurrent turns
  inside one process (e.g. `agy` with `--process-per-session`); otherwise `tendd` pools
  separate processes per `{workspace, provider}` for parallel turns.
- `sandbox` — `"none"` (default), `"bwrap"` (Linux `bubblewrap` local sandbox; requires
  `bwrap` on `PATH` and `cwd_mode = "workspace"`), or `"remote"` (outbound gRPC + mTLS
  to `tend-runner`). See [`config.example.toml`](../config.example.toml) for all
  `sandbox_*` and `runner_*` fields.

## Task sources (`[[tasks.sources]]` and `[[tasks.rules]]`)

Map repositories to a [beads](https://github.com/gastownhall/beads) (`bd`) backlog
explicitly, or let a repo use its own in-tree `.beads/` directory by default (repos
without a rule or `.beads/` simply have an empty task queue):

```toml
[[tasks.sources]]
name = "tend"
type = "beads"
dir  = "/home/you/work/tend-workspace/tend-planning"
labels = ["repo:tend"]      # optional: scope to one repo slice of a shared backlog

[[tasks.rules]]
repos = ["/home/you/work/tend-workspace/tend"]
use   = "tend"
```

Rules match by exact repository root (`repos`) or parent directory prefix (`under`),
with exact `repos` matches taking precedence over `under`.

## Memory sources (`[[memory.sources]]` and `[[memory.rules]]`)

By default each workspace stores Markdown memories and steering notes under
`<repo>/.tend/memory`. To share one memory store across multiple repositories, map them
using the same `repos`/`under` rule syntax:

```toml
[[memory.sources]]
name = "shared"
type = "file"
dir  = "/home/you/work/tend-workspace/tend-memory"

[[memory.rules]]
under = ["/home/you/work/tend-workspace"]
use   = "shared"
```

You can also import existing instruction/memory files into TEND memory via the CLI:

```sh
tend memory import --dry-run
tend memory import
```

## Summarization (`[summarize]`)

Controls how `tendd` condenses injected steering/memory, compacted transcripts, and
resume seeds to `target_chars` (default `2000`):

```toml
[summarize]
backend = "local"           # "none" (default) | "local" | "acp"
target_chars = 2000

[summarize.local]
command = "ollama"
args    = ["run", "llama3.2"]
```

- `none` (default): deterministic truncation (always works offline).
- `local`: pipes the summarization prompt to `command`'s stdin and reads its stdout.
- `acp`: *not yet implemented* — currently degrades to deterministic fallback with a
  warning.

## Context compaction (`[compact]`)

Off by default (`enabled = false`). When enabled, if a provider reports context fullness
above `threshold` (default `0.85`), `tendd` compacts both the agent's context (forwarding
`/compact` when advertised, else `/clear`) and the daemon's transcript log
non-destructively:

```toml
[compact]
enabled   = true
threshold = 0.85
budget    = 0               # 0 = use [summarize].target_chars
```
