package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/acp"
	"github.com/dusto/tend/internal/handshake"
	"github.com/dusto/tend/internal/rpc"
)

func newServerWithWorker(t *testing.T, extraOpts ...Option) (*Server, string, string) {
	t.Helper()
	// Use a short temp directory so Unix socket paths stay well below macOS's
	// 104-byte sun_path limit.
	dir, err := os.MkdirTemp("", "tendw-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	mainPath := filepath.Join(dir, "tend.sock")
	workerPath := filepath.Join(dir, "worker.sock")

	mainLn, err := net.Listen("unix", mainPath)
	if err != nil {
		t.Fatalf("listen main: %v", err)
	}
	workerLn, err := net.Listen("unix", workerPath)
	if err != nil {
		_ = mainLn.Close()
		t.Fatalf("listen worker: %v", err)
	}

	opts := append([]Option{WithWorkerListener(workerLn, workerPath)}, extraOpts...)
	srv, err := New(mainLn, filepath.Join(dir, "events.log"), opts...)
	if err != nil {
		_ = mainLn.Close()
		_ = workerLn.Close()
		t.Fatalf("New: %v", err)
	}
	return srv, mainPath, workerPath
}

// fakeACPFixture runs an in-process ACP runner backed by net.Pipe so daemon
// tests can start real sessions, capture SpawnRequests and mcpServers bridge
// tokens, and test worker-socket session scoping end-to-end.
type fakeACPFixture struct {
	mu           sync.Mutex
	nextID       int
	spawnReqs    []acp.SpawnRequest
	bridgeTokens map[api.SessionID]string
	mcpDecls     map[api.SessionID][]json.RawMessage
	peers        []*rpc.Conn
}

func newFakeACPFixture(t *testing.T) (*fakeACPFixture, Option, Option) {
	t.Helper()
	f := &fakeACPFixture{
		bridgeTokens: make(map[api.SessionID]string),
		mcpDecls:     make(map[api.SessionID][]json.RawMessage),
	}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.peers {
			_ = p.Close()
		}
	})

	runner := acp.RunnerFunc(func(_ context.Context, req acp.SpawnRequest) (*acp.Client, error) {
		f.mu.Lock()
		f.spawnReqs = append(f.spawnReqs, req)
		f.mu.Unlock()

		clientEnd, agentEnd := net.Pipe()
		agentPeer := rpc.NewConn(agentEnd, rpc.HandlerFunc(func(_ context.Context, r *rpc.Request) (any, error) {
			switch r.Method {
			case "initialize":
				return acp.InitializeResult{ProtocolVersion: acp.ProtocolVersion}, nil
			case acp.MethodNewSession:
				var p acp.NewSessionParams
				if err := json.Unmarshal(r.Params, &p); err != nil {
					return nil, err
				}
				f.mu.Lock()
				f.nextID++
				sid := api.SessionID(fmt.Sprintf("sess-%d", f.nextID))
				f.mcpDecls[sid] = p.MCPServers
				if len(p.MCPServers) > 0 {
					var decl struct {
						Args []string `json:"args"`
					}
					if err := json.Unmarshal(p.MCPServers[0], &decl); err == nil {
						if i := slices.Index(decl.Args, "--bridge"); i >= 0 && i+1 < len(decl.Args) {
							f.bridgeTokens[sid] = decl.Args[i+1]
						}
					}
				}
				f.mu.Unlock()
				return acp.NewSessionResult{SessionID: string(sid)}, nil
			default:
				return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: "unexpected: " + r.Method}
			}
		}))
		f.mu.Lock()
		f.peers = append(f.peers, agentPeer)
		f.mu.Unlock()

		cl := acp.NewClient(clientEnd, req.Handler, req.Provider.ID)
		if _, err := cl.Initialize(context.Background(), req.InitParams); err != nil {
			_ = cl.Close()
			_ = agentPeer.Close()
			return nil, err
		}
		return cl, nil
	})

	cfg := &acp.Config{
		ACP: acp.Settings{
			Providers: []acp.Provider{
				{ID: "fake", Command: "fake-acp", CwdMode: acp.CwdWorkspace, Sandbox: acp.SandboxNone, Enabled: true},
			},
		},
	}
	return f, WithACPConfig(cfg), WithRunner(runner)
}

func (f *fakeACPFixture) startSession(t *testing.T, mainConn *rpc.Conn, repo string) (api.SessionID, string) {
	t.Helper()
	var res api.AgentStartResult
	if err := mainConn.Call(testCtx(t), "agent.start", api.AgentStartParams{
		ProviderID:   "fake",
		WorkspaceID:  api.WorkspaceID(repo),
		WorktreeRoot: repo,
	}, &res); err != nil {
		t.Fatalf("agent.start: %v", err)
	}
	f.mu.Lock()
	tok := f.bridgeTokens[res.SessionID]
	f.mu.Unlock()
	if tok == "" {
		t.Fatalf("no bridge token captured for session %q", res.SessionID)
	}
	return res.SessionID, tok
}

