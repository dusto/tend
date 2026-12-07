package acp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/proto"

	runnerv1 "github.com/dusto/tend/gen/tend/runner/v1"
	"github.com/dusto/tend/internal/rpc"
)

// maxFrameBytes bounds one gRPC message (an ACP frame or tool payload).
const maxFrameBytes = 32 << 20

// RunnerKeepaliveTime is how often tendd pings an idle runner connection. The
// runner's keepalive enforcement policy MinTime (cmd/tend-runner) must not
// exceed it, or healthy quiet streams are dropped with too_many_pings.
const RunnerKeepaliveTime = 30 * time.Second

// maxToolErrBytes bounds the message of a ToolError synthesized when a tool
// result cannot be sent.
const maxToolErrBytes = 512

// ErrRunnerSession is returned when a remote runner refuses or fails to start a
// session.
var ErrRunnerSession = errors.New("acp: remote runner session failed")

// ToolHandlerFactory returns a fresh handler for one tool connection on the
// remote runner (one `tend mcp` bridge process). The daemon supplies a scoped
// worker handler so every connection binds to its own session via mcp.resolve
// (the bridge token) and only allowlisted agent/MCP methods are reachable.
// The returned func releases the handler.
type ToolHandlerFactory func() (rpc.Handler, func(), error)

// GRPCRunner is a Runner that executes the provider on a remote tend-runner.
// tendd dials the runner (HTTP/2 + mTLS unless explicitly insecure) and adapts
// the OpenSession stream to an io.ReadWriteCloser for NewClient, so Client,
// Manager, and the normalizer behave exactly as with LocalRunner. MCP tool
// calls the runner reverse-tunnels over the same stream are answered by the
// handler from NewToolHandler, with worktree paths translated both ways.
type GRPCRunner struct {
	// NewToolHandler serves reverse tool calls. If nil, every tool call fails
	// with method-not-found.
	NewToolHandler ToolHandlerFactory
	// Dial overrides how the runner connection is made (tests use bufconn). The
	// default dials Provider.RunnerEndpoint with credentials from the provider
	// config. The returned connection is closed when the session ends.
	Dial func(ctx context.Context, p Provider) (*grpc.ClientConn, error)

	// maxSendBytes overrides maxFrameBytes as the outbound message limit (tests).
	maxSendBytes int
}

// NewGRPCRunner returns a GRPCRunner serving tool calls from newToolHandler.
func NewGRPCRunner(newToolHandler ToolHandlerFactory) *GRPCRunner {
	return &GRPCRunner{NewToolHandler: newToolHandler}
}

// TransportCredentials builds the client credentials for a remote provider:
// mutual TLS from runner_cert_file/runner_key_file (trusting runner_ca_file, or
// the system roots when unset), or plaintext only when runner_insecure is set.
func TransportCredentials(p Provider) (credentials.TransportCredentials, error) {
	if p.RunnerInsecure {
		return insecure.NewCredentials(), nil
	}
	if p.RunnerCertFile == "" || p.RunnerKeyFile == "" {
		return nil, fmt.Errorf("acp: provider %q: mTLS requires runner_cert_file and runner_key_file (or runner_insecure = true)", p.ID)
	}
	cert, err := tls.LoadX509KeyPair(p.RunnerCertFile, p.RunnerKeyFile)
	if err != nil {
		return nil, fmt.Errorf("acp: provider %q: load client certificate: %w", p.ID, err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	if p.RunnerCAFile != "" {
		pem, err := os.ReadFile(p.RunnerCAFile)
		if err != nil {
			return nil, fmt.Errorf("acp: provider %q: read runner_ca_file: %w", p.ID, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("acp: provider %q: runner_ca_file has no valid certificates", p.ID)
		}
		cfg.RootCAs = pool
	}
	return credentials.NewTLS(cfg), nil
}

func (r *GRPCRunner) dial(ctx context.Context, p Provider) (*grpc.ClientConn, error) {
	if r.Dial != nil {
		return r.Dial(ctx, p)
	}
	if p.RunnerEndpoint == "" {
		return nil, fmt.Errorf("acp: provider %q: runner_endpoint is required for sandbox = %q", p.ID, SandboxRemote)
	}
	creds, err := TransportCredentials(p)
	if err != nil {
		return nil, err
	}
	return grpc.NewClient(p.RunnerEndpoint,
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: RunnerKeepaliveTime, Timeout: 10 * time.Second, PermitWithoutStream: true}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxFrameBytes), grpc.MaxCallSendMsgSize(maxFrameBytes)),
	)
}

