# tend

**TEND** — Tasked Editor-Native Delegation. A local-first, supervised Neovim AI work
system: a durable Go daemon (`tendd`), CLI & TUI panels (`tend`), and remote runner
(`tend-runner`) that own ACP provider processes, sessions, a multiplexed durable event
bus, approvals, document collaboration, and editor/pane/LSP tool services.

Neovim is the primary UX via [`tend.nvim`](https://github.com/dusto/tend.nvim), with an
optional rich webview surface via [`tend-ui`](https://github.com/dusto/tend-ui) and
standalone terminal/Kitty panels. Local clients communicate with `tendd` over a
bidirectional JSON-RPC 2.0 Unix socket.

## Documentation

Start with the **[TEND User Documentation Hub](docs/README.md)**:

- **[Getting Started](docs/getting-started.md)** — full install (`tendd`, `tend`, ACP
  providers, `tend.nvim`, optional `tend-ui`) and your first supervised session.
- **[Configuration](docs/configuration.md)** — `config.toml` for providers, beads task
  sources, memory stores, summarization, and compaction.
- **[Daily Workflow](docs/daily-workflow.md)** — sessions, prompt context, approvals &
  outside-worktree consent, diffs, workspace memory, optional beads tasks, and
  compaction/resume.
- **[Document Collaboration](docs/doc-collab.md)** — live multi-agent Markdown editing
  in Neovim (`@tend` directives, `staged`/`direct`/`gated`) with live `tend-ui` preview.
- **[Optional Surfaces & Sandboxing](docs/surfaces-and-sandboxing.md)** — standalone
  TUI/Kitty panels, `tend-ui` webview & preview sandbox, Linux `bwrap` sandboxing, and
  remote Kubernetes + `gVisor` `tend-runner`.
- **[Daemon JSON-RPC API Reference](docs/api.md)** — machine-generated wire contract
  reference.
- **[Remote Runner Deployment](deploy/k8s/README.md)** — Kubernetes + `gVisor` manifests
  for `tend-runner`.

## Install

`tend` ships two local binaries: `tendd` (the daemon) and `tend` (the CLI, TUI/Kitty
panels, and `tend mcp` bridge).

**Prebuilt binaries.** Download the archive for your OS/arch (Linux or macOS,
amd64 or arm64) from the [Releases](https://github.com/dusto/tend/releases) page
and put `tendd` and `tend` on your `PATH`.

**With Go (1.26+).** Install both from source:

```sh
go install github.com/dusto/tend/cmd/tendd@latest
go install github.com/dusto/tend/cmd/tend@latest
```

This drops `tendd` and `tend` in your `$(go env GOPATH)/bin` (put it on `PATH`).
Replace `@latest` with a tag (e.g. `@v0.1.0`) to pin a released version, or build
from a checkout with `go build -o bin/ ./cmd/tendd ./cmd/tend`.

Releases are cut with GoReleaser — see [RELEASING.md](RELEASING.md).

## Quickstart

1. **Install an ACP provider** (e.g. the default Claude adapter):

   ```sh
   npm i -g @agentclientprotocol/claude-agent-acp
   command -v claude-agent-acp
   ```

   `claude`, `codex`, `kiro`, and `agy` are built-in defaults, so no config file is
   required to get started.

2. **Run the daemon:**

   ```sh
   tendd          # or, from a checkout: go run ./cmd/tendd
   ```

   `tendd` is a singleton per user and listens on `$XDG_RUNTIME_DIR/tend/tend.sock`.

3. **Drive it from Neovim** with [`tend.nvim`](https://github.com/dusto/tend.nvim):
   `:TendConnect`, then `:TendSessionNew` → `:TendChat`. Mutating actions surface as
   approval-gated diffs automatically (tasks via `:TendTaskNew` / `:TendTaskPick` are
   optional).

For full setup including `tend-ui`, terminal panels, and `config.toml`, see
[Getting Started](docs/getting-started.md) and [Configuration](docs/configuration.md).

## Editor tools for agents

TEND is **editor-fronted**: an agent's file reads and edits go *through* the daemon to
your Neovim buffers, so an edit shows up as a diff and waits for your approval instead
of scribbling on disk. For agents that speak ACP's client filesystem calls (Claude,
Codex) that happens automatically. For agents that do their own file I/O (such as Kiro),
`tendd` also exposes editor and document-collaboration operations as **MCP tools**
automatically per session:

- **`read_buffer`** — read a file as the editor sees it (live buffer when open, else disk).
- **`open_buffer`** — open a file in your editor (non-mutating).
- **`write_buffer`** / **`edit_buffer`** — propose supervised buffer edits that route
  through the same change-set → approval diff flow.

No manual setup is required: `tendd` declares the MCP server to the agent automatically
and the agent spawns `tend mcp`. The only requirement is that the **`tend` binary is
reachable** (beside `tendd` or on `tendd`'s `PATH`). See [`docs/api.md`](docs/api.md)
for the underlying wire methods.

## Layout

- `cmd/tendd` — daemon entrypoint
- `cmd/tend` — CLI, standalone TUI/Kitty panels, and `tend mcp` bridge
- `cmd/tend-runner` — remote gRPC + mTLS runner server (for Kubernetes + `gVisor`)
- `client/` — shared daemon-socket Go client (`client/clienttest` provides a fake daemon for client tests)
- `internal/rpc` — bidirectional JSON-RPC 2.0 socket server
- `internal/acp` — generic ACP client, provider registry, process pool, and pluggable runners (`Local`, `Bwrap`, `GRPC`)
- `internal/approvals` — workspace-channel approval gate and pending state
- `internal/collab` — live multi-agent document collaboration (`collab.*`, `doc:*`)
- `internal/events` — multiplexed per-stream event bus, durable log, replay, compaction
- `internal/editor` / `internal/files` / `internal/lsp` / `internal/pty` / `internal/mcp` — editor, file, LSP, pane, and MCP tool services
- `internal/memory` / `internal/tasks` — workspace memory/steering and beads task adapter
- `internal/tui` / `internal/term/kitty` — standalone terminal UI shells and Kitty dock/float adapter
- `api/` — single source of truth for the daemon JSON-RPC wire contract (codegen input)
- `proto/tend/runner/v1/` — remote runner gRPC protobuf definitions
- `schemas/` — generated JSON Schemas
- `docs/` — user documentation hub and generated API reference (`docs/api.md`)

## License

MIT — see [LICENSE](LICENSE).