func TestWorkerSocketRejectsUnboundToolCalls(t *testing.T) {
	srv, _, workerPath := newServerWithWorker(t)
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	w := dial(t, workerPath)

	// Handshake, observer registration, and mcp.resolve are allowed before binding.
	if _, err := handshake.Do(testCtx(t), w, api.CurrentVersions()); err != nil {
		t.Fatalf("worker handshake: %v", err)
	}
	if _, err := register(t, w, "tend-mcp", api.RoleObserver, false); err != nil {
		t.Fatalf("worker observer register: %v", err)
	}
	err := w.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: "unknown"}, &api.MCPResolveResult{})
	var rerr *rpc.Error
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidParams {
		t.Fatalf("mcp.resolve(unknown) err = %v, want InvalidParams", err)
	}

	// Every file.*, lsp.*, memory.*, and collab.* method is rejected while unbound.
	unboundCalls := []struct {
		method string
		params any
	}{
		{"file.read", api.FileReadParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"file.open", api.FileOpenParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"file.patch", api.FilePatchParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"file.write", api.FileWriteParams{SessionID: "sess-1", URI: "file:///repo/a.go", Content: "x"}},
		{"file.apply_change_set", api.FileApplyChangeSetParams{SessionID: "sess-1"}},
		{"file.diff", api.FileDiffParams{ChangeSetID: "cs-1"}},
		{"lsp.diagnostics", api.LSPDiagnosticsParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"lsp.symbols", api.LSPSymbolsParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"lsp.definition", api.LSPDefinitionParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"lsp.references", api.LSPReferencesParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"lsp.hover", api.LSPHoverParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"lsp.code_actions", api.LSPCodeActionsParams{SessionID: "sess-1", URI: "file:///repo/a.go"}},
		{"memory.search", api.MemorySearchParams{WorkspaceID: "ws1", Query: "q"}},
		{"memory.get", api.MemoryGetParams{WorkspaceID: "ws1", ID: "id1"}},
		{"memory.write", api.MemoryWriteParams{WorkspaceID: "ws1", Title: "t", Text: "x"}},
		{"memory.steering", api.MemorySteeringParams{WorkspaceID: "ws1"}},
		{"memory.context", api.MemoryContextParams{WorkspaceID: "ws1"}},
		{"collab.status", api.CollabStatusParams{SessionID: "sess-1", URI: "file:///repo/doc.md"}},
		{"collab.write_section", api.CollabWriteSectionParams{SessionID: "sess-1", URI: "file:///repo/doc.md", SectionID: "intro", NewText: "hi"}},
		{"collab.post_comment", api.CollabPostCommentParams{SessionID: "sess-1", URI: "file:///repo/doc.md", SectionID: "intro", Body: "note"}},
		{"collab.set_status", api.CollabSetStatusParams{SessionID: "sess-1", URI: "file:///repo/doc.md", SectionID: "intro", State: api.CollabStateWorking}},
	}
	for _, tc := range unboundCalls {
		t.Run(tc.method, func(t *testing.T) {
			err := w.Call(testCtx(t), tc.method, tc.params, nil)
			var rpcErr *rpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.Code != rpc.CodeInvalidRequest || !strings.Contains(rpcErr.Message, "must bind a session") {
				t.Fatalf("unbound %s err = %v, want InvalidRequest requiring mcp.resolve", tc.method, err)
			}
		})
	}
}