// Spawn opens a session on the remote runner, wraps it as a Client, and runs
// the ACP initialize handshake. On any failure everything is torn down.
func (r *GRPCRunner) Spawn(ctx context.Context, req SpawnRequest) (*Client, error) {
	conn, err := r.dial(ctx, req.Provider)
	if err != nil {
		return nil, fmt.Errorf("acp: dial runner for provider %q: %w", req.Provider.ID, err)
	}
	// The session outlives Spawn's ctx, so the stream gets its own cancelable
	// context. Until ACP initialize succeeds, though, the spawn ctx still bounds
	// it: a canceled or timed-out spawn must tear the stream down (and so the
	// runner's provider) rather than leave it holding the runner's only slot.
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	initDone := make(chan struct{})
	defer close(initDone)
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-initDone:
		}
	}()
	stream, err := runnerv1.NewRunnerServiceClient(conn).OpenSession(sctx)
	if err != nil {
		cancel()
		_ = conn.Close()
		return nil, fmt.Errorf("acp: open runner session: %w", err)
	}
	s := &grpcSession{
		stream: stream, cancel: cancel, conn: conn, runner: r, req: req,
		tools: make(map[uint64]*toolConn),
	}
	s.pipeR, s.pipeW = io.Pipe()

	remoteRoot, err := s.handshake(ctx)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	if filepathAbs(req.WorktreeRoot) && filepathAbs(remoteRoot) {
		if s.tr, err = NewPathTranslator(req.WorktreeRoot, remoteRoot); err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	go s.recvLoop()

	cl := NewClient(s, req.Handler, "remote:"+req.Provider.ID)
	if _, err := cl.Initialize(ctx, req.InitParams); err != nil {
		_ = cl.Close()
		return nil, err
	}
	return cl, nil
}

func filepathAbs(p string) bool { return len(p) > 0 && p[0] == '/' }

// grpcSession adapts one OpenSession stream to io.ReadWriteCloser carrying
// newline-delimited ACP frames, and serves the reverse tool channel.
type grpcSession struct {
	stream grpc.BidiStreamingClient[runnerv1.OpenSessionRequest, runnerv1.OpenSessionResponse]
	cancel context.CancelFunc
	conn   *grpc.ClientConn
	runner *GRPCRunner
	req    SpawnRequest
	tr     *PathTranslator // nil when no translation applies

	sendMu sync.Mutex
	pipeR  *io.PipeReader
	pipeW  *io.PipeWriter

	wbuf bytes.Buffer // partial outbound line (guarded by wmu)
	wmu  sync.Mutex

	toolMu sync.Mutex
	tools  map[uint64]*toolConn
	closed map[uint64]struct{} // conn_ids the runner closed; never recreated

	closeOnce sync.Once
}

type toolConn struct {
	h       rpc.Handler
	release func()
	ctx     context.Context // canceled when the bridge connection closes
	cancel  context.CancelFunc
}

// shutdown cancels in-flight calls on the connection and releases its handler.
func (tc *toolConn) shutdown() {
	tc.cancel()
	if tc.release != nil {
		tc.release()
	}
}

func (s *grpcSession) send(m *runnerv1.OpenSessionRequest) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(m)
}

