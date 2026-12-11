# sessions-and-providers Specification

> Living spec: current observable behavior of ACP provider pooling, session lifecycle,
> turns, selectors, slash commands, resume seeds, resource sampling, and CLI session
> commands in `tend`. Updated by folding OpenSpec changes in the same PR as code
> changes; Git history is its record.

## Purpose

Manage config-driven ACP provider processes and durable workspace-bound agent sessions
so multiple clients (`tend.nvim`, `tend` CLI, `tend-ui`) can start, drive, switch,
follow, cancel, stop, and resume sessions cleanly.

## Requirements

### Requirement: Config-driven ACP provider pool and parallel scheduling
`tendd` SHALL support config-driven ACP providers (defaults: `codex`, `claude`, `kiro`,
`agy`), expose `provider.list`, `provider.start`, `provider.stop`, and
`provider.health` (checking `PATH` availability and state `disabled` | `never_started`
| `running` | `stopped`), and pool processes per `{workspace, provider}` (also keyed
by `worktree_root` when `sandbox != "none"`, max 8 processes per provider). Non-
`concurrent_turns` providers SHALL spread concurrent sessions across processes up to
the cap; `concurrent_turns` providers SHALL pack sessions onto the least-loaded live
process while serializing turns per `session_id`. Provider crash or `provider.stop`
SHALL emit `provider_stopped` on `workspace:<id>` and `agent_error` for affected
sessions. Remote sandbox processes (`CloseWhenSessionless`) SHALL close when their
last session ends. (Constrained by: G-0007 R2)

#### Scenario: Starting an already-running provider is idempotent
- **WHEN** `provider.start` is called for an enabled provider with a live pooled process
- **THEN** `tendd` reuses the running process without spawning a duplicate

#### Scenario: Provider crash notifies affected sessions
- **WHEN** a pooled provider process exits unexpectedly while a turn is running
- **THEN** `tendd` emits `provider_stopped` on the workspace stream, removes the dead process, and emits `agent_error` on each affected session stream

### Requirement: Session lifecycle, optional task association, and MCP injection
`agent.start` SHALL open a session on the provider, treat `task` as optional (requiring
all three `TaskRef` fields if any is supplied, and matching `workspace_id` if both are
set), auto-bind the creating `editor`-role client (leaving non-editor callers headless),
declare the per-session `tend mcp` stdio bridge in `session/new.mcpServers`, reject
duplicate provider-assigned session IDs, and record advertised modes, models, and
thought levels. Legal session states SHALL follow `idle` ↔ `running` ↔
`waiting_approval`/`waiting_clarification`, `error` → `idle`/`ended`, with `ended`
terminal. `agent.stop` SHALL cancel any in-flight turn, transition to `ended`, release
the pool hold, remove the session, and revoke its MCP bridge token.
(Constrained by: T-0001 R1, T-0001 R2, T-0002 R3)

#### Scenario: Session starts without a task and binds creating editor
- **WHEN** an `editor`-role client calls `agent.start` with no `task`
- **THEN** `tendd` creates the session bound to that editor, advertises `tend mcp`, and returns the session ID and stream ID

### Requirement: Turn execution, content blocks, cancellation, and usage accounting
`agent.prompt` SHALL accept plain `text` or typed `content` blocks (`text`,
`resource_link`, `image`, `audio`), rejecting malformed blocks before transitioning
state; SHALL auto-recover `error` → `idle` → `running`; SHALL emit `user_prompt` (when
non-empty) and `agent_prompt_usage` before dispatch; and on completion SHALL emit
`agent_token_usage` (when non-zero or carrying quota metadata) and `turn_end`,
returning the session to `idle`. `agent.cancel` SHALL cancel the active turn context
and send best-effort ACP cancellation (returning `stop_reason: "cancelled"`,
`status: "idle"`), acting as a no-op when idle.
(Constrained by: G-0004 R2)

#### Scenario: Malformed content block does not alter session state
- **WHEN** `agent.prompt` receives a `content` block with an unknown type or missing fields
- **THEN** `tendd` returns an invalid-params error and leaves the session in `idle`

### Requirement: Selectors, labels, editor claim, attach/detach, and CLI controls
`session.set_mode`, `session.set_model`, and `session.set_thought_level` SHALL validate
against provider-advertised choices and emit `agent_*_updated`. `session.rename` SHALL
enforce `MaxSessionLabelLen`, allow empty labels to clear, and emit `session_renamed`.
`session.claim` SHALL require a connected `editor`-role client. `session.attach` and
`session.detach` SHALL require a registered client (detaching when unattached is a
no-op) and SHALL NOT claim editor binding or gate approvals. `session.list` SHALL
include Linux `/proc` CPU%/RSS `resource_usage` (3s poll, nil on unsupported
platforms). `tend ps [--json] [-w <id>]` and `tend stop <session-id>` SHALL drive
`session.list` and `agent.stop` over `tend/client`.
(Constrained by: G-0003 R4, G-0006 R3)

#### Scenario: Attaching to a session does not steal editor binding
- **WHEN** an observer client calls `session.attach` on a session bound to an editor
- **THEN** the observer receives clarification prompts and `waiting_*` updates while editor RPCs continue routing to the bound editor

### Requirement: Cross-restart resume seeds and merged slash commands
`session.resume_seed` SHALL reconstruct a budget-condensed opening prompt from the
durable event log (`summary` records + recent raw turns) and `memory.context`, working
across daemon restarts and ended sessions, setting `summarized: true` if any section
was lossily condensed. `slash.list`, `slash.complete`, and `slash.invoke` SHALL merge
daemon built-ins (`tasks`, `task`, `claim`, `comment`, `close`) ahead of provider
slash commands (daemon built-ins win on collision), return empty completion candidates
for unknown commands/sessions, and forward provider commands through `agent.prompt`.
(Constrained by: G-0002 R2)

#### Scenario: Daemon slash command takes precedence over provider command of same name
- **WHEN** a provider advertises `/tasks` alongside the daemon's built-in `tasks` command
- **THEN** `slash.invoke` executes the daemon's built-in `tasks` handler