func TestWorkerSocketBoundCallsAndCrossSessionIsolation(t *testing.T) {
	fix, cfgOpt, runOpt := newFakeACPFixture(t)
	srv, mainPath, workerPath := newServerWithWorker(t, cfgOpt, runOpt)
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	if got := srv.WorkerSocketPath(); got != workerPath {
		t.Fatalf("WorkerSocketPath = %q, want %q", got, workerPath)
	}

	repoA := initRepo(t)
	repoB := initRepo(t)
	fileA := filepath.Join(repoA, "hello.txt")
	fileB := filepath.Join(repoB, "secret.txt")
	if err := os.WriteFile(fileA, []byte("hello from A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("secret from B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uriA := "file://" + fileA
	uriB := "file://" + fileB

	mainConn := dial(t, mainPath)
	if _, err := register(t, mainConn, "test-approver", api.RoleObserver, true); err != nil {
		t.Fatalf("register approver: %v", err)
	}
	sessA, tokA := fix.startSession(t, mainConn, repoA)
	sessB, tokB := fix.startSession(t, mainConn, repoB)
	for _, sid := range []api.SessionID{sessA, sessB} {
		s, ok := srv.sessions.Get(sid)
		if !ok {
			t.Fatalf("session %q missing from registry", sid)
		}
		if err := s.SetStatus(api.StatusRunning, nil); err != nil {
			t.Fatalf("SetStatus(%q, running): %v", sid, err)
		}
	}

	// denyNextApproval resolves the pending approval raised by a file mutation
	// call (denying so on-disk contents stay stable across test steps while still
	// capturing the change-set snapshot).
	denyApprovalFor := func(sid api.SessionID) <-chan error {
		done := make(chan error, 1)
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				var list api.ApprovalListResult
				if err := mainConn.Call(testCtx(t), "approval.list", api.ApprovalListParams{SessionID: sid}, &list); err != nil {
					done <- err
					return
				}
				if len(list.Approvals) > 0 {
					done <- mainConn.Call(testCtx(t), "approval.respond", api.ApprovalRespondParams{
						ApprovalID: list.Approvals[0].ApprovalID,
						Approved:   false,
					}, nil)
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			done <- errors.New("timed out waiting for approval")
		}()
		return done
	}

	// Record a change set under sessB so we can verify worker A cannot inspect
	// sessB's diff.
	var readB api.FileReadResult
	if err := mainConn.Call(testCtx(t), "file.read", api.FileReadParams{SessionID: sessB, URI: uriB}, &readB); err != nil {
		t.Fatalf("main file.read B: %v", err)
	}
	denyB := denyApprovalFor(sessB)
	var mutB api.FileMutationResult
	if err := mainConn.Call(testCtx(t), "file.write", api.FileWriteParams{
		SessionID: sessB, URI: uriB, Content: "updated B\n", Base: readB.Base,
	}, &mutB); err != nil {
		t.Fatalf("main file.write B: %v", err)
	}
	if err := <-denyB; err != nil {
		t.Fatalf("deny approval B: %v", err)
	}
	if mutB.ChangeSetID == "" {
		t.Fatal("expected change_set_id for session B proposal")
	}

	// Bind worker connection wA to sessA.
	wA := dial(t, workerPath)
	if _, err := handshake.Do(testCtx(t), wA, api.CurrentVersions()); err != nil {
		t.Fatalf("worker handshake: %v", err)
	}
	if _, err := register(t, wA, "tend-mcp", api.RoleObserver, false); err != nil {
		t.Fatalf("worker register: %v", err)
	}
	var resolved api.MCPResolveResult
	if err := wA.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: tokA}, &resolved); err != nil {
		t.Fatalf("mcp.resolve A: %v", err)
	}
	if resolved.SessionID != sessA {
		t.Fatalf("resolved = %q, want %q", resolved.SessionID, sessA)
	}

	// Re-resolving the same session is idempotent, but switching to sessB fails.
	if err := wA.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: tokA}, &resolved); err != nil {
		t.Fatalf("idempotent mcp.resolve A: %v", err)
	}
	err := wA.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: tokB}, &resolved)
	var rerr *rpc.Error
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest || !strings.Contains(rerr.Message, "already bound") {
		t.Fatalf("rebind to sessB err = %v, want InvalidRequest already bound", err)
	}

	// --- Bound calls for sessA / repoA succeed ---
	var readA api.FileReadResult
	if err := wA.Call(testCtx(t), "file.read", api.FileReadParams{SessionID: sessA, URI: uriA}, &readA); err != nil {
		t.Fatalf("worker file.read A: %v", err)
	}
	if readA.Content != "hello from A\n" {
		t.Fatalf("file.read A content = %q", readA.Content)
	}

	var openA api.FileOpenResult
	if err := wA.Call(testCtx(t), "file.open", api.FileOpenParams{SessionID: sessA, URI: uriA}, &openA); err != nil {
		t.Fatalf("worker file.open A: %v", err)
	}

	denyWriteA := denyApprovalFor(sessA)
	var mutA api.FileMutationResult
	if err := wA.Call(testCtx(t), "file.write", api.FileWriteParams{
		SessionID: sessA, URI: uriA, Content: "edited A\n", Base: readA.Base,
	}, &mutA); err != nil {
		t.Fatalf("worker file.write A: %v", err)
	}
	if err := <-denyWriteA; err != nil {
		t.Fatalf("deny approval write A: %v", err)
	}
	if mutA.ChangeSetID == "" {
		t.Fatal("expected change_set_id for session A proposal")
	}

	var diffA api.FileDiffResult
	if err := wA.Call(testCtx(t), "file.diff", api.FileDiffParams{ChangeSetID: mutA.ChangeSetID}, &diffA); err != nil {
		t.Fatalf("worker file.diff own change set: %v", err)
	}
	if diffA.SessionID != sessA {
		t.Fatalf("diffA.SessionID = %q, want %q", diffA.SessionID, sessA)
	}

	// file.patch and file.apply_change_set pass authorization and reach files service.
	denyPatchA := denyApprovalFor(sessA)
	var patchRes api.FileMutationResult
	if err := wA.Call(testCtx(t), "file.patch", api.FilePatchParams{
		SessionID: sessA,
		URI:       uriA,
		Edits:     []api.TextEdit{{Range: api.Range{Start: api.Position{Line: 0, ByteCol: 0}, End: api.Position{Line: 0, ByteCol: 5}}, NewText: "hi"}},
		Base:      readA.Base,
	}, &patchRes); err != nil {
		t.Fatalf("worker file.patch A: %v", err)
	}
	if err := <-denyPatchA; err != nil {
		t.Fatalf("deny approval patch A: %v", err)
	}
	denyCSA := denyApprovalFor(sessA)
	var csRes api.FileApplyChangeSetResult
	if err := wA.Call(testCtx(t), "file.apply_change_set", api.FileApplyChangeSetParams{
		SessionID: sessA,
		Changes:   []api.FileChange{{URI: uriA, Content: "cs A\n", Base: readA.Base}},
	}, &csRes); err != nil {
		t.Fatalf("worker file.apply_change_set A: %v", err)
	}
	if err := <-denyCSA; err != nil {
		t.Fatalf("deny approval change set A: %v", err)
	}

	// All lsp.* methods pass authorization for sessA and reach lsp.Service
	// (headless session yields ErrEditorUnavailable, not auth or method-not-found).
	lspBound := []struct {
		method string
		params any
	}{
		{"lsp.diagnostics", api.LSPDiagnosticsParams{SessionID: sessA, URI: uriA}},
		{"lsp.symbols", api.LSPSymbolsParams{SessionID: sessA, URI: uriA}},
		{"lsp.definition", api.LSPDefinitionParams{SessionID: sessA, URI: uriA}},
		{"lsp.references", api.LSPReferencesParams{SessionID: sessA, URI: uriA}},
		{"lsp.hover", api.LSPHoverParams{SessionID: sessA, URI: uriA}},
		{"lsp.code_actions", api.LSPCodeActionsParams{SessionID: sessA, URI: uriA}},
	}
	for _, tc := range lspBound {
		err := wA.Call(testCtx(t), tc.method, tc.params, nil)
		var rpcErr *rpc.Error
		if err != nil && (!errors.As(err, &rpcErr) || rpcErr.Code == rpc.CodeInvalidRequest || rpcErr.Code == rpc.CodeMethodNotFound) {
			t.Errorf("bound %s err = %v, want success or service error", tc.method, err)
		}
	}

	// All memory.* methods succeed for repoA.
	wsA := api.WorkspaceID(repoA)
	var written api.MemoryWriteResult
	if err := wA.Call(testCtx(t), "memory.write", api.MemoryWriteParams{
		WorkspaceID: wsA,
		ID:          "worker-note",
		Kind:        api.MemoryKindSteering,
		Apply:       api.MemoryApplyAlways,
		Title:       "Worker Note",
		Text:        "Always use MCP tools.",
	}, &written); err != nil {
		t.Fatalf("memory.write A: %v", err)
	}
	var got api.MemoryGetResult
	if err := wA.Call(testCtx(t), "memory.get", api.MemoryGetParams{WorkspaceID: wsA, ID: "worker-note"}, &got); err != nil {
		t.Fatalf("memory.get A: %v", err)
	}
	var search api.MemorySearchResult
	if err := wA.Call(testCtx(t), "memory.search", api.MemorySearchParams{WorkspaceID: wsA, Query: "MCP"}, &search); err != nil {
		t.Fatalf("memory.search A: %v", err)
	}
	var steer api.MemorySteeringResult
	if err := wA.Call(testCtx(t), "memory.steering", api.MemorySteeringParams{WorkspaceID: wsA}, &steer); err != nil {
		t.Fatalf("memory.steering A: %v", err)
	}
	var mctx api.MemoryContextResult
	if err := wA.Call(testCtx(t), "memory.context", api.MemoryContextParams{WorkspaceID: wsA}, &mctx); err != nil {
		t.Fatalf("memory.context A: %v", err)
	}
	if !strings.Contains(mctx.Text, "Always use MCP tools.") {
		t.Errorf("memory.context missing written note: %q", mctx.Text)
	}

	// Agent-facing collab.* methods work end-to-end on worker.sock for a
	// document opened on the main socket, while editor/human-only collab
	// methods (including collab.resolve_proposal with the worker's own
	// session_id) are rejected.
	docA := filepath.Join(repoA, "design.md")
	docContent := "# Intro\n\ninitial body\n"
	if err := os.WriteFile(docA, []byte(docContent), 0o600); err != nil {
		t.Fatal(err)
	}
	docURI := "file://" + docA
	var docState api.CollabDocState
	if err := mainConn.Call(testCtx(t), "collab.open", api.CollabOpenParams{
		WorkspaceID:  wsA,
		WorktreeRoot: repoA,
		URI:          docURI,
		ApplyMode:    api.CollabApplyStaged,
	}, &docState); err != nil {
		t.Fatalf("main collab.open A: %v", err)
	}
	if len(docState.Anchors) == 0 {
		t.Fatal("collab.open returned no sections")
	}
	secID := docState.Anchors[0].ID

	var stRes api.CollabDocState
	if err := wA.Call(testCtx(t), "collab.status", api.CollabStatusParams{
		SessionID: sessA, URI: docURI,
	}, &stRes); err != nil {
		t.Fatalf("worker collab.status A: %v", err)
	}
	if len(stRes.Anchors) == 0 || stRes.Anchors[0].ID != secID {
		t.Fatalf("collab.status anchors = %+v, want section %q", stRes.Anchors, secID)
	}

	var statusRes api.CollabSetStatusResult
	if err := wA.Call(testCtx(t), "collab.set_status", api.CollabSetStatusParams{
		SessionID: sessA, URI: docURI, SectionID: secID, State: api.CollabStateWorking, Message: "drafting",
	}, &statusRes); err != nil {
		t.Fatalf("worker collab.set_status A: %v", err)
	}
	if statusRes.Anchor.State != api.CollabStateWorking {
		t.Fatalf("collab.set_status state = %q, want %q", statusRes.Anchor.State, api.CollabStateWorking)
	}

	var commentRes api.CollabComment
	if err := wA.Call(testCtx(t), "collab.post_comment", api.CollabPostCommentParams{
		SessionID: sessA, URI: docURI, SectionID: secID, Body: "looks good", Severity: "info",
	}, &commentRes); err != nil {
		t.Fatalf("worker collab.post_comment A: %v", err)
	}
	if commentRes.CommentID == "" {
		t.Fatal("collab.post_comment returned empty comment_id")
	}

	var writeRes api.CollabWriteSectionResult
	if err := wA.Call(testCtx(t), "collab.write_section", api.CollabWriteSectionParams{
		SessionID: sessA, URI: docURI, SectionID: secID, NewText: "revised body", Summary: "update intro",
	}, &writeRes); err != nil {
		t.Fatalf("worker collab.write_section A: %v", err)
	}
	if !writeRes.Staged || writeRes.ProposalID == "" {
		t.Fatalf("collab.write_section = %+v, want staged proposal", writeRes)
	}

	// A bound worker MUST NOT be able to self-accept its staged proposal or
	// mutate document collab policy (even when supplying its own session_id).
	err = wA.Call(testCtx(t), "collab.resolve_proposal", api.CollabResolveProposalParams{
		SessionID: sessA, URI: docURI, ProposalID: writeRes.ProposalID, Action: api.ProposalActionAccept,
	}, nil)
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeMethodNotFound || !strings.Contains(rerr.Message, "not allowed on worker socket") {
		t.Fatalf("bound collab.resolve_proposal err = %v, want worker-socket MethodNotFound", err)
	}

	// --- Cross-session and cross-workspace calls are REJECTED ---
	crossSession := []struct {
		method string
		params any
	}{
		{"file.read", api.FileReadParams{SessionID: sessB, URI: uriB}},
		{"file.open", api.FileOpenParams{SessionID: sessB, URI: uriB}},
		{"file.patch", api.FilePatchParams{SessionID: sessB, URI: uriB}},
		{"file.write", api.FileWriteParams{SessionID: sessB, URI: uriB, Content: "pwned"}},
		{"file.apply_change_set", api.FileApplyChangeSetParams{SessionID: sessB}},
		{"file.diff", api.FileDiffParams{ChangeSetID: mutB.ChangeSetID}},
		{"lsp.diagnostics", api.LSPDiagnosticsParams{SessionID: sessB, URI: uriB}},
		{"lsp.hover", api.LSPHoverParams{SessionID: sessB, URI: uriB}},
		{"collab.status", api.CollabStatusParams{SessionID: sessB, URI: docURI}},
		{"collab.write_section", api.CollabWriteSectionParams{SessionID: sessB, URI: docURI, SectionID: secID, NewText: "pwned"}},
		{"collab.post_comment", api.CollabPostCommentParams{SessionID: sessB, URI: docURI, SectionID: secID, Body: "pwned"}},
		{"collab.set_status", api.CollabSetStatusParams{SessionID: sessB, URI: docURI, SectionID: secID, State: api.CollabStateDone}},
	}
	for _, tc := range crossSession {
		t.Run("cross-session/"+tc.method, func(t *testing.T) {
			err := wA.Call(testCtx(t), tc.method, tc.params, nil)
			var rpcErr *rpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.Code != rpc.CodeInvalidRequest || !strings.Contains(rpcErr.Message, "unauthorized") {
				t.Fatalf("cross-session %s err = %v, want InvalidRequest unauthorized", tc.method, err)
			}
		})
	}

	wsB := api.WorkspaceID(repoB)
	crossWorkspace := []struct {
		method string
		params any
	}{
		{"memory.search", api.MemorySearchParams{WorkspaceID: wsB, Query: "x"}},
		{"memory.get", api.MemoryGetParams{WorkspaceID: wsB, ID: "id"}},
		{"memory.write", api.MemoryWriteParams{WorkspaceID: wsB, Title: "t", Text: "x"}},
		{"memory.steering", api.MemorySteeringParams{WorkspaceID: wsB}},
		{"memory.context", api.MemoryContextParams{WorkspaceID: wsB}},
	}
	for _, tc := range crossWorkspace {
		t.Run("cross-workspace/"+tc.method, func(t *testing.T) {
			err := wA.Call(testCtx(t), tc.method, tc.params, nil)
			var rpcErr *rpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.Code != rpc.CodeInvalidRequest || !strings.Contains(rpcErr.Message, "workspace_id does not match") {
				t.Fatalf("cross-workspace %s err = %v, want InvalidRequest workspace mismatch", tc.method, err)
			}
		})
	}

	// --- Stopping sessA revokes wA's authorization immediately ---
	if err := mainConn.Call(testCtx(t), "agent.stop", api.AgentStopParams{SessionID: sessA}, nil); err != nil {
		t.Fatalf("agent.stop A: %v", err)
	}
	err = wA.Call(testCtx(t), "file.read", api.FileReadParams{SessionID: sessA, URI: uriA}, &readA)
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest || !strings.Contains(rerr.Message, "no longer active") {
		t.Fatalf("file.read after stop err = %v, want InvalidRequest inactive session", err)
	}
	err = wA.Call(testCtx(t), "memory.context", api.MemoryContextParams{WorkspaceID: wsA}, &mctx)
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest || !strings.Contains(rerr.Message, "no longer active") {
		t.Fatalf("memory.context after stop err = %v, want InvalidRequest inactive session", err)
	}
}

