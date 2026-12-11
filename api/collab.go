package api

// Collaborative document editing (collab.*): several agents and the user edit
// one Markdown document live, each agent working on a named section rather than
// on drifting line numbers. The daemon's collab coordinator tracks open
// documents, their sections (anchors), soft per-section leases, staged
// proposals, and review comments, and publishes changes on the document's doc
// stream (DocStream). Section text lands in the live editor buffer through
// editor.patch_buffer (anchor mode), never through a disk write.
//
// Section hash: every SectionHash / BaseSectionHash here uses the same
// canonical form as editor.patch_buffer — the lowercase hex SHA-256 of the
// section's lines joined by "\n" with no trailing newline.

// Collab apply modes: how an agent's section write lands.
const (
	// CollabApplyStaged (the default) stores the write as a pending proposal the
	// user accepts or rejects; nothing changes in the buffer until accepted.
	CollabApplyStaged = "staged"
	// CollabApplyDirect patches the live buffer immediately. It falls back to
	// staging when the section changed under the agent (a conflict), so the
	// agent's work is never lost.
	CollabApplyDirect = "direct"
	// CollabApplyGated asks for approval through the approval gate (a file_edit
	// approval carrying the section diff) and patches the buffer on approval.
	CollabApplyGated = "gated"
)

// Collab trigger modes: when directive-bearing sections are dispatched to their
// agents (interpreted by the editor plugin; the daemon only records it).
const (
	CollabTriggerManual = "manual"
	CollabTriggerOnSave = "on_save"
)

// Collab section states (CollabAnchor.State): an agent's progress on a section.
// "working" and "needs_input" hold the section's soft lease for its owner.
const (
	CollabStateQueued     = "queued"
	CollabStateWorking    = "working"
	CollabStateStaged     = "staged"
	CollabStateNeedsInput = "needs_input"
	CollabStateDone       = "done"
	CollabStateError      = "error"
)

// Proposal resolution actions (CollabResolveProposalParams.Action).
const (
	ProposalActionAccept = "accept"
	ProposalActionReject = "reject"
)

// Proposal statuses (CollabProposal.Status).
const (
	ProposalStatusPending  = "pending"
	ProposalStatusAccepted = "accepted"
	ProposalStatusRejected = "rejected"
)

// CollabAnchor is one section of a collaborative document: a heading-delimited
// region or an explicit @tend directive fence. Lines are a 0-indexed half-open
// range [StartLine, EndLine) of the section body (the text an agent reads and
// rewrites — excluding the heading line and the directive comments). The
// directive fields (Role, Provider, Mode, Prompt) come from an @tend comment and
// are empty for a plain heading section. OwnerSessionID, State, and
// StatusMessage are daemon-owned lease/progress state.
type CollabAnchor struct {
	ID        string `json:"id"`
	Heading   string `json:"heading,omitempty"`
	Level     int    `json:"level,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Role      string `json:"role,omitempty"`
	Provider  string `json:"provider,omitempty"`
	// Mode overrides the document's apply mode for this section when set.
	Mode   string `json:"mode,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// PromptHash is the SHA-256 hex of the whitespace-normalized prompt, so a
	// client can tell whether a directive's instructions changed.
	PromptHash  string `json:"prompt_hash,omitempty"`
	SectionHash string `json:"section_hash"`
	// OwnerSessionID is the session holding (or that last held) the section's
	// soft lease.
	OwnerSessionID SessionID `json:"owner_session_id,omitempty"`
	State          string    `json:"state,omitempty"`
	StatusMessage  string    `json:"status_message,omitempty"`
}

// CollabProposal is an agent's staged rewrite of one section. BaseSectionHash
// is the section hash the rewrite was computed against; accepting it patches
// the buffer only if the section still has that hash. Diff is a unified diff of
// the section's text at proposal time against NewText.
type CollabProposal struct {
	ProposalID      string    `json:"proposal_id"`
	URI             string    `json:"uri"`
	SectionID       string    `json:"section_id"`
	SessionID       SessionID `json:"session_id"`
	BaseSectionHash string    `json:"base_section_hash,omitempty"`
	NewText         string    `json:"new_text"`
	Diff            string    `json:"diff,omitempty"`
	Summary         string    `json:"summary,omitempty"`
	// Status is "pending" | "accepted" | "rejected".
	Status string `json:"status"`
	// Feedback is the user's optional note when rejecting.
	Feedback string `json:"feedback,omitempty"`
}

