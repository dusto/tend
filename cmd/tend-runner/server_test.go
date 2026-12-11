package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	runnerv1 "github.com/dusto/tend/gen/tend/runner/v1"
	"github.com/dusto/tend/internal/acp"
	"github.com/dusto/tend/internal/rpc"
)

const agentEnv = "TEND_RUNNER_TEST_AGENT"

// TestMain doubles as the fake ACP provider: when agentEnv is set the test
// binary behaves as an ACP agent over stdio and exits.
func TestMain(m *testing.M) {
	if os.Getenv(agentEnv) != "" {
		runFakeAgent()
		return
	}
	os.Exit(m.Run())
}

type stdio struct{}

func (stdio) Read(b []byte) (int, error)  { return os.Stdin.Read(b) }
func (stdio) Write(b []byte) (int, error) { return os.Stdout.Write(b) }
func (stdio) Close() error                { return nil }

// runFakeAgent answers initialize, test/pid, test/cwd, test/echo, and
// test/tool (which calls the tend-runner worker socket like `tend mcp` would
// and returns the proxied result), and test/exit.
func runFakeAgent() {
	sock := os.Getenv("TEND_RUNNER_TEST_SOCKET")
	h := rpc.HandlerFunc(func(ctx context.Context, req *rpc.Request) (any, error) {
		switch req.Method {
		case "initialize":
			return map[string]any{"protocolVersion": 1}, nil
		case "test/pid":
			return os.Getpid(), nil
		case "test/cwd":
			wd, _ := os.Getwd()
			return wd, nil
		case "test/echo":
			return req.Params, nil
		case "test/exit":
			os.Exit(7)
		case "test/spawn": // start a long-lived helper child, as an MCP server or shell would
			c := exec.Command("sleep", "300")
			if err := c.Start(); err != nil {
				return nil, err
			}
			return c.Process.Pid, nil
		case "test/tool":
			var p struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, err
			}
			c, err := net.Dial("unix", sock)
			if err != nil {
				return nil, err
			}
			conn := rpc.NewConn(c, nil)
			defer func() { _ = conn.Close() }()
			var out json.RawMessage
			if err := conn.Call(ctx, p.Method, p.Params, &out); err != nil {
				var re *rpc.Error
				if errors.As(err, &re) {
					return map[string]any{"error_code": re.Code, "error": re.Message}, nil
				}
				return nil, err
			}
			return map[string]any{"raw": string(out)}, nil
		}
		return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: req.Method}
	})
	conn := rpc.NewConn(stdio{}, h)
	<-conn.Done()
}

type harness struct {
	srv    *Server
	addr   string
	sock   string
	root   string
	tools  *toolRecorder
	runner *acp.GRPCRunner
}

type toolRecorder struct {
	mu       sync.Mutex
	calls    []string
	created  int
	released int
}

func (r *toolRecorder) factory() (rpc.Handler, func(), error) {
	r.mu.Lock()
	r.created++
	r.mu.Unlock()
	h := rpc.HandlerFunc(func(_ context.Context, req *rpc.Request) (any, error) {
		r.mu.Lock()
		r.calls = append(r.calls, req.Method+" "+string(req.Params))
		r.mu.Unlock()
		var p struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(req.Params, &p)
		return map[string]string{"path": p.Path, "content": "doc body"}, nil
	})
	return h, func() { r.mu.Lock(); r.released++; r.mu.Unlock() }, nil
}

func (r *toolRecorder) snapshot() (calls string, created, released int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls, "\n"), r.created, r.released
}

