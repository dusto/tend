// Package harness provides reusable test infrastructure for milestone-0
// integration tests: a fake ACP server and a fake bd, plus helpers to start a
// real daemon wired to them and drive it over the socket as a client. The fake
// ACP server runs as a re-exec of the importing test binary (its TestMain calls
// RunFakeACP when the fake-mode env is set); the daemon spawns it via the config
// from FakeACPConfig.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/acp"
	"github.com/dusto/tend/internal/daemon"
	"github.com/dusto/tend/internal/patch"
	"github.com/dusto/tend/internal/rpc"
)

// Environment variables that switch the re-exec'd test binary into a fake mode.
const (
	EnvFakeACP = "TEND_FAKE_ACP"
	EnvFakeBd  = "TEND_FAKE_BD"
)

// RunFakeACP runs the fake ACP agent over stdio: it serves initialize and
// session/new, and on session/prompt streams a milestone-0 turn — two message
// chunks, a tool call and its completion — before returning end_turn. It is the
// re-exec entrypoint a test binary's TestMain dispatches to when EnvFakeACP is
// set, so the daemon can spawn it as a real provider process.
func RunFakeACP() {
	var nextSession atomic.Int64
	h := rpc.HandlerFunc(func(ctx context.Context, req *rpc.Request) (any, error) {
		switch req.Method {
		case "initialize":
			return acp.InitializeResult{ProtocolVersion: acp.ProtocolVersion}, nil
		case acp.MethodNewSession:
			// Enforce the ACP contract a real agent enforces: mcpServers is a
			// required key (empty array allowed). Rejecting its absence keeps the
			// fake faithful, so a regression that drops the field is caught here
			// rather than only against a live agent.
			var raw map[string]json.RawMessage
			_ = json.Unmarshal(req.Params, &raw)
			if _, ok := raw["mcpServers"]; !ok {
				return nil, &rpc.Error{Code: -32602, Message: "fake acp: session/new missing required mcpServers"}
			}
			// Globally unique: pid distinguishes processes (the pool may spawn
			// several for one {workspace, provider} under concurrent starts) and the
			// counter distinguishes sessions within a process, so no two sessions
			// ever share an id (or therefore an event stream).
			return acp.NewSessionResult{SessionID: fmt.Sprintf("sess-%d-%d", os.Getpid(), nextSession.Add(1))}, nil
		case acp.MethodPrompt:
			var p acp.PromptParams
			_ = json.Unmarshal(req.Params, &p)
			conn := rpc.ConnFromContext(ctx)
			send := func(update map[string]any) {
				_ = conn.Notify(context.Background(), acp.SessionUpdateMethod, map[string]any{
					"sessionId": p.SessionID, "update": update,
				})
			}
			// A prompt of "commands" makes the agent advertise slash commands
			// (ACP available_commands_update) before its messages, so a test can
			// drive the daemon's slash-command aggregation. Gated behind the marker
			// so the default turn keeps its fixed event shape.
			if firstText(p.Prompt) == "commands" {
				send(map[string]any{
					"sessionUpdate": "available_commands_update",
					"availableCommands": []map[string]any{
						{"name": "review", "description": "review the diff", "input": map[string]any{"hint": "<path>"}},
						{"name": "compact"},
					},
				})
			}
			// A prompt of "reqperm" makes the agent request permission for one of its
			// OWN tools over ACP session/request_permission (a request back to the
			// daemon), the way Claude's native Write/Edit/Bash do. The turn blocks in
			// the call until the daemon answers (a prompt-capable client resolves the
			// approval), then streams the outcome as "PERM:<outcome>[:<optionId>]" so a
			// test can assert the mapping. Gated behind the marker so the default turn
			// keeps its fixed shape.
			// "reqperm2" requests permission for two tools concurrently (parallel
			// tool calls) and streams both outcomes, sorted, as "PERM2:<a>,<b>".
			if firstText(p.Prompt) == "reqperm2" {
				res := make(chan string, 2)
				for range 2 {
					go func() { res <- requestPermission(conn, p.SessionID) }()
				}
				got := []string{<-res, <-res}
				sort.Strings(got)
				send(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"text": "PERM2:" + strings.Join(got, ",")}})
				return acp.PromptResult{StopReason: "end_turn"}, nil
			}
			if firstText(p.Prompt) == "reqperm" {
				send(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"text": "PERM:" + requestPermission(conn, p.SessionID)}})
				return acp.PromptResult{StopReason: "end_turn"}, nil
			}
			send(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"text": "hello "}})
			send(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"text": "world"}})
			send(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "read_file"})
			send(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed"})
			// A prompt of "hold:<path>" keeps the turn open (session stays
			// running) until <path> appears, so a test can drive a mid-turn,
			// approval-gated edit before the turn ends. Deterministic: the wait is
			// on a file the test creates, not a sleep.
			if release, ok := holdPath(p.Prompt); ok {
				waitForFile(release, 10*time.Second)
			}
			return acp.PromptResult{StopReason: "end_turn"}, nil
		}
		return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: "fake acp: " + req.Method}
	})
	conn := rpc.NewConn(stdio{}, h)
	<-conn.Done()
}

