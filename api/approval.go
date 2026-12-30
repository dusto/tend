package api

import (
	"encoding/json"
	"time"
)

// Approval kinds: the operation an approval gates.
const (
	ApprovalFileEdit         = "file_edit"
	ApprovalPaneOpen         = "pane_open"
	ApprovalPaneRun          = "pane_run"
	ApprovalCodeAction       = "code_action"
	ApprovalFilesystemAccess = "filesystem_access"
	ApprovalAgentTool        = "agent_tool"
)

// Filesystem-access modes (FilesystemAccessApproval.Mode): the read operation an
// outside-worktree access approval gates. Writes are not represented here — an
// outside-worktree write stays hard-denied.
const (
	FilesystemModeRead        = "read"
	FilesystemModeDiagnostics = "diagnostics"
)

// ApprovalDetail is the decision context for a pending approval: everything about
// the operation a client needs to review and decide without an editor preview. It
// carries the operation kind and exactly one matching body. The gate-owned
// envelope — approval id, created/expiry timestamps — is delivered alongside this
// detail (see the approval gate's pending state and the prompt/list methods), so
// it is not duplicated here.
type ApprovalDetail struct {
	Kind string `json:"kind"`

	FileEdit         *FileEditApproval         `json:"file_edit,omitempty"`
	PaneOpen         *PaneOpenApproval         `json:"pane_open,omitempty"`
	PaneRun          *PaneRunApproval          `json:"pane_run,omitempty"`
	CodeAction       *CodeActionApproval       `json:"code_action,omitempty"`
	FilesystemAccess *FilesystemAccessApproval `json:"filesystem_access,omitempty"`
	AgentTool        *AgentToolApproval        `json:"agent_tool,omitempty"`
}

// AgentToolApproval is the decision context for a provider-native tool call — the
// agent's OWN Write/Edit/Bash/… — which asks for permission over the ACP
// session/request_permission request rather than through tend's own mutating
// methods. Unlike a tend file_edit or pane_run there is no tend change-set or
// pane (the agent owns the operation and its execution), so the raw tool title,
// its ACP kind (edit/execute/read/…), and its full input are carried for the
// client to review and decide. RawInput here is the real, populated tool input —
// the streamed tool_call event's raw_input is empty at that point.
//
// Options are the ACP permission options the agent offered (kind + the agent's
// own label); they become the approval's display choices (G-0014 R1). For a
// native file write (Write/Edit/MultiEdit), Path is the resolved target and Diff
// the unified diff of the proposed change against the file's current content,
// computed when the approval is raised. OutsideWorktree marks a write whose
// target resolves outside the session's worktree.
type AgentToolApproval struct {
	ToolCallID      string           `json:"tool_call_id"`
	Title           string           `json:"title"`
	ToolKind        string           `json:"tool_kind,omitempty"`
	RawInput        json.RawMessage  `json:"raw_input,omitempty"`
	Options         []ApprovalChoice `json:"options,omitempty"`
	Path            string           `json:"path,omitempty"`
	Diff            string           `json:"diff,omitempty"`
	OutsideWorktree bool             `json:"outside_worktree,omitempty"`
}

// Approval choices: how a client may answer an approval. They mirror the ACP
// permission option kinds; the "always" kinds ask the agent to keep a standing
// rule (tend stores none, G-0014 R3).
const (
	ChoiceAllowOnce    = "allow_once"
	ChoiceAllowAlways  = "allow_always"
	ChoiceRejectOnce   = "reject_once"
	ChoiceRejectAlways = "reject_always"
)

// ApprovalChoice is one answer a client may offer: its kind (Choice*) and a
// human label (the agent's own option name for agent_tool).
type ApprovalChoice struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
}

// ApprovalDisplay is the daemon-built presentation of a pending approval. Every
// client renders an approval from this block alone, never from Detail (G-0013):
//   - Title: one-line headline ("Write src/foo.go", "Run: go test ./...").
//   - Subtitle: session label, tool kind, and working directory.
//   - Context: the agent's last message line, i.e. why it wants this.
//   - Diff: unified diff of a proposed file change ("" when not applicable).
//   - Command: the shell command for a run ("" when not applicable).
//   - Body: further plain lines (inputs, paths, environment).
//   - Risk: warnings to make prominent (e.g. "outside the worktree").
//   - Choices: the answers the client may offer, in display order.
type ApprovalDisplay struct {
	Title    string           `json:"title"`
	Subtitle string           `json:"subtitle,omitempty"`
	Context  string           `json:"context,omitempty"`
	Diff     string           `json:"diff,omitempty"`
	Command  string           `json:"command,omitempty"`
	Body     []string         `json:"body,omitempty"`
	Risk     []string         `json:"risk,omitempty"`
	Choices  []ApprovalChoice `json:"choices"`
}