// handshake sends the init message and waits for ready (bounded by ctx),
// returning the runner's worktree root.
func (s *grpcSession) handshake(ctx context.Context) (string, error) {
	p := s.req.Provider
	init := &runnerv1.SessionInit{
		Provider:  p.ID,
		Command:   p.Command,
		Args:      p.Args,
		Env:       p.Env,
		SessionId: string(s.req.Key.Workspace) + "/" + string(s.req.Key.Provider),
	}
	if err := s.send(&runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_Init{Init: init}}); err != nil {
		return "", fmt.Errorf("acp: send runner init: %w", err)
	}
	type result struct {
		root string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		m, err := s.stream.Recv()
		switch {
		case err != nil:
			ch <- result{err: fmt.Errorf("acp: runner handshake: %w", err)}
		case m.GetReady() != nil:
			ch <- result{root: m.GetReady().GetWorktreeRoot()}
		case m.GetExit() != nil:
			ch <- result{err: fmt.Errorf("%w: %s", ErrRunnerSession, m.GetExit().GetError())}
		default:
			ch <- result{err: fmt.Errorf("%w: unexpected first message", ErrRunnerSession)}
		}
	}()
	select {
	case res := <-ch:
		return res.root, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// recvLoop pumps runner messages: ACP frames into the read pipe, tool calls to
// the handler. It ends the pipe (EOF) when the stream ends.
func (s *grpcSession) recvLoop() {
	var endErr error
	defer func() {
		s.releaseTools()
		if endErr == nil || errors.Is(endErr, io.EOF) {
			_ = s.pipeW.Close()
		} else {
			_ = s.pipeW.CloseWithError(endErr)
		}
	}()
	for {
		m, err := s.stream.Recv()
		if err != nil {
			endErr = err
			return
		}
		switch {
		case m.GetAcp() != nil:
			frame := m.GetAcp().GetData()
			if out, err := s.rewriteLenient(frame, true); err == nil {
				frame = out
			}
			if _, err := s.pipeW.Write(append(bytes.TrimRight(frame, "\n"), '\n')); err != nil {
				endErr = err
				return
			}
		case m.GetToolCall() != nil:
			go s.serveToolCall(m.GetToolCall())
		case m.GetToolConnClose() != nil:
			s.closeTool(m.GetToolConnClose().GetConnId())
		case m.GetExit() != nil:
			if e := m.GetExit().GetError(); e != "" {
				endErr = fmt.Errorf("%w: %s", ErrRunnerSession, e)
			}
			return
		}
	}
}

// rewriteLenient translates worktree paths in an ACP frame (toLocal selects the
// direction), leaving paths outside the worktree untouched: ACP frames carry
// ordinary agent-side paths that are not tool authorizations.
func (s *grpcSession) rewriteLenient(frame []byte, toLocal bool) ([]byte, error) {
	if s.tr == nil {
		return frame, nil
	}
	conv := s.tr.ToRemote
	if toLocal {
		conv = s.tr.ToLocal
	}
	return RewriteJSON(frame, func(v string) (string, error) {
		out, err := conv(v)
		if errors.Is(err, ErrOutsideWorktree) {
			return v, nil
		}
		return out, err
	})
}

func (s *grpcSession) toolFor(id uint64) (*toolConn, error) {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	if _, gone := s.closed[id]; gone {
		return nil, &rpc.Error{Code: rpc.CodeInvalidRequest, Message: "tool connection closed"}
	}
	if tc, ok := s.tools[id]; ok {
		return tc, nil
	}
	if s.runner.NewToolHandler == nil {
		return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: "tool calls are not supported"}
	}
	h, release, err := s.runner.NewToolHandler()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(s.stream.Context())
	tc := &toolConn{h: h, release: release, ctx: ctx, cancel: cancel}
	s.tools[id] = tc
	return tc, nil
}

func (s *grpcSession) closeTool(id uint64) {
	s.toolMu.Lock()
	tc := s.tools[id]
	delete(s.tools, id)
	if s.closed == nil {
		s.closed = make(map[uint64]struct{})
	}
	s.closed[id] = struct{}{} // late or queued ToolCall frames must not recreate it
	s.toolMu.Unlock()
	if tc != nil {
		tc.shutdown()
	}
}

func (s *grpcSession) releaseTools() {
	s.toolMu.Lock()
	tools := s.tools
	s.tools = make(map[uint64]*toolConn)
	s.toolMu.Unlock()
	for _, tc := range tools {
		tc.shutdown()
	}
}