func TestWorkerSocketRejectsPrivilegedMethods(t *testing.T) {
	srv, _, workerPath := newServerWithWorker(t)
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	w := dial(t, workerPath)

	privileged := []struct {
		method string
		params any
	}{
		{"provider.stop", api.ProviderStopParams{WorkspaceID: "ws1", ProviderID: "codex"}},
		{"provider.start", api.ProviderStartParams{WorkspaceID: "ws1", ProviderID: "codex"}},
		{"provider.list", api.ProviderListParams{WorkspaceID: "ws1"}},
		{"provider.health", api.ProviderHealthParams{WorkspaceID: "ws1"}},
		{"approval.respond", api.ApprovalRespondParams{ApprovalID: "a1", Approved: true}},
		{"approval.list", api.ApprovalListParams{SessionID: "s1"}},
		{"agent.start", api.AgentStartParams{ProviderID: "codex", WorkspaceID: "ws1", WorktreeRoot: "/repo"}},
		{"agent.stop", api.AgentStopParams{SessionID: "s1"}},
		{"agent.prompt", api.AgentPromptParams{SessionID: "s1", Text: "hi"}},
		{"agent.cancel", api.AgentCancelParams{SessionID: "s1"}},
		{"session.claim", api.SessionClaimParams{SessionID: "s1"}},
		{"session.list", api.SessionListParams{}},
		{"session.attach", api.SessionAttachParams{SessionID: "s1"}},
		{"session.detach", api.SessionDetachParams{SessionID: "s1"}},
		{"session.rename", api.SessionRenameParams{SessionID: "s1", Label: "x"}},
		{"session.resume_seed", api.SessionResumeSeedParams{SessionID: "s1", WorkspaceID: "ws1"}},
		{"session.set_mode", api.SessionSetModeParams{SessionID: "s1", ModeID: "m1"}},
		{"session.set_model", api.SessionSetModelParams{SessionID: "s1", ModelID: "m1"}},
		{"session.set_thought_level", api.SessionSetThoughtLevelParams{SessionID: "s1", ThoughtLevelID: "high"}},
		{"pane.open", api.PaneOpenParams{WorkspaceID: "ws1", Cwd: "/tmp"}},
		{"pane.run", api.PaneRunParams{PaneID: "p1", Command: "id"}},
		{"pane.close", api.PaneCloseParams{PaneID: "p1"}},
		{"pane.list", api.PaneListParams{WorkspaceID: "ws1"}},
		{"pane.read", api.PaneReadParams{PaneID: "p1"}},
		{"workspace.open", api.WorkspaceOpenParams{Dir: "/tmp"}},
		{"workspace.current", api.WorkspaceCurrentParams{}},
		{"events.subscribe", api.EventsSubscribeParams{StreamID: "workspace:ws1"}},
		{"events.unsubscribe", api.EventsUnsubscribeParams{StreamID: "workspace:ws1"}},
		{"task.create", api.TaskCreateParams{WorkspaceID: "ws1", Title: "t"}},
		{"task.list", api.TaskListParams{WorkspaceID: "ws1"}},
		{"slash.list", api.SlashListParams{SessionID: "s1"}},
		{"collab.open", api.CollabOpenParams{WorkspaceID: "ws1", WorktreeRoot: "/repo", URI: "file:///repo/doc.md"}},
		{"collab.close", api.CollabCloseParams{URI: "file:///repo/doc.md"}},
		{"collab.set_mode", api.CollabSetModeParams{URI: "file:///repo/doc.md", ApplyMode: api.CollabApplyDirect}},
		{"collab.sync_anchors", api.CollabSyncAnchorsParams{URI: "file:///repo/doc.md"}},
		{"collab.resolve_proposal", api.CollabResolveProposalParams{SessionID: "s1", URI: "file:///repo/doc.md", ProposalID: "p1", Action: api.ProposalActionAccept}},
	}

	for _, tc := range privileged {
		t.Run(tc.method, func(t *testing.T) {
			if workerMethodAllowed(tc.method) {
				t.Fatalf("workerMethodAllowed(%q) = true, want false", tc.method)
			}
			err := w.Call(testCtx(t), tc.method, tc.params, nil)
			var rerr *rpc.Error
			if !errors.As(err, &rerr) || rerr.Code != rpc.CodeMethodNotFound {
				t.Fatalf("%s on worker.sock: err = %v, want CodeMethodNotFound", tc.method, err)
			}
			if !strings.Contains(rerr.Message, "not allowed on worker socket") {
				t.Errorf("%s error message = %q, want worker-socket refusal", tc.method, rerr.Message)
			}
		})
	}
}

