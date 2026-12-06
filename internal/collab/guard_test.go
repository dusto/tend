package collab

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/editor"
)

// turnLookup is a TurnContexts fake serving one context per session.
type turnLookup map[api.SessionID]context.Context

func (t turnLookup) TurnContext(id api.SessionID) (context.Context, bool) {
	ctx, ok := t[id]
	return ctx, ok
}

// snapRecorder is a SnapshotRecorder fake.
type snapRecorder struct {
	mu      sync.Mutex
	id      api.ChangeSetID
	session api.SessionID
	uri     string
	before  string
	after   string
	unified string
	applied bool
}

func (r *snapRecorder) RecordExternalSnapshot(id api.ChangeSetID, sid api.SessionID, uri, before, after, unified string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.id, r.session, r.uri, r.before, r.after, r.unified = id, sid, uri, before, after, unified
}

func (r *snapRecorder) MarkExternalApplied(id api.ChangeSetID, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == r.id {
		r.applied = true
	}
}

// withOptions rebuilds the fixture's service with extra options.
func (f *fixture) withOptions(opts Options) {
	n := 0
	opts.NewID = func() string { n++; return "id" + string(rune('0'+n)) }
	f.svc = NewService(f.reg, f.ed, f.gate, f.rec, opts)
}

// waitClosed waits for ch to close (an approval/patch reached the fake).
func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the call")
	}
}

type writeOutcome struct {
	res api.CollabWriteSectionResult
	err error
}

func (f *fixture) writeAsync(p api.CollabWriteSectionParams) <-chan writeOutcome {
	out := make(chan writeOutcome, 1)
	go func() {
		res, err := f.svc.WriteSection(context.Background(), p)
		out <- writeOutcome{res, err}
	}()
	return out
}

func recvOutcome(t *testing.T, ch <-chan writeOutcome) writeOutcome {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(5 * time.Second):
		t.Fatal("write did not return")
		return writeOutcome{}
	}
}

// --- P1: gated approvals are bound to the agent's turn ---

