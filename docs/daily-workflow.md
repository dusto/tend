# Daily Workflow

This guide covers day-to-day supervised work with TEND across `tendd`, the `tend` CLI,
and [`tend.nvim`](https://github.com/dusto/tend.nvim). For installation and
`config.toml` setup, see [Getting Started](getting-started.md) and
[Configuration](configuration.md).

## 1. Managing sessions, providers, and selectors

`tendd` owns provider processes and sessions, so sessions survive Neovim disconnects
and can be observed or controlled from multiple clients.

### Creating, attaching, and stopping sessions

| Action | Neovim (`tend.nvim`) | CLI (`tend`) |
|--------|----------------------|--------------|
| Connect & open current repo workspace | `:TendConnect` | Automatic per command |
| Start a new session (pick provider) | `:TendSessionNew` | `tend chat -p <provider>` |
| Open or toggle the chat widget | `:TendChat` | `tend chat -s <id>` |
| Switch / attach to an existing session | `:TendSessionAttach` (`<localLeader>S`) | `tend ps` / `tend chat -s <id>` |
| Disconnect locally (keeps session running in `tendd`) | `:TendSessionDisconnect` | Close terminal |
| End a session permanently (releases provider process) | `:TendSessionStop` | `tend stop <session-id>` |
| Rename the focused session | `:TendSessionRename` | — |
| Inspect live context usage & token counts | `:TendSessionInfo` | `tend ps --json` |
| Cancel an in-flight turn | `:TendStop` | — |

`tendd` pools provider processes per `{workspace, provider}` (up to 8 per provider),
spreading concurrent sessions across processes automatically so you can run parallel
turns—unless a provider sets `concurrent_turns = true` (such as `agy` with
`--process-per-session`), in which case one process handles multiple sessions
concurrently.

### Switching model, mode, thought level, and persona

Inside `tend.nvim`, three independent selector axes drive the focused session when
advertised by the provider:

- **`<localLeader>m`** — change model (`session.set_model`)
- **`<S-Tab>`** — cycle behavior mode (`session.set_mode`)
- **`<localLeader>t`** — change thought level (`session.set_thought_level`)

To select a persona, run `:TendPersona` (discovered in priority order:
`.tend/personas/` → `.claude/agents` / `.opencode/agent` →
`$XDG_CONFIG_HOME/tend/personas`).

## 2. Authoring prompts and reading transcripts

### Attaching editor context

Attach focused context to your next turn without copy-pasting whole files:

- **Visual selection:** `:'<,'>TendAddSelection` (or bind `<Plug>(tend-add-selection)`)
- **Files:** `:TendAddFile`, `<Plug>(tend-add-file)`, or `@` / `<localLeader>f` inside
  the prompt (uses `rg` → `fd` → `git ls-files` → glob)
- **Diagnostics:** `:TendAddDiagnostics` (buffer or cursor line; `<Plug>(tend-add-buffer-diagnostics)` / `<Plug>(tend-add-line-diagnostics)`)
- **Clipboard images & file drops:** `<localLeader>p` or `<C-v>` pastes images via
  native OS tools (`osascript`, `wl-paste`, `xclip`, or `powershell.exe` on WSL—no
  extra Neovim plugin needed), and pasting/dropping file paths inside the widget
  attaches them automatically

Press `d` on an item in the files, selection, or diagnostics list to remove it before
sending. Attachments clear automatically after submitting a prompt or `/slash` command.

### Slash commands (`/`)

Typing `/` on line 1 of the prompt completes both **daemon built-in commands** and
**provider-advertised slash commands** (daemon built-ins win on name collision):

- Built-in daemon commands: `/tasks`, `/task`, `/claim`, `/comment`, `/close`
- Provider commands: forwarded to the active provider (e.g. `/compact`, `/clear` when
  supported)

### Navigating transcripts and inspecting turns

Inside a `TendChat` buffer:

- **`]]` / `[[`** — jump between Markdown headings (H1–H3)
- **`]t` / `[t`** — jump between tool-call blocks
- **`gi`** — open the **Turn Inspector** float for the turn under the cursor (folded
  sections for `Prompt`, `Context`, `Tokens`, and `Tools & MCP`; `za` toggles folds,
  `q`/`<Esc>` closes)
- Insert-entry keys (`i`, `a`, `o`, `c`, etc.) in non-input panels jump focus straight
  to the prompt in Insert mode

## 3. Approvals, outside-worktree consent, and diffs

Every mutating action (`file_edit`, `pane_open`, `pane_run`, native ACP `agent_tool`
calls, and `tend mcp` `write_buffer`/`edit_buffer`) passes through one uniform
daemon approval gate—**approval, not task association, gates mutations**.

### How approvals behave

- **Workspace-wide delivery:** Approvals broadcast on the workspace stream, so even a
  background/unfollowed session surfaces its pending approval live in Neovim (or any
  other prompt-capable client).
- **No TTL; evicted on turn death:** Pending approvals never silently time out while
  you review them. If you cancel the turn (`:TendStop`) or the provider exits, `tendd`
  evicts the pending approval automatically and closes the float.
- **Durable recovery:** Reconnecting Neovim or running `:TendApprove` always fetches
  the authoritative pending list from `tendd`.
- **Approval float keymaps:** `a` approve · `d` deny · `A` / `D` always allow / always
  deny (only when the agent offers them; the agent keeps the standing rule) · `n` / `p`
  cycle pending approvals · `q` hide float (keeps approval pending).

### Outside-worktree consent boundary

TEND enforces strict boundaries around the active git worktree:

- **Outside-worktree reads** (`file.read` and `lsp.*` lookups) raise a
  `filesystem_access` approval when a prompt-capable client is connected (highlighting
  the symlink-resolved path with an `"outside the worktree"` warning). If no
  prompt-capable client is connected (headless), outside-worktree reads are hard-denied.
- **Outside-worktree writes** are **always hard-denied** without raising an approval.

### Reviewing diffs

- **`:TendDiff`** — review the current change set as read-only snapshots (`native`
  side-by-side split or unified buffer, `mini_diff` with automatic fallback to `native`,
  or a custom renderer via `diff_review.backend`).
- **`:TendOpenChanges`** — load changed files into Neovim buffers and focus the first.
- **`]c` / `[c`** — jump between diff hunks during inline diff preview.

### Editor tools for non-ACP-fs agents (`tend mcp`)

Agents that handle file I/O natively instead of calling ACP filesystem methods (such as
Kiro) automatically receive `tend`'s MCP editor tools (`read_buffer`, `open_buffer`,
`write_buffer`, `edit_buffer`) per session. Edits proposed through `write_buffer` and
`edit_buffer` go through the exact same approval and diff flow—no extra configuration
is needed as long as `tend` is on `tendd`'s `PATH`.

