package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
	"github.com/dusto/tend/internal/collab"
	"github.com/dusto/tend/internal/mcp"
	"github.com/dusto/tend/internal/version"
)

// minMCPBridge is the lowest plugin_to_daemon contract the MCP bridge needs: its
// tools call the file and collab methods, and the newest of those, collab.*
// (backing the doc_* tools), landed at 0.31.0. Handshaking against this makes a
// too-old daemon fail clearly at connect rather than advertising a tool and then
// getting a missing-method error on the first call. Bump this in step with the
// newest daemon method any tool calls.
const minMCPBridge = "0.31.0"

// mcpCommand runs tend as a Model Context Protocol server over stdio. An ACP
// agent spawns it (declared via session/new.mcpServers) and calls tend's editor
// tools, so an agent that does not use ACP's client fs callbacks can still work
// through the editor. See docs/adr/0004. The server dials the running daemon and
// routes each tool call to it, scoped to --session.
func mcpCommand() *cli.Command {
	return &cli.Command{
		Name:  "mcp",
		Usage: "run as an MCP server exposing tend's editor tools (spawned by an agent)",
		Description: "Speak the Model Context Protocol over stdio (newline-delimited JSON-RPC 2.0 " +
			"on stdin/stdout) so an ACP agent can call tend's editor tools. Not run by hand; the " +
			"daemon declares it via session/new.mcpServers and the agent spawns it.",
		Flags: []cli.Flag{
			// --session binds this bridge to one session so tool calls route to
			// the right editor. Used when the session id is known up front.
			&cli.StringFlag{Name: "session", Usage: "session id this bridge serves"},
			// --bridge is how the daemon binds a spawned bridge: it declares a
			// token (the session id does not exist yet at declaration time) and
			// the bridge resolves it to a session id via mcp.resolve on first use.
			&cli.StringFlag{Name: "bridge", Usage: "bridge token; resolved to a session id at runtime"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			// Dial the daemon up front: the bridge is spawned inside a live
			// session, so the daemon is running. Tool calls reuse this one
			// connection (the stdio server processes messages sequentially).
			conn, err := dialRegister(ctx, cmd.String("socket"), "tend-mcp", minMCPBridge)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()

			srv := mcp.NewServer(mcp.Options{
				Name:    "tend",
				Version: version.Version,
				Tools:   mcp.AllTools(),
				Caller:  &daemonCaller{conn: conn, session: cmd.String("session"), token: cmd.String("bridge")},
			})
			return srv.Serve(ctx, os.Stdin, os.Stdout)
		},
	}
}

// daemonCaller routes MCP tools/call invocations to the daemon over conn, scoped
// to one session. It implements mcp.ToolCaller.
//
// The session is identified either directly (session, from --session) or by a
// bridge token (token, from --bridge) resolved to a session id at runtime — the
// daemon declares the bridge before the provider assigns the session id, so the
// id is not known until the bridge dials back. Resolution is done once, lazily,
// on the first tool call (always inside a prompt turn, well after the daemon has
// bound the token), and cached.
type daemonCaller struct {
	conn    *client.Conn
	session string
	token   string

	resolveOnce sync.Once
	resolveErr  error
}

// sessionID returns the session this bridge serves, resolving the bridge token
// on first use when no session id was given directly.
func (c *daemonCaller) sessionID(ctx context.Context) (string, error) {
	if c.session != "" {
		return c.session, nil
	}
	if c.token == "" {
		return "", fmt.Errorf("no session is bound to this mcp bridge")
	}
	c.resolveOnce.Do(func() {
		var res api.MCPResolveResult
		if err := c.conn.Call(ctx, "mcp.resolve", api.MCPResolveParams{Token: c.token}, &res); err != nil {
			c.resolveErr = err
			return
		}
		c.session = string(res.SessionID)
	})
	if c.resolveErr != nil {
		return "", c.resolveErr
	}
	if c.session == "" {
		return "", fmt.Errorf("no session is bound to this mcp bridge")
	}
	return c.session, nil
}

func (c *daemonCaller) Call(ctx context.Context, name string, arguments json.RawMessage) (string, error) {
	switch name {
	case "read_buffer":
		return c.readBuffer(ctx, arguments)
	case "open_buffer":
		return c.openBuffer(ctx, arguments)
	case "write_buffer":
		return c.writeBuffer(ctx, arguments)
	case "edit_buffer":
		return c.editBuffer(ctx, arguments)
	case "doc_outline":
		return c.docOutline(ctx, arguments)
	case "doc_read_section":
		return c.docReadSection(ctx, arguments)
	case "doc_write_section":
		return c.docWriteSection(ctx, arguments)
	case "doc_post_comment":
		return c.docPostComment(ctx, arguments)
	case "doc_set_status":
		return c.docSetStatus(ctx, arguments)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

// readBuffer implements the read_buffer tool via file.read, scoped to the
// bridge's session so the content reflects that session's editor (its live
// buffer when open, otherwise disk).
func (c *daemonCaller) readBuffer(ctx context.Context, arguments json.RawMessage) (string, error) {
	var a struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(arguments, &a); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	if a.URI == "" {
		return "", fmt.Errorf("uri is required")
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	res, err := c.read(ctx, sid, a.URI)
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

// openBuffer implements the open_buffer tool via file.open, asking the bridge's
// session to open the file in its editor. Non-mutating: it reports whether an
// editor received the request (a headless session is a no-op, not an error).
func (c *daemonCaller) openBuffer(ctx context.Context, arguments json.RawMessage) (string, error) {
	var a struct {
		URI *string `json:"uri"`
	}
	if err := json.Unmarshal(arguments, &a); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	if a.URI == nil || *a.URI == "" {
		return "", fmt.Errorf("uri is required")
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	var res api.FileOpenResult
	if err := c.conn.Call(ctx, "file.open", api.FileOpenParams{
		SessionID: api.SessionID(sid),
		URI:       *a.URI,
	}, &res); err != nil {
		return "", err
	}
	if !res.Open {
		return "no editor is attached to this session, so nothing was opened", nil
	}
	return "opened", nil
}

// writeBuffer implements the write_buffer tool: it proposes replacing the whole
// file via file.write, which runs the daemon's change-set -> approval flow, so
// the user reviews a diff and the write lands only if they approve.
func (c *daemonCaller) writeBuffer(ctx context.Context, arguments json.RawMessage) (string, error) {
	uri, newText, err := parseWriteArgs(arguments)
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}

	base, err := c.read(ctx, sid, uri)
	if err != nil {
		return "", err
	}
	var res api.FileMutationResult
	if err := c.conn.Call(ctx, "file.write", api.FileWriteParams{
		SessionID: api.SessionID(sid),
		URI:       uri,
		Content:   newText,
		Base:      base.Base,
	}, &res); err != nil {
		return "", err
	}
	return mutationSummary(res), nil
}

// editBuffer implements the edit_buffer tool: it proposes targeted text edits
// via file.patch, which (like write) runs through the change-set -> approval
// flow. Positions are 0-indexed line and byte column, matching api.Range.
func (c *daemonCaller) editBuffer(ctx context.Context, arguments json.RawMessage) (string, error) {
	uri, edits, err := parseEditArgs(arguments)
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}

	base, err := c.read(ctx, sid, uri)
	if err != nil {
		return "", err
	}
	var res api.FileMutationResult
	if err := c.conn.Call(ctx, "file.patch", api.FilePatchParams{
		SessionID: api.SessionID(sid),
		URI:       uri,
		Edits:     edits,
		Base:      base.Base,
	}, &res); err != nil {
		return "", err
	}
	return mutationSummary(res), nil
}

// parseWriteArgs validates write_buffer arguments at the bridge boundary. MCP
// arguments come from model output, so a JSON-schema "required" is only a hint;
// the required fields are decoded as pointers to distinguish an omitted field
// from its zero value. A missing new_text is rejected rather than becoming a
// silent proposal to blank the file, but an explicit empty new_text is a valid
// whole-file clear.
func parseWriteArgs(arguments json.RawMessage) (uri, newText string, err error) {
	var a struct {
		URI     *string `json:"uri"`
		NewText *string `json:"new_text"`
	}
	if err := json.Unmarshal(arguments, &a); err != nil {
		return "", "", fmt.Errorf("invalid arguments: %w", err)
	}
	if a.URI == nil || *a.URI == "" {
		return "", "", fmt.Errorf("uri is required")
	}
	if a.NewText == nil {
		return "", "", fmt.Errorf("new_text is required")
	}
	return *a.URI, *a.NewText, nil
}

// parseEditArgs validates edit_buffer arguments at the bridge boundary. Every
// range field is decoded as a pointer so an omitted start_line/start_column/
// end_line/end_column does not silently collapse to a 0:0 edit; new_text is
// required present but may be empty (a pure deletion of the range).
func parseEditArgs(arguments json.RawMessage) (uri string, edits []api.TextEdit, err error) {
	var a struct {
		URI   *string `json:"uri"`
		Edits []struct {
			StartLine   *int    `json:"start_line"`
			StartColumn *int    `json:"start_column"`
			EndLine     *int    `json:"end_line"`
			EndColumn   *int    `json:"end_column"`
			NewText     *string `json:"new_text"`
		} `json:"edits"`
	}
	if err := json.Unmarshal(arguments, &a); err != nil {
		return "", nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if a.URI == nil || *a.URI == "" {
		return "", nil, fmt.Errorf("uri is required")
	}
	if len(a.Edits) == 0 {
		return "", nil, fmt.Errorf("edits is required and must be non-empty")
	}
	edits = make([]api.TextEdit, len(a.Edits))
	for i, e := range a.Edits {
		if e.StartLine == nil || e.StartColumn == nil || e.EndLine == nil || e.EndColumn == nil || e.NewText == nil {
			return "", nil, fmt.Errorf("edits[%d]: start_line, start_column, end_line, end_column, and new_text are all required", i)
		}
		edits[i] = api.TextEdit{
			Range: api.Range{
				Start: api.Position{Line: *e.StartLine, ByteCol: *e.StartColumn},
				End:   api.Position{Line: *e.EndLine, ByteCol: *e.EndColumn},
			},
			NewText: *e.NewText,
		}
	}
	return *a.URI, edits, nil
}

// read fetches the file's current content and base from the daemon, scoped to
// the bridge's session. Callers use the base for conflict detection: it is the
// revision the mutation is submitted against, so the daemon's apply-time recheck
// catches any change during the approval wait. (The user's review of the diff is
// the ultimate guard against an edit computed against stale content.)
func (c *daemonCaller) read(ctx context.Context, sid, uri string) (api.FileReadResult, error) {
	var res api.FileReadResult
	err := c.conn.Call(ctx, "file.read", api.FileReadParams{
		SessionID: api.SessionID(sid),
		URI:       uri,
	}, &res)
	return res, err
}

// mutationSummary renders a file mutation result as tool output. An unapproved
// mutation is not a tool error — the user chose not to apply it — so it returns
// a plain message the agent can act on rather than surfacing isError.
func mutationSummary(res api.FileMutationResult) string {
	if !res.Applied {
		if res.Reason != "" {
			return "not applied: " + res.Reason
		}
		return "not applied (the user did not approve the change)"
	}
	return "applied"
}

// docArgs are the doc_* tool arguments. Required string fields are decoded as
// pointers so an omitted field is distinguished from an explicit empty one
// (new_text may legitimately be empty: clearing a section).
type docArgs struct {
	URI             *string `json:"uri"`
	SectionID       *string `json:"section_id"`
	NewText         *string `json:"new_text"`
	BaseSectionHash *string `json:"base_section_hash"`
	Summary         string  `json:"summary"`
	Body            *string `json:"body"`
	Severity        string  `json:"severity"`
	State           *string `json:"state"`
	Message         string  `json:"message"`
}

// parseDocArgs decodes doc_* arguments and checks that each named field is
// present (and, except new_text, non-empty).
func parseDocArgs(arguments json.RawMessage, required ...string) (docArgs, error) {
	var a docArgs
	if err := json.Unmarshal(arguments, &a); err != nil {
		return a, fmt.Errorf("invalid arguments: %w", err)
	}
	fields := map[string]*string{
		"uri": a.URI, "section_id": a.SectionID, "new_text": a.NewText,
		"base_section_hash": a.BaseSectionHash, "body": a.Body, "state": a.State,
	}
	for _, name := range required {
		v := fields[name]
		if v == nil || (*v == "" && name != "new_text") {
			return a, fmt.Errorf("%s is required", name)
		}
	}
	return a, nil
}

// outlineSection is one section in the compact outline the doc tools return.
type outlineSection struct {
	SectionID string `json:"section_id"`
	Heading   string `json:"heading,omitempty"`
	Level     int    `json:"level,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Role      string `json:"role,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	Owner     string `json:"owner,omitempty"`
	State     string `json:"state,omitempty"`
	Status    string `json:"status,omitempty"`
}

// docOutline is the compact document summary returned by doc_outline.
type docOutline struct {
	URI              string            `json:"uri"`
	ApplyMode        string            `json:"apply_mode"`
	Sections         []outlineSection  `json:"sections"`
	PendingProposals []outlineProposal `json:"pending_proposals,omitempty"`
}

type outlineProposal struct {
	ProposalID string `json:"proposal_id"`
	SectionID  string `json:"section_id"`
	SessionID  string `json:"session_id,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

// outlineOf condenses a collab document snapshot for an agent.
func outlineOf(st api.CollabDocState) docOutline {
	out := docOutline{URI: st.URI, ApplyMode: st.ApplyMode, Sections: make([]outlineSection, 0, len(st.Anchors))}
	for _, a := range st.Anchors {
		out.Sections = append(out.Sections, outlineSection{
			SectionID: a.ID, Heading: a.Heading, Level: a.Level, StartLine: a.StartLine, EndLine: a.EndLine,
			Role: a.Role, Provider: a.Provider, Mode: a.Mode, Prompt: a.Prompt,
			Owner: string(a.OwnerSessionID), State: a.State, Status: a.StatusMessage,
		})
	}
	for _, p := range st.Proposals {
		if p.Status == api.ProposalStatusPending {
			out.PendingProposals = append(out.PendingProposals, outlineProposal{
				ProposalID: p.ProposalID, SectionID: p.SectionID, SessionID: string(p.SessionID), Summary: p.Summary,
			})
		}
	}
	return out
}

func toJSON(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// status fetches the collab snapshot of uri, scoped to the bridge's session.
func (c *daemonCaller) status(ctx context.Context, sid, uri string) (api.CollabDocState, error) {
	var st api.CollabDocState
	err := c.conn.Call(ctx, "collab.status", api.CollabStatusParams{SessionID: api.SessionID(sid), URI: uri}, &st)
	return st, err
}

// docOutline implements doc_outline via collab.status.
func (c *daemonCaller) docOutline(ctx context.Context, arguments json.RawMessage) (string, error) {
	a, err := parseDocArgs(arguments, "uri")
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	st, err := c.status(ctx, sid, *a.URI)
	if err != nil {
		return "", err
	}
	return toJSON(outlineOf(st))
}

// sectionRead is doc_read_section's result.
type sectionRead struct {
	SectionID   string           `json:"section_id"`
	SectionHash string           `json:"section_hash"`
	StartLine   int              `json:"start_line"`
	EndLine     int              `json:"end_line"`
	Content     string           `json:"content"`
	Outline     []outlineSection `json:"outline"`
}

// docReadSection implements doc_read_section: the section's geometry comes from
// collab.status, its text from file.read (the live buffer when open), and its
// hash is computed canonically over exactly those lines.
func (c *daemonCaller) docReadSection(ctx context.Context, arguments json.RawMessage) (string, error) {
	a, err := parseDocArgs(arguments, "uri", "section_id")
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	st, err := c.status(ctx, sid, *a.URI)
	if err != nil {
		return "", err
	}
	file, err := c.read(ctx, sid, *a.URI)
	if err != nil {
		return "", err
	}
	res, err := extractSection(st, file.Content, *a.SectionID)
	if err != nil {
		return "", err
	}
	return toJSON(res)
}

// extractSection slices section id out of content using live bounds. It
// re-parses content first so lines appended to the section since the last
// anchor sync are never truncated; if the section is a custom non-parsed anchor
// it falls back to the cached range only when its hash still matches. A missing
// section whose cached hash no longer matches fails as a stale anchor rather
// than returning unrelated text.
func extractSection(st api.CollabDocState, content, id string) (sectionRead, error) {
	var anchor *api.CollabAnchor
	for i := range st.Anchors {
		if st.Anchors[i].ID == id {
			anchor = &st.Anchors[i]
			break
		}
	}
	if anchor == nil {
		return sectionRead{}, fmt.Errorf("unknown section %q (see doc_outline)", id)
	}
	lines := collab.SplitLines(content)
	start, end, found := 0, 0, false
	for _, p := range collab.Parse(content) {
		if p.ID == id {
			start, end, found = p.StartLine, p.EndLine, true
			break
		}
	}
	if !found {
		cStart, cEnd := anchor.StartLine, anchor.EndLine
		fits := cStart >= 0 && cStart <= cEnd && cEnd <= len(lines)
		if !fits || collab.SectionHash(lines[cStart:cEnd]) != anchor.SectionHash {
			return sectionRead{}, fmt.Errorf("section %q is stale or no longer in the document", id)
		}
		start, end = cStart, cEnd
	}
	body := lines[start:end]
	return sectionRead{
		SectionID:   id,
		SectionHash: collab.SectionHash(body),
		StartLine:   start,
		EndLine:     end,
		Content:     strings.Join(body, "\n"),
		Outline:     outlineOf(st).Sections,
	}, nil
}

// docWriteSection implements doc_write_section via collab.write_section.
func (c *daemonCaller) docWriteSection(ctx context.Context, arguments json.RawMessage) (string, error) {
	a, err := parseDocArgs(arguments, "uri", "section_id", "new_text", "base_section_hash")
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	var res api.CollabWriteSectionResult
	if err := c.conn.Call(ctx, "collab.write_section", api.CollabWriteSectionParams{
		SessionID:       api.SessionID(sid),
		URI:             *a.URI,
		SectionID:       *a.SectionID,
		NewText:         *a.NewText,
		BaseSectionHash: *a.BaseSectionHash,
		Summary:         a.Summary,
	}, &res); err != nil {
		return "", err
	}
	return writeSectionSummary(res), nil
}

// writeSectionSummary renders a section write's outcome as tool output. A
// refused write (another agent holds the section, or the user denied it) is a
// plain outcome, not a tool error.
func writeSectionSummary(res api.CollabWriteSectionResult) string {
	switch {
	case res.Applied:
		return "applied to the live buffer (new section_hash " + res.SectionHash + ")"
	case res.Staged:
		msg := "staged as proposal " + res.ProposalID + " for the user to accept or reject"
		if res.Reason != "" {
			msg += " (" + res.Reason + ")"
		}
		return msg
	case res.Reason != "":
		return "not written: " + res.Reason
	default:
		return "not written"
	}
}

// docPostComment implements doc_post_comment via collab.post_comment.
func (c *daemonCaller) docPostComment(ctx context.Context, arguments json.RawMessage) (string, error) {
	a, err := parseDocArgs(arguments, "uri", "section_id", "body")
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	var res api.CollabComment
	if err := c.conn.Call(ctx, "collab.post_comment", api.CollabPostCommentParams{
		SessionID: api.SessionID(sid),
		URI:       *a.URI,
		SectionID: *a.SectionID,
		Body:      *a.Body,
		Severity:  a.Severity,
	}, &res); err != nil {
		return "", err
	}
	return "comment " + res.CommentID + " posted on section " + res.SectionID, nil
}

// docSetStatus implements doc_set_status via collab.set_status.
func (c *daemonCaller) docSetStatus(ctx context.Context, arguments json.RawMessage) (string, error) {
	a, err := parseDocArgs(arguments, "uri", "section_id", "state")
	if err != nil {
		return "", err
	}
	sid, err := c.sessionID(ctx)
	if err != nil {
		return "", err
	}
	var res api.CollabSetStatusResult
	if err := c.conn.Call(ctx, "collab.set_status", api.CollabSetStatusParams{
		SessionID: api.SessionID(sid),
		URI:       *a.URI,
		SectionID: *a.SectionID,
		State:     *a.State,
		Message:   a.Message,
	}, &res); err != nil {
		return "", err
	}
	return "section " + res.Anchor.ID + " is now " + res.Anchor.State, nil
}
