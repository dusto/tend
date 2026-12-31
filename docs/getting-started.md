# Getting Started with TEND

This guide walks through installing the `tend` daemon and CLI, configuring an ACP
provider, connecting Neovim (`tend.nvim`), running your first supervised session, and
optionally attaching `tend-ui` or terminal panels.

## Prerequisites

- **OS:** Linux or macOS (`amd64` and `arm64`; `bubblewrap` local sandboxing is Linux-only).
- **Go 1.26+** if building from source (not needed when using prebuilt release archives).
- **Neovim 0.12+** for [`tend.nvim`](https://github.com/dusto/tend.nvim) (uses built-in
  `vim.pack`).
- **At least one ACP-compatible agent CLI** (for example `claude-agent-acp`,
  `codex-acp`, `agy`, or `kiro`).
- *(Optional, for `tend-ui`)* Prebuilt binaries are published for Linux and macOS
  (`amd64` and `arm64`; Linux needs GTK 3 and WebKitGTK 4.1 runtime libraries). Building
  from source additionally requires Go 1.26+ with cgo, `gcc`, and the GTK 3 / WebKitGTK 4.1
  dev packages.

## 1. Install `tendd` and `tend`

TEND ships two local binaries: `tendd` (the durable daemon) and `tend` (the CLI, TUI
panels, and `tend mcp` bridge).

**Prebuilt binaries (recommended):** Download the archive for your OS and architecture
(`linux_amd64`, `linux_arm64`, `darwin_amd64`, or `darwin_arm64`) plus `checksums.txt`
from [GitHub Releases](https://github.com/dusto/tend/releases), verify integrity and
SLSA build provenance, and extract `tendd` and `tend` onto your `PATH`:

```sh
# Verify SHA-256 checksum and GitHub build provenance attestation
sha256sum -c --ignore-missing checksums.txt
gh attestation verify tend_<ver>_<os>_<arch>.tar.gz --repo dusto/tend

# Extract both binaries onto your PATH
tar -xzf tend_<ver>_<os>_<arch>.tar.gz -C ~/.local/bin tendd tend
```

**From source with Go 1.26+:**

```sh
go install github.com/dusto/tend/cmd/tendd@latest
go install github.com/dusto/tend/cmd/tend@latest
```

Make sure `$(go env GOPATH)/bin` is on your `PATH`, and verify both binaries resolve:

```sh
command -v tendd tend
```

> Keeping `tend` on `tendd`'s `PATH` (or beside `tendd`) is required so ACP agents can
> automatically spawn `tend mcp` for supervised editor tools (`read_buffer`,
> `open_buffer`, `write_buffer`, `edit_buffer`).

## 2. Install an ACP provider

Without a config file, `tendd` includes built-in provider entries for `claude`, `codex`,
`kiro`, and `agy`. Installing `claude-agent-acp` is the quickest default path (it uses
your existing Claude authentication):

```sh
npm i -g @agentclientprotocol/claude-agent-acp
command -v claude-agent-acp
```

To customize providers or enable others (`codex-acp`, `agy acp`, `kiro`, or sandboxed
variants), see [Configuration](configuration.md).

## 3. Start the daemon

```sh
tendd
```

`tendd` is a singleton per user and listens on `$XDG_RUNTIME_DIR/tend/tend.sock` (plus
a scoped `worker.sock` for sandboxed MCP bridges). Verify the daemon is reachable from
another terminal:

```sh
tend ps
```

## 4. Install and connect `tend.nvim`

Add `tend.nvim` to your Neovim 0.12+ `init.lua`:

```lua
vim.pack.add({ "https://github.com/dusto/tend.nvim" })
require("tend").setup({})
```

To pin a specific release tag from
[`tend.nvim` Releases](https://github.com/dusto/tend.nvim/releases):

```lua
vim.pack.add({
  { src = "https://github.com/dusto/tend.nvim", version = "v0.1.0" },
})
require("tend").setup({})
```

Open Neovim inside any git repository and connect to the daemon:

1. `:TendConnect` — attaches to `tendd` and opens the workspace for the current repo.
2. `:TendSessionNew` — picks an enabled provider and starts a session.
3. `:TendChat` — opens the chat and prompt windows.

See [`tend.nvim`](https://github.com/dusto/tend.nvim#readme) and `:help tend.txt` for
keymaps, `<Plug>` bindings, and plugin integrations.

## 5. Run your first supervised edit

Send a prompt in `:TendChat` asking the agent to inspect and edit a file:

- **Reads prefer live buffers** so the agent sees unsaved edits in Neovim.
- **Mutations are approval-gated** (no task is required first): file edits, buffer
  writes, and shell commands pause and surface an approval prompt with an inline diff.
- Approve or deny directly in the prompt, or run `:TendApprove` to list pending
  approvals at any time. Pending approvals never expire by TTL; cancelling a turn
  (`:TendStop`) evicts its pending approvals automatically.
- Review changes with `:TendDiff` or `:TendOpenChanges`.
- *(Optional)* Select text and run `:'<,'>TendTaskNew` to turn it into a beads task;
  press `<C-d>` to create it and hand it to a new session on any enabled provider.

## 6. Optional: attach peer clients

Because `tendd` owns sessions and the durable event stream, you can attach additional
peer clients to the same workspace without interrupting Neovim:

- **Rich webview (`tend-ui`):** Download a prebuilt archive (`linux_amd64`,
  `linux_arm64`, `darwin_amd64`, or `darwin_arm64`) from
  [`tend-ui` Releases](https://github.com/dusto/tend-ui/releases) (verify with
  `gh attestation verify tend-ui_<ver>_<os>_<arch>.tar.gz --repo dusto/tend-ui`), or
  build from source (see [`tend-ui` Install & build](https://github.com/dusto/tend-ui#install)).
  On macOS, `tend-ui` currently ships unsigned; clear the quarantine attribute after
  extracting (`xattr -d com.apple.quarantine ./tend-ui`) before first launch. Launch
  from your project directory:

  ```sh
  tend-ui --version
  tend-ui
  ```

  `tend-ui` connects over `tend.sock` (and reconnects automatically if `tendd` starts
  later), rendering the live session timeline, inline artifacts, approvals, sandboxed
  HTML/SVG previews, and live collaborative Markdown previews.

- **Standalone terminal TUI / Kitty panels:**

  ```sh
  tend statusbar          # live one-line status bar
  tend approvals          # interactive approval queue
  tend roster             # live session list
  tend chat               # terminal chat attached to a session
  tend kitty up           # dock/float panels inside Kitty (requires remote control)
  ```

  When another client owns the `approvals` surface, `tend.nvim` automatically defers
  its popup and resumes seamlessly if that client disconnects (`ui.external_surfaces`).

## Troubleshooting

| Symptom | Check |
|---------|-------|
| `:TendConnect` or `tend ps` cannot connect | Confirm `tendd` is running and check its startup log for the socket path (`$XDG_RUNTIME_DIR/tend/tend.sock`). Pass `--socket` to `tend` if overridden. |
| Provider fails to start | Confirm the provider binary (e.g. `claude-agent-acp`, `codex-acp`, `agy`) is on `tendd`'s `PATH`, and check `enabled = true` in `config.toml`. |
| Agent cannot see `read_buffer` / `edit_buffer` MCP tools | Confirm the `tend` binary is on `tendd`'s `PATH` or installed in the same directory as `tendd`. |
| Debugging plugin ↔ daemon RPCs | Run `:TendEvents` inside Neovim to inspect live protocol events. |
