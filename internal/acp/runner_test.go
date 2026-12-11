package acp

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/rpc"
)

func TestLocalRunnerSpawnAndInitialize(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var r LocalRunner
	cl, err := r.Spawn(ctx, SpawnRequest{
		Key: Key{Workspace: "ws1", Provider: "fake"},
		Provider: Provider{
			ID:      "fake",
			Command: exe,
			Env:     []string{"TEND_FAKE_ACP=respond"},
			CwdMode: CwdWorkspace,
			Enabled: true,
		},
		WorktreeRoot: t.TempDir(),
		InitParams:   InitializeParams{ProtocolVersion: ProtocolVersion},
	})
	if err != nil {
		t.Fatalf("LocalRunner.Spawn: %v", err)
	}
	defer func() { _ = cl.Close() }()

	if cl.PID() == 0 {
		t.Error("expected non-zero PID for live local process")
	}
}

func TestLocalRunnerSpawnTimeoutCleansUp(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var r LocalRunner
	_, err = r.Spawn(ctx, SpawnRequest{
		Key: Key{Workspace: "ws1", Provider: "hang"},
		Provider: Provider{
			ID:      "hang",
			Command: exe,
			Env:     []string{"TEND_FAKE_ACP=hang"},
			CwdMode: CwdWorkspace,
			Enabled: true,
		},
		WorktreeRoot: t.TempDir(),
		InitParams:   InitializeParams{ProtocolVersion: ProtocolVersion},
	})
	if err == nil {
		t.Fatal("expected timeout error from hanging provider")
	}
}

func newPipeClient(t *testing.T, h rpc.Handler) *Client {
	t.Helper()
	clientEnd, peerEnd := net.Pipe()
	peer := rpc.NewConn(peerEnd, h)
	cl := NewClient(clientEnd, nil, "test-pipe")
	t.Cleanup(func() {
		_ = cl.Close()
		_ = peer.Close()
	})
	return cl
}