// agent.cancel/stop cancels the turn context: the pending approval is evicted
// at once, nothing is patched, and the section's lease is restored.
func TestWriteGatedTurnCancelEvictsApproval(t *testing.T) {
	f := newFixture(t)
	turn, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	f.withOptions(Options{TurnContexts: turnLookup{"s1": turn}})
	f.open(t, api.CollabApplyGated)
	f.gate.block = make(chan struct{})

	out := f.writeAsync(api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x"})
	waitClosed(t, f.gate.block)
	if a := f.anchor(t, "sec-auth"); a.State != api.CollabStateWorking {
		t.Errorf("lease while pending = %+v", a)
	}
	cancelTurn()
	o := recvOutcome(t, out)
	if !errors.Is(o.err, context.Canceled) || o.res.Applied {
		t.Fatalf("outcome = %+v, %v", o.res, o.err)
	}
	if f.ed.patchCount() != 0 {
		t.Error("evicted approval patched the buffer")
	}
	if a := f.anchor(t, "sec-auth"); a.State != "" || a.OwnerSessionID != "" {
		t.Errorf("lease not restored: %+v", a)
	}
}

// Closing the document also evicts a pending gated approval.
func TestWriteGatedDocCloseEvictsApproval(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyGated)
	f.gate.block = make(chan struct{})

	out := f.writeAsync(api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x"})
	waitClosed(t, f.gate.block)
	if _, err := f.svc.Close(context.Background(), api.CollabCloseParams{URI: f.uri}); err != nil {
		t.Fatal(err)
	}
	if o := recvOutcome(t, out); !errors.Is(o.err, ErrNotOpen) {
		t.Fatalf("outcome = %+v, %v", o.res, o.err)
	}
	if f.ed.patchCount() != 0 {
		t.Error("closed doc was patched")
	}
}

// --- P2: leases of stopped sessions expire ---

func TestLeaseOfStoppedSessionExpires(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(f *fixture)
	}{
		{"ended", func(f *fixture) {
			s, _ := f.reg.Get("s2")
			if err := s.SetStatus(api.StatusEnded, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"removed", func(f *fixture) { f.reg.Remove("s2") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.open(t, api.CollabApplyDirect)
			ctx := context.Background()
			if _, err := f.svc.SetStatus(ctx, api.CollabSetStatusParams{
				SessionID: "s2", URI: f.uri, SectionID: "sec-auth", State: api.CollabStateWorking,
			}); err != nil {
				t.Fatal(err)
			}
			tc.stop(f)
			if _, err := f.svc.SetStatus(ctx, api.CollabSetStatusParams{
				SessionID: "s1", URI: f.uri, SectionID: "sec-auth", State: api.CollabStateWorking,
			}); err != nil {
				t.Errorf("lease of stopped owner still held: %v", err)
			}
			res, err := f.svc.WriteSection(ctx, api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x"})
			if err != nil || !res.Applied {
				t.Errorf("write = %+v, %v", res, err)
			}
		})
	}
}

// --- P2: in-flight writes are tied to their document instance ---

// The document is closed and reopened while a direct patch is in flight: the
// write aborts and the new instance is untouched.
func TestWriteDirectAbortsWhenDocReopened(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	f.ed.onPatch = func(ctx context.Context) {
		f.ed.onPatch = nil
		if _, err := f.svc.Close(context.Background(), api.CollabCloseParams{URI: f.uri}); err != nil {
			t.Error(err)
		}
		f.open(t, api.CollabApplyDirect)
		<-ctx.Done() // Close cancels the old instance's in-flight patch
	}
	_, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x"})
	if !errors.Is(err, ErrNotOpen) {
		t.Fatalf("err = %v, want ErrNotOpen", err)
	}
	if f.ed.patchCount() != 0 {
		t.Error("buffer patched for a closed document")
	}
	if a := f.anchor(t, "sec-auth"); a.State != "" || a.OwnerSessionID != "" {
		t.Errorf("reopened doc mutated: %+v", a)
	}
}

// Closed and reopened while staging read the section: no proposal lands on the
// new instance.
func TestStageAbortsWhenDocReopened(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	f.ed.onRead = func() {
		f.ed.onRead = nil
		if _, err := f.svc.Close(context.Background(), api.CollabCloseParams{URI: f.uri}); err != nil {
			t.Error(err)
		}
		f.open(t, "")
	}
	_, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x"})
	if !errors.Is(err, ErrNotOpen) {
		t.Fatalf("err = %v, want ErrNotOpen", err)
	}
	st, _ := f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
	if len(st.Proposals) != 0 || f.anchor(t, "sec-auth").State != "" {
		t.Errorf("reopened doc mutated: %+v", st)
	}
}

func TestResolveProposalAbortsWhenDocReopened(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	id := stageOne(t, f)
	f.ed.onPatch = func(ctx context.Context) {
		f.ed.onPatch = nil
		if _, err := f.svc.Close(context.Background(), api.CollabCloseParams{URI: f.uri}); err != nil {
			t.Error(err)
		}
		f.open(t, "")
		<-ctx.Done()
	}
	_, err := f.svc.ResolveProposal(context.Background(), api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionAccept})
	if !errors.Is(err, ErrNotOpen) {
		t.Fatalf("err = %v, want ErrNotOpen", err)
	}
	if f.ed.patchCount() != 0 || f.anchor(t, "sec-auth").State != "" || f.rec.has(EventSectionApplied) {
		t.Errorf("closed doc's accept leaked: patches %d events %v", f.ed.patchCount(), f.rec.types())
	}
}

// --- P2: leases survive staging and acceptance ---

// Another session takes the lease while a staged write reads the section: the
// write is refused and the holder's working state is kept.
func TestStageRechecksLease(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	f.ed.onRead = func() {
		f.ed.onRead = nil
		if _, err := f.svc.SetStatus(context.Background(), api.CollabSetStatusParams{
			SessionID: "s2", URI: f.uri, SectionID: "sec-auth", State: api.CollabStateWorking,
		}); err != nil {
			t.Error(err)
		}
	}
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x"})
	if err != nil || res.Staged || !strings.Contains(res.Reason, "s2") {
		t.Fatalf("res = %+v, %v", res, err)
	}
	st, _ := f.svc.Status(context.Background(), api.CollabStatusParams{URI: f.uri})
	if len(st.Proposals) != 0 {
		t.Errorf("proposals = %+v", st.Proposals)
	}
	if a := f.anchor(t, "sec-auth"); a.OwnerSessionID != "s2" || a.State != api.CollabStateWorking {
		t.Errorf("lease overwritten: %+v", a)
	}
}

// Accepting a proposal while another live session works the section leaves it
// pending; once that session stops, the accept goes through.
func TestResolveProposalRespectsLease(t *testing.T) {
	f := newFixture(t)
	f.open(t, "")
	id := stageOne(t, f)
	ctx := context.Background()
	if _, err := f.svc.SetStatus(ctx, api.CollabSetStatusParams{
		SessionID: "s2", URI: f.uri, SectionID: "sec-auth", State: api.CollabStateWorking,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionAccept})
	if err != nil || res.Applied || res.Reason != "section is currently leased by another session" {
		t.Fatalf("res = %+v, %v", res, err)
	}
	st, _ := f.svc.Status(ctx, api.CollabStatusParams{URI: f.uri})
	if st.Proposals[0].Status != api.ProposalStatusPending || f.ed.patchCount() != 0 {
		t.Errorf("proposal = %+v, patches %d", st.Proposals[0], f.ed.patchCount())
	}
	if a := f.anchor(t, "sec-auth"); a.OwnerSessionID != "s2" || a.State != api.CollabStateWorking {
		t.Errorf("lease clobbered: %+v", a)
	}

	f.reg.Remove("s2")
	if res, err := f.svc.ResolveProposal(ctx, api.CollabResolveProposalParams{URI: f.uri, ProposalID: id, Action: api.ProposalActionAccept}); err != nil || !res.Applied {
		t.Errorf("accept after the holder stopped = %+v, %v", res, err)
	}
}

// --- P2: gated writes verify the live section and register a snapshot ---

func TestWriteGatedVerifiesLiveSection(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(f *fixture)
		base   string
		reason string
	}{
		{"editor unavailable", func(f *fixture) { f.ed.readErr = editor.ErrEditorUnavailable }, "", "open in the bound editor"},
		{"buffer not open", func(f *fixture) { f.ed.notOpen = true }, "", "open in the bound editor"},
		{"section gone", func(f *fixture) { f.ed.content = "# Title\nintro\n" }, "", "no longer in the live buffer"},
		{"stale base", nil, "stale", "conflict"},
		{"section edited", func(f *fixture) { f.ed.content = strings.Replace(testDoc, "old auth", "user edit", 1) }, "", "conflict"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.open(t, api.CollabApplyGated)
			if tc.setup != nil {
				tc.setup(f)
			}
			res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
				SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "x", BaseSectionHash: tc.base,
			})
			if err != nil || res.Applied || res.Staged || !strings.Contains(res.Reason, tc.reason) {
				t.Fatalf("res = %+v, %v", res, err)
			}
			if f.gate.callCount() != 0 || f.ed.patchCount() != 0 {
				t.Errorf("approval raised (%d) or patched (%d) on unverified text", f.gate.callCount(), f.ed.patchCount())
			}
			if a := f.anchor(t, "sec-auth"); a.State != "" {
				t.Errorf("lease not restored: %+v", a)
			}
		})
	}
}