// firstText returns the text of the prompt's first content block, or "" when the
// prompt is empty or its first block is not text.
func firstText(prompt []json.RawMessage) string {
	if len(prompt) == 0 {
		return ""
	}
	var block struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(prompt[0], &block)
	return block.Text
}

// requestPermission issues an ACP session/request_permission request back to the
// daemon (the way a real agent's native tool does) and returns the resolved
// outcome as "<outcome>[:<optionId>]" (e.g. "selected:allow", "cancelled"). It
// offers the standard allow_always/allow_once/reject_once options and a populated
// rawInput, so a test exercises the real gate bridge and option selection.
func requestPermission(conn *rpc.Conn, sessionID string) string {
	var resp struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = conn.Call(context.Background(), acp.PermissionMethod, map[string]any{
		"sessionId": sessionID,
		"toolCall": map[string]any{
			"toolCallId": "perm-1",
			"title":      "Write file",
			"kind":       "edit",
			"rawInput":   map[string]any{"file_path": "/tmp/x.go", "content": "package x"},
		},
		"options": []map[string]any{
			{"kind": "allow_always", "name": "Allow always", "optionId": "allow_always"},
			{"kind": "allow_once", "name": "Allow", "optionId": "allow"},
			{"kind": "reject_once", "name": "Reject", "optionId": "reject"},
		},
	}, &resp)
	if resp.Outcome.OptionID != "" {
		return resp.Outcome.Outcome + ":" + resp.Outcome.OptionID
	}
	return resp.Outcome.Outcome
}

// holdPath returns the release-file path encoded in a "hold:<path>" prompt, so
// the fake agent knows to keep the turn open until that file appears.
func holdPath(prompt []json.RawMessage) (string, bool) {
	text := firstText(prompt)
	const marker = "hold:"
	if len(text) > len(marker) && text[:len(marker)] == marker {
		return text[len(marker):], true
	}
	return "", false
}

