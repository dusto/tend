# AGENTS.md

Guardrails and conventions for working in **tend** (the TEND daemon `tendd` + CLI `tend`).
Harness-agnostic: this file is the source of truth so any agent or contributor — regardless
of tooling — knows the standards, tech choices, and available guidance.

## Project

TEND (Tasked Editor-Native Delegation): a local-first, supervised Neovim AI work system.
`tendd` owns ACP provider processes, task-scoped sessions, a multiplexed event bus,
approvals, and editor/pane/LSP tool services. The Neovim plugin (`tend.nvim`) and the CLI
talk to the daemon over a **bidirectional JSON-RPC 2.0 Unix socket**.

## Architecture, ADRs & OpenSpec Store

This is a **code repository**. All ADRs, living system diagrams, initiative RFCs,
cross-repo behavioral contracts, per-repo living specs, and in-flight OpenSpec changes
live in `tend-planning`, configured as an OpenSpec Store (G-0008 R1). Machine-readable
wire schemas (`api/` → `schemas/`, `docs/api.md`, and `proto/tend/runner/v1/`) stay
here (G-0009 R1).

Read `../tend-planning/agents/shared-rules.md` first; shared rules are not repeated
here. Register the store locally (`openspec store register ../tend-planning`) and use
`openspec workset` (or keep `../tend-planning` checked out on `main`). If pinning
contract snapshots, read contracts at the tag in `.architecture-version`.

| What | Where |
|------|-------|
| OpenSpec Store pointer | `openspec/config.yaml` (`store: tend-planning`, config-only) |
| This repo's ADRs (prefix `T`) | `tend-planning/adr/tend/`: cite `T-NNNN Rn` |
| Global ADRs | `tend-planning/adr/global/`: cite `G-NNNN Rn` |
| New ADRs | PR in `tend-planning`, **never** in this repo (G-0008 R1) |
| Living system diagrams | `tend-planning/architecture/` |
| Initiative designs (RFCs) | `tend-planning/rfcs/` |
| Living specs (this repo) | `tend-planning/openspec/specs/tend/` |
| In-flight OpenSpec changes | `tend-planning/openspec/changes/` |
| Contracts this repo implements | `tend-planning/openspec/specs/contracts/{daemon-jsonrpc,worker-socket,runner-grpc}/spec.md` (**provider**) at `.architecture-version` |
| Work tracking (beads) | `BEADS_DIR=../tend-planning/.beads bd ...` (label `repo:tend`) |

## Engineering & Token Discipline (Strict)

### 1. Code Like a Lazy Senior Dev (Minimal Diffs)
* **Reuse before writing.** Search the repo (`rg`) for existing helpers, types, and patterns before creating new ones.
* **No speculative abstractions.** Do not add wrappers, interfaces, feature flags, config knobs, or error handlers for hypothetical future cases. Solve only the stated problem.
* **Touch the fewest lines possible.** Keep diffs small and local. Do not reformat, rename, or "clean up" unrelated code nearby.
* **Delete over add.** If a requirement can be met by removing or simplifying existing code rather than adding a new branch, do that.

### 2. Context & Tool Hygiene (Zero-Bloat Reads)
* **Read surgical slices, never whole files.** Locate targets with `rg -n` first, then read only `±30` lines around the match. Never re-read a file already in context unless you edited it.
* **Map structure before content.** List file paths or symbol signatures before opening files.
* **Filter noisy CLI output at the shell.** Never dump raw logs from `git`, `kubectl`, `docker`, `terraform`, builds, or test suites into context. Pipe through `rg`, `head`, `tail`, `jq`, or use quiet/summary flags (`-q`, `--short`, `--stat`) so only failures and diffs enter context.

### 3. Execution & Output Style
* **Fail fast.** If an approach fails twice with the same error, stop guessing and report the exact blocker.
* **Be terse.** No preamble, no post-edit walkthroughs, and no restating what the diff already shows. Output only the root cause, the minimal change, or direct questions.

## Dev commands

```sh
go build ./...                 # build
go test ./...                  # tests (stdlib testing, table-driven)
go vet ./...                   # vet
gofmt -l .                     # format check (must be empty)
golangci-lint run              # lint (config: .golangci.yml)
go generate ./...              # regenerate schemas/ + docs/api.md from api/
```