func TestWriteGatedRecordsSnapshot(t *testing.T) {
	f := newFixture(t)
	snaps := &snapRecorder{}
	f.withOptions(Options{Snapshots: snaps})
	f.open(t, api.CollabApplyGated)
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "new auth\nmore",
	})
	if err != nil || !res.Applied {
		t.Fatalf("res = %+v, %v", res, err)
	}
	var detail api.ApprovalDetail
	if err := json.Unmarshal(f.gate.detail, &detail); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(testDoc, "old auth", "new auth\nmore", 1)
	if snaps.id == "" || snaps.id != detail.FileEdit.ChangeSetID || snaps.session != "s1" || snaps.uri != f.uri ||
		snaps.before != testDoc || snaps.after != want || snaps.unified != detail.FileEdit.Targets[0].Diff || !snaps.applied {
		t.Errorf("snapshot = %+v (approval %+v)", snaps, detail.FileEdit)
	}
}

// --- P2: section text is preserved verbatim ---

// A trailing blank line survives a write: the patch carries the text verbatim,
// the fallback hash is the literal split, and the geometry counts the line.
func TestWriteSectionPreservesTrailingBlankLines(t *testing.T) {
	f := newFixture(t)
	f.open(t, api.CollabApplyDirect)
	before := f.anchor(t, "sec-auth")
	res, err := f.svc.WriteSection(context.Background(), api.CollabWriteSectionParams{
		SessionID: "s1", URI: f.uri, SectionID: "sec-auth", NewText: "a\n\n",
	})
	if err != nil || !res.Applied {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if got := f.ed.patches[0].NewText; got != "a\n\n" {
		t.Errorf("patched text = %q", got)
	}
	a := f.anchor(t, "sec-auth")
	if a.EndLine-a.StartLine != 3 || a.StartLine != before.StartLine || a.SectionHash != SectionHash([]string{"a", "", ""}) {
		t.Errorf("anchor = %+v", a)
	}

	// The no-hash-reported fallback hashes the same literal split.
	w := write{doc: nil, newText: "a\n\n"}
	if got := SectionHash(strings.Split(w.newText, "\n")); got != sha("a\n\n") {
		t.Errorf("fallback hash = %s", got)
	}
}

// --- P2: explicitly empty Content / Anchors ---

func TestOpenHonorsExplicitlyEmptyLiveState(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	st, err := f.svc.Open(ctx, api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: f.uri, Content: new("")})
	if err != nil || len(st.Anchors) != 0 {
		t.Fatalf("empty content open = %+v, %v", st.Anchors, err)
	}
	f = newFixture(t)
	st, err = f.svc.Open(ctx, api.CollabOpenParams{WorkspaceID: "ws", WorktreeRoot: f.root, URI: f.uri, Anchors: []api.CollabAnchor{}})
	if err != nil || len(st.Anchors) != 0 {
		t.Fatalf("empty anchors open = %+v, %v", st.Anchors, err)
	}
	// Omitted both: disk.
	if st := f.open(t, ""); len(st.Anchors) != 3 {
		t.Errorf("omitted open = %+v", st.Anchors)
	}

	// The wire form keeps the distinction both ways.
	var p api.CollabOpenParams
	if err := json.Unmarshal([]byte(`{"uri":"u","content":"","anchors":[]}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Content == nil || *p.Content != "" || p.Anchors == nil {
		t.Errorf("decoded = %+v", p)
	}
	raw, _ := json.Marshal(api.CollabOpenParams{Content: new(""), Anchors: []api.CollabAnchor{}})
	if !strings.Contains(string(raw), `"content":""`) || !strings.Contains(string(raw), `"anchors":[]`) {
		t.Errorf("encoded = %s", raw)
	}
	raw, _ = json.Marshal(api.CollabOpenParams{})
	if strings.Contains(string(raw), "content") || strings.Contains(string(raw), "anchors") {
		t.Errorf("omitted encoded = %s", raw)
	}
}