// startRunner starts a real gRPC server around a real Server and returns a
// harness whose GRPCRunner dials it. creds are server transport credentials
// (nil = plaintext); dialCreds are the client's.
func startRunner(t *testing.T, serverCreds, dialCreds credentials.TransportCredentials) *harness {
	t.Helper()
	root := t.TempDir()
	sock := filepath.Join(t.TempDir(), "run", "worker.sock") // rpc.Listen creates run/ as 0700
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Config{
		Version: "test", SandboxKind: "gvisor", WorktreeRoot: root, WorkerSocket: sock,
		ProviderAllowlist: []string{exe},
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if serverCreds != nil {
		opts = append(opts, grpc.Creds(serverCreds))
	}
	gs := grpc.NewServer(opts...)
	runnerv1.RegisterRunnerServiceServer(gs, srv)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)

	if dialCreds == nil {
		dialCreds = insecure.NewCredentials()
	}
	h := &harness{srv: srv, addr: ln.Addr().String(), sock: sock, root: root, tools: &toolRecorder{}}
	h.runner = acp.NewGRPCRunner(h.tools.factory)
	h.runner.Dial = func(context.Context, acp.Provider) (*grpc.ClientConn, error) {
		return grpc.NewClient(h.addr, grpc.WithTransportCredentials(dialCreds))
	}
	return h
}

func (h *harness) spawn(t *testing.T, localRoot string) (*acp.Client, error) {
	t.Helper()
	exe, _ := os.Executable()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return h.runner.Spawn(ctx, acp.SpawnRequest{
		Key: acp.Key{Workspace: "ws", Provider: "far"},
		Provider: acp.Provider{
			ID: "far", Command: exe, Sandbox: acp.SandboxRemote,
			Env: []string{agentEnv + "=1", "TEND_RUNNER_TEST_SOCKET=" + h.sock},
		},
		WorktreeRoot: localRoot,
		InitParams:   acp.InitializeParams{ProtocolVersion: acp.ProtocolVersion},
	})
}

func TestHealth(t *testing.T) {
	h := startRunner(t, nil, nil)
	conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	res, err := runnerv1.NewRunnerServiceClient(conn).Health(context.Background(), &runnerv1.HealthRequest{})
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	if res.GetVersion() != "test" || res.GetSandboxKind() != "gvisor" || len(res.GetProviders()) != 1 || res.GetProviders()[0] != exe {
		t.Errorf("health = %v", res)
	}
}

