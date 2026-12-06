# 7. Hybrid runner transport: gRPC for remote runners and a scoped worker socket

- Status: accepted
- Date: 2026-12-06
- Refs: tend-q1d, tend-q1d.1

## Context

tend v1 is strictly local: **tendd** spawns ACP provider processes directly as
local child processes over stdio, and every local client — **tend.nvim**, the
**tend** CLI, **tend-ui**, and the `tend mcp` stdio bridge (ADR 0004) — talks to
tendd over a single bidirectional JSON-RPC 2.0 Unix socket (`tend.sock`). Because
the v1 client surface was local-only and LuaJIT in Neovim has native JSON and
libuv pipes with no protobuf/gRPC runtime, `AGENTS.md` deliberately rejected
gRPC/protobuf as a client transport.

Two requirements now push beyond unsandboxed local child processes:

1. **Hard local sandboxing (`bubblewrap`).** ADR 0004 noted that advertising MCP
   editor tools cannot stop an agent from preferring its own native disk-write
   tools. Running a provider inside `bubblewrap` (`bwrap`) with the worktree
   mounted read-only (`--ro-bind`) physically enforces buffer-only collaboration
   — and `--bind` restricts writes strictly to the active worktree. However,
   exposing the main `tend.sock` inside a sandboxed process would defeat the
   isolation: any same-user caller on `tend.sock` can invoke control-plane RPCs
   (`provider.stop`, `pane.open`, `pane.run`, `session.claim`,
   `approval.respond`) or register as an editor/prompt-capable client to approve
   its own mutations.
2. **Remote isolated execution (Kubernetes + `gVisor`).** For stronger syscall
   isolation or offloading agent execution off the workstation, providers need to
   run inside remote `tend-runner` pods (`runtimeClassName: gvisor`). Crossing a
   network boundary requires bidirectional streaming, flow control, keepalives,
   cancellation propagation, mTLS/token authentication, and clean traversal of
   Kubernetes Ingress / Gateway API / Tailscale / SSH tunnels — none of which
   raw newline-delimited JSON-RPC over a Unix socket provides.

At the same time, replacing the local Unix-socket JSON-RPC contract for
`tend.nvim`, `tend`, and `tend-ui` would impose a heavy FFI/protobuf burden on
Neovim for zero benefit.

## Decision

Adopt **Option A (hybrid transport)**: keep local JSON-RPC 2.0 over Unix sockets
unchanged for editor/CLI/UI clients, introduce **gRPC over HTTP/2 + mTLS**
strictly on the **`tendd` ↔ remote `tend-runner`** boundary, and split out a
**scoped worker endpoint** for sandboxed agents and their MCP bridges.

- **Local client transport is unchanged.** `tend.nvim`, `tend` CLI, and
  `tend-ui` continue to speak bidirectional JSON-RPC 2.0 over `tend.sock`. No
  Lua gRPC dependency, no change to the `api/` Go-struct wire contract, and no
  disruption to existing clients.

- **Pluggable `acp.Runner` seam behind `acp.Pool`.** Extract a `Runner`
  interface (`Spawn(ctx, SpawnRequest) (*Client, error)`) and a `MultiRunner`
  dispatcher keyed by provider `sandbox` mode (`"none"` | `"bwrap"` |
  `"remote"`). `LocalRunner` remains the default for `"none"`; `BwrapRunner` and
  `GRPCRunner` plug into `MultiRunner` without changing daemon wiring,
  `acp.Manager`, `Normalizer`, `PermissionRouter`, or `approvals.Gate`. Any
  provider configured with a sandbox mode whose runner is not registered fails
  closed (`ErrUnsupportedSandbox`) rather than silently running unsandboxed.

