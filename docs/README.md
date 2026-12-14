# TEND Documentation

**TEND (Tasked Editor-Native Delegation)** is a local-first, supervised,
terminal-native agentic IDE built around one durable Go daemon (`tendd`) and multiple
peer clients:

- **[`tend`](https://github.com/dusto/tend)** (this repo) — the `tendd` daemon, `tend`
  CLI & standalone TUI/Kitty panels, `tend mcp` editor-tools bridge, and remote
  `tend-runner` server.
- **[`tend.nvim`](https://github.com/dusto/tend.nvim)** — primary Neovim client (chat,
  tool-call blocks, diffs, approvals, Document-First Collab Mode, and editor services).
- **[`tend-ui`](https://github.com/dusto/tend-ui)** — optional standalone webview client
  for rich session timelines, inline artifacts, approvals, sandboxed HTML/SVG previews,
  and live collaborative Markdown previews.

All local clients speak bidirectional JSON-RPC 2.0 over a local Unix socket
(`$XDG_RUNTIME_DIR/tend/tend.sock`), so sessions outlive editor restarts and can be
observed or controlled from multiple clients at once.

## Guides

| Guide | What it covers |
|-------|----------------|
| [Getting Started](getting-started.md) | Install `tendd`/`tend`, an ACP provider, `tend.nvim`, and optional `tend-ui`; run your first supervised session |
| [Configuration](configuration.md) | `config.toml` setup for ACP providers, beads task sources, shared memory stores, summarization, and compaction |
| [Daily Workflow](daily-workflow.md) | Sessions, selector axes, prompt context, approvals & outside-worktree consent, diffs, workspace memory, beads tasks, and compaction/resume |
| [Document Collaboration](doc-collab.md) | Live multi-agent Markdown editing in Neovim (`@tend` directives, `staged`/`direct`/`gated` modes, `doc_*` MCP tools) and live `tend-ui` preview |
| [Optional Surfaces & Sandboxing](surfaces-and-sandboxing.md) | Standalone TUI shells, Kitty panels & `external_surfaces`, `tend-ui` webview & preview sandbox, Linux `bwrap` sandboxing, and remote Kubernetes + `gVisor` `tend-runner` |

## Client & reference documentation

- **Neovim client (`tend.nvim`)**:
  [README](https://github.com/dusto/tend.nvim#readme) and built-in vimdoc
  (`:help tend.txt`) for Neovim installation, `:Tend*` commands, keymaps, highlight
  groups, and `external_surfaces`.
- **Rich webview surface (`tend-ui`)**:
  [README](https://github.com/dusto/tend-ui#readme) for GTK3/WebKitGTK prerequisites,
  build/run, and webview controls.
- **Wire protocol reference (generated)**: [Daemon JSON-RPC API (`docs/api.md`)](api.md).
- **Remote runner deployment**: [Kubernetes + gVisor manifests (`deploy/k8s/README.md`)](../deploy/k8s/README.md)
  and [`config.example.toml`](../config.example.toml).
