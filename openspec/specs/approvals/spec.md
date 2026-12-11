# approvals Specification

> Living spec: current observable behavior of the daemon approval gate in `tend`.
> Updated by folding OpenSpec changes in the same PR as code changes; Git history is
> its record. Mechanism lives in code and design docs; permanent rules live in ADRs.

## Purpose

Supervise mutating agent actions (file writes/edits, pane command execution, native
provider tool permissions) and outside-worktree reads through a durable, workspace-wide
approval gate in `tendd`.

## Requirements

### Requirement: Workspace-wide live delivery and durable snapshot
The daemon SHALL publish `approval_requested` and `approval_resolved` events on the
repo-wide workspace stream (`ScopeWorkspace`) and SHALL serve the full pending set from
`approval.list`. It SHALL NOT deliver approvals on session streams or `prompt.raise`.
(Constrained by: G-0003 R1, G-0003 R2, G-0003 R3, G-0003 R4)

#### Scenario: Any workspace subscriber observes a pending approval
- **WHEN** an agent requests a gated mutation in a session that no client has attached to
- **THEN** `tendd` emits `approval_requested` on `workspace:<id>`
- **AND** `approval.list` returns the pending approval with its full detail

#### Scenario: Reconnecting client recovers missed events
- **WHEN** a client disconnects while an approval is raised and later reconnects
- **THEN** calling `approval.list` returns the still-pending approval

### Requirement: No TTL and eviction on turn death
The daemon SHALL NOT auto-expire pending approvals after a timeout, and SHALL leave
`expires_at` unset. When the turn holding a pending approval is cancelled or ends, the
daemon SHALL evict the approval and emit `approval_resolved` with `approved: false` and
the cancellation cause in `reason`. (Constrained by: G-0004 R1, G-0004 R2, G-0004 R3)

#### Scenario: Turn cancelled while approval is pending
- **WHEN** `agent.cancel` or provider exit terminates a turn blocked on an approval
- **THEN** `tendd` emits `approval_resolved` on `workspace:<id>` with `approved: false` and a non-empty `reason`
- **AND** `approval.list` no longer includes that approval

### Requirement: Approval, not task association, gates mutations
The daemon SHALL gate `file.write`, `file.patch`, `file.apply_change_set`, and
`pane.run` through the approval gate regardless of whether the session has a bound task.
(Constrained by: T-0002 R1, T-0002 R2, T-0002 R3)

#### Scenario: Task-less session requests a file edit or command run
- **WHEN** a session without a bound task calls `file.apply_change_set` or `pane.run`
- **THEN** `tendd` raises a pending approval rather than rejecting for lack of a task

### Requirement: Outside-worktree read consent and write hard-deny
The daemon SHALL gate outside-worktree reads (`file.read`, LSP navigation reads) behind
a `filesystem_access` approval when a prompt-capable client is connected, re-verifying
the symlink-resolved target before reading, and SHALL hard-deny outside-worktree reads
when no prompt-capable client is connected. Outside-worktree writes SHALL always
hard-deny. (Constrained by: G-0005 R1, G-0005 R2, G-0005 R3, G-0005 R4)

#### Scenario: Headless session attempts an outside-worktree read
- **WHEN** no prompt-capable client is registered and `file.read` targets a path outside the worktree
- **THEN** `tendd` returns `ErrOutsideWorkspace` without raising an approval

#### Scenario: Outside-worktree write is always refused
- **WHEN** `file.write` or `file.apply_change_set` targets a path resolving outside the worktree
- **THEN** `tendd` rejects the mutation without raising an approval