// waitForFile polls until path exists or the deadline passes.
func waitForFile(path string, d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// stdio is the fake agent's transport: read stdin, write stdout.
type stdio struct{}

func (stdio) Read(b []byte) (int, error)  { return os.Stdin.Read(b) }
func (stdio) Write(b []byte) (int, error) { return os.Stdout.Write(b) }
func (stdio) Close() error                { return nil }

// FakeACPConfig returns an ACP config whose only provider, "codex", is exe run
// with EnvFakeACP set — so a daemon built WithACPConfig(FakeACPConfig(exe))
// spawns the fake ACP server instead of the real codex. exe is normally the test
// binary (os.Executable()).
func FakeACPConfig(exe string) *acp.Config {
	return &acp.Config{ACP: acp.Settings{Providers: []acp.Provider{{
		ID:      "codex",
		Command: exe,
		Env:     []string{EnvFakeACP + "=1"},
		CwdMode: acp.CwdInherit,
		Enabled: true,
	}}}}
}

// RunFakeBd acts as the bd CLI: it reads its subcommand from the arguments and
// prints canned JSON. It is stateless (good for wiring tests, not round-trip
// state). It is the re-exec entrypoint for EnvFakeBd.
func RunFakeBd() {
	args := os.Args[1:]
	if len(args) == 0 {
		os.Exit(0)
	}
	switch args[0] {
	case "create":
		title := ""
		if len(args) > 1 {
			title = args[1]
		}
		fmt.Printf(`{"id":"fake-1","title":%q,"status":"open"}`, title)
	case "show":
		fmt.Print(`[{"id":"fake-1","title":"t","status":"open","description":"d"}]`)
	case "list":
		fmt.Print(`[{"id":"fake-1","title":"t","status":"open"}]`)
	}
	os.Exit(0)
}

// StartServer starts a daemon over a fresh unix socket in dir and serves it in
// the background. The caller shuts it down. It returns the socket path.
func StartServer(dir string, opts ...daemon.Option) (*daemon.Server, string, error) {
	sock := filepath.Join(dir, "tend.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, "", err
	}
	srv, err := daemon.New(ln, filepath.Join(dir, "events.log"), opts...)
	if err != nil {
		_ = ln.Close()
		return nil, "", err
	}
	go func() { _ = srv.Serve() }()
	return srv, sock, nil
}

// Client is a connected test client. It dispatches daemon->client notifications
// (event.push, prompt.raise) into collectors so tests can assert on them, and —
// when it acts as a bound editor — answers the daemon->editor reverse requests
// (editor.*) from a settable buffer/diagnostics state.
type Client struct {
	conn *rpc.Conn

	mu      chan struct{} // 1-slot mutex
	events  []api.Event
	prompts []api.PromptRaiseParams

	// Editor state served on daemon->editor reverse calls. buffers holds the
	// files this editor reports as open (content + changedtick); diagnostics
	// holds per-file LSP diagnostics; current is the active buffer's uri.
	buffers     map[string]editorBuffer
	diagnostics map[string][]api.Diagnostic
	current     string
	wroteBuffer map[string]string // uri -> last content written via editor.write_buffer
}

// editorBuffer is an open buffer: its content, changedtick, and the tracked
// anchors (extmark stand-ins) registered on it, keyed by anchor id.
type editorBuffer struct {
	content string
	tick    int64
	anchors map[string]span
}

// span is a half-open byte-offset range [start, end) into a buffer's content.
// Anchors are kept as offsets (not line/col) so they shift with edits the way
// an editor extmark does.
type span struct{ start, end int }

// Dial connects to the daemon at sock.
func Dial(sock string) (*Client, error) {
	nc, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	c := newClient()
	c.conn = rpc.NewConn(nc, rpc.HandlerFunc(c.handle))
	return c, nil
}

// newClient returns a Client with empty editor state and no connection.
func newClient() *Client {
	c := &Client{
		mu:          make(chan struct{}, 1),
		buffers:     make(map[string]editorBuffer),
		diagnostics: make(map[string][]api.Diagnostic),
		wroteBuffer: make(map[string]string),
	}
	c.mu <- struct{}{}
	return c
}

// SetOpenBuffer makes this editor report uri as an open buffer with the given
// content (and a fixed changedtick), and marks it the current buffer. It is how
// a test arms the editor before a reverse call reads it.
func (c *Client) SetOpenBuffer(uri, content string) {
	c.lock()
	defer c.unlock()
	c.buffers[uri] = editorBuffer{content: content, tick: 1}
	c.current = uri
}

// SetAnchor registers a tracked anchor id spanning r in the open buffer uri, so
// an anchor-mode editor.patch_buffer can address that section. Like an editor
// extmark, the anchor then moves with edits made elsewhere in the buffer. The
// buffer must already be open (SetOpenBuffer) and r valid within it.
func (c *Client) SetAnchor(uri, id string, r api.Range) error {
	c.lock()
	defer c.unlock()
	b, ok := c.buffers[uri]
	if !ok {
		return fmt.Errorf("harness: buffer %s not open", uri)
	}
	start, err := posOffset(b.content, r.Start)
	if err != nil {
		return err
	}
	end, err := posOffset(b.content, r.End)
	if err != nil {
		return err
	}
	if start > end {
		return fmt.Errorf("harness: anchor %s: start after end", id)
	}
	if b.anchors == nil {
		b.anchors = make(map[string]span)
	}
	b.anchors[id] = span{start: start, end: end}
	c.buffers[uri] = b
	return nil
}

// Anchor returns the current text of anchor id in buffer uri, so a test can
// compute a BaseSectionHash or assert an anchor-mode patch landed.
func (c *Client) Anchor(uri, id string) (string, bool) {
	c.lock()
	defer c.unlock()
	b, ok := c.buffers[uri]
	if !ok {
		return "", false
	}
	sp, ok := b.anchors[id]
	if !ok {
		return "", false
	}
	return b.content[sp.start:sp.end], true
}

// Buffer returns the open buffer uri's current content and changedtick.
func (c *Client) Buffer(uri string) (content string, tick int64, ok bool) {
	c.lock()
	defer c.unlock()
	b, ok := c.buffers[uri]
	return b.content, b.tick, ok
}

// SetDiagnostics sets the diagnostics this editor reports for uri.
func (c *Client) SetDiagnostics(uri string, diags []api.Diagnostic) {
	c.lock()
	defer c.unlock()
	c.diagnostics[uri] = diags
}

// WroteBuffer returns the content last written to uri via editor.write_buffer,
// so a test can confirm an approved open-buffer edit was applied through the
// reverse call rather than to disk.
func (c *Client) WroteBuffer(uri string) (string, bool) {
	c.lock()
	defer c.unlock()
	v, ok := c.wroteBuffer[uri]
	return v, ok
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) handle(_ context.Context, req *rpc.Request) (any, error) {
	switch req.Method {
	case "event.push":
		var p api.EventPushParams
		if json.Unmarshal(req.Params, &p) == nil {
			c.lock()
			c.events = append(c.events, p.Event)
			c.unlock()
		}
	case "prompt.raise":
		var p api.PromptRaiseParams
		if json.Unmarshal(req.Params, &p) == nil {
			c.lock()
			c.prompts = append(c.prompts, p)
			c.unlock()
		}
	case "editor.current_buffer":
		c.lock()
		defer c.unlock()
		return api.EditorCurrentBufferResult{URI: c.current}, nil
	case "editor.read_buffer":
		var p api.EditorReadBufferParams
		_ = json.Unmarshal(req.Params, &p)
		c.lock()
		defer c.unlock()
		if b, ok := c.buffers[p.URI]; ok {
			tick := b.tick
			return api.EditorReadBufferResult{Content: b.content, Base: api.FileBase{ChangedTick: &tick}, Open: true}, nil
		}
		// Not open here: the daemon falls back to disk.
		return api.EditorReadBufferResult{Open: false}, nil
	case "editor.write_buffer":
		var p api.EditorWriteBufferParams
		_ = json.Unmarshal(req.Params, &p)
		c.lock()
		defer c.unlock()
		c.wroteBuffer[p.URI] = p.Content
		next := c.buffers[p.URI].tick + 1
		c.buffers[p.URI] = editorBuffer{content: p.Content, tick: next}
		return api.EditorWriteBufferResult{Base: api.FileBase{ChangedTick: &next}}, nil
	case "editor.patch_buffer":
		var p api.EditorPatchBufferParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
		}
		c.lock()
		defer c.unlock()
		return c.patchBuffer(p)
	case "editor.diagnostics":
		var p api.EditorDiagnosticsParams
		_ = json.Unmarshal(req.Params, &p)
		c.lock()
		defer c.unlock()
		_, open := c.buffers[p.URI]
		return api.EditorDiagnosticsResult{URI: p.URI, Open: open, Diagnostics: c.diagnostics[p.URI]}, nil
	}
	return nil, nil
}

