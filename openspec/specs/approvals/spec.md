# approvals Specification

> Living spec: current observable behavior of the daemon approval gate, RPCs, and ACP
> permission routing in `tend`. Updated by folding OpenSpec changes in the same PR as
> code changes; Git history is its record. Mechanism lives in code and design docs;
> permanent rules live in ADRs.

## Purpose

Supervise mutating agent actions (`file_edit`, `pane_open`, `pane_run`, `agent_tool`)
and outside-worktree reads (`filesystem_access`) through one durable, workspace-wide
approval gate in `tendd`.

## Requirements

### Requirement: Workspace-wide live delivery and durable snapshot
The daemon SHALL publish `approval_requested` and `approval_resolved` events on the
repo-wide workspace stream (`ScopeWorkspace`) and SHALL serve the full pending set from
`approval.list` (open to all clients including read-only observers, optionally filtered
by `session_id`). It SHALL NOT deliver approvals on session streams or `prompt.raise`
(which is reserved for attach-scoped clarification prompts).
(Constrained by: G-0003 R1, G-0003 R2, G-0003 R3, G-0003 R4)

#### Scenario: Any workspace subscriber observes a pending approval
- **WHEN** an agent requests a gated mutation in a session that no client has attached to
- **THEN** `tendd` emits `approval_requested` on `workspace:<id>`
- **AND** `approval.list` returns the pending approval with its full detail

#### Scenario: Reconnecting client recovers missed events
- **WHEN** a client disconnects while an approval is raised and later reconnects
- **THEN** calling `approval.list` returns the still-pending approval

### Requirement: Prompt-capable resolution, state guards, and mutual exclusion
`approval.respond` SHALL require a registered client with `prompt_capable: true`
(returning `1006 not_prompt_capable` otherwise) and SHALL reject unknown or
already-resolved approval IDs with `InvalidParams`. `approvals.Gate.Request` SHALL
require the session to be `running` (`running` → `waiting_approval` → `running`). If a
session leaves `waiting_approval` before resolution, `approval.respond` SHALL refuse
the decision and evict the approval. Single-authority `claim(id)` SHALL ensure exactly
one of resolution or eviction fires per approval.
(Constrained by: G-0003 R2, G-0004 R2)

#### Scenario: Observer client cannot approve or deny
- **WHEN** a client registered with `prompt_capable: false` calls `approval.respond`
- **THEN** `tendd` returns `1006 not_prompt_capable` and leaves the approval pending

### Requirement: No TTL and eviction on turn death
The daemon SHALL NOT auto-expire pending approvals after a timeout, and SHALL leave
`expires_at` unset. When the turn holding a pending approval is cancelled or ends, the
daemon SHALL evict the approval and emit `approval_resolved` with `approved: false` and
the cancellation cause in `reason`. Resuming a session SHALL raise a fresh approval
with a new ID if it re-reaches a gated action.
(Constrained by: G-0004 R1, G-0004 R2, G-0004 R3)

#### Scenario: Turn cancelled while approval is pending
- **WHEN** `agent.cancel` or provider exit terminates a turn blocked on an approval
- **THEN** `tendd` emits `approval_resolved` on `workspace:<id>` with `approved: false` and a non-empty `reason`
- **AND** `approval.list` no longer includes that approval

### Requirement: Native ACP permission bridging and artifact emission
`acp.PermissionRouter` SHALL intercept inbound ACP `session/request_permission`
requests ahead of `Normalizer`, gate them on `approvals.Gate` bound to the active turn
context as `agent_tool` approvals (`tool_call_id`, `title`, `tool_kind`, `raw_input`),
and map approve → `selected` (`allow_once` or first `allow*`), deny → `reject_once`
(or first `reject*`), and eviction/malformed/unknown-session → `cancelled`. When an
approved native `Write`, `Edit`, or `MultiEdit` targets a symlink-resolved path inside
`worktree_root`, `tendd` SHALL best-effort emit `artifact_written` on the session
stream. (Constrained by: G-0003 R1, G-0004 R2)

#### Scenario: Native provider Write tool routes through the workspace approval gate
- **WHEN** a provider sends ACP `session/request_permission` for a `Write` tool call inside the worktree and a prompt-capable client approves it
- **THEN** `tendd` replies `{outcome: {outcome: "selected", optionId: <allow>}}` and emits `artifact_written` on the session stream

### Requirement: Approval, not task association, gates mutations
The daemon SHALL gate `file.write`, `file.patch`, `file.apply_change_set`,
agent-initiated `pane.open` (when `session_id` is set; user-initiated `pane.open`
without `session_id` is ungated), and `pane.run` through the approval gate regardless
of whether the session has a bound task. (Constrained by: T-0002 R1, T-0002 R2, T-0002 R3)

#### Scenario: Task-less session requests a file edit or command run
- **WHEN** a session without a bound task calls `file.apply_change_set` or `pane.run`
- **THEN** `tendd` raises a pending approval rather than rejecting for lack of a task

### Requirement: Outside-worktree read consent and write hard-deny
The daemon SHALL gate outside-worktree reads (`file.read` with `mode: "read"`, and all
6 `lsp.*` reads with `mode: "diagnostics"`) behind a `filesystem_access` approval when
a prompt-capable client is connected, re-verifying the symlink-resolved target before
reading, and SHALL hard-deny outside-worktree reads when no prompt-capable client is
connected. Configured `extra_readable_roots` SHALL default to empty. Outside-worktree
writes SHALL always hard-deny. (Constrained by: G-0005 R1, G-0005 R2, G-0005 R3, G-0005 R4, G-0005 R5)

#### Scenario: Headless session attempts an outside-worktree read
- **WHEN** no prompt-capable client is registered and `file.read` targets a path outside the worktree
- **THEN** `tendd` returns `ErrOutsideWorkspace` without raising an approval

#### Scenario: Outside-worktree write is always refused
- **WHEN** `file.write` or `file.apply_change_set` targets a path resolving outside the worktree
- **THEN** `tendd` rejects the mutation without raising an approval