// FilesystemAccessApproval is the decision context for reading a file that
// resolves outside the session's worktree: the agent asks and the user consents
// per access. Both the requested uri and the resolved path are carried — they
// differ when a symlink is involved, and the user is consenting to the RESOLVED
// target. Mode is the read operation (read|diagnostics); outside-worktree writes
// are never represented here (they stay hard-denied). Tool names the daemon
// method that requested access, for context.
type FilesystemAccessApproval struct {
	RequestedURI string `json:"requested_uri"`
	ResolvedPath string `json:"resolved_path"`
	Mode         string `json:"mode"`
	Tool         string `json:"tool,omitempty"`
}

// PaneOpenApproval is the decision context for an agent-initiated pane open: it
// allocates a shell and changes terminal UI even with no command, so the user
// confirms it. The working directory is the operation's salient detail.
type PaneOpenApproval struct {
	WorkspaceID WorkspaceID `json:"workspace_id,omitempty"`
	Cwd         string      `json:"cwd,omitempty"`
}

// FileEditApproval is the decision context for a file mutation: the change-set id
// and the per-target diffs and bases. The diff and base let a non-editor client
// review the exact proposed change and the revision it was computed against.
type FileEditApproval struct {
	ChangeSetID ChangeSetID      `json:"change_set_id"`
	Targets     []FileEditTarget `json:"targets"`
}

// FileEditTarget is one file in a file-edit approval.
type FileEditTarget struct {
	URI string `json:"uri"`
	// Base is the revision the edit was computed against (changedtick for an open
	// buffer, content hash for a closed file).
	Base FileBase `json:"base"`
	// Diff is a unified diff of the current content against the proposed content.
	Diff string `json:"diff"`
}

// PaneRunApproval is the decision context for running a command in a pane: the
// exact command, working directory, and an environment summary, plus the target
// pane.
type PaneRunApproval struct {
	PaneID  PaneID   `json:"pane_id"`
	Command string   `json:"command"`
	Cwd     string   `json:"cwd"`
	Env     []string `json:"env,omitempty"`
}

// CodeActionApproval is the decision context for a mutating code action: its
// title and the file it targets. The resulting edits flow through the file-edit
// path, so the change itself is reviewed as a file_edit.
type CodeActionApproval struct {
	Title string `json:"title"`
	URI   string `json:"uri"`
}

// --- approval.list / approval.respond (plugin -> daemon) ---

// ApprovalListParams lists pending approvals. SessionID, when set, filters to one
// session; empty lists all.
type ApprovalListParams struct {
	SessionID SessionID `json:"session_id,omitempty"`
}

// ApprovalListResult is the set of pending approvals, each a self-contained
// payload (envelope + detail).
type ApprovalListResult struct {
	Approvals []ApprovalSummary `json:"approvals"`
}

// ApprovalSummary is one pending approval as delivered to a client: the
// gate-owned envelope (id, session, kind, expiry), the daemon-built Display that
// clients render, and the typed decision Detail (api.ApprovalDetail), kept for
// automation and debugging only.
type ApprovalSummary struct {
	ApprovalID ApprovalID      `json:"approval_id"`
	SessionID  SessionID       `json:"session_id"`
	Kind       string          `json:"kind"`
	ExpiresAt  time.Time       `json:"expires_at,omitzero"`
	Display    ApprovalDisplay `json:"display"`
	Detail     json.RawMessage `json:"detail,omitempty"`
}

// ApprovalRespondParams resolves a pending approval. Only prompt-capable clients
// may call it. Choice, when set, must be one of the approval's display choices
// and agree with Approved (an allow_* kind iff approved); absent, it means
// allow_once when approved and reject_once otherwise (G-0014 R2).
type ApprovalRespondParams struct {
	ApprovalID ApprovalID `json:"approval_id"`
	Approved   bool       `json:"approved"`
	Reason     string     `json:"reason,omitempty"`
	Choice     string     `json:"choice,omitempty"`
}

// ApprovalRespondResult is the (empty) acknowledgement that a respond was
// accepted. It is a request, not a notification: the caller must be able to
// observe capability and validity errors. The resolution itself is broadcast to
// clients as an approval_resolved event.
type ApprovalRespondResult struct{}