// CollabComment is an agent's review note on a section. Severity is free-form
// (conventionally "info" | "warning" | "error").
type CollabComment struct {
	CommentID string    `json:"comment_id"`
	URI       string    `json:"uri"`
	SectionID string    `json:"section_id"`
	SessionID SessionID `json:"session_id,omitempty"`
	Body      string    `json:"body"`
	Severity  string    `json:"severity,omitempty"`
}

// CollabDocState is the full snapshot of an open collaborative document: its
// modes, sections in document order, proposals (pending and resolved), and
// comments. StreamID is the doc stream its live changes are published on.
type CollabDocState struct {
	URI         string           `json:"uri"`
	WorkspaceID WorkspaceID      `json:"workspace_id"`
	StreamID    StreamID         `json:"stream_id"`
	ApplyMode   string           `json:"apply_mode"`
	TriggerMode string           `json:"trigger_mode"`
	Anchors     []CollabAnchor   `json:"anchors"`
	Proposals   []CollabProposal `json:"proposals"`
	Comments    []CollabComment  `json:"comments"`
}

// --- collab.* methods (plugin -> daemon) ---

// CollabOpenParams opens (or refreshes) a document for collaboration. URI must
// resolve inside WorktreeRoot. Sections come from Anchors when present (the
// editor's live extmark-tracked view; an empty array means the live buffer has
// no sections), else from parsing Content when present (the live buffer text;
// "" is an empty buffer with no sections), else from parsing the file on disk.
// Re-opening an open document refreshes its sections and any non-empty mode,
// keeping leases, proposals, and comments. Empty ApplyMode defaults to "staged"; empty TriggerMode to "manual".
type CollabOpenParams struct {
	WorkspaceID  WorkspaceID    `json:"workspace_id"`
	WorktreeRoot string         `json:"worktree_root"`
	URI          string         `json:"uri"`
	Content      *string        `json:"content,omitempty"`
	ApplyMode    string         `json:"apply_mode,omitempty"`
	TriggerMode  string         `json:"trigger_mode,omitempty"`
	Anchors      []CollabAnchor `json:"anchors,omitzero"`
}

// CollabCloseParams stops collaboration on a document, discarding its pending
// proposals and comments.
type CollabCloseParams struct {
	URI string `json:"uri"`
}

// CollabCloseResult reports whether the document was open.
type CollabCloseResult struct {
	Closed bool `json:"closed"`
}

// CollabStatusParams fetches an open document's snapshot. SessionID, when set
// (an agent's call through tend mcp), additionally requires the URI to lie
// inside that session's worktree.
type CollabStatusParams struct {
	SessionID SessionID `json:"session_id,omitempty"`
	URI       string    `json:"uri"`
}

// CollabSetModeParams changes a document's default apply mode.
type CollabSetModeParams struct {
	URI       string `json:"uri"`
	ApplyMode string `json:"apply_mode"`
}

// CollabSyncAnchorsParams replaces a document's section geometry with the
// editor's live view (extmark-tracked ranges and hashes). The editor owns the
// geometry and directive fields; the daemon keeps its lease/progress state
// (owner, state, status message) for sections whose id persists.
type CollabSyncAnchorsParams struct {
	URI     string         `json:"uri"`
	Anchors []CollabAnchor `json:"anchors"`
}

// CollabSyncAnchorsResult is the merged section list after the sync.
type CollabSyncAnchorsResult struct {
	Anchors []CollabAnchor `json:"anchors"`
}

// CollabWriteSectionParams submits an agent's rewrite of one section. NewText
// replaces the section body verbatim: it is split on "\n" literally, so a
// trailing "\n" ends with an empty line (round-tripping doc_read_section's
// content, which has no trailing newline, unchanged). BaseSectionHash is the section hash the agent read
// (from doc_read_section); empty uses the daemon's last-known hash. How the
// write lands depends on the effective apply mode (the section's Mode, else the
// document's ApplyMode).
type CollabWriteSectionParams struct {
	SessionID       SessionID `json:"session_id"`
	URI             string    `json:"uri"`
	SectionID       string    `json:"section_id"`
	NewText         string    `json:"new_text"`
	BaseSectionHash string    `json:"base_section_hash,omitempty"`
	Summary         string    `json:"summary,omitempty"`
}

