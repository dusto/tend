package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	runnerv1 "github.com/dusto/tend/gen/tend/runner/v1"
	"github.com/dusto/tend/internal/rpc"
)

// Config configures a runner Server.
type Config struct {
	// Version is reported by Health.
	Version string
	// SandboxKind is the isolation the runner provides, reported by Health
	// (for example "gvisor"); empty reports "none".
	SandboxKind string
	// WorktreeRoot is the absolute directory providers run in. A session may
	// narrow it with a relative path but can never leave it.
	WorktreeRoot string
	// WorkerSocket is the pod-local Unix socket the tend mcp bridge dials. Its
	// calls are proxied back to tendd over the session stream. Empty disables it.
	WorkerSocket string
	// ProviderAllowlist is the set of commands a session may launch. Empty
	// allows none: the runner fails closed.
	ProviderAllowlist []string
}

// Server implements runnerv1.RunnerServiceServer. It serves one session at a
// time because the pod-local worker socket maps to exactly one session.
type Server struct {
	runnerv1.UnimplementedRunnerServiceServer
	cfg    Config
	active atomic.Bool

	baseCtx    context.Context // canceled by Shutdown to end every session
	baseCancel context.CancelFunc
	mu         sync.Mutex
	closing    bool
	wg         sync.WaitGroup // active OpenSession handlers
}

// NewServer returns a Server for cfg.
func NewServer(cfg Config) (*Server, error) {
	if !filepath.IsAbs(cfg.WorktreeRoot) {
		return nil, fmt.Errorf("tend-runner: worktree root %q must be absolute", cfg.WorktreeRoot)
	}
	cfg.WorktreeRoot = filepath.Clean(cfg.WorktreeRoot)
	base, cancel := context.WithCancel(context.Background())
	return &Server{cfg: cfg, baseCtx: base, baseCancel: cancel}, nil
}

// begin registers an active session handler, refusing once Shutdown started.
func (s *Server) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.wg.Add(1)
	return true
}

// Shutdown ends every active session and blocks until their handlers have
// killed and reaped their providers and removed their tool sockets. New
// sessions are refused from the moment it is called.
func (s *Server) Shutdown() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.baseCancel()
	s.wg.Wait()
}

// Health reports the runner's version, allowlisted providers, and sandbox kind.
func (s *Server) Health(context.Context, *runnerv1.HealthRequest) (*runnerv1.HealthResponse, error) {
	kind := s.cfg.SandboxKind
	if kind == "" {
		kind = "none"
	}
	return &runnerv1.HealthResponse{
		Version:     s.cfg.Version,
		Providers:   slices.Clone(s.cfg.ProviderAllowlist),
		SandboxKind: kind,
	}, nil
}

// sessionStream serializes sends on the OpenSession stream.
type sessionStream struct {
	mu sync.Mutex
	s  runnerv1.RunnerService_OpenSessionServer
}

func (ss *sessionStream) send(m *runnerv1.OpenSessionResponse) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.s.Send(m)
}

// OpenSession launches the requested allowlisted provider and relays ACP frames
// until the provider exits, the client disconnects, or the stream is canceled,
// then kills the provider and closes the tool socket.
func (s *Server) OpenSession(stream runnerv1.RunnerService_OpenSessionServer) error {
	first, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "expected init: %v", err)
	}
	init := first.GetInit()
	if init == nil {
		return status.Error(codes.InvalidArgument, "first message must be init")
	}
	if !s.active.CompareAndSwap(false, true) {
		return status.Error(codes.ResourceExhausted, "runner already has an active session")
	}
	defer s.active.Store(false)
	if !s.begin() {
		return status.Error(codes.Unavailable, "runner is shutting down")
	}
	defer s.wg.Done()

	dir, err := s.resolveDir(init)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	defer context.AfterFunc(s.baseCtx, cancel)()
	out := &sessionStream{s: stream}

	// Not exec.CommandContext: teardown must kill and reap in one place below.
	cmd := exec.Command(init.GetCommand(), init.GetArgs()...) //nolint:gosec // command is checked against the allowlist in resolveDir
	cmd.Dir = dir
	setProcessGroup(cmd)
	cmd.Env = append(os.Environ(), init.GetEnv()...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return status.Errorf(codes.Internal, "stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return status.Errorf(codes.Internal, "stdout pipe: %v", err)
	}

	bridge, err := s.startToolBridge(ctx, out)
	if err != nil {
		return status.Errorf(codes.Internal, "tool socket: %v", err)
	}
	defer bridge.close()

	if err := cmd.Start(); err != nil {
		_ = out.send(exitMsg(-1, fmt.Sprintf("start %q: %v", init.GetCommand(), err)))
		return nil
	}
	slog.Info("tend-runner: session started", "provider", init.GetProvider(), "session", init.GetSessionId(), "pid", cmd.Process.Pid, "dir", dir)
	if err := out.send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Ready{Ready: &runnerv1.SessionReady{WorktreeRoot: dir}}}); err != nil {
		killAndReap(cmd)
		return err
	}

	// Provider stdout -> ACP frames. Done when the process closes stdout.
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		if err := relayStdout(stdout, out); err != nil {
			slog.Debug("tend-runner: relay stdout", "err", err)
		}
	}()

	// Client messages -> provider stdin / tool results. Ends when the client
	// closes or cancels the stream.
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		if err := s.relayClient(stream, stdin, bridge); !errors.Is(err, io.EOF) {
			slog.Debug("tend-runner: client stream ended", "err", err)
		}
	}()

	select {
	case <-stdoutDone: // provider exited (or stdout closed)
	case <-recvDone: // client went away
	case <-ctx.Done():
	}
	_ = stdin.Close()
	killAndReap(cmd) // closes stdout so the reader finishes
	<-stdoutDone

	code := 0
	if ps := cmd.ProcessState; ps != nil {
		code = ps.ExitCode()
	}
	if stream.Context().Err() == nil {
		_ = out.send(exitMsg(int32(code), "")) //nolint:gosec // exit codes fit in int32
	}
	slog.Info("tend-runner: session ended", "provider", init.GetProvider(), "exit_code", code)
	return nil
}