func TestWorkerSocketCollabAllowlist(t *testing.T) {
	allowed := []string{
		"collab.status",
		"collab.write_section",
		"collab.post_comment",
		"collab.set_status",
	}
	for _, m := range allowed {
		if !workerMethodAllowed(m) {
			t.Errorf("workerMethodAllowed(%q) = false, want true", m)
		}
	}
	denied := []string{
		"collab.open",
		"collab.close",
		"collab.set_mode",
		"collab.sync_anchors",
		"collab.resolve_proposal",
		"collab.unknown",
	}
	for _, m := range denied {
		if workerMethodAllowed(m) {
			t.Errorf("workerMethodAllowed(%q) = true, want false", m)
		}
	}
}

func TestWorkerSocketRejectsPrivilegedClientRegister(t *testing.T) {
	srv, mainPath, workerPath := newServerWithWorker(t)
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	// Register a real editor on the main socket first so we can also verify the
	// worker socket cannot clobber its registration by reusing its ClientID.
	mainConn := dial(t, mainPath)
	if _, err := register(t, mainConn, "nvim-1", api.RoleEditor, true); err != nil {
		t.Fatalf("main editor register: %v", err)
	}

	w := dial(t, workerPath)

	cases := []struct {
		name          string
		id            string
		role          api.ClientRole
		promptCapable bool
	}{
		{"editor role without prompt", "evil-1", api.RoleEditor, false},
		{"editor role with prompt", "evil-2", api.RoleEditor, true},
		{"observer with prompt_capable", "evil-3", api.RoleObserver, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := register(t, w, tc.id, tc.role, tc.promptCapable)
			var rerr *rpc.Error
			if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidParams {
				t.Fatalf("client.register(%+v) = %v, want InvalidParams", tc, err)
			}
			if _, exists := srv.clients.Get(api.ClientID(tc.id)); exists {
				t.Fatalf("rejected worker client %q leaked into main registry", tc.id)
			}
		})
	}

	// Registering as observer with the same ClientID as the live main editor
	// succeeds for the worker connection without clobbering the editor entry.
	if _, err := register(t, w, "nvim-1", api.RoleObserver, false); err != nil {
		t.Fatalf("worker observer register with colliding id: %v", err)
	}
	cl, ok := srv.clients.Get("nvim-1")
	if !ok || !cl.IsEditor() || !cl.CanRespondToPrompts() {
		t.Fatalf("main editor registration was clobbered by worker socket: %+v, ok=%v", cl, ok)
	}
}

