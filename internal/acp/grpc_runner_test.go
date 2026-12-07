package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	runnerv1 "github.com/dusto/tend/gen/tend/runner/v1"
	"github.com/dusto/tend/internal/rpc"
)

// fakeRunner is a scriptable RunnerService: after the init it replies ready and
// then runs script with the stream.
type fakeRunner struct {
	runnerv1.UnimplementedRunnerServiceServer
	ready  *runnerv1.OpenSessionResponse
	script func(t *testing.T, st runnerv1.RunnerService_OpenSessionServer, init *runnerv1.SessionInit)
	t      *testing.T

	mu     sync.Mutex
	init   *runnerv1.SessionInit
	done   chan struct{}
	addr   string        // listen address, set by startFake
	initCh chan struct{} // closed once the init message arrived
}

func (f *fakeRunner) initSeen() <-chan struct{} { return f.initCh }

func (f *fakeRunner) OpenSession(st runnerv1.RunnerService_OpenSessionServer) error {
	defer close(f.done)
	m, err := st.Recv()
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.init = m.GetInit()
	f.mu.Unlock()
	close(f.initCh)
	if err := st.Send(f.ready); err != nil {
		return err
	}
	if f.script != nil {
		f.script(f.t, st, m.GetInit())
	}
	<-st.Context().Done()
	return nil
}

func readyMsg(root string) *runnerv1.OpenSessionResponse {
	return &runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Ready{Ready: &runnerv1.SessionReady{WorktreeRoot: root}}}
}

func acpMsg(v string) *runnerv1.OpenSessionResponse {
	return &runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Acp{Acp: &runnerv1.ACPFrame{Data: []byte(v)}}}
}

func startFake(t *testing.T, f *fakeRunner) *GRPCRunner {
	t.Helper()
	f.t = t
	f.done = make(chan struct{})
	f.initCh = make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	gs := grpc.NewServer()
	runnerv1.RegisterRunnerServiceServer(gs, f)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	return &GRPCRunner{Dial: func(context.Context, Provider) (*grpc.ClientConn, error) {
		return grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	}}
}

func remoteReq(h rpc.Handler) SpawnRequest {
	return SpawnRequest{
		Key:          Key{Workspace: "ws", Provider: "far"},
		Provider:     Provider{ID: "far", Command: "agent", Args: []string{"acp"}, Env: []string{"K=V"}, Sandbox: SandboxRemote},
		WorktreeRoot: "/home/u/repo",
		InitParams:   InitializeParams{ProtocolVersion: ProtocolVersion},
		Handler:      h,
	}
}

// echoInitialize answers every request frame it reads with a result built by
// reply, and forwards received frames to got.
func serveACP(st runnerv1.RunnerService_OpenSessionServer, got chan<- string, reply func(method string) string) {
	for {
		m, err := st.Recv()
		if err != nil {
			return
		}
		if m.GetAcp() == nil {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(m.GetAcp().GetData(), &req)
		got <- string(m.GetAcp().GetData())
		res := reply(req.Method)
		_ = st.Send(acpMsg(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":` + res + `}`))
	}
}

func TestGRPCRunnerSpawnInitializeAndTranslate(t *testing.T) {
	got := make(chan string, 8)
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go serveACP(st, got, func(method string) string {
			if method == "initialize" {
				return `{"protocolVersion":1}`
			}
			return `{"path":"/workspace/out.md","uri":"file:///workspace/out.md","text":"/workspace/raw","outside":"/etc/hosts"}`
		})
	}}
	r := startFake(t, f)

	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = cl.Close() }()

	f.mu.Lock()
	init := f.init
	f.mu.Unlock()
	if init.GetCommand() != "agent" || len(init.GetArgs()) != 1 || init.GetEnv()[0] != "K=V" || init.GetProvider() != "far" {
		t.Errorf("init = %v", init)
	}

	var res map[string]string
	if err := cl.Call(context.Background(), "session/new", map[string]string{"cwd": "/home/u/repo/sub", "prompt": "see /home/u/repo/x"}, &res); err != nil {
		t.Fatalf("Call: %v", err)
	}
	<-got // initialize frame
	frame := <-got
	if !strings.Contains(frame, `"cwd":"/workspace/sub"`) || !strings.Contains(frame, "see /home/u/repo/x") {
		t.Errorf("outbound frame not translated correctly: %s", frame)
	}
	if res["path"] != "/home/u/repo/out.md" || res["uri"] != "file:///home/u/repo/out.md" ||
		res["text"] != "/workspace/raw" || res["outside"] != "/etc/hosts" {
		t.Errorf("inbound result = %v", res)
	}
}