- **Scoped worker Unix socket (`worker.sock`).** `tendd` listens on a dedicated
  worker Unix socket alongside `tend.sock` and points spawned `tend mcp` bridges
  at `worker.sock`. Connections on `worker.sock` are served through a restricted
  allowlisted handler that exposes **only** agent/MCP-facing methods:
  `daemon.hello`, observer-only `client.register`, `mcp.resolve`, `file.*`,
  `memory.*`, `lsp.*`, and (forward-compatible) `collab.*`. Control-plane
  methods (`provider.*`, `approval.*`, `agent.*`, `session.*`, `pane.*`,
  `workspace.*`, `events.*`, `task.*`, `slash.*`) are rejected. Worker
  `client.register` refuses `role == "editor"` and `prompt_capable == true` and
  never writes into the daemon's main client registry, so a sandboxed agent can
  never approve its own mutations or clobber a live editor's registration.

- **gRPC strictly on `tendd` ↔ remote `tend-runner`.** The gRPC stance in
  `AGENTS.md` is narrowed, not reversed: gRPC + protobuf remain excluded from
  the editor/CLI/UI client contract, and are permitted **solely** on the narrow
  remote runner transport (`proto/tend/runner/v1/runner.proto`: `Health`,
  `OpenSession` carrying raw ACP JSON-RPC frames adapted to an
  `io.ReadWriteCloser` for `acp.Client`, `InvokeTool` for remote MCP callbacks
  scoped by session bridge token, and `Telemetry`). Every remote runner
  connection requires HTTP/2 + mTLS (plus per-session bridge token auth on tool
  callbacks).

## Consequences

- **Zero disruption to `tend.nvim` and local workflows.** Existing local
  installations keep working identically with `LocalRunner` as the default;
  moving a provider to `bwrap` or remote K8s/`gVisor` becomes a per-provider
  config choice (`sandbox`, `sandbox_write_mode`) invisible to Neovim.
- **Hard enforcement of supervision.** Binding only `worker.sock` (never
  `tend.sock`) and a read-only worktree inside `bwrap` closes the ADR 0004
  supervision gap: the agent physically cannot bypass `tend mcp` or reach admin
  daemon RPCs.
- **Minimal daemon churn.** `acp.Client` already wraps a generic
  `io.ReadWriteCloser` (`acp.NewClient`), so `GRPCRunner` adapts `OpenSession`
  directly into the existing ACP session manager, normalizer, and approval
  pipeline.
- **Two transports to maintain, cleanly separated.** Local client RPCs stay
  source-of-truth Go structs in `api/` (JSON-RPC 2.0); remote runner transport
  owns a narrow `.proto` contract in `proto/tend/runner/v1/` (gRPC). Neither
  duplicates the other's surface.
- **No wire-contract break.** Adding `worker.sock` and the `acp.Runner` seam
  adds no new JSON-RPC methods or schema changes, so no contract version bump is
  needed.

## Alternatives considered

- **Replace `tend.sock` with gRPC for all clients (including `tend.nvim`):**
  rejected. Neovim plugins run on LuaJIT with no native protobuf or HTTP/2 gRPC
  client; adding a C/FFI shim or local proxy sidecar adds operational complexity
  and fragility to the primary editor path for no local benefit.
- **Tunnel raw JSON-RPC 2.0 over WebSockets / SSH / raw TCP to remote runners:**
  rejected. Re-implementing multiplexed bidirectional streams (ACP + MCP
  callbacks + telemetry + future PTY), keepalives, cancellation, flow control,
  and mTLS over raw sockets or WebSockets rebuilds gRPC poorly and complicates
  Kubernetes Ingress / Gateway API routing.
- **Keep a single `tend.sock` and rely on per-method token checks inside the
  main mux:** rejected. Mounting `tend.sock` into a `bwrap` sandbox still
  exposes every control-plane RPC parser and state-mutating endpoint to an
  untrusted process; a separate socket with a strict allowlisted mux provides a
  smaller attack surface and clean mount isolation (bind only `worker.sock`,
  never `$XDG_RUNTIME_DIR`).
- **Run `tendd` itself remotely inside Kubernetes:** rejected. `tendd` owns the
  local editor gateway (`daemon->editor` reverse RPCs to Neovim), local git
  worktree resolution, local panes, and local durable event logs; keeping
  `tendd` local as the control plane avoids shipping editor state and local
  filesystem access to a remote cluster.
