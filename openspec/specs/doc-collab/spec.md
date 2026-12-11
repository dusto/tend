# doc-collab Specification

> Living spec: current observable behavior of the live multi-agent document
> collaboration coordinator (`internal/collab`) and `doc:*` stream in `tend`. Updated
> by folding OpenSpec changes in the same PR as code changes; Git history is its record.

## Purpose

Coordinate concurrent human and multi-agent editing of structured Markdown documents
inside a live bound Neovim buffer using section-scoped anchors, soft leases, and
staged/direct/gated apply modes without writing directly to disk.

## Requirements

### Requirement: Section parsing, lifecycle, and worktree confinement
`collab.open` SHALL enforce `worktree.ResolvePath`, load sections from supplied
`anchors` > `content` > disk (missing file opens empty), parse ATX headings (ignoring
code fences) plus single-line and fenced `<!-- @tend ... -->` directives (`id`, `role`,
`provider`, `mode`, `prompt`) with canonical SHA-256 `SectionHash` and `PromptHash`,
default `apply_mode = "staged"` and `trigger_mode = "manual"`, and return the document
stream `doc:<workspace_id>:<16-hex-path-hash>`. `collab.sync_anchors` SHALL merge
updated editor anchor spans while preserving lease and progress state for persisting
section IDs. `collab.close` SHALL cancel the document context (aborting in-flight
patches/approvals) and discard pending proposals, comments, and leases.
(Constrained by: G-0002 R2, G-0005 R3)

#### Scenario: Anchor resync preserves active leases across human edits
- **WHEN** the editor sends `collab.sync_anchors` with shifted line numbers for existing section IDs
- **THEN** `tendd` updates the stored spans without dropping active section leases or pending proposals

### Requirement: Soft per-section leases and status tracking
`collab.set_status` SHALL accept `queued`, `working`, `staged`, `needs_input`, `done`,
and `error`, emitting `collab_agent_status` on the `doc:*` stream. `working` and
`needs_input` SHALL hold a soft lease on the section; other states SHALL release it.
Conflicting `collab.set_status` or `collab.write_section` calls from another session
while a live session holds the lease SHALL be rejected (`ErrLeaseHeld`); leases held by
vanished or `ended` sessions SHALL auto-expire. (Constrained by: G-0002 R2)

#### Scenario: Second agent cannot overwrite a leased section
- **WHEN** session A sets section `overview` to `working` and session B calls `collab.write_section` on `overview`
- **THEN** `tendd` refuses session B's write while session A remains active

### Requirement: Staged, direct, and gated buffer-only section writes
`collab.write_section` SHALL never write to disk and SHALL honor a valid per-section
`mode` override over the document's `apply_mode`:
- `staged`: store a pending `CollabProposal` with unified diff, mark the section
  `staged`, and emit `collab_proposal_created`.
- `direct`: patch the live buffer via `editor.patch_buffer` (anchor mode); on success
  shift downstream anchors and emit `collab_section_applied`; on `1002 conflict` or
  `1003 editor_unavailable`, fall back automatically to staging a proposal so agent
  output is never lost.
- `gated`: verify the live section still exists and matches `base_section_hash`, record
  a `file.diff` snapshot (`collab-<id>`), block on `approvals.Gate` (`file_edit`) bound
  to the RPC, document, and session turn contexts (evicting on doc close or turn
  cancellation), and apply via `editor.patch_buffer` on approval.
(Constrained by: G-0004 R2, T-0001 R3)

#### Scenario: Direct write falls back to staged proposal on buffer conflict
- **WHEN** `collab.write_section` in `direct` mode receives `1002 conflict` from `editor.patch_buffer`
- **THEN** `tendd` stages the write as a pending proposal and emits `collab_proposal_created`

#### Scenario: Gated collab write evicts approval on turn cancel or doc close
- **WHEN** `collab.close` or `agent.cancel` occurs while a `gated` section write awaits approval
- **THEN** `tendd` evicts the pending `file_edit` approval with `approval_resolved(approved: false)`

### Requirement: Proposal resolution, comments, and live MCP section reads
`collab.resolve_proposal` SHALL accept `accept` or `reject` (with optional `feedback`),
rejecting double-resolution (`ErrProposalResolved`), concurrent accept
(`ErrProposalBusy`), and accept on sections leased by another session, leaving the
proposal pending on `1002 conflict` or `1003 editor_unavailable`, and emitting
`collab_proposal_resolved`. `collab.post_comment` SHALL require a non-empty `body`
(optional `severity`: `info`|`warning`|`error`) and emit `collab_comment_added`.
MCP `doc_read_section` SHALL re-parse live buffer content before falling back to a
hash-verified cached anchor range (failing on stale anchors).
*(Current branch note: `collab.*` is registered on `tend.sock`; `"collab."` is
allowlisted and session-authorized on `worker.sock`, with handler registration on
`newWorkerMux` pending.)* (Constrained by: G-0007 R3, T-0001 R1)

#### Scenario: Double-resolving a proposal is rejected
- **WHEN** `collab.resolve_proposal` is called on a proposal that has already been accepted or rejected
- **THEN** `tendd` returns `ErrProposalResolved`
