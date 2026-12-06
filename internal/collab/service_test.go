package collab

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/approvals"
	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/editor"
	"github.com/dusto/tend/internal/rpc"
	"github.com/dusto/tend/internal/session"
)

const testDoc = `# Title
intro
## Auth
old auth
## Next
<!-- @tend id=next mode=direct -->
next body
`

// fakeEditor serves ReadBuffer from content and records PatchBuffer calls.
// onRead/onPatch, when set, run (unlocked) at the start of each call; a patch
// whose ctx is cancelled by then fails without being recorded.
type fakeEditor struct {
	mu        sync.Mutex
	content   string
	notOpen   bool
	readErr   error
	patchErr  error
	patches   []api.EditorPatchBufferParams
	via       []api.SessionID
	onRead    func()
	onPatch   func(ctx context.Context)
	readCalls int
}

func (f *fakeEditor) ReadBuffer(_ context.Context, _ api.SessionID, _ api.EditorReadBufferParams) (api.EditorReadBufferResult, error) {
	if f.onRead != nil {
		f.onRead()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	if f.readErr != nil {
		return api.EditorReadBufferResult{}, f.readErr
	}
	if f.notOpen {
		return api.EditorReadBufferResult{}, nil
	}
	return api.EditorReadBufferResult{Content: f.content, Open: true}, nil
}

func (f *fakeEditor) PatchBuffer(ctx context.Context, sid api.SessionID, p api.EditorPatchBufferParams) (api.EditorPatchBufferResult, error) {
	if f.onPatch != nil {
		f.onPatch(ctx)
		if err := ctx.Err(); err != nil {
			return api.EditorPatchBufferResult{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, p)
	f.via = append(f.via, sid)
	if f.patchErr != nil {
		return api.EditorPatchBufferResult{}, f.patchErr
	}
	return api.EditorPatchBufferResult{SectionHash: sha(p.NewText)}, nil
}

func (f *fakeEditor) patchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.patches)
}

// fakeApprover answers with outcome, or — when block is set — signals block
// and waits for its ctx to be cancelled, like a pending approval being evicted.
type fakeApprover struct {
	mu      sync.Mutex
	outcome approvals.Outcome
	calls   int
	detail  json.RawMessage
	block   chan struct{}
}

func (a *fakeApprover) Request(ctx context.Context, _ *session.Session, _ string, detail json.RawMessage) (approvals.Outcome, error) {
	a.mu.Lock()
	a.calls++
	a.detail = detail
	block, outcome := a.block, a.outcome
	a.mu.Unlock()
	if block != nil {
		close(block)
		<-ctx.Done()
		return approvals.Outcome{}, ctx.Err()
	}
	return outcome, nil
}

func (a *fakeApprover) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

type recorder struct {
	mu     sync.Mutex
	events []api.Event
}

func (r *recorder) Publish(ev api.Event) (api.Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return ev, nil
}

func (r *recorder) types() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	for i, e := range r.events {
		out[i] = e.Type
	}
	return out
}

func (r *recorder) has(typ string) bool {
	return slices.Contains(r.types(), typ)
}

