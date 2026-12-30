package acp

import (
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/diff"
	"github.com/dusto/tend/internal/session"
	"github.com/dusto/tend/internal/worktree"
)

// maxArtifactContent caps the new-content embedded in an artifact_written event
// (mirrors the files service); above it the content is omitted (Truncated set).
const maxArtifactContent = 256 * 1024

// plannedWrite is a native file write (Write/Edit/MultiEdit) resolved before its
// approval: the target, the resulting content, and the diff against the file's
// current content. The diff is shown on the approval and reused for the
// artifact once the write is allowed.
type plannedWrite struct {
	path    string
	content string
	diff    string
}

// planWrite resolves a native tool's raw input into a plannedWrite. ok is false
// for a non-write tool or an unreadable edit target; outside reports a write
// whose file_path resolves outside the worktree (never planned, flagged as a
// risk on the approval).
func planWrite(rawInput json.RawMessage, worktreeRoot string) (w plannedWrite, ok, outside bool) {
	path, newContent, ok := writeResult(rawInput, worktreeRoot)
	if !ok {
		var in struct {
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal(rawInput, &in) == nil && in.FilePath != "" {
			_, inside := resolveInWorktree(in.FilePath, worktreeRoot)
			outside = !inside && worktreeRoot != ""
		}
		return plannedWrite{}, false, outside
	}
	// The current (pre-write) content for the diff; empty for a new file.
	old, _ := os.ReadFile(path)
	return plannedWrite{path: path, content: newContent, diff: diff.Unified(string(old), newContent)}, true, false
}

// emitArtifact publishes an artifact_written record for an approved NATIVE
// file-write tool — Claude's own Write/Edit/MultiEdit — so a client renders the
// result inline exactly as it does for a tend editor-tool write, even though the
// agent performs this write itself. Best-effort: a publish error is logged and
// never affects the turn.
func (r *PermissionRouter) emitArtifact(sess *session.Session, toolCallID string, w plannedWrite) {
	if r.emit == nil {
		return
	}
	art := api.ArtifactWritten{
		SessionID: sess.ID,
		URI:       "file://" + w.path,
		Diff:      w.diff,
	}
	if len(w.content) > maxArtifactContent {
		art.Truncated = true
	} else {
		art.Content = w.content
	}
	payload, err := json.Marshal(art)
	if err != nil {
		return
	}
	if _, err := r.emit.Publish(api.Event{
		StreamID: api.SessionStream(sess.ID),
		Scope:    api.ScopeSession,
		Type:     "artifact_written",
		Payload:  payload,
	}); err != nil {
		slog.Warn("acp: emit artifact_written failed", "session", sess.ID, "tool_call", toolCallID, "err", err)
	}
}

// writeResult inspects a native tool's raw input and, for a file write it
// recognises by shape (Write = content; Edit = old_string/new_string; MultiEdit =
// edits[]), returns the resolved absolute path (bounded to worktreeRoot) and the
// file's resulting content. ok is false for a non-write tool, a path outside the
// worktree, or an edit whose current content cannot be read.
func writeResult(rawInput json.RawMessage, worktreeRoot string) (path, content string, ok bool) {
	var in struct {
		FilePath   string  `json:"file_path"`
		Content    *string `json:"content"`
		OldString  *string `json:"old_string"`
		NewString  *string `json:"new_string"`
		ReplaceAll bool    `json:"replace_all"`
		Edits      []struct {
			OldString  string `json:"old_string"`
			NewString  string `json:"new_string"`
			ReplaceAll bool   `json:"replace_all"`
		} `json:"edits"`
	}
	if json.Unmarshal(rawInput, &in) != nil || in.FilePath == "" {
		return "", "", false
	}
	path, ok = resolveInWorktree(in.FilePath, worktreeRoot)
	if !ok {
		return "", "", false
	}
	switch {
	case in.Content != nil: // Write: the full new file content is given.
		return path, *in.Content, true
	case len(in.Edits) > 0: // MultiEdit: apply the sequence to the current content.
		cur, err := os.ReadFile(path)
		if err != nil {
			return "", "", false
		}
		out := string(cur)
		for _, e := range in.Edits {
			out = applyReplace(out, e.OldString, e.NewString, e.ReplaceAll)
		}
		return path, out, true
	case in.OldString != nil && in.NewString != nil: // Edit: one replacement.
		cur, err := os.ReadFile(path)
		if err != nil {
			return "", "", false
		}
		return path, applyReplace(string(cur), *in.OldString, *in.NewString, in.ReplaceAll), true
	}
	return "", "", false
}

// applyReplace mirrors the agent's edit semantics: replace the first occurrence
// of old with new, or all occurrences when replaceAll is set. An empty old is a
// no-op (an empty match would otherwise splice new everywhere).
func applyReplace(s, old, new string, replaceAll bool) string {
	if old == "" {
		return s
	}
	if replaceAll {
		return strings.ReplaceAll(s, old, new)
	}
	return strings.Replace(s, old, new, 1)
}

// resolveInWorktree resolves filePath (absolute, or relative to worktreeRoot) to
// a path confirmed inside the worktree, with SYMLINKS resolved first — so a link
// inside the worktree that points outside it cannot make the artifact read escape
// (worktree.ResolvePath handles the not-yet-existing leaf too). ok is false for an
// out-of-worktree path.
func resolveInWorktree(filePath, worktreeRoot string) (string, bool) {
	if worktreeRoot == "" || filePath == "" {
		return "", false
	}
	abs := filePath
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(worktreeRoot, abs)
	}
	// Build a proper file:// URI (encodes spaces etc.) for the shared resolver.
	resolved, err := worktree.ResolvePath((&url.URL{Scheme: "file", Path: abs}).String(), worktreeRoot)
	if err != nil {
		return "", false
	}
	return resolved, true
}
