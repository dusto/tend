# memory-and-tasks Specification

> Living spec: current observable behavior of pull-based workspace memory, steering
> activation, provenance-preserving memory import, budget-bounded summarization, and
> beads task integration in `tend`. Updated by folding OpenSpec changes in the same PR
> as code changes; Git history is its record.

## Purpose

Provide pull-based workspace knowledge (`memory.*`), glob/always steering, safe import
of external harness rules (`tend memory import`), budget-condensed context assembly,
and workspace-scoped beads task tracking (`task.*`).

## Requirements

### Requirement: Confined Markdown memory store, search, write, and steering
Workspace memory SHALL store Markdown + YAML frontmatter entries in `<repo>/.tend/memory`
or a config-mapped directory (`[[memory.sources]]` + `[[memory.rules]]`, where exact
`repos` match takes precedence over `under` prefix match), confined via `os.OpenRoot`
(skipping symlinks on scan and refusing symlink store dirs or targets on write).
`memory.search` SHALL rank multi-term matches (title/tag above body, recency tiebreak,
default limit 20, snippets 40/180 chars) and emit `memory_searched`. `memory.get` SHALL
return full entry bodies. `memory.write` SHALL upsert without approval gating, validate
explicit IDs as safe filename segments (no `..`), accept optional task binding, and
emit `memory_written`. `memory.steering` SHALL activate entries by `apply` mode
(`always`, `glob` supporting `**`/`*`/`?`, or `manual` never auto-injected), rejecting
invalid `apply` on write and failing hand-authored unknown values closed to `manual`.
(Constrained by: G-0007 R3)

#### Scenario: Symlink inside memory directory is refused on write
- **WHEN** `memory.write` targets an ID whose path resolves through a symlink
- **THEN** `tendd` refuses the write via `os.OpenRoot` confinement

#### Scenario: Unknown hand-authored steering apply mode fails closed
- **WHEN** a hand-edited memory file specifies an unrecognized `apply` value
- **THEN** `memory.steering` treats it as `manual` and never auto-injects it

### Requirement: Budget-bounded context assembly and summarizer fallback
`memory.context` SHALL assemble applicable steering entries first plus up to `limit`
(default 5) query-matched `note` entries and condense via `[summarize]` (`backend =
none | local | acp`, default `target_chars = 2000`). Input already within budget SHALL
return verbatim (`summarized: false`). The `local` backend SHALL pipe prompts to the
configured CLI and fall back to deterministic truncation on error or over-budget
output; unimplemented `acp` completer configuration SHALL degrade cleanly to
deterministic fallback with a warning. (Constrained by: G-0002 R2)

#### Scenario: Context within budget returns verbatim
- **WHEN** assembled steering and notes fit within the requested character budget
- **THEN** `memory.context` returns the uncondensed text with `summarized: false`

### Requirement: Provenance-preserving memory import (`tend memory import`)
`tend memory import [dir] [-s <source>...] [--dry-run] [--json]` SHALL support adapters
`agents`, `claude`, `copilot`, `cursor`, and `kiro`, recording a SHA-256
`provenance.hash` over normalized owned fields. Re-importing SHALL update pristine
import-owned entries in place, mark identical entries `unchanged`, and skip entries
edited by a human since import or colliding with a non-import / different-source ID.
(Constrained by: G-0002 R2)

#### Scenario: Human-edited imported memory is never overwritten on re-import
- **WHEN** a user edits a previously imported memory file and re-runs `tend memory import`
- **THEN** the importer detects the provenance hash mismatch and skips the entry

### Requirement: Config-mapped beads task provider and label slicing
`tendd` SHALL resolve a workspace's task source in priority order: `[[tasks.rules]]`
(`repos` exact match > `under` prefix match) → named `[[tasks.sources]]` (`type =
"beads"`, running `bd` in `dir` with optional AND-scoped `labels`) → auto-detected
in-repo `.beads/` → read-only empty provider (mutations error `"no source configured"`).
`task.create`, `task.show`, `task.list`, `task.claim`, `task.comment`, and `task.close`
SHALL reject foreign-workspace `TaskRef`s, treat out-of-label-scope issues as absent,
auto-apply configured source labels on create, and emit `task_created`, `task_updated`,
`task_commented`, and `task_closed` on `workspace:<id>`. (Constrained by: G-0007 R3)

#### Scenario: Label-sliced shared planning repo hides sibling repo issues
- **WHEN** a workspace maps to a shared beads repo with `labels = ["repo:tend"]` and a client calls `task.show` on an issue labeled only `repo:tend-ui`
- **THEN** `tendd` reports the task as absent