type fixture struct {
	svc  *Service
	ed   *fakeEditor
	gate *fakeApprover
	rec  *recorder
	reg  *session.Registry
	root string
	uri  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "adr.md")
	if err := os.WriteFile(path, []byte(testDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := session.NewRegistry()
	reg.Create("s1", "agy", "ws", api.TaskRef{}, root)
	reg.Create("s2", "claude", "ws", api.TaskRef{}, root)
	reg.Create("far", "claude", "ws", api.TaskRef{}, t.TempDir())
	n := 0
	f := &fixture{
		ed:   &fakeEditor{content: testDoc},
		gate: &fakeApprover{outcome: approvals.Outcome{Approved: true}},
		rec:  &recorder{},
		reg:  reg,
		root: root,
		uri:  "file://" + path,
	}
	f.svc = NewService(reg, f.ed, f.gate, f.rec, Options{NewID: func() string { n++; return "id" + strconv.Itoa(n) }})
	return f
}

func (f *fixture) open(t *testing.T, mode string) api.CollabDocState {
	t.Helper()
	st, err := f.svc.Open(context.Background(), api.CollabOpenParams{
		WorkspaceID: "ws", WorktreeRoot: f.root, URI: f.uri, ApplyMode: mode,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st
}

func (f *fixture) anchor(t *testing.T, id string) api.CollabAnchor {
	t.Helper()
	st, err := f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, a := range st.Anchors {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("no anchor %q in %+v", id, st.Anchors)
	return api.CollabAnchor{}
}

func conflictErr() error { return &rpc.Error{Code: api.ErrConflict, Message: "section hash mismatch"} }

func TestOpenParsesDiskAndDefaults(t *testing.T) {
	f := newFixture(t)
	st := f.open(t, "")
	if st.ApplyMode != api.CollabApplyStaged || st.TriggerMode != api.CollabTriggerManual {
		t.Errorf("modes = %s/%s, want staged/manual", st.ApplyMode, st.TriggerMode)
	}
	if scope, ok := st.StreamID.Scope(); !ok || scope != api.ScopeDoc || !strings.HasPrefix(string(st.StreamID), "doc:ws:") {
		t.Errorf("stream = %q", st.StreamID)
	}
	var ids []string
	for _, a := range st.Anchors {
		ids = append(ids, a.ID)
	}
	if strings.Join(ids, ",") != "sec-title,sec-auth,next" {
		t.Errorf("anchors = %v", ids)
	}
	// Re-opening keeps the same stream and refreshes modes.
	st2 := f.open(t, api.CollabApplyDirect)
	if st2.StreamID != st.StreamID || st2.ApplyMode != api.CollabApplyDirect {
		t.Errorf("reopen = %+v", st2)
	}
}

func TestOpenValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tests := []struct {
		name string
		p    api.CollabOpenParams
		want error
	}{
		{"outside worktree", api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: "file:///etc/passwd"}, ErrOutsideWorkspace},
		{"traversal", api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: "file://" + f.root + "/../x.md"}, ErrOutsideWorkspace},
		{"bad uri", api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: "http://x"}, ErrBadURI},
		{"missing root", api.CollabOpenParams{WorkspaceID: "ws", URI: f.uri}, ErrInvalidParams},
		{"bad mode", api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: f.uri, ApplyMode: "yolo"}, ErrInvalidMode},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.svc.Open(ctx, tc.p); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestOpenUsesContentOrAnchors(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	st, err := f.svc.Open(ctx, api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: f.uri, Content: new("# Live\nbuf\n")})
	if err != nil || len(st.Anchors) != 1 || st.Anchors[0].ID != "sec-live" {
		t.Fatalf("content open = %+v, %v", st.Anchors, err)
	}
	st, err = f.svc.Open(ctx, api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: f.uri,
		Anchors: []api.CollabAnchor{{ID: "x", StartLine: 0, EndLine: 1, SectionHash: "h"}}})
	if err != nil || len(st.Anchors) != 1 || st.Anchors[0].ID != "x" {
		t.Fatalf("anchors open = %+v, %v", st.Anchors, err)
	}
}

func TestWriteSectionStaged(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	auth := f.anchor(t, "sec-auth")
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "new auth\n", Summary: "rewrite",
	})
	if err != nil || !res.Staged || res.Applied || res.ProposalID == "" {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if f.ed.patchCount() != 0 {
		t.Error("staged write patched the buffer")
	}
	st, _ := f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
	if len(st.Proposals) != 1 {
		t.Fatalf("proposals = %+v", st.Proposals)
	}
	p := st.Proposals[0]
	if p.Status != api.ProposalStatusPending || p.SessionID != "s1" || p.NewText != "new auth\n" ||
		p.BaseSectionHash != auth.SectionHash || p.Summary != "rewrite" {
		t.Errorf("proposal = %+v", p)
	}
	if !strings.Contains(p.Diff, "-old auth") || !strings.Contains(p.Diff, "+new auth") {
		t.Errorf("diff = %q", p.Diff)
	}
	if a := f.anchor(t, "sec-auth"); a.State != api.CollabStateStaged || a.OwnerSessionID != "s1" {
		t.Errorf("anchor = %+v", a)
	}
	if !f.rec.has(EventProposalCreated) {
		t.Errorf("events = %v", f.rec.types())
	}
	for _, e := range f.rec.events {
		if e.StreamID != st.StreamID || e.Scope != api.ScopeDoc {
			t.Errorf("event %s on %s/%s", e.Type, e.StreamID, e.Scope)
		}
	}
}