// patchBuffer serves editor.patch_buffer against the fake buffer state. Anchor
// mode verifies the anchor's section hash and replaces its span; range mode
// verifies the changedtick and applies the edits via internal/patch. Either way
// a stale base is an ErrConflict rpc error, the tick advances, and the other
// anchors shift with the edit. The caller holds c.mu.
func (c *Client) patchBuffer(p api.EditorPatchBufferParams) (any, error) {
	conflict := func(msg string) error {
		data, _ := json.Marshal(api.ConflictData{URI: p.URI})
		return &rpc.Error{Code: api.ErrConflict, Message: msg, Data: data}
	}
	invalid := func(err error) error {
		return &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
	}
	anchorMode, rangeMode := p.AnchorID != "", len(p.Edits) > 0
	if anchorMode == rangeMode {
		return nil, invalid(errors.New("exactly one of anchor_id or edits is required"))
	}
	b, ok := c.buffers[p.URI]
	if !ok {
		return nil, invalid(fmt.Errorf("buffer %s not open", p.URI))
	}
	anchors := make(map[string]span, len(b.anchors))
	maps.Copy(anchors, b.anchors)

	var content string
	res := api.EditorPatchBufferResult{}
	if anchorMode {
		sp, ok := b.anchors[p.AnchorID]
		if !ok {
			return nil, conflict("unknown anchor " + p.AnchorID)
		}
		if p.BaseSectionHash != "" && sectionHash(b.content[sp.start:sp.end]) != p.BaseSectionHash {
			return nil, conflict("anchor section changed")
		}
		content = b.content[:sp.start] + p.NewText + b.content[sp.end:]
		for id, a := range anchors {
			anchors[id] = shiftSpan(a, sp, len(p.NewText))
		}
		// The patched anchor spans exactly its new text. shiftSpan alone would
		// leave an empty anchor empty (an insert at its end lands after it).
		anchors[p.AnchorID] = span{sp.start, sp.start + len(p.NewText)}
		res.SectionHash = sectionHash(p.NewText)
	} else {
		if p.Base.ChangedTick == nil || *p.Base.ChangedTick != b.tick {
			return nil, conflict("buffer changedtick moved on")
		}
		out, err := patch.Apply([]byte(b.content), p.Edits)
		if err != nil {
			return nil, invalid(err)
		}
		content = string(out)
		shiftAnchors(anchors, b.content, p.Edits)
	}

	next := b.tick + 1
	c.buffers[p.URI] = editorBuffer{content: content, tick: next, anchors: anchors}
	res.Base = api.FileBase{ChangedTick: &next}
	return res, nil
}

