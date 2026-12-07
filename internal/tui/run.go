package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
)

// Config is what a shell needs to reach the daemon and scope itself.
type Config struct {
	// Socket is the tendd socket ("" = the default).
	Socket string
	// Workspace scopes the shell and its surface registration ("" = all).
	Workspace string
	// Once renders a single snapshot and exits (statusbar, approvals, roster).
	Once bool
	// Session and Provider select/start the chat session.
	Session  string
	Provider string
	// Cwd is the worktree root for a chat session the shell starts itself.
	Cwd string
	// ClientID overrides the registered client id (default tend-<surface>-<pid>).
	ClientID string
	// Poll is the periodic snapshot refresh (default 3s); Backoff the first
	// re-dial delay (default 250ms).
	Poll    time.Duration
	Backoff time.Duration
	// Drain bounds how long chat waits at end of input for a running turn's final
	// events (default 3s); RPCTimeout bounds each chat RPC except agent.prompt
	// (default 10s).
	Drain      time.Duration
	RPCTimeout time.Duration
}

// minPluginToDaemon matches the CLI's other read-only commands; registering
// surfaces raises it automatically.
const minPluginToDaemon = "0.8.0"

func (c Config) options(surface string, own bool) client.Options {
	id := c.ClientID
	if id == "" {
		id = fmt.Sprintf("tend-%s-%d", surface, os.Getpid())
	}
	o := client.Options{
		Socket:            c.Socket,
		ClientID:          id,
		Role:              api.RoleObserver,
		MinPluginToDaemon: minPluginToDaemon,
	}
	if own {
		o.Surfaces = []string{surface}
		o.WorkspaceID = c.Workspace
		// Only the approvals console answers prompts; claiming it elsewhere would
		// let a read-only view look capable.
		o.PromptCapable = surface == api.SurfaceApprovals
	}
	return o
}

func (c Config) newLink(surface string) *Link {
	l := NewLink(c.options(surface, true))
	if c.Backoff > 0 {
		l.Backoff = c.Backoff
	}
	return l
}

// Terminal is the shell's view of the terminal: where it draws and reads. All
// fields are plain values or io interfaces, so tests drive it with buffers.
type Terminal struct {
	// In supplies key presses (nil: no keyboard). For chat it supplies lines.
	In io.Reader
	// Out receives rendering.
	Out io.Writer
	// TTY marks Out as an interactive terminal: ANSI in-place redraw, alternate
	// screen, color. False appends plain text (pipes, logs, tests).
	TTY bool
	// Size reports the screen size (nil: 80x24).
	Size func() (w, h int)
}

func (t Terminal) size() (int, int) {
	if t.Size == nil {
		return 80, 24
	}
	return t.Size()
}

func (t Terminal) style() Style { return Style{Color: t.TTY} }

// RunOnce connects once, renders one plain snapshot of p, and disconnects. It
// registers no surface: a scripted snapshot must not claim ownership of a UI.
func RunOnce(ctx context.Context, cfg Config, t Terminal, p Panel) error {
	conn, err := client.Dial(ctx, cfg.options(p.Surface(), false))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	p.SetConnected(true)
	if err := p.Fetch(ctx, conn); err != nil {
		return err
	}
	_, err = fmt.Fprintln(t.Out, p.View(0, 0, Style{}))
	return err
}