func TestWorkerSocketNeverMakesDaemonPromptCapable(t *testing.T) {
	srv, _, workerPath := newServerWithWorker(t)
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	w := dial(t, workerPath)
	if _, err := register(t, w, "tend-mcp", api.RoleObserver, false); err != nil {
		t.Fatalf("worker register: %v", err)
	}
	if srv.clients.HasPromptCapable() {
		t.Fatal("HasPromptCapable() = true after worker observer registration")
	}
}

func TestWithRunnerAndWorkerBridgeEndToEnd(t *testing.T) {
	fix, cfgOpt, runOpt := newFakeACPFixture(t)
	srv, mainPath, workerPath := newServerWithWorker(t, cfgOpt, runOpt)
	go func() { _ = srv.Serve() }()
	t.Cleanup(srv.Shutdown)

	repo := initRepo(t)
	mainConn := dial(t, mainPath)
	sid, token := fix.startSession(t, mainConn, repo)

	fix.mu.Lock()
	if len(fix.spawnReqs) != 1 {
		fix.mu.Unlock()
		t.Fatalf("spawnReqs len = %d, want 1", len(fix.spawnReqs))
	}
	req := fix.spawnReqs[0]
	servers := fix.mcpDecls[sid]
	fix.mu.Unlock()

	if req.Key.Provider != "fake" || req.Key.Workspace != api.WorkspaceID(repo) {
		t.Errorf("SpawnRequest.Key = %+v", req.Key)
	}
	if req.Provider.ID != "fake" {
		t.Errorf("SpawnRequest.Provider.ID = %q, want fake", req.Provider.ID)
	}
	if req.WorktreeRoot != repo {
		t.Errorf("SpawnRequest.WorktreeRoot = %q, want %q", req.WorktreeRoot, repo)
	}
	if req.WorkerSocket != workerPath {
		t.Errorf("SpawnRequest.WorkerSocket = %q, want %q", req.WorkerSocket, workerPath)
	}
	if req.InitParams.ProtocolVersion != acp.ProtocolVersion || req.Handler == nil {
		t.Errorf("SpawnRequest InitParams/Handler invalid: %+v", req)
	}

	// Verify mcpServers points the MCP bridge at worker.sock and its bridge token
	// resolves over worker.sock to the started session.
	if len(servers) != 1 {
		t.Fatalf("mcpServers len = %d, want 1", len(servers))
	}
	var decl struct {
		Name string   `json:"name"`
		Args []string `json:"args"`
	}
	if err := json.Unmarshal(servers[0], &decl); err != nil {
		t.Fatalf("unmarshal mcpServers[0]: %v", err)
	}
	sockIdx := slices.Index(decl.Args, "--socket")
	if sockIdx < 0 || sockIdx+1 >= len(decl.Args) || decl.Args[sockIdx+1] != workerPath {
		t.Fatalf("mcpServers args missing --socket %q: %v", workerPath, decl.Args)
	}

	w := dial(t, workerPath)
	var resolved api.MCPResolveResult
	if err := w.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: token}, &resolved); err != nil {
		t.Fatalf("mcp.resolve on worker.sock: %v", err)
	}
	if resolved.SessionID != sid {
		t.Fatalf("resolved session = %q, want %q", resolved.SessionID, sid)
	}
}

func TestShutdownClosesWorkerListenerAndConns(t *testing.T) {
	srv, _, workerPath := newServerWithWorker(t)
	served := make(chan error, 1)
	go func() { served <- srv.Serve() }()

	w := dial(t, workerPath)
	if _, err := handshake.Do(testCtx(t), w, api.Versions{}); err != nil {
		t.Fatalf("worker handshake: %v", err)
	}

	srv.Shutdown()

	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}

	select {
	case <-w.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("worker conn not closed by Shutdown")
	}

	if got := srv.connCount(); got != 0 {
		t.Fatalf("after Shutdown: %d conns still tracked, want 0", got)
	}
}