// shiftAnchors moves anchors (offsets into base) through edits the way an editor
// shifts extmarks, in the same canonical order patch.Apply uses: by start
// offset against base, a zero-length insert before a replacement at the same
// start, and input order among ties. Edits must already be validated by
// patch.Apply against base.
func shiftAnchors(anchors map[string]span, base string, edits []api.TextEdit) {
	type edit struct {
		sp    span
		n     int
		order int
	}
	es := make([]edit, len(edits))
	for i, e := range edits {
		start, _ := posOffset(base, e.Range.Start)
		end, _ := posOffset(base, e.Range.End)
		es[i] = edit{span{start, end}, len(e.NewText), i}
	}
	sort.SliceStable(es, func(i, j int) bool {
		a, b := es[i], es[j]
		if a.sp.start != b.sp.start {
			return a.sp.start < b.sp.start
		}
		aIns, bIns := a.sp.start == a.sp.end, b.sp.start == b.sp.end
		if aIns != bIns {
			return aIns
		}
		return a.order < b.order
	})
	// Apply left to right, translating each base span by the size delta of the
	// edits already applied before it, so anchors are shifted in the current
	// (partially patched) coordinates.
	delta := 0
	for _, e := range es {
		cur := span{e.sp.start + delta, e.sp.end + delta}
		for id, a := range anchors {
			anchors[id] = shiftSpan(a, cur, e.n)
		}
		delta += e.n - (e.sp.end - e.sp.start)
	}
}

