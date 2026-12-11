# daemon-and-workspace Specification

> Living spec: current observable behavior of `tendd` socket lifecycle, config loading,
> version handshake, client registration, and workspace resolution in `tend`. Updated
> by folding OpenSpec changes in the same PR as code changes; Git history is its record.

## Purpose

Provide a single local-first, non-HTTP daemon (`tendd`) over a secure Unix domain
socket with strict contract version negotiation, stable client identity tracking, and
git-worktree-aware workspace resolution.

## Requirements

### Requirement: Secure singleton Unix socket startup and strict config loading
`tendd` SHALL listen on `$XDG_RUNTIME_DIR/tend/tend.sock` (fallback
`<tmp>/tend-<uid>/tend.sock`) and a distinct `--worker-socket` (`TEND_WORKER_SOCKET`,
default `worker.sock` in the same runtime dir), refusing startup if both resolve to
the same path. Missing runtime directories SHALL be created `0700`; existing symlink,
non-directory, non-user-owned, or group/other-accessible directories SHALL be refused
without mutating permissions. Active existing sockets (200ms dial check) SHALL cause a
second `tendd` to log and exit `0`; stale user-owned sockets SHALL be reclaimed and
created `0600`. `tendd` SHALL never serve HTTP. Config lookup (`$TEND_CONFIG`,
`$XDG_CONFIG_HOME/tend/config.toml`, `~/.config/tend/config.toml`) SHALL use built-in
defaults when absent, replace defaults when present, and fail startup on malformed
TOML or unknown keys. (Constrained by: G-0006 R1, G-0007 R1, G-0007 R3)

#### Scenario: Second daemon exits cleanly when socket is live
- **WHEN** `tendd` starts while another `tendd` instance is accepting connections on `tend.sock`
- **THEN** the second process logs that a daemon is already running and exits `0` without disrupting the live socket

#### Scenario: Insecure runtime directory is refused
- **WHEN** the runtime socket directory is a symlink or has group/other permissions
- **THEN** `tendd` refuses to start and does not chmod or remove the directory

### Requirement: Reject-at-handshake version negotiation and schema validation
`daemon.hello` SHALL return the daemon's current method-set versions
(`plugin_to_daemon`, `daemon_to_editor`, `daemon_to_client`) and a random 16-byte hex
`daemon_epoch`. When `required` versions are supplied, `tendd` SHALL reject any
non-empty set whose major version differs or where `have < required`. Incoming RPC
params SHALL be validated against the schemas generated from `api/`.
(Constrained by: G-0002 R1, G-0002 R2, G-0002 R3)

#### Scenario: Client requiring an incompatible major version is rejected
- **WHEN** a client sends `daemon.hello` with `required.daemon_to_client = "0.13.0"` against a `1.x` daemon
- **THEN** `tendd` returns a version incompatibility error instead of degrading silently

### Requirement: Stable client identity and ownership-checked cleanup
`client.register` SHALL require a non-empty `client_id` and valid `role` (`editor` |
`observer`), capture the connection as a reverse RPC caller, and replace any prior
entry for the same `client_id`. On disconnect, cleanup SHALL remove the entry and
release editor bindings / session attachments only if the disconnecting connection
still owns that `client_id`. (Constrained by: G-0006 R3, G-0007 R1)

#### Scenario: Stale disconnect does not evict a reconnected client
- **WHEN** a client reconnects and re-registers the same `client_id` before the old socket closes
- **THEN** closing the old socket leaves the new registration, editor bindings, and attachments intact

### Requirement: Git common-dir workspace identity and ephemeral read-only fallback
`workspace.open` SHALL resolve directories inside git via symlink-canonical
`--git-common-dir` as `workspace_id` (shared across linked worktrees, distinct across
separate clones) and `--show-toplevel` as `worktree_root` + 12-hex-char SHA-256
`worktree_id`. Directories outside git SHALL open as ephemeral read-only workspaces
(`workspace_id: "ephemeral:<canonical-path>"`, `ephemeral: true`). `workspace.current`
before any `workspace.open` on the connection SHALL return `1005 no_active_workspace`.
(Constrained by: G-0005 R3)

#### Scenario: Linked git worktrees share one workspace identity
- **WHEN** two sessions open different linked worktrees of the same git repository
- **THEN** `workspace.open` returns the same `workspace_id` with distinct `worktree_root` and `worktree_id` values

#### Scenario: Directory outside git opens as ephemeral read-only workspace
- **WHEN** `workspace.open` targets a directory not inside a git repository
- **THEN** `tendd` returns `ephemeral: true` and `workspace_id` prefixed with `ephemeral:`