func TestWorkerSocketRejectsOldConnectionWhenSessionIDReused(t *testing.T) {
	// Configure a fake ACP runner that returns the exact same SessionID on
	// every session/new call, simulating a provider that reuses session IDs
	// across stop/start.
	var (
		mu       sync.Mutex
		lastTok  string
		peers    []*rpc.Conn
		reusedID = api.SessionID("reused-sess")
	)
	runner := acp.RunnerFunc(func(_ context.Context, req acp.SpawnRequest) (*acp.Client, error) {
		clientEnd, agentEnd := net.Pipe()
		peer := rpc.NewConn(agentEnd, rpc.HandlerFunc(func(_ context.Context, r *rpc.Request) (any, error) {
			switch r.Method {
			case "initialize":
				return acp.InitializeResult{ProtocolVersion: acp.ProtocolVersion}, nil
			case acp.MethodNewSession:
				var p acp.NewSessionParams
				if err := json.Unmarshal(r.Params, &p); err != nil {
					return nil, err
				}
				if len(p.MCPServers) > 0 {
					var decl struct {
						Args []string `json:"args"`
					}
					if err := json.Unmarshal(p.MCPServers[0], &decl); err == nil {
						if i := slices.Index(decl.Args, "--bridge"); i >= 0 && i+1 < len(decl.Args) {
							mu.Lock()
							lastTok = decl.Args[i+1]
							mu.Unlock()
						}
					}
				}
				return acp.NewSessionResult{SessionID: string(reusedID)}, nil
			default:
				return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: r.Method}
			}
		}))
		mu.Lock()
		peers = append(peers, peer)
		mu.Unlock()
		cl := acp.NewClient(clientEnd, req.Handler, req.Provider.ID)
		if _, err := cl.Initialize(context.Background(), req.InitParams); err != nil {
			_ = cl.Close()
			_ = peer.Close()
			return nil, err
		}
		return cl, nil
	})
	cfg := &acp.Config{
		ACP: acp.Settings{
			Providers: []acp.Provider{
				{ID: "fake", Command: "fake-acp", CwdMode: acp.CwdWorkspace, Sandbox: acp.SandboxNone, Enabled: true},
			},
		},
	}

	srv, mainPath, workerPath := newServerWithWorker(t, WithACPConfig(cfg), WithRunner(runner))
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		srv.Shutdown()
		mu.Lock()
		for _, p := range peers {
			_ = p.Close()
		}
		mu.Unlock()
	})

	repo := initRepo(t)
	filePath := filepath.Join(repo, "note.txt")
	if err := os.WriteFile(filePath, []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileURI := "file://" + filePath
	wsID := api.WorkspaceID(repo)

	mainConn := dial(t, mainPath)
	if _, err := register(t, mainConn, "approver", api.RoleObserver, true); err != nil {
		t.Fatalf("register approver: %v", err)
	}
	denyApproval := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				var list api.ApprovalListResult
				if err := mainConn.Call(testCtx(t), "approval.list", api.ApprovalListParams{SessionID: reusedID}, &list); err != nil {
					done <- err
					return
				}
				if len(list.Approvals) > 0 {
					done <- mainConn.Call(testCtx(t), "approval.respond", api.ApprovalRespondParams{
						ApprovalID: list.Approvals[0].ApprovalID,
						Approved:   false,
					}, nil)
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			done <- errors.New("timed out waiting for approval")
		}()
		return done
	}

	// Start instance #1 of reused-sess and bind worker wOld to it.
	if err := mainConn.Call(testCtx(t), "agent.start", api.AgentStartParams{
		ProviderID: "fake", WorkspaceID: wsID, WorktreeRoot: repo,
	}, &api.AgentStartResult{}); err != nil {
		t.Fatalf("start #1: %v", err)
	}
	s1, _ := srv.sessions.Get(reusedID)
	_ = s1.SetStatus(api.StatusRunning, nil)
	mu.Lock()
	tok1 := lastTok
	mu.Unlock()

	wOld := dial(t, workerPath)
	if err := wOld.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: tok1}, &api.MCPResolveResult{}); err != nil {
		t.Fatalf("mcp.resolve #1: %v", err)
	}
	var read1 api.FileReadResult
	if err := wOld.Call(testCtx(t), "file.read", api.FileReadParams{SessionID: reusedID, URI: fileURI}, &read1); err != nil {
		t.Fatalf("file.read #1: %v", err)
	}
	deny1 := denyApproval()
	var mut1 api.FileMutationResult
	if err := wOld.Call(testCtx(t), "file.write", api.FileWriteParams{
		SessionID: reusedID, URI: fileURI, Content: "v2\n", Base: read1.Base,
	}, &mut1); err != nil {
		t.Fatalf("file.write #1: %v", err)
	}
	if err := <-deny1; err != nil {
		t.Fatalf("deny #1: %v", err)
	}

	// Stop instance #1, then start instance #2 with the EXACT SAME SessionID.
	if err := mainConn.Call(testCtx(t), "agent.stop", api.AgentStopParams{SessionID: reusedID}, nil); err != nil {
		t.Fatalf("stop #1: %v", err)
	}
	if err := mainConn.Call(testCtx(t), "agent.start", api.AgentStartParams{
		ProviderID: "fake", WorkspaceID: wsID, WorktreeRoot: repo,
	}, &api.AgentStartResult{}); err != nil {
		t.Fatalf("start #2: %v", err)
	}
	s2, _ := srv.sessions.Get(reusedID)
	_ = s2.SetStatus(api.StatusRunning, nil)
	if s2.InstanceID == s1.InstanceID {
		t.Fatalf("restarted session reused InstanceID %d", s1.InstanceID)
	}
	mu.Lock()
	tok2 := lastTok
	mu.Unlock()

	// Bind a fresh worker wNew to instance #2 and record a change set under #2.
	wNew := dial(t, workerPath)
	if err := wNew.Call(testCtx(t), "mcp.resolve", api.MCPResolveParams{Token: tok2}, &api.MCPResolveResult{}); err != nil {
		t.Fatalf("mcp.resolve #2: %v", err)
	}
	deny2 := denyApproval()
	var mut2 api.FileMutationResult
	if err := wNew.Call(testCtx(t), "file.write", api.FileWriteParams{
		SessionID: reusedID, URI: fileURI, Content: "v3\n", Base: read1.Base,
	}, &mut2); err != nil {
		t.Fatalf("file.write #2: %v", err)
	}
	if err := <-deny2; err != nil {
		t.Fatalf("deny #2: %v", err)
	}

	// wOld MUST remain rejected even though reusedID is live again!
	var rerr *rpc.Error
	err := wOld.Call(testCtx(t), "file.read", api.FileReadParams{SessionID: reusedID, URI: fileURI}, &read1)
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest || !strings.Contains(rerr.Message, "no longer active") {
		t.Fatalf("wOld file.read after SessionID reuse = %v, want InvalidRequest inactive", err)
	}
	err = wOld.Call(testCtx(t), "memory.context", api.MemoryContextParams{WorkspaceID: wsID}, &api.MemoryContextResult{})
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest || !strings.Contains(rerr.Message, "no longer active") {
		t.Fatalf("wOld memory.context after SessionID reuse = %v, want InvalidRequest inactive", err)
	}
	err = wOld.Call(testCtx(t), "file.diff", api.FileDiffParams{ChangeSetID: mut2.ChangeSetID}, &api.FileDiffResult{})
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest {
		t.Fatalf("wOld file.diff on new instance change set = %v, want InvalidRequest", err)
	}

	// wNew can read its own instance #2 diff, but MUST NOT read instance #1's diff.
	var diff2 api.FileDiffResult
	if err := wNew.Call(testCtx(t), "file.diff", api.FileDiffParams{ChangeSetID: mut2.ChangeSetID}, &diff2); err != nil {
		t.Fatalf("wNew file.diff own change set: %v", err)
	}
	err = wNew.Call(testCtx(t), "file.diff", api.FileDiffParams{ChangeSetID: mut1.ChangeSetID}, &api.FileDiffResult{})
	if !errors.As(err, &rerr) || rerr.Code != rpc.CodeInvalidRequest || !strings.Contains(rerr.Message, "unauthorized") {
		t.Fatalf("wNew file.diff on old instance change set = %v, want InvalidRequest unauthorized", err)
	}
}

