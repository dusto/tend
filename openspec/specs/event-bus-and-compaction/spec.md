# event-bus-and-compaction Specification

> Living spec: current observable behavior of the multiplexed durable event bus,
> replay, backpressure, non-destructive transcript compaction, and automatic context
> compaction trigger in `tend`. Updated by folding OpenSpec changes in the same PR as
> code changes; Git history is its record.

## Purpose

Provide durable, ordered, replayable event streaming across workspace, session, pane,
and collaborative-document scopes over a single JSON-RPC connection, plus turn-aligned
compaction to bound transcript and provider context size.

## Requirements

### Requirement: Durable per-stream append-only event log and monotonic sequencing
`tendd` SHALL persist events to `<runtime-dir>/events.log` (`0600`, `fsync` per write)
with contiguous monotonic per-stream `seq` starting at `1` across daemon restarts for
scopes `workspace:<id>`, `session:<id>`, `pane:<id>`, and `doc:<ws>:<16-hex>`.
`artifact_written` payloads SHALL cap inline content at 256 KiB and set
`truncated: true` when truncated. (Constrained by: G-0002 R2, G-0003 R1)

#### Scenario: Sequences remain monotonic across daemon restart
- **WHEN** `tendd` restarts with an existing `events.log` containing sequence `1..42` for a stream
- **THEN** the next event appended to that stream receives `seq: 43`

### Requirement: Multiplexed subscribe, replay-before-live, and two-tier backpressure
`events.subscribe` SHALL replay persisted events after `last_seq` (batches of 64)
before streaming live `event.push` notifications on the same connection. Subscribing
twice to the same stream on one connection SHALL fail with `InvalidRequest`. When a
per-stream send buffer (256 items) fills, `tendd` SHALL drop only that subscription
and emit `event.subscription_closed` with `last_sent_seq`; when a socket write stalls
past `5s`, `tendd` SHALL close the connection. (Constrained by: G-0002 R2)

#### Scenario: Slow subscriber on one stream does not drop sibling subscriptions
- **WHEN** a client's buffer for `session:A` overflows while `workspace:W` is drained
- **THEN** `tendd` closes only `session:A` with `event.subscription_closed` and keeps `workspace:W` streaming

### Requirement: Non-destructive turn-boundary compaction and `cursor_compacted`
`Store.Compact` SHALL preserve the most recent 256 raw records (`DefaultRetention`),
reject requests overlapping existing summaries or intruding into retention
(`ErrWithinRetention`, `ErrSummaryOverlap`), and append a non-destructive
`kind: "summary"` record (`Seq = from_seq`, `CursorSeq = to_seq`) leaving raw records
in the log. Reads SHALL serve the summary record at `from_seq` in place of
`[from_seq, to_seq]`. Subscribing with `last_seq` strictly inside `[from_seq, to_seq)`
SHALL fail with `1001 cursor_compacted` carrying `CursorCompactedData{stream_id,
boundary_seq: from_seq}`. (Constrained by: G-0002 R2)

#### Scenario: Stale cursor inside compacted range receives `cursor_compacted`
- **WHEN** a client subscribes with `last_seq` falling inside a compacted `[from_seq, to_seq)` range
- **THEN** `events.subscribe` returns error `1001 cursor_compacted` with `boundary_seq: from_seq`

### Requirement: Opt-in post-turn compaction trigger
When `[compact]` is enabled (`enabled = false` default, `threshold = 0.85`), after a
turn transitions to `idle` with provider-reported `agent_context_usage` at or above
`threshold`, `tendd` SHALL run a per-session re-entrancy-guarded compaction pass that
forwards `/compact` (or `/clear` fallback) if advertised by the provider and compacts
daemon transcript records outside retention via the configured summarizer. Providers
that do not report `usage_update` SHALL leave the trigger inert.
(Constrained by: G-0002 R2)

#### Scenario: Trigger fires only when enabled and usage crosses threshold
- **WHEN** `[compact].enabled` is `true` and a provider reports `used / window >= threshold`
- **THEN** `tendd` compacts the daemon transcript outside retention and invokes `/compact` (or `/clear`) if advertised by the provider