// serveToolCall runs one reverse tool call through the daemon's scoped worker
// handler. Params arrive in runner paths and are strictly translated to local
// ones (anything escaping the worktree is refused); results are translated back.
func (s *grpcSession) serveToolCall(c *runnerv1.ToolCall) {
	res := &runnerv1.ToolResult{CallId: c.GetCallId()}
	result, err := s.invokeTool(c)
	if err != nil {
		var re *rpc.Error
		if errors.As(err, &re) {
			res.Error = &runnerv1.ToolError{Code: int32(re.Code), Message: re.Message} //nolint:gosec // JSON-RPC codes fit in int32
		} else {
			res.Error = &runnerv1.ToolError{Code: rpc.CodeInternalError, Message: err.Error()}
		}
	} else {
		res.Result = result
	}
	msg := &runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_ToolResult{ToolResult: res}}
	// A message over the gRPC limit fails SendMsg and tears down the whole
	// stream, so check the size first and answer with a bounded ToolError that
	// lets the bridge fail fast instead of hanging until its own timeout.
	if limit := s.sendLimit(); proto.Size(msg) > limit {
		res = toolFailure(c.GetCallId(), fmt.Sprintf("tool result too large (%d bytes, limit %d)", proto.Size(msg), limit))
		msg = &runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_ToolResult{ToolResult: res}}
	}
	if err := s.send(msg); err != nil {
		slog.Debug("acp: send tool result", "call", c.GetCallId(), "err", err)
		if res.GetError() != nil {
			return
		}
		// Best effort: report the failure on the same call_id.
		fail := toolFailure(c.GetCallId(), "tool result could not be sent: "+err.Error())
		if err := s.send(&runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_ToolResult{ToolResult: fail}}); err != nil {
			slog.Debug("acp: send tool error", "call", c.GetCallId(), "err", err)
		}
	}
}

// sendLimit is the largest message the stream may carry.
func (s *grpcSession) sendLimit() int {
	if s.runner != nil && s.runner.maxSendBytes > 0 {
		return s.runner.maxSendBytes
	}
	return maxFrameBytes
}

// toolFailure builds an internal-error ToolResult whose message is bounded.
func toolFailure(callID uint64, msg string) *runnerv1.ToolResult {
	if len(msg) > maxToolErrBytes {
		msg = strings.ToValidUTF8(msg[:maxToolErrBytes], "")
	}
	return &runnerv1.ToolResult{CallId: callID, Error: &runnerv1.ToolError{Code: rpc.CodeInternalError, Message: msg}}
}

func (s *grpcSession) invokeTool(c *runnerv1.ToolCall) ([]byte, error) {
	tc, err := s.toolFor(c.GetConnId())
	if err != nil {
		return nil, err
	}
	params := json.RawMessage(c.GetParams())
	if s.tr != nil {
		if params, err = s.tr.RewriteToLocal(params); err != nil {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
		}
	}
	// The call is bounded by its bridge connection (and so the session): it is
	// canceled when the runner reports the connection closed or the stream ends.
	out, err := tc.h.Handle(tc.ctx, &rpc.Request{Method: c.GetMethod(), Params: params})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("acp: marshal tool result: %w", err)
	}
	if s.tr != nil {
		if raw, err = s.rewriteLenient(raw, false); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// Read implements io.Reader over inbound ACP frames (one per line).
func (s *grpcSession) Read(b []byte) (int, error) { return s.pipeR.Read(b) }

// Write implements io.Writer: every complete line becomes one ACPFrame.
func (s *grpcSession) Write(b []byte) (int, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.wbuf.Write(b)
	for {
		i := bytes.IndexByte(s.wbuf.Bytes(), '\n')
		if i < 0 {
			return len(b), nil
		}
		line := bytes.Clone(s.wbuf.Next(i + 1)[:i])
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if out, err := s.rewriteLenient(line, false); err == nil {
			line = out
		}
		if err := s.send(&runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_Acp{Acp: &runnerv1.ACPFrame{Data: line}}}); err != nil {
			return 0, err
		}
	}
}

// Close cancels the stream (the runner kills the provider process) and closes
// the runner connection. It is safe to call more than once.
func (s *grpcSession) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.pipeW.CloseWithError(io.ErrClosedPipe)
		_ = s.pipeR.Close()
		s.releaseTools()
		_ = s.conn.Close()
	})
	return nil
}