## 4. Workspace memory and steering

TEND keeps prompts lean by injecting only active steering rules and letting agents pull
workspace knowledge on demand via `memory.*` tools.

- **Search & read notes:** `:TendMemory [query]` searches `<repo>/.tend/memory` (or a
  config-mapped directory from `[[memory.sources]]`) and shows full entries in a
  read-only float.
- **Write a note:** `:[range]TendMemoryWrite` opens a centered Markdown form (`# Title`,
  `# Tags`, `# Body`; prefilled from a visual selection if given). Writes save directly
  without an approval prompt.
- **Steering modes:** Memory entries with `apply` frontmatter control auto-injection:
  `always` (every turn), `glob` (when matching files are active, supporting
  `**`/`*`/`?`), or `manual` (pull-only; unrecognized values fail closed to `manual`).
- **Import existing agent instructions:** Import rules from existing harness files
  (`agents`, `claude`, `copilot`, `cursor`, `kiro`) with provenance tracking so
  human-edited memories are never overwritten on re-import:

  ```sh
  tend memory import --dry-run
  tend memory import
  tend memory import -s claude -s cursor
  ```

## 5. Optional beads task tracking

Tasks are optional—you can converse and approve edits in task-less sessions at any
time. When a repo has `.beads/` or matches a `[[tasks.rules]]` entry in `config.toml`
(see [Configuration](configuration.md#task-sources-taskssources-and-tasksrules)):

- **`:[range]TendTaskNew`** — author a task in a Markdown form (`# Title`,
  `# Description`, `# Acceptance criteria`, `# Labels`, `# Priority`). A visual
  selection prefills the title and description (with a deletable `Source:` line).
  `<C-s>` creates the task; `<C-d>` creates it and opens the delegate picker;
  `q`/`<Esc>` cancels.
- **Delegate picker** — lists `+ New session · <provider>` for every provider the
  daemon has enabled (your default first), then the running sessions. The provider you
  pick becomes the default, so `:TendProvider` is optional.
- **`:TendTaskDelegate`** — open the delegate picker for the current task.
- **`:TendTaskPick`** — pick a task from the workspace backlog, then delegate it.
- **`:TendClaim`** — claim the focused task for your configured assignee (default
  `$USER`).
- **Chat slash commands:** `/tasks`, `/task`, `/claim`, `/comment`, `/close`.

## 6. Durability, compaction, and resuming sessions

- **Durable event log:** `tendd` persists workspace, session, pane, and doc streams to
  `<runtime-dir>/events.log` (`fsync` per write). Reconnecting clients replay missed
  events from their cursor automatically.
- **Context compaction:** When `[compact].enabled = true` in `config.toml` and a
  provider reports context fullness at or above `threshold` (default `0.85`), `tendd`
  compacts both sides together—forwarding `/compact` (or `/clear`) if advertised by the
  provider and writing a non-destructive summary record for older daemon transcript
  events (keeping the most recent 256 raw records intact).
- **Resuming across restarts:** `session.resume_seed` reconstructs a budget-condensed
  opening prompt from persisted summaries, recent turns, and `memory.context`, even
  after a daemon restart or ended session.
- **Monitoring:** Check live session status and resource usage (Linux CPU%/RSS) via
  `tend ps` or `:TendSessionInfo`.
