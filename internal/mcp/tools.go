package mcp

import "encoding/json"

// EditorTools returns the editor tools tend advertises to an agent (see
// docs/adr/0004): read_buffer, open_buffer, write_buffer, edit_buffer.
//
// write_buffer and edit_buffer are SUPERVISED: they run through the daemon's
// change-set -> approval flow, so proposing one asks for the user's approval
// (they review a diff) rather than writing directly. read_buffer and open_buffer
// are non-mutating.
func EditorTools() []Tool {
	return []Tool{
		{
			Name:        "read_buffer",
			Title:       "Read buffer",
			Description: "Read a file as the user's editor sees it — the live buffer (INCLUDING unsaved edits) when the file is open, otherwise disk. Prefer this over reading the file from disk directly (native file-read / cat) for any file the user may be editing, so you see the current buffer state rather than a stale on-disk copy.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the file to read" }
				},
				"required": ["uri"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "open_buffer",
			Title:       "Open buffer",
			Description: "Open a file in the user's editor (Neovim, VS Code, …) so it appears as a buffer/tab. Use this whenever the user asks to open, show, or bring up a file in their editor — do NOT shell out to the editor (e.g. `nvim --remote`) or probe for editor sockets; this is the supported way. Non-mutating; a no-op when the session has no editor attached.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the file to open" }
				},
				"required": ["uri"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "write_buffer",
			Title:       "Write buffer",
			Description: "Propose replacing a file's ENTIRE content as a SUPERVISED edit through the user's editor: they review a diff and it applies to the live buffer only on approval — not a direct write. Prefer this over writing the file directly (native file-write) for any file the user is editing, so the change lands in their live buffer and is reviewed as a diff. Use edit_buffer for targeted changes to a large file.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the file to write" },
					"new_text": { "type": "string", "description": "the file's full proposed new content" }
				},
				"required": ["uri", "new_text"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "edit_buffer",
			Title:       "Edit buffer",
			Description: "Propose targeted, non-overlapping text edits to a file as a SUPERVISED edit through the user's editor. Each edit replaces the text in a [start, end) range with new_text; positions are 0-indexed line and byte column. The user reviews the resulting diff and it applies to the live buffer only on approval. Prefer this over editing the file directly (native edit) for any file the user is editing. Read the file first (read_buffer) so your positions match its current content.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the file to edit" },
					"edits": {
						"type": "array",
						"description": "non-overlapping edits applied together",
						"items": {
							"type": "object",
							"properties": {
								"start_line": { "type": "integer", "description": "0-indexed start line" },
								"start_column": { "type": "integer", "description": "0-indexed start byte column" },
								"end_line": { "type": "integer", "description": "0-indexed end line (exclusive of the range end)" },
								"end_column": { "type": "integer", "description": "0-indexed end byte column" },
								"new_text": { "type": "string", "description": "replacement text for the range" }
							},
							"required": ["start_line", "start_column", "end_line", "end_column", "new_text"],
							"additionalProperties": false
						}
					}
				},
				"required": ["uri", "edits"],
				"additionalProperties": false
			}`),
		},
	}
}

// DocTools returns the section-scoped collaborative-document tools: doc_outline,
// doc_read_section, doc_write_section, doc_post_comment, doc_set_status. They
// address a document open for live collaboration (collab.open) by stable
// section id rather than drifting line numbers; a write lands per the
// document's apply mode (staged proposal, direct live-buffer patch, or gated).
func DocTools() []Tool {
	return []Tool{
		{
			Name:        "doc_outline",
			Title:       "Document outline",
			Description: "Outline a document open for live collaboration: its sections (section_id, heading, line range, delegated role/provider, current owner and state), apply mode, and pending proposals. Call this first to find the section_id you were delegated.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the collaborative document" }
				},
				"required": ["uri"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "doc_read_section",
			Title:       "Read document section",
			Description: "Read one section of a collaborative document from the user's live buffer (including unsaved edits). Returns the section's exact content, its section_hash (pass it to doc_write_section as base_section_hash), its current line range, and the document outline for context.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the collaborative document" },
					"section_id": { "type": "string", "description": "section id from doc_outline" }
				},
				"required": ["uri", "section_id"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "doc_write_section",
			Title:       "Write document section",
			Description: "Replace one section's body in a collaborative document. new_text replaces only that section (not the heading or other sections). Depending on the document's mode it is applied to the live buffer directly, staged as a proposal the user accepts or rejects, or sent for approval; a write to a section another agent is working on is refused. Use the section_hash from doc_read_section as base_section_hash so edits the user made meanwhile are never overwritten (a conflicting write is staged instead).",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the collaborative document" },
					"section_id": { "type": "string", "description": "section id from doc_outline" },
					"new_text": { "type": "string", "description": "the section's full new body" },
					"base_section_hash": { "type": "string", "description": "section_hash returned by doc_read_section" },
					"summary": { "type": "string", "description": "one-line summary of the change, shown to the user" }
				},
				"required": ["uri", "section_id", "new_text", "base_section_hash"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "doc_post_comment",
			Title:       "Comment on document section",
			Description: "Post a review comment on a collaborative document section without changing its text (e.g. a concern, question, or suggestion for the user or another agent).",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the collaborative document" },
					"section_id": { "type": "string", "description": "section id from doc_outline" },
					"body": { "type": "string", "description": "the comment text" },
					"severity": { "type": "string", "enum": ["info", "warning", "error"], "description": "how important the comment is (default info)" }
				},
				"required": ["uri", "section_id", "body"],
				"additionalProperties": false
			}`),
		},
		{
			Name:        "doc_set_status",
			Title:       "Set document section status",
			Description: "Report your progress on a collaborative document section so the user and other agents see it. Set working when you start (this claims the section; it fails if another agent holds it), needs_input when blocked on the user, and done or error when finished.",
			InputSchema: schema(`{
				"type": "object",
				"properties": {
					"uri": { "type": "string", "description": "file:// URI of the collaborative document" },
					"section_id": { "type": "string", "description": "section id from doc_outline" },
					"state": { "type": "string", "enum": ["queued", "working", "staged", "needs_input", "done", "error"], "description": "your state on the section" },
					"message": { "type": "string", "description": "short status line shown to the user" }
				},
				"required": ["uri", "section_id", "state"],
				"additionalProperties": false
			}`),
		},
	}
}

// AllTools returns every tool the tend MCP bridge advertises: the editor tools
// followed by the collaborative-document tools.
func AllTools() []Tool {
	return append(EditorTools(), DocTools()...)
}

// schema parses a JSON-Schema literal into a RawMessage, panicking on a
// malformed literal — the schemas are compile-time constants, so a bad one is a
// programmer error that should fail fast in tests.
func schema(s string) json.RawMessage {
	var v json.RawMessage
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		panic("mcp: invalid tool schema literal: " + err.Error())
	}
	return v
}