func TestWriteSectionDirect(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	before := f.anchor(t, "sec-auth")
	next := f.anchor(t, "next")
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "line 1\nline 2", BaseSectionHash: before.SectionHash,
	})
	if err != nil || !res.Applied || res.Staged || res.SectionHash != sha("line 1\nline 2") {
		t.Fatalf("res = %+v, %v", res, err)
	}
	p := f.ed.patches[0]
	if p.URI != f.uri || p.AnchorID != "sec-auth" || p.BaseSectionHash != before.SectionHash || p.NewText != "line 1\nline 2" {
		t.Errorf("patch = %+v", p)
	}
	a := f.anchor(t, "sec-auth")
	if a.SectionHash != res.SectionHash || a.State != api.CollabStateDone || a.EndLine != a.StartLine+2 {
		t.Errorf("anchor after apply = %+v", a)
	}
	// The following section shifts by the one added line.
	if n := f.anchor(t, "next"); n.StartLine != next.StartLine+1 || n.EndLine != next.EndLine+1 {
		t.Errorf("next = %+v, was %+v", n, next)
	}
	if !f.rec.has(EventSectionApplied) || f.rec.has(EventProposalCreated) {
		t.Errorf("events = %v", f.rec.types())
	}
}

// A direct write whose section changed under the agent falls back to a
// proposal instead of losing the work.
func TestWriteSectionDirectConflictStages(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	f.ed.patchErr = conflictErr()
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "mine",
	})
	if err != nil || res.Applied || !res.Staged || res.ProposalID == "" || res.Reason == "" {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if !f.rec.has(EventProposalCreated) || f.rec.has(EventSectionApplied) {
		t.Errorf("events = %v", f.rec.types())
	}
	if a := f.anchor(t, "sec-auth"); a.State != api.CollabStateStaged {
		t.Errorf("anchor = %+v", a)
	}
}

func TestWriteSectionDirectHeadlessStages(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	f.ed.patchErr = editor.ErrEditorUnavailable
	f.ed.readErr = editor.ErrEditorUnavailable // diff falls back to disk
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "mine",
	})
	if err != nil || !res.Staged {
		t.Fatalf("res = %+v, %v", res, err)
	}
	st, _ := f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
	if !strings.Contains(st.Proposals[0].Diff, "-old auth") {
		t.Errorf("disk-fallback diff = %q", st.Proposals[0].Diff)
	}
}

func TestWriteSectionDirectOtherErrorRestoresLease(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	f.ed.patchErr = errors.New("boom")
	if _, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x",
	}); err == nil {
		t.Fatal("want error")
	}
	if a := f.anchor(t, "sec-auth"); a.State != "" || a.OwnerSessionID != "" {
		t.Errorf("lease not restored: %+v", a)
	}
}

