# editor-mcp-and-tools Specification

> Living spec: current observable behavior of editor binding, editor-aware file tools,
> LSP tools, daemon-owned PTY panes, worktree path resolution, and the `tend mcp`
> stdio bridge in `tend`. Updated by folding OpenSpec changes in the same PR as code
> changes; Git history is its record.

## Purpose

Route agent file, LSP, and pane operations through `tendd` to the live bound editor
and worktree with conflict detection, approval supervision, and uniform MCP tool
exposure across all ACP providers.

## Requirements

### Requirement: Session editor binding and reverse RPC routing
`tendd` SHALL route `editor.*` reverse RPCs (`editor.current_buffer`, `read_buffer`,
`write_buffer`, `patch_buffer`, `selection`, `open`, `diff`, `diagnostics`, `symbols`,
`definition`, `references`, `hover`, `code_actions`) exclusively to the session's bound
live `editor`-role client, returning `1003 editor_unavailable` if headless or if the
owner reconnected as an observer. Client disconnect SHALL release active bindings while
retaining `expectedEditor` for identity-checked auto-rebind on reconnect.
(Constrained by: G-0002 R2, G-0007 R1)

#### Scenario: Headless session calls an editor-backed LSP method
- **WHEN** a session with no bound editor invokes `lsp.diagnostics`
- **THEN** `tendd` returns `1003 editor_unavailable`

### Requirement: Editor-aware file tools, change-set atomicity, and worktree bounds
All worktree checks SHALL resolve symlinks (walking to the longest existing ancestor
for not-yet-created leaves) before enforcing boundaries. `file.read` SHALL read from
the live bound editor buffer (`changedtick`) when open or from disk (`content_hash`)
when closed/headless, gating outside-worktree reads behind `filesystem_access` consent
(or hard-denying if headless). `file.open` SHALL stay strictly within the worktree and
return `{open: false}` when headless. `file.write` and `file.patch` SHALL hard-deny
outside-worktree targets, preflight base verification (open↔closed mismatch or stale
base returns `1002 conflict`), raise a `file_edit` approval, re-verify base freshness,
apply (`editor.write_buffer` when open; atomic temp+rename preserving mode when
closed), and emit `artifact_written`. `file.apply_change_set` SHALL preflight all
targets before raising a single `file_edit` approval, apply closed disk files first
with backup/rollback on mid-apply error, and apply open editor buffers last. `file.diff`
SHALL serve the 16 most recent change-set snapshots per session and return
`1007 unknown_change_set` for unknown/evicted IDs.
(Constrained by: G-0005 R1, G-0005 R2, G-0005 R3, G-0005 R4, T-0002 R1)

#### Scenario: Stale base rejects a file edit with conflict
- **WHEN** a buffer changes after a proposal is built so `changedtick` no longer matches on apply
- **THEN** `tendd` returns `1002 conflict` without overwriting the user's newer edits

#### Scenario: Symlink escaping the worktree cannot be written
- **WHEN** `file.write` targets a symlink inside the worktree pointing to `/etc/hosts`
- **THEN** `worktree.ResolvePath` resolves the symlink target and hard-denies the write

### Requirement: Editor-fronted LSP navigation and list-only code actions
All 6 `lsp.*` methods (`diagnostics`, `symbols`, `definition`, `references`, `hover`,
`code_actions`) SHALL route through the bound editor (`1003 editor_unavailable` when
headless). An empty `uri` SHALL resolve `editor.current_buffer` and silently return
empty results if no buffer is open or it lies outside the worktree; an explicit
outside-worktree `uri` SHALL gate behind `filesystem_access` (`mode: "diagnostics"`)
with TOCTOU re-resolution. `lsp.code_actions` SHALL remain list-only (mutations apply
through `file.apply_change_set`). (Constrained by: G-0005 R1, G-0005 R2)

#### Scenario: Empty URI with outside-worktree current buffer does not prompt
- **WHEN** `lsp.diagnostics` is called with empty `uri` while the editor's active buffer is outside the worktree
- **THEN** `tendd` returns an empty diagnostic list without raising a consent prompt or leaking the path

### Requirement: Daemon-owned PTY panes
`tendd` SHALL manage daemon-owned PTYs (`$SHELL` fallback `/bin/sh`) via `pane.open`
(ungated when `session_id` is omitted; `pane_open`-gated when `session_id` is set),
`pane.run` (requires `session_id`, `pane_run`-gated, writes `<command>\n`),
`pane.read` (authoritative scrollback with optional `tail`), `pane.list` (reporting
`view_state: "detached"`), and `pane.close` (terminating the process group), streaming
`pane_output` and `pane_exited` on `pane:<id>`. (Constrained by: T-0002 R1, T-0002 R2)

#### Scenario: User-initiated pane open does not require approval while agent-initiated does
- **WHEN** `pane.open` is called with `session_id` set
- **THEN** `tendd` raises a `pane_open` approval before spawning the shell

### Requirement: Uniform MCP stdio bridge (`tend mcp`) and bridge token resolution
`tend mcp` SHALL speak MCP `2025-06-18` over stdio (32 MiB max line), handshake
`tendd` requiring `plugin_to_daemon >= 0.31.0`, advertise 9 uniform tools
(`read_buffer`, `open_buffer`, `write_buffer`, `edit_buffer`, `doc_outline`,
`doc_read_section`, `doc_write_section`, `doc_post_comment`, `doc_set_status`), resolve
its 16-byte hex `--bridge` token lazily via `mcp.resolve` (rejecting unknown tokens or
ended sessions with `InvalidParams`), validate required args with pointer decoding,
and report human approval denial on supervised writes as normal text (`"not applied:
..."`) rather than an MCP protocol error.
(Constrained by: G-0006 R1, G-0007 R3, T-0001 R1, T-0001 R2, T-0001 R3)

#### Scenario: Ended session bridge token is rejected
- **WHEN** a `tend mcp` bridge calls `mcp.resolve` after `agent.stop` has ended its session
- **THEN** `tendd` rejects the token with `InvalidParams`