// RunPanel runs a live panel until the user quits or ctx ends. It registers the
// panel's surface, follows the workspace stream (when scoped), refreshes on
// events and on a timer, and redraws. On return the connection is closed, so the
// daemon drops the surface and peers (tend.nvim) take it back.
func RunPanel(ctx context.Context, cfg Config, t Terminal, p Panel) error {
	ctx, cancel := context.WithCancel(ctx)
	link := cfg.newLink(p.Surface())
	if cfg.Workspace != "" {
		_ = link.Subscribe(ctx, api.WorkspaceStream(api.WorkspaceID(cfg.Workspace))) // recorded; subscribed on connect
	}
	linkDone := make(chan struct{})
	go func() { defer close(linkDone); link.Run(ctx) }()
	defer func() { cancel(); <-linkDone }()

	var keys <-chan Key
	if t.In != nil {
		keys = ReadKeys(ctx, t.In)
	}
	poll := cfg.Poll
	if poll <= 0 {
		poll = 3 * time.Second
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()

	scr := newScreen(t, p.Inline())
	scr.enter()
	defer scr.leave()

	connected := false
	fetch := func() {
		if !connected {
			return
		}
		fctx, fcancel := context.WithTimeout(ctx, 5*time.Second)
		defer fcancel()
		p.SetError(p.Fetch(fctx, link))
	}
	for {
		scr.draw(p)
		select {
		case <-ctx.Done():
			return nil
		case m := <-link.Msgs():
			switch m.Kind {
			case MsgConnected:
				connected = true
				p.SetConnected(true)
				fetch()
			case MsgDisconnected:
				connected = false
				p.SetConnected(false)
				p.SetError(m.Err)
			case MsgEvent:
				if p.Event(m.Event) {
					fetch()
				}
			}
		case <-tick.C:
			fetch()
		case k, ok := <-keys:
			if !ok {
				keys = nil
				continue
			}
			kctx, kcancel := context.WithTimeout(ctx, 10*time.Second)
			quit := p.Key(kctx, link, k)
			kcancel()
			if quit {
				return nil
			}
		}
	}
}

// screen draws a Panel onto a Terminal.
type screen struct {
	t      Terminal
	inline bool
	last   string // last plain frame, to avoid re-appending identical lines
}

func newScreen(t Terminal, inline bool) *screen { return &screen{t: t, inline: inline} }

func (s *screen) enter() {
	if s.t.TTY && !s.inline {
		_, _ = io.WriteString(s.t.Out, "\x1b[?1049h\x1b[?25l")
	}
}

func (s *screen) leave() {
	switch {
	case s.t.TTY && !s.inline:
		_, _ = io.WriteString(s.t.Out, "\x1b[?25h\x1b[?1049l")
	case s.t.TTY:
		_, _ = io.WriteString(s.t.Out, "\r\x1b[K")
	}
}

func (s *screen) draw(p Panel) {
	w, h := s.t.size()
	if !s.t.TTY {
		// Not a terminal: append each distinct frame plain.
		frame := p.View(0, 0, Style{})
		if frame != s.last {
			s.last = frame
			_, _ = fmt.Fprintln(s.t.Out, frame)
		}
		return
	}
	st := s.t.style()
	if s.inline {
		_, _ = io.WriteString(s.t.Out, "\r"+p.View(w, 1, st)+"\x1b[K")
		return
	}
	lines := strings.Split(p.View(w, h, st), "\n")
	var b strings.Builder
	b.WriteString("\x1b[H")
	for i, l := range lines {
		b.WriteString(l + "\x1b[K")
		if i < len(lines)-1 {
			b.WriteString("\r\n")
		}
	}
	b.WriteString("\x1b[J")
	_, _ = io.WriteString(s.t.Out, b.String())
}

// RunChat runs the line-based chat shell: it attaches to (or starts) a session,
// streams its events, and sends each input line as a prompt. Input is not read
// until the session is attached, so piped prompts are queued rather than lost; at
// end of input it waits for the running turn's final events before exiting.
func RunChat(ctx context.Context, cfg Config, t Terminal) error {
	ctx, cancel := context.WithCancel(ctx)
	link := cfg.newLink(api.SurfaceChat)
	linkDone := make(chan struct{})
	go func() { defer close(linkDone); link.Run(ctx) }()
	defer func() { cancel(); <-linkDone }()

	c := &chatShell{
		cfg: cfg, link: link, out: t.Out, view: NewChatView(t.style()), turnDone: make(chan error, 1),
		drainTimeout: cmpOr(cfg.Drain, 3*time.Second), rpcTimeout: cmpOr(cfg.RPCTimeout, 10*time.Second),
	}
	var lines <-chan string // nil until attached
	startedInput := false
	var drain <-chan time.Time

	for {
		if c.attached && !startedInput {
			startedInput = true
			if t.In == nil {
				c.eof = true
			} else {
				ch := make(chan string)
				go readLines(ctx, t.In, ch)
				lines = ch
			}
		}
		if c.eof && !c.busy {
			if !c.awaitingEnd {
				return nil
			}
			if drain == nil {
				drain = time.After(c.drainTimeout)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-drain:
			return nil
		case m := <-link.Msgs():
			if err := c.onMsg(ctx, m); err != nil {
				return err
			}
		case err := <-c.turnDone:
			c.busy = false
			if err != nil {
				c.print(c.view.Notice("prompt failed: " + err.Error()))
			}
		case line, ok := <-lines:
			if !ok {
				lines = nil
				c.eof = true
				continue
			}
			if quit := c.onLine(ctx, line); quit {
				return nil
			}
		}
	}
}

func cmpOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func readLines(ctx context.Context, r io.Reader, out chan<- string) {
	defer close(out)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		select {
		case out <- sc.Text():
		case <-ctx.Done():
			return
		}
	}
}

// chatShell is the chat runner's state; it is touched only by RunChat's loop
// goroutine (the prompt goroutine reports back through turnDone).
type chatShell struct {
	cfg       Config
	link      *Link
	out       io.Writer
	view      *ChatView
	session   api.SessionID
	connected bool
	busy      bool
	eof       bool
	turnDone  chan error

	attached bool         // the initial attach finished; input may be read
	stream   api.StreamID // the followed session's stream; other streams' events are stale
	tail     uint64       // stream seq at subscribe: events up to it are history
	// awaitingEnd is set while a prompt's turn_end has not been seen, so end of
	// input can wait for the full streamed response.
	awaitingEnd  bool
	drainTimeout time.Duration
	rpcTimeout   time.Duration
}

// rpc bounds one synchronous daemon call.
func (c *chatShell) rpc(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.rpcTimeout)
}