// A section's own mode= overrides the document's apply mode.
func TestWriteSectionAnchorModeOverride(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyStaged)
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "next", NewText: "direct!",
	})
	if err != nil || !res.Applied {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

func TestWriteSectionRefusedWhileLeased(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	ctx := context.Background()
	if _, err := f.svc.SetStatus(ctx, api.CollabSetStatusParams{
		SessionID: "s2", URI: f.uri, SectionID: "sec-auth", State: api.CollabStateWorking,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.WriteSection(ctx, api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x",
	})
	if err != nil || res.Applied || res.Staged || !strings.Contains(res.Reason, "s2") {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if f.ed.patchCount() != 0 {
		t.Error("leased section was patched")
	}
	if a := f.anchor(t, "sec-auth"); a.OwnerSessionID != "s2" || a.State != api.CollabStateWorking {
		t.Errorf("lease disturbed: %+v", a)
	}
	// The lease holder itself may write.
	if res, err := f.svc.WriteSection(ctx, api.CollabWriteSectionParams{
		SessionID: "s2", URI: f.uri, SectionID: "sec-auth", NewText: "x",
	}); err != nil || !res.Applied {
		t.Fatalf("holder write = %+v, %v", res, err)
	}
}

func TestWriteSectionGated(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyGated)
	ctx := context.Background()
	res, err := f.svc.WriteSection(ctx, api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "ok"})
	if err != nil || !res.Applied || f.gate.calls != 1 {
		t.Fatalf("approved = %+v, %v (calls %d)", res, err, f.gate.calls)
	}
	var detail api.ApprovalDetail
	if err := json.Unmarshal(f.gate.detail, &detail); err != nil || detail.Kind != api.ApprovalFileEdit ||
		len(detail.FileEdit.Targets) != 1 || !strings.Contains(detail.FileEdit.Targets[0].Diff, "+ok") {
		t.Errorf("approval detail = %s", f.gate.detail)
	}

	f.gate.outcome = approvals.Outcome{Approved: false, Reason: "nope"}
	res, err = f.svc.WriteSection(ctx, api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-title", NewText: "x"})
	if err != nil || res.Applied || res.Staged || !strings.Contains(res.Reason, "nope") {
		t.Fatalf("denied = %+v, %v", res, err)
	}
	if f.ed.patchCount() != 1 {
		t.Errorf("denied write patched (patches %d)", f.ed.patchCount())
	}
	if a := f.anchor(t, "sec-title"); a.State != "" {
		t.Errorf("denied write left state %+v", a)
	}
}

func TestWriteSectionValidation(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	ctx := context.Background()
	tests := []struct {
		name string
		p    api.CollabWriteSectionParams
		want error
	}{
		{"unknown section", api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "nope"}, ErrUnknownSection},
		{"missing section", api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri}, ErrInvalidParams},
		{"unknown session", api.CollabWriteSectionParams{SessionID: "zz", URI: f.uri, SectionID: "sec-auth"}, ErrNoSession},
		{"session outside its worktree", api.CollabWriteSectionParams{SessionID: "far", URI: f.uri, SectionID: "sec-auth"}, ErrOutsideWorkspace},
		{"not open", api.CollabWriteSectionParams{SessionID: "s1", URI: "file://" + f.root + "/other.md", SectionID: "x"}, ErrNotOpen},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.svc.WriteSection(ctx, tc.p); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func stageOne(t *testing.T, f *fixture) string {
	t.Helper()
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "proposed",
	})
	if err != nil || !res.Staged {
		t.Fatalf("stage = %+v, %v", res, err)
	}
	return res.ProposalID
}

func TestResolveProposalAccept(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	id := stageOne(t, f)
	ctx := context.Background()
	res, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionAccept})
	if err != nil || !res.Applied || res.SectionHash != sha("proposed") {
		t.Fatalf("accept = %+v, %v", res, err)
	}
	// Without a caller session, the proposing session's editor applies it.
	if f.ed.via[0] != "s1" || f.ed.patches[0].AnchorID != "sec-auth" || f.ed.patches[0].NewText != "proposed" {
		t.Errorf("patch via %v = %+v", f.ed.via, f.ed.patches)
	}
	st, _ := f.svc.Status(ctx, api.CollabStatusParams{URI: f.uri})
	if st.Proposals[0].Status != api.ProposalStatusAccepted {
		t.Errorf("proposal = %+v", st.Proposals[0])
	}
	if a := f.anchor(t, "sec-auth"); a.SectionHash != sha("proposed") || a.State != api.CollabStateDone {
		t.Errorf("anchor = %+v", a)
	}
	if !f.rec.has(EventProposalResolved) || !f.rec.has(EventSectionApplied) {
		t.Errorf("events = %v", f.rec.types())
	}
	if _, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionReject}); !errors.Is(err, ErrProposalResolved) {
		t.Errorf("re-resolve err = %v", err)
	}
}