func TestMultiRunnerDefaultsAndDispatch(t *testing.T) {
	mr := NewMultiRunner()

	// Default registration covers both "" and SandboxNone.
	for _, mode := range []SandboxMode{"", SandboxNone} {
		r, ok := mr.RunnerFor(mode)
		if !ok {
			t.Fatalf("RunnerFor(%q): not registered", mode)
		}
		if _, isLocal := r.(LocalRunner); !isLocal {
			t.Fatalf("RunnerFor(%q) = %T, want LocalRunner", mode, r)
		}
	}

	// Unregistered sandbox modes fail loudly instead of running unsandboxed.
	for _, mode := range []SandboxMode{SandboxBwrap, SandboxRemote} {
		if _, ok := mr.RunnerFor(mode); ok {
			t.Fatalf("RunnerFor(%q) should be unregistered by default", mode)
		}
		_, err := mr.Spawn(context.Background(), SpawnRequest{
			Provider: Provider{ID: "p", Sandbox: mode},
		})
		if !errors.Is(err, ErrUnsupportedSandbox) {
			t.Fatalf("Spawn(mode=%q) err = %v, want ErrUnsupportedSandbox", mode, err)
		}
	}

	// Plugging in custom runners routes each mode and forwards the full SpawnRequest.
	var gotBwrap, gotRemote SpawnRequest
	bwrapClient := newPipeClient(t, nil)
	remoteClient := newPipeClient(t, nil)
	mr.Register(SandboxBwrap, RunnerFunc(func(_ context.Context, req SpawnRequest) (*Client, error) {
		gotBwrap = req
		return bwrapClient, nil
	}))
	mr.Register(SandboxRemote, RunnerFunc(func(_ context.Context, req SpawnRequest) (*Client, error) {
		gotRemote = req
		return remoteClient, nil
	}))

	h := rpc.HandlerFunc(func(_ context.Context, _ *rpc.Request) (any, error) { return nil, nil })
	bwrapReq := SpawnRequest{
		Key:          Key{Workspace: "ws1", Provider: "agy"},
		Provider:     Provider{ID: "agy", Command: "agy", Sandbox: SandboxBwrap, SandboxWriteMode: SandboxWriteRO},
		WorktreeRoot: "/repo/wt",
		WorkerSocket: "/run/tend/worker.sock",
		InitParams:   InitializeParams{ProtocolVersion: ProtocolVersion},
		Handler:      h,
	}
	cl, err := mr.Spawn(context.Background(), bwrapReq)
	if err != nil {
		t.Fatalf("Spawn(bwrap): %v", err)
	}
	if cl != bwrapClient {
		t.Fatalf("Spawn(bwrap) returned %v, want bwrapClient", cl)
	}
	if gotBwrap.Key != bwrapReq.Key || gotBwrap.WorktreeRoot != bwrapReq.WorktreeRoot ||
		gotBwrap.WorkerSocket != bwrapReq.WorkerSocket || gotBwrap.Provider.SandboxWriteMode != SandboxWriteRO ||
		gotBwrap.Handler == nil {
		t.Fatalf("bwrap request fields not forwarded: %+v", gotBwrap)
	}

	remoteReq := SpawnRequest{
		Key:          Key{Workspace: "ws1", Provider: "claude"},
		Provider:     Provider{ID: "claude", Command: "claude-agent-acp", Sandbox: SandboxRemote},
		WorktreeRoot: "/repo/wt",
		WorkerSocket: "/run/tend/worker.sock",
		InitParams:   InitializeParams{ProtocolVersion: ProtocolVersion},
	}
	cl, err = mr.Spawn(context.Background(), remoteReq)
	if err != nil {
		t.Fatalf("Spawn(remote): %v", err)
	}
	if cl != remoteClient {
		t.Fatalf("Spawn(remote) returned %v, want remoteClient", cl)
	}
	if gotRemote.Key != remoteReq.Key || gotRemote.Provider.Sandbox != SandboxRemote {
		t.Fatalf("remote request fields not forwarded: %+v", gotRemote)
	}

	// Register(mode, nil) unregisters a runner cleanly.
	mr.Register(SandboxBwrap, nil)
	if _, ok := mr.RunnerFor(SandboxBwrap); ok {
		t.Fatal("expected SandboxBwrap to be unregistered after nil Register")
	}
}

func TestMultiRunnerBehindPoolAndManager(t *testing.T) {
	mr := NewMultiRunner()
	var spawnedKey Key
	mr.Register(SandboxNone, RunnerFunc(func(_ context.Context, req SpawnRequest) (*Client, error) {
		spawnedKey = req.Key
		return newPipeClient(t, rpc.HandlerFunc(func(_ context.Context, r *rpc.Request) (any, error) {
			if r.Method == MethodNewSession {
				return NewSessionResult{SessionID: "sess-mr-1"}, nil
			}
			return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: r.Method}
		})), nil
	}))

	pool := NewPool(func(ctx context.Context, key Key) (Process, error) {
		cl, err := mr.Spawn(ctx, SpawnRequest{
			Key:          key,
			Provider:     Provider{ID: string(key.Provider), Sandbox: SandboxNone},
			WorktreeRoot: WorktreeRootFromContext(ctx),
		})
		if err != nil {
			return nil, err
		}
		return cl, nil
	}, nil, Options{Max: 1})
	defer func() { _ = pool.Close() }()

	mgr := NewManager(pool)
	key := Key{Workspace: "ws1", Provider: "codex"}
	sess, err := mgr.Open(WithWorktreeRoot(context.Background(), "/repo/wt"), key, NewSessionParams{Cwd: "/repo/wt"})
	if err != nil {
		t.Fatalf("Manager.Open: %v", err)
	}
	if sess.ID != "sess-mr-1" {
		t.Fatalf("session id = %q, want sess-mr-1", sess.ID)
	}
	if spawnedKey != key {
		t.Fatalf("spawned key = %+v, want %+v", spawnedKey, key)
	}
}

