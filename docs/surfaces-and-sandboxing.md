# Optional Surfaces & Sandboxing

`tend.nvim` is 100% self-sufficient in any terminal, and local unsandboxed providers
work out of the box. When you want richer visual surfaces, external terminal panels, or
isolated provider execution, TEND provides optional peer clients and pluggable
sandboxing—all coordinated by the same `tendd` daemon.

## 1. Optional peer surfaces

Every optional surface connects to `tendd` as a peer client over
`$XDG_RUNTIME_DIR/tend/tend.sock` (`tendd` never serves HTTP or UI assets).

### Standalone terminal TUI shells (`tend`)

Run lightweight terminal surfaces directly from any terminal or multiplexer pane:

```sh
tend statusbar [-w <workspace>] [--once]       # live one-line status bar (sessions, pending approvals, connection)
tend approvals [-w <workspace>] [--once]       # review and approve/deny pending approvals
tend roster    [-w <workspace>] [--once]       # live list of agent sessions
tend chat      [-w <workspace>] [-s <id>] [-p <provider>]  # line-based chat stream & prompt
```

In `tend approvals`:
- `a` / `d` approve or deny the selected approval once.
- `A` / `D` answer "always allow" / "always deny". These keys appear only when the agent
  offers those options. The agent keeps the standing rule, so manage or revoke it in the
  agent's own settings (tend stores none).
- A failed answer shows in a red banner until the next key press.
- An approval stays listed until `tendd` reports it resolved.

Pass `--once` on `statusbar`, `approvals`, or `roster` to print a single plain snapshot
and exit (scriptable; registers no surface with `tendd`).

### Kitty docks and floating popups (`tend kitty`)

If you use Kitty with remote control enabled (`allow_remote_control yes` /
`$KITTY_LISTEN_ON`), `tend kitty` manages TUI panels as docked or floating Kitty
windows:

```sh
tend kitty status [--json]                                  # detect Kitty mode and list running tend panels
tend kitty up [--roles statusbar,approvals,chat,roster]     # idempotently launch configured panels
tend kitty toggle <role>                                    # show/hide a panel (launching it if needed)
tend kitty down                                             # close all tend-managed Kitty panels
```

Optional flags: `--to` (override `$KITTY_LISTEN_ON`), `--kitten` (explicit `kitten`
binary path), `--socket` (daemon socket), and `--workspace` (workspace ID).

### Neovim `external_surfaces` auto-coordination

When another client (such as `tend approvals` or a Kitty approvals panel) registers
ownership of the `approvals` surface with `tendd`:

- `tend.nvim` automatically defers its automatic approval popup so you aren't prompted
  in two places at once.
- If the external client disconnects, `tend.nvim` resumes automatic popups seamlessly.
- `:TendApprove` always opens the Neovim approval float manually regardless of external
  surfaces.
- Disable coordination in Neovim with:

  ```lua
  require("tend").setup({ ui = { external_surfaces = "never" } }) -- default: "auto"
  ```