// sectionHash is the canonical anchor section hash: the lowercase hex SHA-256
// of the section's lines joined by "\n" with no trailing newline, matching
// Neovim's vim.fn.sha256(table.concat(lines, "\n")). An anchor whose span ends
// at the start of the next line includes that line's terminator, which the
// line-joined form omits, so one trailing "\n" is dropped before hashing.
func sectionHash(section string) string {
	return patch.ContentHash([]byte(strings.TrimSuffix(section, "\n")))
}

// shiftSpan moves anchor a to account for edit replacing span e with n bytes.
// An anchor wholly before the edit is untouched, one wholly after shifts by the
// size delta, and one overlapping the edit grows or shrinks to still cover it.
func shiftSpan(a, e span, n int) span {
	delta := n - (e.end - e.start)
	switch {
	case a.end <= e.start:
		return a
	case a.start >= e.end:
		return span{a.start + delta, a.end + delta}
	default:
		return span{min(a.start, e.start), max(a.end, e.end) + delta}
	}
}

// posOffset converts a {line, byte_col} position to a byte offset in content.
func posOffset(content string, p api.Position) (int, error) {
	line, off := 0, 0
	for line < p.Line {
		i := strings.IndexByte(content[off:], '\n')
		if i < 0 {
			return 0, fmt.Errorf("harness: line %d out of range", p.Line)
		}
		off += i + 1
		line++
	}
	lineLen := strings.IndexByte(content[off:], '\n')
	if lineLen < 0 {
		lineLen = len(content) - off
	}
	if p.Line < 0 || p.ByteCol < 0 || p.ByteCol > lineLen {
		return 0, fmt.Errorf("harness: position %d:%d out of range", p.Line, p.ByteCol)
	}
	return off + p.ByteCol, nil
}

func (c *Client) lock()   { <-c.mu }
func (c *Client) unlock() { c.mu <- struct{}{} }

// Call invokes a daemon method.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	return c.conn.Call(ctx, method, params, result)
}

// Events returns the collected events on a stream, in arrival order.
func (c *Client) Events(stream api.StreamID) []api.Event {
	c.lock()
	defer c.unlock()
	var out []api.Event
	for _, ev := range c.events {
		if ev.StreamID == stream {
			out = append(out, ev)
		}
	}
	return out
}

// EventTypes returns the types of collected events on a stream, in arrival order.
func (c *Client) EventTypes(stream api.StreamID) []string {
	c.lock()
	defer c.unlock()
	var out []string
	for _, ev := range c.events {
		if ev.StreamID == stream {
			out = append(out, ev.Type)
		}
	}
	return out
}

// Prompts returns the prompts raised to this client.
func (c *Client) Prompts() []api.PromptRaiseParams {
	c.lock()
	defer c.unlock()
	return append([]api.PromptRaiseParams(nil), c.prompts...)
}

// WaitEventCount waits until at least n events have arrived on a stream.
func (c *Client) WaitEventCount(stream api.StreamID, n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if len(c.EventTypes(stream)) >= n {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// WaitPrompt waits until at least one prompt has been raised and returns the
// first. A mutating call (e.g. file.patch) blocks on the approval gate, so a
// test issues it on another goroutine, waits here for the prompt, then resolves
// it with approval.respond.
func (c *Client) WaitPrompt(d time.Duration) (api.PromptRaiseParams, bool) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if p := c.Prompts(); len(p) > 0 {
			return p[0], true
		}
		time.Sleep(time.Millisecond)
	}
	return api.PromptRaiseParams{}, false
}