func TestPoolPartitionsSandboxedProviderByWorktree(t *testing.T) {
	var spawned []Key
	pool := NewPool(func(_ context.Context, key Key) (Process, error) {
		spawned = append(spawned, key)
		return newPipeClient(t, rpc.HandlerFunc(func(_ context.Context, r *rpc.Request) (any, error) {
			if r.Method == MethodNewSession {
				return NewSessionResult{SessionID: "sess-" + filepath.Base(key.WorktreeRoot)}, nil
			}
			return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: r.Method}
		})), nil
	}, nil, Options{
		Max: 4,
		PartitionByWorktree: func(id api.ProviderID) bool {
			return id == "bwrap-prov"
		},
	})
	defer func() { _ = pool.Close() }()

	// Sandboxed provider: worktree A and worktree B in the same workspace must
	// NOT share a process, while a second acquire in worktree A reuses A's.
	baseSandboxed := Key{Workspace: "ws1", Provider: "bwrap-prov"}
	ctxA := WithWorktreeRoot(context.Background(), "/repo/wt-a")
	ctxB := WithWorktreeRoot(context.Background(), "/repo/wt-b")

	lA1, err := pool.Acquire(ctxA, baseSandboxed, "s1")
	if err != nil {
		t.Fatalf("Acquire wt-a #1: %v", err)
	}
	procA := lA1.Process()
	lA1.Release()

	lB, err := pool.Acquire(ctxB, baseSandboxed, "s2")
	if err != nil {
		t.Fatalf("Acquire wt-b: %v", err)
	}
	procB := lB.Process()
	lB.Release()

	if procA == procB {
		t.Fatal("sandboxed provider reused worktree A process for worktree B")
	}
	if lA1.Key().WorktreeRoot != "/repo/wt-a" || lB.Key().WorktreeRoot != "/repo/wt-b" {
		t.Fatalf("partitioned keys = %+v / %+v", lA1.Key(), lB.Key())
	}

	// Re-acquiring in worktree A reuses procA.
	lA2, err := pool.Acquire(ctxA, baseSandboxed, "s3")
	if err != nil {
		t.Fatalf("Acquire wt-a #2: %v", err)
	}
	if lA2.Process() != procA {
		t.Fatal("expected reuse within the same worktree")
	}
	lA2.Release()

	// Workspace-level RunningFor, Seen, and StopKey aggregate across worktrees.
	if got := pool.RunningFor(baseSandboxed); got != 2 {
		t.Fatalf("RunningFor(workspace) = %d, want 2", got)
	}
	if !pool.Seen(baseSandboxed) {
		t.Fatal("Seen(workspace) = false, want true")
	}
	if stopped := pool.StopKey(baseSandboxed); stopped != 2 {
		t.Fatalf("StopKey(workspace) = %d, want 2", stopped)
	}

	// Local provider: worktree A and worktree B keep workspace-level reuse.
	baseLocal := Key{Workspace: "ws1", Provider: "local-prov"}
	lLocA, err := pool.Acquire(ctxA, baseLocal, "s4")
	if err != nil {
		t.Fatalf("Acquire local wt-a: %v", err)
	}
	procLocA := lLocA.Process()
	lLocA.Release()

	lLocB, err := pool.Acquire(ctxB, baseLocal, "s5")
	if err != nil {
		t.Fatalf("Acquire local wt-b: %v", err)
	}
	if lLocB.Process() != procLocA {
		t.Fatal("local provider should reuse process across worktrees in same workspace")
	}
	lLocB.Release()

	if len(spawned) != 3 {
		t.Fatalf("total spawns = %d (%+v), want 3 (wt-a, wt-b, local)", len(spawned), spawned)
	}
}