See `:help tend-config-ui` in [`tend.nvim`](https://github.com/dusto/tend.nvim).

### Rich webview surface (`tend-ui`)

[`tend-ui`](https://github.com/dusto/tend-ui) is an optional standalone desktop window
(`webview_go` + in-process loopback HTTP/SSE server) that attaches to `tendd` for your
launch directory (`cd <repo> && tend-ui`):

- **Live timeline & controls:** Observe streaming turns, switch sessions, send prompts,
  cancel/stop turns, and approve/deny pending approvals scoped strictly to the focused
  session.
- **Inline artifacts & separate-origin preview sandbox:** Displays written-file
  artifacts inline in the timeline, and renders agent-authored HTML/SVG artifacts on a
  **separate loopback origin** (`127.0.0.1`, distinct port, per-run random token,
  in-memory store capped at 256 entries, zero filesystem or daemon access). Preview
  iframes enforce `sandbox="allow-scripts"` (never `allow-same-origin`) and a strict
  `Content-Security-Policy` (`default-src 'none'; connect-src 'none'; form-action 'none';
  base-uri 'none'; frame-src 'none'`).
- **Live collaborative Markdown preview:** Open `collab preview` from the titlebar (see
  [Document Collaboration](doc-collab.md#6-live-rendered-preview-in-tend-ui)).

Prebuilt archives for Linux and macOS (`amd64` and `arm64`) with SHA-256 `checksums.txt`
and GitHub Artifact Attestations (`gh attestation verify --repo dusto/tend-ui`) are
published on [`tend-ui` Releases](https://github.com/dusto/tend-ui/releases) (unsigned
on macOS — run `xattr -d com.apple.quarantine ./tend-ui` before first launch). See
[`tend-ui` Install & build](https://github.com/dusto/tend-ui#install) for GTK 3 /
WebKitGTK 4.1 requirements and source-build instructions.

## 2. Local sandboxing (`sandbox = "bwrap"`, Linux)

On Linux, `tendd` can isolate ACP providers inside [`bubblewrap`](https://github.com/containers/bubblewrap)
(`bwrap`) without changing how Neovim or `tend-ui` work.

### Prerequisites

- Linux with `bwrap` installed and on `tendd`'s `PATH`.
- `tendd` **fails closed** at startup if any enabled provider uses `sandbox = "bwrap"`
  and `bwrap` or `worker.sock` is unavailable.

### Configuration (`config.toml`)

```toml
[[acp.providers]]
id = "claude-boxed"
command = "claude-agent-acp"
cwd_mode = "workspace"          # required: "inherit" is refused for bwrap
sandbox = "bwrap"
sandbox_write_mode = "ro"       # "ro" (default; buffer-only edits) | "rw" (worktree writable)
sandbox_network = "allow"       # "allow" (default; LLM APIs) | "none" (unshare-net)
sandbox_ro_binds = ["/home/you/.nvm"]     # optional extra read-only host paths
env = ["ANTHROPIC_API_KEY=..."]           # scrubbed env: safe allowlist + these entries
enabled = true
```

### Isolation guarantees

- Runs with `--unshare-pid --unshare-ipc --unshare-uts --die-with-parent --new-session`
  (plus `--unshare-net` when `sandbox_network = "none"`), a read-only system root, and
  the worktree bound read-only (`"ro"`, default) or read-write (`"rw"`).
- Mounts **only** `tendd`'s scoped `worker.sock` read-only at `/run/tend/worker.sock`
  (never `tend.sock`, and refuses any bind source that exposes `tend.sock`).
- `worker.sock` exposes strictly allowlisted agent/MCP methods (`daemon.hello`,
  observer-only `client.register`, `mcp.resolve`, `file.*`, `memory.*`, `lsp.*`, and
  agent-facing `collab.*`), rejects all control-plane namespaces (`approval.*`,
  `session.*`, `provider.*`, `pane.*`, `workspace.*`, `events.*`, `task.*`, `slash.*`),
  and authorizes every call against the bound live session instance and workspace.
- Because `sandbox_write_mode = "ro"` makes the worktree read-only inside the sandbox,
  edits flow exclusively through TEND's supervised editor tools (`tend mcp`).

## 3. Remote sandboxing (`sandbox = "remote"`, Kubernetes + `gVisor`)

For stronger isolation or off-host execution, `tendd` can run ACP providers inside a
remote `tend-runner` (`cmd/tend-runner`)—for example, a hardened Kubernetes pod running
under `gVisor`.

### How it connects

- `tendd` dials **outbound** to `tend-runner` over gRPC HTTP/2 + TLS 1.3 **mutual TLS**
  (no inbound port or tunnel back to your workstation is required).
- `tend-runner` enforces a fail-closed `--provider-allowlist`, confines paths to
  `--worktree-root`, kills and reaps the provider's entire process group on teardown,
  and reverse-tunnels pod-local `tend mcp` tool calls back over the `OpenSession` gRPC
  stream into `tendd`'s scoped worker handler (subject to the same allowlist and
  approval gate as `worker.sock`).

### Daemon configuration (`config.toml`)

```toml
[[acp.providers]]
id = "claude-remote"
command = "claude-agent-acp"    # must appear in tend-runner's --provider-allowlist
sandbox = "remote"
runner_endpoint  = "tend-runner.example.com:7443"
runner_ca_file   = "/home/you/.config/tend/runner-ca.pem"
runner_cert_file = "/home/you/.config/tend/runner-client.pem"
runner_key_file  = "/home/you/.config/tend/runner-client.key"
# runner_insecure = true        # plaintext; local testing / kubectl port-forward only (no TLS files)
# runner_tend_command  = "tend" # tend binary on the pod PATH
# runner_worker_socket = "/run/tend/worker.sock"
enabled = true
```

### Deploying `tend-runner`

Prebuilt multi-arch (`linux/amd64`, `linux/arm64`) release images are published to GHCR
with GitHub Artifact Attestations on every `tend` release tag:

```sh
gh attestation verify oci://ghcr.io/dusto/tend-runner:<tag> --repo dusto/tend
podman pull ghcr.io/dusto/tend-runner:<tag>
```

Full image derivation, local Containerfile builds, mTLS certificate generation,
Kubernetes + `gVisor` manifests, and `NetworkPolicy` setup live in:

- [`deploy/k8s/README.md`](../deploy/k8s/README.md)
- [`deploy/tend-runner/Containerfile`](../deploy/tend-runner/Containerfile)

> **Unimplemented roadmap items (remote runner):** Remote pod CPU/RSS `Telemetry`
> streaming, remote PTY (`AttachPTY`), automatic Tier-2 git workspace sync into pods,
> and sidecar mTLS key isolation are planned roadmap items and are not yet implemented.