func TestResolveProposalAcceptViaCallerSession(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	id := stageOne(t, f)
	if _, err := f.svc.ResolveProposal(context.Background(), api.CollabResolveProposalParams{
		SessionID: "s2", URI: f.uri, ProposalID: id, Action: api.ProposalActionAccept,
	}); err != nil {
		t.Fatal(err)
	}
	if f.ed.via[0] != "s2" {
		t.Errorf("patched via %v, want s2", f.ed.via)
	}
}

func TestResolveProposalAcceptConflictStaysPending(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	id := stageOne(t, f)
	f.ed.patchErr = conflictErr()
	res, err := f.svc.ResolveProposal(context.Background(), api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionAccept})
	if err != nil || res.Applied || !strings.Contains(res.Reason, "conflict") {
		t.Fatalf("res = %+v, %v", res, err)
	}
	st, _ := f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
	if st.Proposals[0].Status != api.ProposalStatusPending {
		t.Errorf("proposal = %+v", st.Proposals[0])
	}
	if f.rec.has(EventProposalResolved) {
		t.Error("conflicting accept emitted a resolution")
	}
}

func TestResolveProposalReject(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	id := stageOne(t, f)
	ctx := context.Background()
	res, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionReject, Feedback: "too terse"})
	if err != nil || res.Applied {
		t.Fatalf("res = %+v, %v", res, err)
	}
	st, _ := f.svc.Status(ctx, api.CollabStatusParams{URI: f.uri})
	if p := st.Proposals[0]; p.Status != api.ProposalStatusRejected || p.Feedback != "too terse" {
		t.Errorf("proposal = %+v", p)
	}
	if a := f.anchor(t, "sec-auth"); a.State != "" || !strings.Contains(a.StatusMessage, "too terse") {
		t.Errorf("anchor = %+v", a)
	}
	if f.ed.patchCount() != 0 || !f.rec.has(EventProposalResolved) {
		t.Errorf("patches %d events %v", f.ed.patchCount(), f.rec.types())
	}
}

func TestResolveProposalValidation(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	ctx := context.Background()
	if _, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: "x", Action: "maybe"}); !errors.Is(err, ErrInvalidAction) {
		t.Errorf("bad action err = %v", err)
	}
	if _, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: "x", Action: api.ProposalActionAccept}); !errors.Is(err, ErrUnknownProposal) {
		t.Errorf("unknown proposal err = %v", err)
	}
}

func TestSetStatusLeases(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	ctx := context.Background()
	set := func(sid api.SessionID, state string) error {
		_, err := f.svc.SetStatus(ctx, api.CollabSetStatusParams{SessionID: sid, URI: f.uri, SectionID: "sec-auth", State: state, Message: "m"})
		return err
	}
	if err := set("s1", api.CollabStateWorking); err != nil {
		t.Fatal(err)
	}
	if err := set("s2", api.CollabStateWorking); !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("competing lease err = %v", err)
	}
	if err := set("s1", api.CollabStateDone); err != nil {
		t.Fatal(err)
	}
	if err := set("s2", api.CollabStateWorking); err != nil {
		t.Errorf("lease after release: %v", err)
	}
	if err := set("s2", "sleeping"); !errors.Is(err, ErrInvalidState) {
		t.Errorf("bad state err = %v", err)
	}
	if !f.rec.has(EventAgentStatus) {
		t.Errorf("events = %v", f.rec.types())
	}
}