Toolchain is pinned in `.mise.toml` (Go 1.26.3). CI runs build + test + vet + gofmt +
golangci-lint on every PR, plus a codegen-drift check.

### Before pushing a PR (required)

Run **all** of these locally and ensure they pass — do not push a PR until they are green.
CI enforces the same checks; running them locally first is mandatory, not optional.

```sh
go build ./...                 # must succeed
go test ./...                  # all tests pass
go vet ./...                   # no findings
gofmt -l .                     # output must be empty
golangci-lint run              # 0 issues
go generate ./... && git diff --exit-code schemas/ docs/api.md   # no codegen drift
../tend-planning/scripts/check-adr-refs.sh .                     # no local ADRs; valid citations
```

## Tech choices (ADR)

These are deliberate. Do not introduce the rejected alternatives without an explicit decision.

| Area | Choice | Not |
|---|---|---|
| Transport | bidirectional JSON-RPC 2.0 over Unix socket for all local clients. gRPC + protobuf is permitted **only** on the `tendd` ↔ remote `tend-runner` boundary (`proto/tend/runner/v1`, G-0007 R1, G-0007 R4) | gRPC / protobuf for editor/CLI/UI clients |
| Wire contract | Go types in `api/` are the single source of truth; codegen → `schemas/`, `docs/api.md` | hand-maintained schemas |
| CLI | `urfave/cli` v3 (`github.com/urfave/cli/v3`) | cobra |
| Config | struct-based decoding (TOML for provider defs) | viper |
| Testing | stdlib `testing`, table-driven | testify |
| Logging | `log/slog` (+ `samber/slog-*` handlers as needed) | zap / logrus / zerolog |
| Code indexing | SQLite — prefer pure-Go `modernc.org/sqlite` (no cgo) | cgo drivers |
| Dependency injection | manual constructor injection | wire / dig / fx / samber/do |

## Conventions

- **Commits & branches: conventional style.** Commit subjects `feat: …`, `fix: …`,
  `refactor: …`, `chore: …`, `docs: …`. Branch names `type/short-desc`
  (e.g. `refactor/rename-namespace-to-tend`). Never prefix with task keys.
- **Branch + PR per task.** Reference the task in a `Refs: <id>` footer, not the subject.
- **Layout:** `cmd/tendd`, `cmd/tend`, `cmd/tend-runner`, `internal/{rpc,acp,tasks,events,approvals,editor,pty,lsp,memory}`,
  `api/` (wire-contract source of truth), `schemas/` + `docs/` (generated).

## Coding guidance (skill index)

The following Go practice areas are the standards for this repo. They are **vendored** as
skills under `.claude/skills/` (from `samber/cc-skills-golang`, MIT, pinned — see
`.claude/skills/ATTRIBUTION.md`) so they work across harnesses, not just Claude Code. The
expectations apply under any harness — follow them even if the skill isn't auto-loaded.

**Core**

- `golang-project-layout`, `golang-naming`, `golang-code-style`
- `golang-error-handling` — wrap with `%w`, sentinel errors, `errors.Is/As`, slog
- `golang-concurrency` — goroutines, channels, pools, no leaks (process pool, event bus)
- `golang-context` — propagation, cancellation, deadlines across the daemon
- `golang-structs-interfaces` — accept interfaces, return structs; small interfaces
- `golang-design-patterns` — functional options, graceful shutdown, resilience
- `golang-cli` — CLI structure (with `urfave/cli` v3)
- `golang-testing` — table-driven, fakes, goleak
- `golang-lint`, `golang-continuous-integration`
- `golang-safety` — nil/panic/concurrent-map/numeric safety
- `golang-security` — injection (esp. `pane.run` command exec), socket/file safety, secrets
- `golang-documentation`, `golang-modernize`, `golang-dependency-management`

**Also in scope**

- `golang-performance`, `golang-benchmark` — for the event bus / process pool hot paths
- `golang-observability`, `golang-samber-slog` — structured logging
- `golang-database` — SQLite code-indexing store
- `golang-troubleshooting` — debugging the concurrent daemon (pprof, delve, race, GODEBUG)

**Deliberately excluded** (do not reach for these): cobra/viper, testify, gRPC, GraphQL,
Swagger, DI frameworks (wire/dig/fx/samber-do), and the other `samber-*` libraries
(lo/mo/ro/hot/oops).

## License

MIT.