func TestOpenSessionEndToEnd(t *testing.T) {
	h := startRunner(t, nil, nil)
	localRoot := "/home/dev/repo"
	cl, err := h.spawn(t, localRoot)
	if err != nil {
		t.Fatalf("Spawn (includes ACP initialize): %v", err)
	}
	ctx := context.Background()

	// The provider runs in the runner's worktree root.
	var cwd string
	if err := cl.Call(ctx, "test/cwd", nil, &cwd); err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(h.root); cwd != want && cwd != h.root {
		t.Errorf("provider cwd = %q, want %q", cwd, h.root)
	}

	// ACP echo with worktree path translation in both directions.
	var echo map[string]string
	if err := cl.Call(ctx, "test/echo", map[string]string{"cwd": localRoot + "/sub", "note": "/home/dev/repo/untouched"}, &echo); err != nil {
		t.Fatal(err)
	}
	if echo["cwd"] != localRoot+"/sub" || echo["note"] != "/home/dev/repo/untouched" {
		t.Errorf("echo round trip = %v", echo)
	}

	// Reverse tool call: the agent (as tend mcp) calls the pod-local socket; the
	// call reaches tendd's handler with local paths, and the result comes back
	// with remote paths.
	var tool struct {
		Raw string `json:"raw"` // the runner-side tool result, uninterpreted by tendd's ACP path rewriting
	}
	params := map[string]any{"method": "file.read", "params": map[string]string{"session_id": "s1", "path": h.root + "/docs/a.md"}}
	if err := cl.Call(ctx, "test/tool", params, &tool); err != nil {
		t.Fatalf("test/tool: %v", err)
	}
	calls, created, _ := h.tools.snapshot()
	if !strings.Contains(calls, `"path":"`+localRoot+`/docs/a.md"`) || !strings.Contains(calls, "file.read") {
		t.Errorf("tendd handler saw %q, want local-translated path", calls)
	}
	if !strings.Contains(tool.Raw, `"path":"`+h.root+`/docs/a.md"`) || !strings.Contains(tool.Raw, "doc body") {
		t.Errorf("agent saw %s, want remote path + content", tool.Raw)
	}
	if created != 1 {
		t.Errorf("handlers created = %d, want 1 (one per tool connection)", created)
	}

	// Escaping paths are refused before reaching tendd's handler.
	for _, p := range []string{"/etc/passwd", h.root + "/../secret", "../../x"} {
		var bad struct {
			Code int    `json:"error_code"`
			Err  string `json:"error"`
		}
		params := map[string]any{"method": "file.read", "params": map[string]string{"session_id": "s1", "path": p}}
		if err := cl.Call(ctx, "test/tool", params, &bad); err != nil {
			t.Fatal(err)
		}
		if bad.Code != rpc.CodeInvalidParams {
			t.Errorf("path %q: error = %+v, want invalid params", p, bad)
		}
	}
	if calls, _, _ := h.tools.snapshot(); strings.Contains(calls, "passwd") || strings.Contains(calls, "secret") {
		t.Errorf("escaping call reached tendd: %s", calls)
	}

	// Clean teardown: Close kills the provider, removes the socket, frees the slot.
	var pid int
	if err := cl.Call(ctx, "test/pid", nil, &pid); err != nil {
		t.Fatal(err)
	}
	_ = cl.Close()
	waitFor(t, "provider process to be killed", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	waitFor(t, "worker socket removal", func() bool { _, err := os.Stat(h.sock); return os.IsNotExist(err) })
	waitFor(t, "tool handler release", func() bool { _, c, rel := h.tools.snapshot(); return rel == c })
	waitFor(t, "session slot release", func() bool { return !h.srv.active.Load() })

	cl2, err := h.spawn(t, localRoot)
	if err != nil {
		t.Fatalf("second session after teardown: %v", err)
	}
	_ = cl2.Close()
}

func TestProviderExitEndsSession(t *testing.T) {
	h := startRunner(t, nil, nil)
	cl, err := h.spawn(t, "/home/dev/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = cl.Call(ctx, "test/exit", nil, nil) // the process dies mid-call
	select {
	case <-cl.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("client not done after provider exit")
	}
	waitFor(t, "session slot release", func() bool { return !h.srv.active.Load() })
}

func TestSecondConcurrentSessionRejected(t *testing.T) {
	h := startRunner(t, nil, nil)
	cl, err := h.spawn(t, "/home/dev/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	if _, err := h.spawn(t, "/home/dev/repo"); err == nil || status.Code(errors.Unwrap(err)) != codes.ResourceExhausted && !strings.Contains(err.Error(), "active session") {
		t.Fatalf("second session err = %v, want ResourceExhausted", err)
	}
	// The first session is unaffected.
	var pid int
	if err := cl.Call(context.Background(), "test/pid", nil, &pid); err != nil {
		t.Fatalf("first session broken: %v", err)
	}
}

func TestOpenSessionRejectsBadInit(t *testing.T) {
	h := startRunner(t, nil, nil)
	exe, _ := os.Executable()
	conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	cli := runnerv1.NewRunnerServiceClient(conn)

	open := func(first *runnerv1.OpenSessionRequest) error {
		st, err := cli.OpenSession(context.Background())
		if err != nil {
			return err
		}
		if err := st.Send(first); err != nil {
			return err
		}
		_, err = st.Recv()
		return err
	}
	init := func(cmd, rel string) *runnerv1.OpenSessionRequest {
		return &runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_Init{Init: &runnerv1.SessionInit{Command: cmd, WorktreeRelRoot: rel}}}
	}
	for name, tc := range map[string]struct {
		req  *runnerv1.OpenSessionRequest
		code codes.Code
	}{
		"not allowlisted": {init("/bin/sh", ""), codes.PermissionDenied},
		"rel escape":      {init(exe, "../x"), codes.InvalidArgument},
		"rel escape deep": {init(exe, "a/../../x"), codes.InvalidArgument},
		"abs rel":         {init(exe, "/etc"), codes.InvalidArgument},
		"not init":        {&runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_Acp{Acp: &runnerv1.ACPFrame{Data: []byte("{}")}}}, codes.InvalidArgument},
	} {
		if got := status.Code(open(tc.req)); got != tc.code {
			t.Errorf("%s: code = %v, want %v", name, got, tc.code)
		}
	}
	if h.srv.active.Load() {
		t.Error("rejected init left the session slot held")
	}
}