func TestGRPCRunnerCloseCancelsStream(t *testing.T) {
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go serveACP(st, make(chan string, 8), func(string) string { return `{"protocolVersion":1}` })
	}}
	r := startFake(t, f)
	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = cl.Close()
	_ = cl.Close() // idempotent
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("server stream not canceled on Close")
	}
	select {
	case <-cl.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client Done not closed")
	}
}

func TestGRPCRunnerRemoteExitClosesClient(t *testing.T) {
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go func() {
			m, _ := st.Recv() // initialize request
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(m.GetAcp().GetData(), &req)
			_ = st.Send(acpMsg(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{}}`))
			_ = st.Send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Exit{Exit: &runnerv1.SessionExit{ExitCode: 3}}})
		}()
	}}
	r := startFake(t, f)
	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	select {
	case <-cl.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client not done after provider exit")
	}
}

func TestGRPCRunnerHandshakeFailure(t *testing.T) {
	exit := &runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_Exit{Exit: &runnerv1.SessionExit{ExitCode: -1, Error: "start \"agent\": boom"}}}
	f := &fakeRunner{ready: exit}
	r := startFake(t, f)
	_, err := r.Spawn(context.Background(), remoteReq(nil))
	if !errors.Is(err, ErrRunnerSession) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want ErrRunnerSession with reason", err)
	}
}

func TestGRPCRunnerHandshakeContextTimeout(t *testing.T) {
	// A runner that accepts the session but never answers initialize.
	f := &fakeRunner{ready: readyMsg("/workspace")}
	r := startFake(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := r.Spawn(ctx, remoteReq(nil)); err == nil {
		t.Fatal("expected initialize timeout")
	}
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("failed spawn leaked the stream")
	}
}

func TestGRPCRunnerToolCalls(t *testing.T) {
	results := make(chan *runnerv1.ToolResult, 4)
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go func() {
			for {
				m, err := st.Recv()
				if err != nil {
					return
				}
				switch {
				case m.GetToolResult() != nil:
					results <- m.GetToolResult()
				case m.GetAcp() != nil: // answer initialize, then fire tool calls
					var req struct {
						ID json.RawMessage `json:"id"`
					}
					_ = json.Unmarshal(m.GetAcp().GetData(), &req)
					_ = st.Send(acpMsg(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{}}`))
					call := func(id, conn uint64, method, params string) {
						_ = st.Send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_ToolCall{
							ToolCall: &runnerv1.ToolCall{CallId: id, ConnId: conn, Method: method, Params: []byte(params)}}})
					}
					call(1, 7, "file.read", `{"session_id":"s","path":"/workspace/a.md"}`)
					call(2, 7, "file.read", `{"session_id":"s","path":"/etc/passwd"}`)
					call(3, 7, "file.read", `{"session_id":"s","path":"../../x"}`)
					call(4, 7, "boom", `{}`)
					call(5, 8, "file.read", `{"session_id":"s","path":"a.md"}`)
				}
			}
		}()
	}}
	r := startFake(t, f)

	var mu sync.Mutex
	var seen []string
	var created, released int
	r.NewToolHandler = func() (rpc.Handler, func(), error) {
		mu.Lock()
		created++
		mu.Unlock()
		return rpc.HandlerFunc(func(_ context.Context, req *rpc.Request) (any, error) {
				mu.Lock()
				seen = append(seen, req.Method+" "+string(req.Params))
				mu.Unlock()
				if req.Method == "boom" {
					return nil, &rpc.Error{Code: rpc.CodeInvalidRequest, Message: "nope"}
				}
				var p struct {
					Path string `json:"path"`
				}
				_ = json.Unmarshal(req.Params, &p)
				return map[string]string{"path": p.Path, "content": "hi"}, nil
			}), func() {
				mu.Lock()
				released++
				mu.Unlock()
			}, nil
	}

	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[uint64]*runnerv1.ToolResult{}
	for range 5 {
		select {
		case res := <-results:
			byID[res.GetCallId()] = res
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out; got %d results", len(byID))
		}
	}
	if res := byID[1]; res.GetError() != nil || !bytes.Contains(res.GetResult(), []byte(`"path":"/workspace/a.md"`)) {
		t.Errorf("call 1 = %v (handler must see local path, result remote)", res)
	}
	for _, id := range []uint64{2, 3} {
		if e := byID[id].GetError(); e == nil || e.GetCode() != rpc.CodeInvalidParams {
			t.Errorf("call %d = %v, want invalid params (path escape)", id, byID[id])
		}
	}
	if e := byID[4].GetError(); e == nil || e.GetCode() != rpc.CodeInvalidRequest || e.GetMessage() != "nope" {
		t.Errorf("call 4 = %v", byID[4])
	}
	if res := byID[5]; res.GetError() != nil || !bytes.Contains(res.GetResult(), []byte(`"path":"a.md"`)) {
		t.Errorf("call 5 = %v", res)
	}
	mu.Lock()
	joined := strings.Join(seen, "\n")
	nCreated := created
	mu.Unlock()
	if !strings.Contains(joined, "/home/u/repo/a.md") {
		t.Errorf("handler never saw the translated local path: %v", seen)
	}
	if strings.Contains(joined, "/etc/passwd") || strings.Contains(joined, "..") {
		t.Errorf("escaping call reached the handler: %s", joined)
	}
	if nCreated != 2 {
		t.Errorf("handlers created = %d, want one per conn_id (2)", nCreated)
	}
	_ = cl.Close()
	mu.Lock()
	defer mu.Unlock()
	if released != 2 {
		t.Errorf("handlers released = %d, want 2", released)
	}
}

