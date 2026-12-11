# runners-and-sandboxing Specification

> Living spec: current observable behavior of the pluggable `acp.Runner` seam,
> `BwrapRunner`, scoped `worker.sock`, `GRPCRunner`, `cmd/tend-runner`, and hardened
> K8s/`gVisor` manifests in `tend`. Updated by folding OpenSpec changes in the same PR
> as code changes; Git history is its record.

## Purpose

Isolate ACP provider execution locally (`bubblewrap`) or remotely (Kubernetes +
`gVisor` over gRPC/mTLS) while keeping `tend.sock` local JSON-RPC 2.0 and restricting
sandboxed agent tool callbacks to a strictly allowlisted, session-bound surface.

## Requirements

### Requirement: Pluggable `acp.Runner` seam fails closed on unregistered modes
`acp.Pool` SHALL spawn providers through `acp.Runner` (`MultiRunner` pre-registering
`LocalRunner` for `sandbox = "none"`). Any provider configured with an unregistered
sandbox mode SHALL fail closed with `ErrUnsupportedSandbox` rather than falling back to
unsandboxed execution. `tendd` SHALL fail startup if an enabled `bwrap` provider lacks
`worker.sock` or `bwrap` on `PATH`. (Constrained by: G-0007 R2)

#### Scenario: Unregistered sandbox mode fails closed
- **WHEN** a provider is configured with an unregistered `sandbox` mode and `agent.start` attempts to spawn it
- **THEN** `MultiRunner` returns `ErrUnsupportedSandbox` and spawns no process

### Requirement: Scoped `worker.sock` allowlist and session-instance authorization
`worker.sock` SHALL serve only the allowlisted surface (`daemon.hello`, observer-only
`client.register`, `mcp.resolve`, `file.*`, `memory.*`, `lsp.*`, and allowlisted
`collab.*`), rejecting all control-plane namespaces (`provider.*`, `approval.*`,
`agent.*`, `session.*`, `pane.*`, `workspace.*`, `events.*`, `task.*`, `slash.*`) with
`CodeMethodNotFound`. Worker `client.register` SHALL reject `role != "observer"` or
`prompt_capable == true` and SHALL never write into the daemon's main client registry.
All tool calls on a worker connection SHALL be rejected until `mcp.resolve` binds the
connection to one live `(SessionID, InstanceID)` (rebinding rejected), SHALL enforce
`session_id == bound.ID` for `file.*`/`lsp.*`/`collab.*`, `workspace_id ==
bound.WorkspaceID` for `memory.*`, and change-set `(SessionID, InstanceID)` ownership
for `file.diff`, and SHALL revoke access immediately on session stop even if the same
`SessionID` is later reused. (Constrained by: G-0007 R3, T-0001 R2)

#### Scenario: Sandboxed agent attempts control-plane RPC or editor registration
- **WHEN** a connection on `worker.sock` calls `approval.respond`, `provider.stop`, or `client.register` with `prompt_capable: true`
- **THEN** `tendd` rejects the request and leaves main daemon state and client registry untouched

#### Scenario: Worker connection cannot access another session or workspace
- **WHEN** a `worker.sock` connection bound to session A calls `file.read` with session B's ID or `memory.search` on another workspace
- **THEN** `tendd` rejects the call

### Requirement: Local `BwrapRunner` filesystem, namespace, network, and env isolation
`BwrapRunner` (`sandbox = "bwrap"`) SHALL refuse `cwd_mode = "inherit"`, isolate
providers with `--unshare-pid --unshare-ipc --unshare-uts --die-with-parent
--new-session` (plus `--unshare-net` when `sandbox_network = "none"`), bind the
worktree `--ro-bind` (default `sandbox_write_mode = "ro"`) or `--bind` (`"rw"`), mount
ONLY `worker.sock` read-only at `/run/tend/worker.sock`, refuse any bind source equal
to or containing `tend.sock`, scrub inherited env to the strict allowlist plus explicit
provider overrides and `TEND_SOCKET=/run/tend/worker.sock`, and redact provider env
values from captured bwrap stderr (4 KiB cap). (Constrained by: G-0007 R2, G-0007 R3)

#### Scenario: Mount containing main `tend.sock` is refused
- **WHEN** a `bwrap` bind source would expose the directory containing `tend.sock`
- **THEN** `BwrapRunner` refuses to launch the sandbox

### Requirement: Remote `GRPCRunner` and `cmd/tend-runner` over mTLS with reverse tool tunnelling
gRPC + protobuf (`proto/tend/runner/v1/runner.proto`: `Health` and bidi `OpenSession`
with 32 MiB max message size and 30s keepalive) SHALL be used solely on the `tendd` ↔
`tend-runner` boundary and SHALL require TLS 1.3 + mutual TLS (`--tls-cert`,
`--tls-key`, `--tls-client-ca` / `runner_cert_file`, `runner_key_file`) unless explicit
`--insecure` / `runner_insecure = true` is set (mutually exclusive with TLS flags).
`tend-runner` SHALL require a non-empty fail-closed `--provider-allowlist`, allow one
active session at a time (`ResourceExhausted` if busy), confine paths to
`--worktree-root` via `os.OpenRoot`, kill the provider's process group on teardown,
and tunnel pod-local `tend mcp` traffic over `OpenSession` (`ToolCall`/`ToolResult`/
`ToolConnClose`) into per-`conn_id` `newWorkerMux()` handlers on `tendd` with strict
inbound runner-root → local-worktree path translation (rejecting escapes).
(Constrained by: G-0002 R1, G-0007 R1, G-0007 R4)

#### Scenario: Disallowed provider on remote runner is rejected
- **WHEN** `tendd` sends `SessionInit` naming a provider not present in `--provider-allowlist`
- **THEN** `tend-runner` rejects the session without spawning any subprocess

#### Scenario: Runner TLS without client CA is refused
- **WHEN** `tend-runner` starts with `--tls-cert` and `--tls-key` but without `--tls-client-ca`
- **THEN** `tend-runner` refuses to start to enforce mTLS