// A symlink inside the worktree root must not let worktree_rel_root create or
// enter directories outside it.
func TestOpenSessionRejectsSymlinkEscape(t *testing.T) {
	h := startRunner(t, nil, nil)
	exe, _ := os.Executable()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(h.root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(h.root, "ok"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok", filepath.Join(h.root, "inside")); err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	cli := runnerv1.NewRunnerServiceClient(conn)
	open := func(rel string) (*runnerv1.OpenSessionResponse, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		st, err := cli.OpenSession(ctx)
		if err != nil {
			return nil, err
		}
		init := &runnerv1.SessionInit{Command: exe, WorktreeRelRoot: rel, Env: []string{agentEnv + "=1"}}
		if err := st.Send(&runnerv1.OpenSessionRequest{Message: &runnerv1.OpenSessionRequest_Init{Init: init}}); err != nil {
			return nil, err
		}
		return st.Recv()
	}
	for _, rel := range []string{"link", "link/sub", "link/a/b"} {
		if _, err := open(rel); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: err = %v, want InvalidArgument", rel, err)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("directory created outside the root: %v", entries)
	}
	waitFor(t, "slot release", func() bool { return !h.srv.active.Load() })
	// A symlink that stays inside the root is fine, and reports the real path.
	res, err := open("inside/sub")
	if err != nil {
		t.Fatalf("inside symlink rejected: %v", err)
	}
	realRoot, _ := filepath.EvalSymlinks(h.root)
	if got := res.GetReady().GetWorktreeRoot(); got != filepath.Join(realRoot, "ok", "sub") {
		t.Errorf("worktree root = %q", got)
	}
}

func TestSessionStartFailureReportsExit(t *testing.T) {
	root := t.TempDir()
	srv, err := NewServer(Config{WorktreeRoot: root, ProviderAllowlist: []string{"/nonexistent/agent"}})
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	gs := grpc.NewServer()
	runnerv1.RegisterRunnerServiceServer(gs, srv)
	go func() { _ = gs.Serve(ln) }()
	defer gs.Stop()
	r := acp.NewGRPCRunner(nil)
	r.Dial = func(context.Context, acp.Provider) (*grpc.ClientConn, error) {
		return grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	_, err = r.Spawn(context.Background(), acp.SpawnRequest{
		Provider: acp.Provider{ID: "x", Command: "/nonexistent/agent"}, WorktreeRoot: "/w",
	})
	if !errors.Is(err, acp.ErrRunnerSession) {
		t.Fatalf("err = %v, want ErrRunnerSession", err)
	}
}

func TestNewServerRequiresAbsRoot(t *testing.T) {
	if _, err := NewServer(Config{WorktreeRoot: "rel"}); err == nil {
		t.Fatal("relative worktree root accepted")
	}
}

func TestMutualTLS(t *testing.T) {
	dir := t.TempDir()
	caCert, caKey, caPath := newCA(t, dir)
	serverCert, serverKey := issue(t, dir, "server", caCert, caKey, true)
	clientCert, clientKey := issue(t, dir, "client", caCert, caKey, false)

	creds, err := serverCredentials(serverCert, serverKey, caPath, false)
	if err != nil || creds == nil {
		t.Fatalf("serverCredentials: %v", err)
	}
	// A client with a CA-signed certificate gets through.
	good, err := acp.TransportCredentials(acp.Provider{ID: "p", RunnerCAFile: caPath, RunnerCertFile: clientCert, RunnerKeyFile: clientKey})
	if err != nil {
		t.Fatal(err)
	}
	h := startRunner(t, creds, good)
	cl, err := h.spawn(t, "/home/dev/repo")
	if err != nil {
		t.Fatalf("mTLS Spawn: %v", err)
	}
	_ = cl.Close()

	// A plaintext client and a client without a certificate are refused.
	for name, c := range map[string]credentials.TransportCredentials{
		"plaintext": insecure.NewCredentials(),
		"no client cert": credentials.NewClientTLSFromCert(func() *x509.CertPool {
			p := x509.NewCertPool()
			b, _ := os.ReadFile(caPath)
			p.AppendCertsFromPEM(b)
			return p
		}(), "127.0.0.1"),
	} {
		conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(c))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = runnerv1.NewRunnerServiceClient(conn).Health(ctx, &runnerv1.HealthRequest{})
		cancel()
		_ = conn.Close()
		if err == nil {
			t.Errorf("%s client was accepted by an mTLS server", name)
		}
	}
}

func TestServerCredentialsValidation(t *testing.T) {
	dir := t.TempDir()
	cert, key := issueSelf(t, dir)
	for name, tc := range map[string]struct {
		cert, key, ca string
		insecure      bool
		wantErr       bool
		wantNil       bool
	}{
		"plaintext needs flag":  {wantErr: true},
		"insecure":              {insecure: true, wantNil: true},
		"insecure with tls":     {cert: cert, key: key, insecure: true, wantErr: true},
		"cert without key":      {cert: cert, wantErr: true},
		"ca without cert":       {ca: cert, wantErr: true},
		"tls without client ca": {cert: cert, key: key, wantErr: true},
		"mtls":                  {cert: cert, key: key, ca: cert},
		"bad ca":                {cert: cert, key: key, ca: key, wantErr: true},
		"missing ca":            {cert: cert, key: key, ca: filepath.Join(dir, "none"), wantErr: true},
	} {
		c, err := serverCredentials(tc.cert, tc.key, tc.ca, tc.insecure)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", name, err, tc.wantErr)
		}
		if err == nil && (c == nil) != tc.wantNil {
			t.Errorf("%s: creds nil = %v", name, c == nil)
		}
	}
}

func TestRunRefusesServerOnlyTLS(t *testing.T) {
	dir := t.TempDir()
	cert, key := issueSelf(t, dir)
	err := newApp().Run(context.Background(), []string{"tend-runner", "--listen", "127.0.0.1:0", "--tls-cert", cert, "--tls-key", key,
		"--worktree-root", t.TempDir(), "--provider-allowlist", "agent"})
	if err == nil || !strings.Contains(err.Error(), "tls-client-ca") {
		t.Fatalf("err = %v, want refusal citing --tls-client-ca", err)
	}
}

func TestKeepalivePolicyMatchesClient(t *testing.T) {
	if !keepalivePolicy.PermitWithoutStream {
		t.Error("PermitWithoutStream must be set: tendd pings quiet idle streams")
	}
	if keepalivePolicy.MinTime != 10*time.Second || keepalivePolicy.MinTime > acp.RunnerKeepaliveTime {
		t.Errorf("MinTime = %v, client pings every %v", keepalivePolicy.MinTime, acp.RunnerKeepaliveTime)
	}
}

func TestRunRequiresAllowlist(t *testing.T) {
	err := newApp().Run(context.Background(), []string{"tend-runner", "--insecure", "--listen", "127.0.0.1:0"})
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunServesAndShutsDown(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- newApp().Run(ctx, []string{"tend-runner", "--insecure", "--listen", addr, "--worktree-root", t.TempDir(),
			"--worker-socket", "", "--provider-allowlist", "agent", "--sandbox-kind", "gvisor"})
	}()
	var res *runnerv1.HealthResponse
	waitFor(t, "runner to serve", func() bool {
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		cctx, c := context.WithTimeout(ctx, time.Second)
		defer c()
		res, err = runnerv1.NewRunnerServiceClient(conn).Health(cctx, &runnerv1.HealthRequest{})
		return err == nil
	})
	if res.GetSandboxKind() != "gvisor" || len(res.GetProviders()) != 1 {
		t.Errorf("health = %v", res)
	}
	cancel()
	// signal.NotifyContext derives from ctx, so cancel triggers shutdown.
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not shut down")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// --- test PKI ---

func newCA(t *testing.T, dir string) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	path := filepath.Join(dir, "ca.pem")
	writePEM(t, path, "CERTIFICATE", der)
	return cert, key, path
}

func issue(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, server bool) (certPath, keyPath string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	usage := x509.ExtKeyUsageClientAuth
	if server {
		usage = x509.ExtKeyUsageServerAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certPath, keyPath = filepath.Join(dir, name+".pem"), filepath.Join(dir, name+".key")
	writePEM(t, certPath, "CERTIFICATE", der)
	writePEM(t, keyPath, "EC PRIVATE KEY", kb)
	return certPath, keyPath
}

func issueSelf(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	ca, caKey, _ := newCA(t, dir)
	return issue(t, dir, "self", ca, caKey, true)
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// processGone reports whether pid no longer runs (a zombie awaiting a reaper
// that is not us counts as gone).
func processGone(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return os.IsNotExist(err)
	}
	i := strings.LastIndexByte(string(b), ')')
	return i >= 0 && i+2 < len(b) && b[i+2] == 'Z'
}

// Helpers the provider spawned must die with it, not outlive the session.
func TestSessionEndKillsProviderDescendants(t *testing.T) {
	h := startRunner(t, nil, nil)
	cl, err := h.spawn(t, "/home/dev/repo")
	if err != nil {
		t.Fatal(err)
	}
	var child int
	if err := cl.Call(context.Background(), "test/spawn", nil, &child); err != nil {
		t.Fatal(err)
	}
	if processGone(child) {
		t.Fatal("helper child is not running")
	}
	_ = cl.Close()
	waitFor(t, "provider descendant to be killed", func() bool { return processGone(child) })
}

// Shutdown must not return until providers are dead and sockets removed, and
// must refuse new sessions.
func TestShutdownWaitsForProviderTeardown(t *testing.T) {
	h := startRunner(t, nil, nil)
	cl, err := h.spawn(t, "/home/dev/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	var pid, child int
	if err := cl.Call(context.Background(), "test/pid", nil, &pid); err != nil {
		t.Fatal(err)
	}
	if err := cl.Call(context.Background(), "test/spawn", nil, &child); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() { h.srv.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	// Immediately after Shutdown returns: no waiting.
	if !processGone(pid) || !processGone(child) {
		t.Errorf("provider (%v) or descendant (%v) survived Shutdown", processGone(pid), processGone(child))
	}
	if _, err := os.Stat(h.sock); !os.IsNotExist(err) {
		t.Errorf("worker socket left behind: %v", err)
	}
	if _, err := h.spawn(t, "/home/dev/repo"); err == nil {
		t.Error("session accepted after Shutdown")
	}
}

// Connections accepted around bridge shutdown must be closed, never leaked, and
// close() must not deadlock.
func TestToolBridgeCloseRejectsLateConnections(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "run", "w.sock")
	srv, err := NewServer(Config{WorktreeRoot: t.TempDir(), WorkerSocket: sock})
	if err != nil {
		t.Fatal(err)
	}
	b, err := srv.startToolBridge(context.Background(), &sessionStream{})
	if err != nil {
		t.Fatal(err)
	}
	b.close()

	// A connection handed to serveConn after close is closed immediately.
	c1, c2 := net.Pipe()
	b.serveConn(context.Background(), c1)
	_ = c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c2.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("late connection left open: %v", err)
	}
	b.mu.Lock()
	n := len(b.conns)
	b.mu.Unlock()
	if n != 0 {
		t.Errorf("late connection registered: %d conns", n)
	}
}

func TestToolBridgeCloseRacingDials(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "run", "w.sock")
	srv, err := NewServer(Config{WorktreeRoot: t.TempDir(), WorkerSocket: sock})
	if err != nil {
		t.Fatal(err)
	}
	b, err := srv.startToolBridge(context.Background(), &sessionStream{s: nopStream{}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			c, err := net.Dial("unix", sock)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			// The bridge must close every connection when it shuts down.
			if _, err := c.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("connection survived bridge close")
			}
		})
	}
	time.Sleep(10 * time.Millisecond)
	closed := make(chan struct{})
	go func() { b.close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("bridge.close deadlocked")
	}
	wg.Wait()
}

// nopStream discards sends (ToolConnClose notifications during teardown).
type nopStream struct {
	runnerv1.RunnerService_OpenSessionServer
}

func (nopStream) Send(*runnerv1.OpenSessionResponse) error { return nil }