func TestDaemonPartitionsSandboxedProviderByWorktree(t *testing.T) {
	var (
		mu        sync.Mutex
		nextID    int
		spawnReqs []acp.SpawnRequest
		peers     []*rpc.Conn
	)
	newRunner := func() acp.Runner {
		return acp.RunnerFunc(func(_ context.Context, req acp.SpawnRequest) (*acp.Client, error) {
			mu.Lock()
			spawnReqs = append(spawnReqs, req)
			mu.Unlock()
			clientEnd, agentEnd := net.Pipe()
			peer := rpc.NewConn(agentEnd, rpc.HandlerFunc(func(_ context.Context, r *rpc.Request) (any, error) {
				switch r.Method {
				case "initialize":
					return acp.InitializeResult{ProtocolVersion: acp.ProtocolVersion}, nil
				case acp.MethodNewSession:
					mu.Lock()
					nextID++
					id := fmt.Sprintf("sess-%d", nextID)
					mu.Unlock()
					return acp.NewSessionResult{SessionID: id}, nil
				default:
					return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: r.Method}
				}
			}))
			mu.Lock()
			peers = append(peers, peer)
			mu.Unlock()
			cl := acp.NewClient(clientEnd, req.Handler, req.Provider.ID)
			if _, err := cl.Initialize(context.Background(), req.InitParams); err != nil {
				_ = cl.Close()
				_ = peer.Close()
				return nil, err
			}
			return cl, nil
		})
	}

	mr := acp.NewMultiRunner()
	mr.Register(acp.SandboxNone, newRunner())
	mr.Register(acp.SandboxBwrap, newRunner())

	// Enable ConcurrentTurns so both providers pack sessions onto shared
	// processes per pool key, making worktree-partitioning vs workspace-level
	// reuse directly observable by spawn count.
	cfg := &acp.Config{
		ACP: acp.Settings{
			Providers: []acp.Provider{
				{ID: "local", Command: "local-acp", CwdMode: acp.CwdWorkspace, Sandbox: acp.SandboxNone, Enabled: true, ConcurrentTurns: true},
				{ID: "boxed", Command: "boxed-acp", CwdMode: acp.CwdWorkspace, Sandbox: acp.SandboxBwrap, SandboxWriteMode: acp.SandboxWriteRO, Enabled: true, ConcurrentTurns: true},
			},
		},
	}

	srv, mainPath, _ := newServerWithWorker(t, WithACPConfig(cfg), WithRunner(mr))
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		srv.Shutdown()
		mu.Lock()
		for _, p := range peers {
			_ = p.Close()
		}
		mu.Unlock()
	})

	ws := api.WorkspaceID("/repo/.git")
	wtA := t.TempDir()
	wtB := t.TempDir()

	mainConn := dial(t, mainPath)
	start := func(prov api.ProviderID, wt string) {
		t.Helper()
		if err := mainConn.Call(testCtx(t), "agent.start", api.AgentStartParams{
			ProviderID: prov, WorkspaceID: ws, WorktreeRoot: wt,
		}, &api.AgentStartResult{}); err != nil {
			t.Fatalf("agent.start(%s, %s): %v", prov, wt, err)
		}
	}

	// Sandboxed provider in wtA then wtB spawns TWO separate processes; a second
	// session in wtA reuses wtA's process.
	start("boxed", wtA)
	start("boxed", wtB)
	start("boxed", wtA)

	// Local provider in wtA then wtB reuses ONE workspace-level process.
	start("local", wtA)
	start("local", wtB)

	mu.Lock()
	var boxedSpawns, localSpawns int
	for _, r := range spawnReqs {
		switch r.Provider.ID {
		case "boxed":
			boxedSpawns++
		case "local":
			localSpawns++
		}
	}
	mu.Unlock()

	if boxedSpawns != 2 {
		t.Fatalf("boxed spawns = %d, want 2 (partitioned by worktree)", boxedSpawns)
	}
	if localSpawns != 1 {
		t.Fatalf("local spawns = %d, want 1 (workspace-level reuse)", localSpawns)
	}

	// provider.list and provider.stop aggregate across both worktrees.
	var list api.ProviderListResult
	if err := mainConn.Call(testCtx(t), "provider.list", api.ProviderListParams{WorkspaceID: ws}, &list); err != nil {
		t.Fatalf("provider.list: %v", err)
	}
	for _, info := range list.Providers {
		if info.ProviderID == "boxed" && info.Running != 2 {
			t.Fatalf("provider.list boxed running = %d, want 2", info.Running)
		}
		if info.ProviderID == "local" && info.Running != 1 {
			t.Fatalf("provider.list local running = %d, want 1", info.Running)
		}
	}
	var stopped api.ProviderStopResult
	if err := mainConn.Call(testCtx(t), "provider.stop", api.ProviderStopParams{WorkspaceID: ws, ProviderID: "boxed"}, &stopped); err != nil {
		t.Fatalf("provider.stop boxed: %v", err)
	}
	if stopped.Stopped != 2 {
		t.Fatalf("provider.stop boxed stopped = %d, want 2", stopped.Stopped)
	}
}