func (c *chatShell) print(s string) { _, _ = io.WriteString(c.out, s) }

func (c *chatShell) onMsg(ctx context.Context, m Msg) error {
	switch m.Kind {
	case MsgConnected:
		first := !c.connected && c.session == ""
		c.connected = true
		if first {
			rctx, cancel := c.rpc(ctx)
			defer cancel()
			if err := c.attachInitial(rctx); err != nil {
				return err
			}
			c.attached = true
			return nil
		}
		c.print(c.view.Notice("reconnected"))
	case MsgDisconnected:
		if c.connected {
			c.connected = false
			c.print(c.view.Notice("disconnected from tendd, retrying…"))
		}
	case MsgEvent:
		// Events queued before an /attach belong to the session we left.
		if m.Event.StreamID != c.stream {
			return nil
		}
		if m.Event.Type == "turn_end" && m.Event.Seq > c.tail {
			c.awaitingEnd = false
		}
		c.print(c.view.Event(m.Event))
	}
	return nil
}

// attachInitial picks the session to follow: --session, else the workspace's
// first live session, else a new one on --provider.
func (c *chatShell) attachInitial(ctx context.Context) error {
	if c.cfg.Session != "" {
		return c.attach(ctx, api.SessionID(c.cfg.Session))
	}
	sessions, err := listSessions(ctx, c.link, c.cfg.Workspace)
	if err != nil {
		return fmt.Errorf("session.list: %w", err)
	}
	if len(sessions) > 0 {
		return c.attach(ctx, sessions[0].SessionID)
	}
	if c.cfg.Provider == "" {
		return errors.New("no active session in this workspace: pass --session to attach, or --provider to start one")
	}
	ws, root, err := c.resolveWorkspace(ctx)
	if err != nil {
		return err
	}
	var res api.AgentStartResult
	err = c.link.Call(ctx, "agent.start", api.AgentStartParams{
		ProviderID:   api.ProviderID(c.cfg.Provider),
		WorkspaceID:  ws,
		WorktreeRoot: root,
	}, &res)
	if err != nil {
		return fmt.Errorf("agent.start: %w", err)
	}
	c.print(c.view.Notice("started session " + string(res.SessionID)))
	return c.attach(ctx, res.SessionID)
}

// resolveWorkspace returns the workspace and worktree root a new provider
// session starts in: --workspace and the working directory as given, else
// whatever the daemon resolves for the working directory.
func (c *chatShell) resolveWorkspace(ctx context.Context) (api.WorkspaceID, string, error) {
	if c.cfg.Workspace != "" {
		return api.WorkspaceID(c.cfg.Workspace), c.cfg.Cwd, nil
	}
	var info api.WorkspaceInfo
	method, params := "workspace.current", any(api.WorkspaceCurrentParams{})
	if c.cfg.Cwd != "" {
		method, params = "workspace.open", api.WorkspaceOpenParams{Dir: c.cfg.Cwd}
	}
	if err := c.link.Call(ctx, method, params, &info); err != nil {
		return "", "", fmt.Errorf("cannot resolve a workspace to start %s in (%s: %w); pass --workspace", c.cfg.Provider, method, err)
	}
	if info.WorkspaceID == "" || info.WorktreeRoot == "" {
		return "", "", fmt.Errorf("cannot resolve a workspace to start %s in: daemon returned none; pass --workspace", c.cfg.Provider)
	}
	return info.WorkspaceID, info.WorktreeRoot, nil
}