func TestGRPCRunnerToolCallWithoutHandler(t *testing.T) {
	results := make(chan *runnerv1.ToolResult, 1)
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go func() {
			for {
				m, err := st.Recv()
				if err != nil {
					return
				}
				if m.GetAcp() != nil {
					_ = st.Send(acpMsg(`{"jsonrpc":"2.0","id":1,"result":{}}`))
					_ = st.Send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_ToolCall{ToolCall: &runnerv1.ToolCall{CallId: 9, ConnId: 1, Method: "file.read", Params: []byte(`{}`)}}})
				}
				if m.GetToolResult() != nil {
					results <- m.GetToolResult()
				}
			}
		}()
	}}
	r := startFake(t, f)
	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	select {
	case res := <-results:
		if res.GetError().GetCode() != rpc.CodeMethodNotFound {
			t.Errorf("result = %v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no tool result")
	}
}

func TestGRPCSessionWriteSplitsLines(t *testing.T) {
	var sent []string
	var mu sync.Mutex
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go func() {
			for {
				m, err := st.Recv()
				if err != nil {
					return
				}
				mu.Lock()
				sent = append(sent, string(m.GetAcp().GetData()))
				mu.Unlock()
			}
		}()
	}}
	r := startFake(t, f)
	conn, err := r.Dial(context.Background(), Provider{})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := runnerv1.NewRunnerServiceClient(conn).OpenSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, cancel := context.WithCancel(context.Background())
	s := &grpcSession{stream: stream, cancel: cancel, conn: conn, runner: r, tools: map[uint64]*toolConn{}}
	s.pipeR, s.pipeW = ioPipe()
	defer func() { _ = s.Close() }()
	if err := stream.Send(&runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_Init{Init: &runnerv1.SessionInit{}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`{"a":`, "1}\n{\"b\":2}\n\n", `{"c"`, ":3}\n"} {
		if n, err := s.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatalf("Write(%q) = %d, %v", part, n, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n == 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(sent, "|") != `{"a":1}|{"b":2}|{"c":3}` {
		t.Errorf("frames = %q", sent)
	}
}

func TestGRPCRunnerRequiresEndpoint(t *testing.T) {
	_, err := (&GRPCRunner{}).Spawn(context.Background(), remoteReq(nil))
	if err == nil || !strings.Contains(err.Error(), "runner_endpoint") {
		t.Fatalf("err = %v", err)
	}
}

func TestMultiRunnerDispatchesRemote(t *testing.T) {
	mr := NewMultiRunner()
	mr.Register(SandboxRemote, NewGRPCRunner(nil))
	r, ok := mr.RunnerFor(SandboxRemote)
	if !ok {
		t.Fatal("remote not registered")
	}
	if _, ok := r.(*GRPCRunner); !ok {
		t.Fatalf("runner = %T", r)
	}
}

func TestTransportCredentials(t *testing.T) {
	dir := t.TempDir()
	if c, err := TransportCredentials(Provider{ID: "p", RunnerInsecure: true}); err != nil || c.Info().SecurityProtocol != "insecure" {
		t.Fatalf("insecure creds = %v, %v", c, err)
	}
	for name, p := range map[string]Provider{
		"no certs":     {ID: "p"},
		"cert only":    {ID: "p", RunnerCertFile: "x"},
		"missing file": {ID: "p", RunnerCertFile: filepath.Join(dir, "c"), RunnerKeyFile: filepath.Join(dir, "k")},
	} {
		if _, err := TransportCredentials(p); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	cert, key := writeSelfSigned(t, dir)
	bad := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(bad, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TransportCredentials(Provider{ID: "p", RunnerCertFile: cert, RunnerKeyFile: key, RunnerCAFile: bad}); err == nil {
		t.Error("bad CA accepted")
	}
	if _, err := TransportCredentials(Provider{ID: "p", RunnerCertFile: cert, RunnerKeyFile: key, RunnerCAFile: filepath.Join(dir, "none")}); err == nil {
		t.Error("missing CA accepted")
	}
	c, err := TransportCredentials(Provider{ID: "p", RunnerCertFile: cert, RunnerKeyFile: key, RunnerCAFile: cert})
	if err != nil || c.Info().SecurityProtocol != "tls" {
		t.Fatalf("mtls creds = %v, %v", c, err)
	}
}

// Canceling the spawn ctx while the runner is still answering initialize must
// tear down the stream (the runner's only slot), not leak it.
func TestGRPCRunnerSpawnCancelClosesStream(t *testing.T) {
	f := &fakeRunner{ready: readyMsg("/workspace")} // never answers initialize
	r := startFake(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := r.Spawn(ctx, remoteReq(nil)); errc <- err }()
	select {
	case <-f.initSeen():
	case <-time.After(5 * time.Second):
		t.Fatal("init never reached the runner")
	}
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("Spawn succeeded after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Spawn did not return after cancel")
	}
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled spawn leaked the stream")
	}
}

// After initialize succeeds the session must outlive the spawn ctx.
func TestGRPCRunnerSessionOutlivesSpawnContext(t *testing.T) {
	f := &fakeRunner{ready: readyMsg("/workspace"), script: func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go serveACP(st, make(chan string, 8), func(string) string { return `{"protocolVersion":1}` })
	}}
	r := startFake(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cl, err := r.Spawn(ctx, remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	cancel()
	select {
	case <-cl.Done():
		t.Fatal("session died with the spawn ctx")
	case <-f.done:
		t.Fatal("stream canceled with the spawn ctx")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestRunnerKeepaliveMatchesRunnerPolicy(t *testing.T) {
	if RunnerKeepaliveTime < 10*time.Second {
		t.Fatalf("client keepalive %v is below the runner's 10s enforcement MinTime", RunnerKeepaliveTime)
	}
}

// toolCallScript starts the ACP initialize responder and then runs fire once
// initialize was answered; results are forwarded to results.
func toolCallScript(results chan<- *runnerv1.ToolResult, fire func(st runnerv1.RunnerService_OpenSessionServer)) func(*testing.T, runnerv1.RunnerService_OpenSessionServer, *runnerv1.SessionInit) {
	return func(_ *testing.T, st runnerv1.RunnerService_OpenSessionServer, _ *runnerv1.SessionInit) {
		go func() {
			fired := false
			for {
				m, err := st.Recv()
				if err != nil {
					return
				}
				switch {
				case m.GetToolResult() != nil:
					results <- m.GetToolResult()
				case m.GetAcp() != nil && !fired:
					fired = true
					var req struct {
						ID json.RawMessage `json:"id"`
					}
					_ = json.Unmarshal(m.GetAcp().GetData(), &req)
					_ = st.Send(acpMsg(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{}}`))
					fire(st)
				}
			}
		}()
	}
}

func sendToolCall(st runnerv1.RunnerService_OpenSessionServer, id, conn uint64, method string) {
	_ = st.Send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_ToolCall{
		ToolCall: &runnerv1.ToolCall{CallId: id, ConnId: conn, Method: method, Params: []byte(`{}`)}}})
}

// Closing a bridge connection cancels its in-flight calls and a late ToolCall
// for the closed conn_id must not recreate it.
func TestGRPCRunnerToolConnCloseCancelsInflight(t *testing.T) {
	results := make(chan *runnerv1.ToolResult, 4)
	f := &fakeRunner{ready: readyMsg("/workspace")}
	f.script = toolCallScript(results, func(st runnerv1.RunnerService_OpenSessionServer) {
		sendToolCall(st, 1, 3, "slow")
		go func() {
			time.Sleep(100 * time.Millisecond) // let the call start
			_ = st.Send(&runnerv1.OpenSessionResponse{Message: &runnerv1.OpenSessionResponse_ToolConnClose{ToolConnClose: &runnerv1.ToolConnClose{ConnId: 3}}})
			time.Sleep(100 * time.Millisecond)
			sendToolCall(st, 2, 3, "late")
		}()
	})
	r := startFake(t, f)

	var mu sync.Mutex
	created := 0
	var methods []string
	canceled := make(chan struct{})
	r.NewToolHandler = func() (rpc.Handler, func(), error) {
		mu.Lock()
		created++
		mu.Unlock()
		return rpc.HandlerFunc(func(ctx context.Context, req *rpc.Request) (any, error) {
			mu.Lock()
			methods = append(methods, req.Method)
			mu.Unlock()
			if req.Method == "slow" {
				select {
				case <-ctx.Done():
					close(canceled)
					return nil, ctx.Err()
				case <-time.After(10 * time.Second):
					return "late", nil
				}
			}
			return "ok", nil
		}), func() {}, nil
	}
	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()

	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call not canceled by ToolConnClose")
	}
	byID := map[uint64]*runnerv1.ToolResult{}
	for range 2 {
		select {
		case res := <-results:
			byID[res.GetCallId()] = res
		case <-time.After(5 * time.Second):
			t.Fatalf("missing results, got %d", len(byID))
		}
	}
	if byID[2].GetError() == nil {
		t.Errorf("late call on closed conn succeeded: %v", byID[2])
	}
	mu.Lock()
	defer mu.Unlock()
	if created != 1 || len(methods) != 1 {
		t.Errorf("closed conn recreated: created=%d methods=%v", created, methods)
	}
}

// A result that cannot be sent (too large) must come back as a bounded
// ToolError with the same call_id, not silence.
func TestGRPCRunnerOversizedToolResultSendsError(t *testing.T) {
	results := make(chan *runnerv1.ToolResult, 4)
	f := &fakeRunner{ready: readyMsg("/workspace")}
	f.script = toolCallScript(results, func(st runnerv1.RunnerService_OpenSessionServer) { sendToolCall(st, 42, 1, "big") })
	r := startFake(t, f)
	r.maxSendBytes = 4096 // the 8 KiB result cannot be sent
	r.NewToolHandler = func() (rpc.Handler, func(), error) {
		return rpc.HandlerFunc(func(context.Context, *rpc.Request) (any, error) {
			return strings.Repeat("x", 8192), nil
		}), func() {}, nil
	}
	cl, err := r.Spawn(context.Background(), remoteReq(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	select {
	case res := <-results:
		if res.GetCallId() != 42 || res.GetError() == nil || len(res.GetError().GetMessage()) > maxToolErrBytes {
			t.Errorf("result = %v, want bounded ToolError for call 42", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no error result for oversized tool result")
	}
}