func TestSyncAnchorsKeepsLeaseState(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	ctx := context.Background()
	if _, err := f.svc.SetStatus(ctx, api.CollabSetStatusParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", State: api.CollabStateWorking}); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.SyncAnchors(ctx, api.CollabSyncAnchorsParams{URI: f.uri, Anchors: []api.CollabAnchor{
		{ID: "sec-auth", StartLine: 10, EndLine: 12, SectionHash: "h1", OwnerSessionID: "spoof", State: api.CollabStateDone},
		{ID: "fresh", StartLine: 12, EndLine: 13, SectionHash: "h2", State: api.CollabStateWorking},
	}})
	if err != nil || len(res.Anchors) != 2 {
		t.Fatalf("sync = %+v, %v", res, err)
	}
	a, b := res.Anchors[0], res.Anchors[1]
	if a.StartLine != 10 || a.SectionHash != "h1" || a.OwnerSessionID != "s1" || a.State != api.CollabStateWorking {
		t.Errorf("synced auth = %+v", a)
	}
	if b.State != "" || b.OwnerSessionID != "" {
		t.Errorf("new anchor carried client lease state: %+v", b)
	}
}

func TestPostCommentAndSetMode(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	ctx := context.Background()
	c, err := f.svc.PostComment(ctx, api.CollabPostCommentParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", Body: "needs threat model", Severity: "warning"})
	if err != nil || c.CommentID == "" || c.Body != "needs threat model" {
		t.Fatalf("comment = %+v, %v", c, err)
	}
	if _, err := f.svc.PostComment(ctx, api.CollabPostCommentParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", Body: " "}); !errors.Is(err, ErrInvalidParams) {
		t.Errorf("empty body err = %v", err)
	}
	if !f.rec.has(EventCommentAdded) {
		t.Errorf("events = %v", f.rec.types())
	}
	st, err := f.svc.SetMode(ctx, api.CollabSetModeParams{URI: f.uri, ApplyMode: api.CollabApplyGated})
	if err != nil || st.ApplyMode != api.CollabApplyGated || len(st.Comments) != 1 {
		t.Fatalf("set mode = %+v, %v", st, err)
	}
	if _, err := f.svc.SetMode(ctx, api.CollabSetModeParams{URI: f.uri, ApplyMode: "x"}); !errors.Is(err, ErrInvalidMode) {
		t.Errorf("bad mode err = %v", err)
	}
	if res, _ := f.svc.Close(ctx, api.CollabCloseParams{URI: f.uri}); !res.Closed {
		t.Error("close reported not open")
	}
	if _, err := f.svc.Status(ctx, api.CollabStatusParams{URI: f.uri}); !errors.Is(err, ErrNotOpen) {
		t.Errorf("status after close err = %v", err)
	}
}

// Concurrent writers to one direct section: the lease admits one at a time and
// nothing races (run under -race).
func TestConcurrentWrites(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	var wg sync.WaitGroup
	for _, sid := range []api.SessionID{"s1", "s2", "s1", "s2"} {
		wg.Go(func() {
			_, _ = f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{SessionID: sid, URI: f.uri, SectionID: "sec-auth", NewText: string(sid)})
			_, _ = f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
		})
	}
	wg.Wait()
}

func TestRegister(t *testing.T) {
	f := newFixture(t)
	m := dispatch.NewMux(api.PluginToDaemon)
	if err := Register(m, f.svc); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{MethodOpen, MethodClose, MethodStatus, MethodSetMode, MethodSyncAnchors,
		MethodWriteSection, MethodResolveProposal, MethodPostComment, MethodSetStatus} {
		if !m.Registered(name) {
			t.Errorf("%s not registered", name)
		}
	}
}

func TestToRPCError(t *testing.T) {
	var re *rpc.Error
	if err := toRPCError(ErrNotOpen); !errors.As(err, &re) || re.Code != rpc.CodeInvalidParams {
		t.Errorf("ErrNotOpen -> %v", err)
	}
	if err := toRPCError(conflictErr()); !errors.As(err, &re) || re.Code != api.ErrConflict {
		t.Errorf("conflict -> %v", err)
	}
	if err := toRPCError(errors.New("x")); !errors.As(err, &re) || re.Code != rpc.CodeInternalError {
		t.Errorf("other -> %v", err)
	}
}