// attach follows id's stream, leaving any previously followed session.
func (c *chatShell) attach(ctx context.Context, id api.SessionID) error {
	if c.session != "" && c.session != id {
		_ = c.link.Unsubscribe(ctx, api.SessionStream(c.session))
	}
	c.session = id
	c.stream = api.SessionStream(id)
	c.tail = 0
	c.awaitingEnd = false
	c.view = NewChatView(c.view.st)
	c.print(c.view.Notice("attached to session " + string(id) + " — /help for commands"))
	tail, err := c.link.SubscribeTail(ctx, c.stream)
	if err != nil {
		return fmt.Errorf("events.subscribe: %w", err)
	}
	c.tail = tail
	return nil
}

// onLine handles one input line, reporting whether the shell should exit.
func (c *chatShell) onLine(ctx context.Context, line string) (quit bool) {
	cmd := ParseChatLine(line)
	switch cmd.Name {
	case "":
		if cmd.Arg != "" {
			c.prompt(ctx, cmd.Arg)
		}
	case "quit", "exit", "q":
		return true
	case "help":
		c.print(c.view.Notice("/sessions  /attach <id>  /cancel  /stop  /quit   (// sends a literal slash)"))
	case "sessions":
		c.listSessions(ctx)
	case "attach":
		switch {
		case cmd.Arg == "":
			c.print(c.view.Notice("usage: /attach <session-id> (see /sessions)"))
		case c.busy:
			// /cancel, /stop and the turn's own completion all target c.session.
			c.print(c.view.Notice("turn in flight; /cancel before switching sessions"))
		default:
			rctx, cancel := c.rpc(ctx)
			defer cancel()
			if err := c.attach(rctx, api.SessionID(cmd.Arg)); err != nil {
				c.print(c.view.Notice(err.Error()))
			}
		}
	case "cancel":
		c.simple(ctx, "agent.cancel", api.AgentCancelParams{SessionID: c.session}, "turn cancelled")
	case "stop":
		c.simple(ctx, "agent.stop", api.AgentStopParams{SessionID: c.session}, "session stopped")
	default:
		c.print(c.view.Notice("unknown command /" + cmd.Name + " (try /help)"))
	}
	return false
}

func (c *chatShell) simple(ctx context.Context, method string, params any, ok string) {
	if c.session == "" {
		c.print(c.view.Notice("no session attached"))
		return
	}
	rctx, cancel := c.rpc(ctx)
	defer cancel()
	if err := c.link.Call(rctx, method, params, nil); err != nil {
		c.print(c.view.Notice(method + ": " + err.Error()))
		return
	}
	c.print(c.view.Notice(ok))
}

func (c *chatShell) listSessions(ctx context.Context) {
	rctx, cancel := c.rpc(ctx)
	defer cancel()
	sessions, err := listSessions(rctx, c.link, c.cfg.Workspace)
	if err != nil {
		c.print(c.view.Notice("session.list: " + err.Error()))
		return
	}
	if len(sessions) == 0 {
		c.print(c.view.Notice("no active sessions"))
		return
	}
	var b strings.Builder
	for _, s := range sessions {
		cur := " "
		if s.SessionID == c.session {
			cur = "*"
		}
		fmt.Fprintf(&b, "%s %s  %s  %s  %s\n", cur, cleanLine(string(s.SessionID)), cleanLine(string(s.ProviderID)), cleanLine(string(s.Status)), sessionTitle(s))
	}
	c.print(b.String())
}

// prompt sends text as a turn. agent.prompt blocks until the turn ends, so it
// runs off the loop; output arrives meanwhile as session events.
func (c *chatShell) prompt(ctx context.Context, text string) {
	switch {
	case c.session == "":
		c.print(c.view.Notice("no session attached"))
		return
	case c.busy:
		c.print(c.view.Notice("a turn is already running — wait, or /cancel"))
		return
	}
	c.busy = true
	c.awaitingEnd = true
	c.view.Sent()
	session := c.session
	go func() {
		err := c.link.Call(ctx, "agent.prompt", api.AgentPromptParams{SessionID: session, Text: text}, &api.AgentPromptResult{})
		select {
		case c.turnDone <- err:
		case <-ctx.Done():
		}
	}()
}