// resolveDir validates the init request against the allowlist and worktree
// root and returns the provider's working directory.
func (s *Server) resolveDir(init *runnerv1.SessionInit) (string, error) {
	if !slices.Contains(s.cfg.ProviderAllowlist, init.GetCommand()) {
		return "", status.Errorf(codes.PermissionDenied, "provider command %q is not allowlisted", init.GetCommand())
	}
	rel := init.GetWorktreeRelRoot()
	if filepath.IsAbs(rel) {
		return "", status.Errorf(codes.InvalidArgument, "worktree_rel_root %q must be relative", rel)
	}
	for _, el := range strings.Split(filepath.ToSlash(rel), "/") {
		if el == ".." {
			return "", status.Errorf(codes.InvalidArgument, "worktree_rel_root %q escapes the worktree", rel)
		}
	}
	dir, err := s.confinedDir(rel)
	if err != nil {
		return "", err
	}
	return dir, nil
}

// confinedDir creates (if needed) and returns the real path of rel under the
// worktree root. The root is opened with os.OpenRoot, so a symlink anywhere in
// rel (existing or planted) that would leave the root is refused instead of
// followed; the returned path has all symlinks resolved and is re-verified to
// be inside the resolved root.
func (s *Server) confinedDir(rel string) (string, error) {
	if err := os.MkdirAll(s.cfg.WorktreeRoot, 0o750); err != nil {
		return "", status.Errorf(codes.Internal, "worktree root: %v", err)
	}
	realRoot, err := filepath.EvalSymlinks(s.cfg.WorktreeRoot)
	if err != nil {
		return "", status.Errorf(codes.Internal, "worktree root: %v", err)
	}
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return "", status.Errorf(codes.Internal, "worktree root: %v", err)
	}
	defer func() { _ = root.Close() }()

	rel = filepath.Clean(filepath.FromSlash(rel))
	if rel != "." {
		if err := root.MkdirAll(rel, 0o750); err != nil {
			return "", status.Errorf(codes.InvalidArgument, "worktree_rel_root %q is not a directory inside the worktree: %v", rel, err)
		}
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(realRoot, rel))
	if err != nil {
		return "", status.Errorf(codes.Internal, "worktree dir: %v", err)
	}
	if r, err := filepath.Rel(realRoot, dir); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", status.Errorf(codes.InvalidArgument, "worktree_rel_root %q escapes the worktree", rel)
	}
	return dir, nil
}

func exitMsg(code int32, errMsg string) *runnerv1.OpenSessionResponse {
	return &runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Exit{Exit: &runnerv1.SessionExit{ExitCode: code, Error: errMsg}}}
}

// killAndReap kills the provider's whole process group (so helpers it spawned
// cannot outlive the session), reaps the provider, and waits briefly for the
// rest of the process group to exit.
func killAndReap(cmd *exec.Cmd) {
	pgid := 0
	if cmd.Process != nil {
		pgid = cmd.Process.Pid
	}
	killProcessGroup(cmd)
	_ = cmd.Wait()
	waitProcessGroupGone(pgid)
}