// CollabWriteSectionResult reports how a section write landed: Applied (patched
// into the live buffer; SectionHash is the new hash), Staged (stored as
// proposal ProposalID), or neither with Reason (another session holds the
// section's lease, or a gated write was denied).
type CollabWriteSectionResult struct {
	Applied     bool   `json:"applied"`
	Staged      bool   `json:"staged"`
	ProposalID  string `json:"proposal_id,omitempty"`
	SectionHash string `json:"section_hash,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// CollabResolveProposalParams accepts or rejects a pending proposal. Accepting
// patches the buffer through SessionID's bound editor when set, else through the
// proposing session's. Feedback is an optional note recorded on a rejection.
type CollabResolveProposalParams struct {
	SessionID  SessionID `json:"session_id,omitempty"`
	URI        string    `json:"uri"`
	ProposalID string    `json:"proposal_id"`
	Action     string    `json:"action"`
	Feedback   string    `json:"feedback,omitempty"`
}

// CollabResolveProposalResult reports the outcome. On accept, Applied is true
// and SectionHash is the section's new hash; if the section changed since the
// proposal (a conflict) or no editor could apply it, Applied is false, Reason
// says why, and the proposal stays pending.
type CollabResolveProposalResult struct {
	Applied     bool   `json:"applied"`
	SectionHash string `json:"section_hash,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// CollabPostCommentParams posts an agent's review comment on a section.
type CollabPostCommentParams struct {
	SessionID SessionID `json:"session_id"`
	URI       string    `json:"uri"`
	SectionID string    `json:"section_id"`
	Body      string    `json:"body"`
	Severity  string    `json:"severity,omitempty"`
}

// CollabSetStatusParams reports an agent's progress on a section. Moving to
// "working" (or "needs_input") takes the section's soft lease and fails while
// another session holds it; any other state releases it.
type CollabSetStatusParams struct {
	SessionID SessionID `json:"session_id"`
	URI       string    `json:"uri"`
	SectionID string    `json:"section_id"`
	State     string    `json:"state"`
	Message   string    `json:"message,omitempty"`
}

// CollabSetStatusResult echoes the section after the status change.
type CollabSetStatusResult struct {
	Anchor CollabAnchor `json:"anchor"`
}

// --- collab_* events (doc stream) ---

// CollabAgentStatusEvent reports a section's agent state change.
type CollabAgentStatusEvent struct {
	URI       string    `json:"uri"`
	SectionID string    `json:"section_id"`
	SessionID SessionID `json:"session_id,omitempty"`
	State     string    `json:"state"`
	Message   string    `json:"message,omitempty"`
}

// CollabProposalEvent carries a newly staged proposal.
type CollabProposalEvent struct {
	URI      string         `json:"uri"`
	Proposal CollabProposal `json:"proposal"`
}

// CollabProposalResolvedEvent reports a proposal's resolution. Applied is true
// when an accepted proposal was patched into the buffer.
type CollabProposalResolvedEvent struct {
	URI        string    `json:"uri"`
	ProposalID string    `json:"proposal_id"`
	SectionID  string    `json:"section_id"`
	SessionID  SessionID `json:"session_id,omitempty"`
	Status     string    `json:"status"`
	Applied    bool      `json:"applied,omitempty"`
	Feedback   string    `json:"feedback,omitempty"`
}

// CollabSectionAppliedEvent reports new section text landing in the live
// buffer. ProposalID is set when it came from an accepted proposal.
type CollabSectionAppliedEvent struct {
	URI         string    `json:"uri"`
	SectionID   string    `json:"section_id"`
	SessionID   SessionID `json:"session_id,omitempty"`
	SectionHash string    `json:"section_hash"`
	ProposalID  string    `json:"proposal_id,omitempty"`
}

// CollabCommentEvent carries a newly posted comment.
type CollabCommentEvent struct {
	URI     string        `json:"uri"`
	Comment CollabComment `json:"comment"`
}
