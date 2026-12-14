# Live Multi-Agent Document Collaboration

**Document-First Collab Mode** lets you and multiple agents co-author structured
Markdown documents (ADRs, RFCs, design docs, specs) concurrently inside a live Neovim
buffer—with **zero disk writes until `:w`** and optional live rendered preview in
[`tend-ui`](https://github.com/dusto/tend-ui).

## How it works

Whole-file edits break down when a human and several agents edit the same document at
once: every keystroke invalidates every agent's pending patch. TEND avoids that by
partitioning Markdown documents into **extmark-anchored sections**:

- `tend.nvim` binds Neovim extmarks to each Markdown heading and `@tend` directive so
  section boundaries shift automatically as you type elsewhere in the buffer, syncing
  anchor geometry to `tendd` on a 300ms debounce.
- Agents address sections by `section_id` and SHA-256 `base_section_hash`, never
  drifting line numbers.
- `tendd` enforces **soft per-section leases** (`working` / `needs_input` claim a
  section and reject conflicting writes from other sessions; leases auto-expire if a
  session ends).
- Edits splice directly into the live buffer range (never writing to disk behind your
  back), preserving clean undo boundaries and insert-mode safety.

## 1. Annotate sections with `@tend` directives

You can delegate work on any Markdown section using invisible HTML comment directives—
either single-line directly beneath an ATX heading, or as a fenced block:

```markdown
## Security & Isolation
<!-- @tend id=security role=reviewer provider=claude mode=staged prompt="Review threat model and sandboxing boundaries" -->

## API Sketch
<!-- @tend id=api role=architect provider=agy mode=direct -->
Draft the request/response examples for the endpoint.
<!-- @tend:end -->
```

Supported attributes: `id`, `role`, `provider`, `mode` (`staged` | `direct` | `gated`),
and `prompt`.

You don't have to type directive syntax by hand—in Neovim, run **`[range]:TendDelegate`**
(even before turning collab mode on) to insert a fenced `@tend` block below the cursor
or wrap a visual selection, prompting for an optional role and direction text.

## 2. Enable collab mode and run agents

Make sure Neovim is connected to the daemon (`:TendConnect`) and the buffer has a file
path inside the workspace:

| Command | What it does |
|---------|--------------|
| `:TendCollab [staged\|direct\|gated\|off]` | Toggle collab mode on the current buffer (default `staged`), switch apply mode, or turn it off (`off`) |
| `:TendCollabMode [staged\|direct\|gated]` | Set or cycle the buffer's apply mode (`staged` → `direct` → `gated` → `staged`) |
| `:[range]TendDelegate` | Insert or wrap a fenced `@tend` directive block |
| `:TendCollabRun[!]` | Sync anchors and dispatch the `@tend` directive under the cursor (skips unchanged directives unless `!`) |
| `:TendCollabRunAll[!]` | Sync anchors and dispatch every changed `@tend` directive in the buffer (`!` forces all) |
| `:TendCollabRoster` | Open a floating roster of delegated/active sections (`<CR>` jumps, `q` closes) |

When collab mode is active, a right-aligned mode badge (`󱚠 collab · <mode>`) appears
and `tend.nvim` subscribes to the document's `doc:*` stream. Trigger mode defaults to
`manual` (dispatch explicitly with `:TendCollabRun` / `:TendCollabRunAll`) and can be
configured to `on_save` (`BufWritePost`).

## 3. Apply modes (`staged`, `direct`, `gated`)

Each document has a default apply mode (overridable per section via `mode=` in a
directive or live via `:TendCollabMode`):

- **`staged` (default):** Non-blocking. The agent's proposed section body is stored as a
  pending proposal and rendered inline as virtual lines (`[ga] accept · [gr] reject ·
  [gd] diff` with a compact diff preview). Nothing enters your buffer until you accept.
- **`direct`:** Splices immediately into the live buffer range with a brief
  `TendCollabDirect` attribution flash (1500ms). If the section changed under the agent
  (hash mismatch) or the editor is unavailable, `tendd` automatically falls back to
  staging a proposal so agent work is never lost.
- **`gated`:** Verifies the live section hash and blocks on the daemon approval gate as
  a `file_edit` approval (evicted cleanly if the turn is cancelled or the doc closes),
  then patches the live buffer on approval.

## 4. Reviewing proposals and navigating in Neovim

While collab mode is active, `tend.nvim` installs buffer-local keymaps and **restores
any displaced user mappings cleanly** when you run `:TendCollab off`:

| Keymap | Action |
|--------|--------|
| `ga` | Accept the staged proposal on the current section |
| `gr` | Reject the staged proposal (prompts for optional feedback) |
| `gd` | Open full diff review comparing live section text against the proposal |
| `]a` / `[a` | Cycle sections needing attention (pending proposals, comments, `needs_input`, `error`, `staged`) |
| `<localLeader>td` | Delegate (`:TendDelegate`) |
| `<localLeader>dr` / `<localLeader>dR` | Run current directive (`:TendCollabRun`) / run all (`:TendCollabRunAll`) |
| `<localLeader>ds` | Open the collab roster (`:TendCollabRoster`) |
| `<localLeader>dm` | Cycle apply mode (`:TendCollabMode`) |

Customize visual badges and highlights (`TendCollabWorking`, `TendCollabStaged`,
`TendCollabDirect`, `TendCollabComment`, `TendCollabSign`) via `vim.api.nvim_set_hl`—
see [`tend.nvim` Customization](https://github.com/dusto/tend.nvim#customization-ricing)
and `:help :TendCollab`.

## 5. Agent MCP tools (`doc_*`)

`tendd` automatically exposes five document-collaboration MCP tools via `tend mcp` on
both `tend.sock` and the scoped `worker.sock` (so local `bwrap` and remote sandboxed
agents can collaborate too):

- **`doc_outline`** — inspect the document's section structure and status.
- **`doc_read_section`** — read a section's live buffer content and current
  `base_section_hash`.
- **`doc_write_section`** — propose or apply an updated section body according to the
  active apply mode (`staged` / `direct` / `gated`).
- **`doc_post_comment`** — attach an inline review comment (`info` | `warning` |
  `error`) to a section without mutating text.
- **`doc_set_status`** — report section progress (`queued`, `working`, `staged`,
  `needs_input`, `done`, `error`) and acquire/release the soft section lease.

## 6. Live rendered preview in `tend-ui`

To view a live rendered Markdown preview side-by-side while collaborating in Neovim:

1. Launch [`tend-ui`](https://github.com/dusto/tend-ui) from your repository directory.
2. Open the **`collab preview`** view from the titlebar.
3. Enter the document's file path (or `file://` URI)—and optionally its `doc:*` stream
   ID—in the **Watch document** form, or select an already-tracked document in the left
   rail.

`tend-ui` subscribes to the daemon's `doc:*` SSE stream and re-renders the compiled
Markdown live as sections are applied, proposals arrive, and you save or edit in
Neovim.