// relayStdout forwards each stdout line as an ACPFrame. It reads whole lines so
// large frames are never truncated.
func relayStdout(r io.Reader, out *sessionStream) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			if serr := out.send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Acp{Acp: &runnerv1.ACPFrame{Data: bytes.Clone(trimmed)}}}); serr != nil {
				return serr
			}
		}
		if err != nil {
			return nil //nolint:nilerr // EOF/closed pipe is the normal end of provider output
		}
	}
}

// relayClient writes inbound ACP frames to the provider and routes tool results.
func (s *Server) relayClient(stream runnerv1.RunnerService_OpenSessionServer, stdin io.Writer, b *toolBridge) error {
	for {
		m, err := stream.Recv()
		if err != nil {
			return err
		}
		switch {
		case m.GetAcp() != nil:
			frame := append(bytes.Clone(m.GetAcp().GetData()), '\n')
			if _, err := stdin.Write(frame); err != nil {
				return err
			}
		case m.GetToolResult() != nil:
			b.deliver(m.GetToolResult())
		}
	}
}

// toolBridge exposes a pod-local Unix socket for tend mcp and proxies each
// JSON-RPC request back to tendd as a ToolCall on the session stream.
type toolBridge struct {
	ln      net.Listener
	out     *sessionStream
	nextID  atomic.Uint64
	nextCon atomic.Uint64

	mu      sync.Mutex
	pending map[uint64]chan *runnerv1.ToolResult
	conns   map[*rpc.Conn]struct{}
	closed  bool // set under mu by close; later connections are refused
	wg      sync.WaitGroup

	acceptDone chan struct{} // closed when the accept loop has returned
}

func (s *Server) startToolBridge(ctx context.Context, out *sessionStream) (*toolBridge, error) {
	b := &toolBridge{out: out, pending: make(map[uint64]chan *runnerv1.ToolResult), conns: make(map[*rpc.Conn]struct{}), acceptDone: make(chan struct{})}
	if s.cfg.WorkerSocket == "" {
		close(b.acceptDone)
		return b, nil
	}
	ln, err := rpc.Listen(s.cfg.WorkerSocket)
	if err != nil {
		return nil, err
	}
	b.ln = ln
	go func() {
		defer close(b.acceptDone)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b.serveConn(ctx, c)
		}
	}()
	return b, nil
}

func (b *toolBridge) serveConn(ctx context.Context, c net.Conn) {
	connID := b.nextCon.Add(1)
	h := rpc.HandlerFunc(func(hctx context.Context, req *rpc.Request) (any, error) {
		return b.call(hctx, connID, req)
	})
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = c.Close() // accepted after shutdown began
		return
	}
	conn := rpc.NewConn(c, h)
	b.conns[conn] = struct{}{}
	b.wg.Go(func() {
		select {
		case <-conn.Done():
		case <-ctx.Done():
			_ = conn.Close()
		}
		b.mu.Lock()
		delete(b.conns, conn)
		b.mu.Unlock()
		_ = b.out.send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_ToolConnClose{ToolConnClose: &runnerv1.ToolConnClose{ConnId: connID}}})
	})
	b.mu.Unlock()
}

// call forwards one request to tendd and waits for its result.
func (b *toolBridge) call(ctx context.Context, connID uint64, req *rpc.Request) (any, error) {
	id := b.nextID.Add(1)
	ch := make(chan *runnerv1.ToolResult, 1)
	b.mu.Lock()
	b.pending[id] = ch
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}()

	msg := &runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_ToolCall{ToolCall: &runnerv1.ToolCall{
		CallId: id, ConnId: connID, Method: req.Method, Params: req.Params,
	}}}
	if err := b.out.send(msg); err != nil {
		return nil, &rpc.Error{Code: rpc.CodeInternalError, Message: "tendd unreachable: " + err.Error()}
	}
	select {
	case res := <-ch:
		if e := res.GetError(); e != nil {
			return nil, &rpc.Error{Code: int(e.GetCode()), Message: e.GetMessage()}
		}
		if len(res.GetResult()) == 0 {
			return nil, nil
		}
		return json.RawMessage(res.GetResult()), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *toolBridge) deliver(res *runnerv1.ToolResult) {
	b.mu.Lock()
	ch := b.pending[res.GetCallId()]
	b.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

// close stops accepting, joins the accept loop, drops live tool connections,
// and waits for them. Connections registered after the closed flag is set are
// closed by serveConn, so none can slip past the sweep.
func (b *toolBridge) close() {
	if b.ln != nil {
		_ = b.ln.Close()
	}
	<-b.acceptDone
	b.mu.Lock()
	b.closed = true
	for c := range b.conns {
		_ = c.Close()
	}
	b.mu.Unlock()
	b.wg.Wait()
}
