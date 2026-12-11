// Package collab is the daemon's live collaborative-document coordinator. It
// tracks the Markdown documents open for multi-agent editing, each document's
// sections (anchors: heading regions and @tend directive fences, see Parse),
// soft per-section leases, staged proposals, and review comments, and publishes
// every change on the document's doc stream (api.DocStream).
//
// Agents address sections by stable id rather than by line number. A section
// write lands according to the effective apply mode: "staged" stores a pending
// proposal the user accepts or rejects; "direct" splices the live buffer through
// editor.patch_buffer (anchor mode, verified by the section hash) and falls back
// to staging on a conflict so no agent work is lost; "gated" asks the approval
// gate first. Nothing here writes to disk — text reaches the file only when the
// user saves the buffer.
package collab

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/approvals"
	"github.com/dusto/tend/internal/diff"
	"github.com/dusto/tend/internal/editor"
	"github.com/dusto/tend/internal/rpc"
	"github.com/dusto/tend/internal/session"
	"github.com/dusto/tend/internal/worktree"
)

// Collab method names.
const (
	MethodOpen            = "collab.open"
	MethodClose           = "collab.close"
	MethodStatus          = "collab.status"
	MethodSetMode         = "collab.set_mode"
	MethodSyncAnchors     = "collab.sync_anchors"
	MethodWriteSection    = "collab.write_section"
	MethodResolveProposal = "collab.resolve_proposal"
	MethodPostComment     = "collab.post_comment"
	MethodSetStatus       = "collab.set_status"
)

// Collab event types (published on the doc stream).
const (
	EventAgentStatus      = "collab_agent_status"
	EventProposalCreated  = "collab_proposal_created"
	EventProposalResolved = "collab_proposal_resolved"
	EventSectionApplied   = "collab_section_applied"
	EventCommentAdded     = "collab_comment_added"
)

// Errors returned by the collab service.
var (
	ErrNoSession        = errors.New("collab: unknown session")
	ErrBadURI           = worktree.ErrBadURI
	ErrOutsideWorkspace = worktree.ErrOutsideWorkspace
	ErrNotOpen          = errors.New("collab: document is not open for collaboration")
	ErrUnknownSection   = errors.New("collab: unknown section")
	ErrUnknownProposal  = errors.New("collab: unknown proposal")
	ErrProposalResolved = errors.New("collab: proposal is already resolved")
	ErrProposalBusy     = errors.New("collab: proposal is being resolved")
	ErrInvalidMode      = errors.New("collab: invalid mode")
	ErrInvalidState     = errors.New("collab: invalid state")
	ErrInvalidAction    = errors.New("collab: invalid proposal action")
	ErrInvalidParams    = errors.New("collab: invalid params")
	ErrLeaseHeld        = errors.New("collab: section is leased by another session")
)

// editorClient is the slice of editor.Service the coordinator drives.
type editorClient interface {
	ReadBuffer(ctx context.Context, sessionID api.SessionID, p api.EditorReadBufferParams) (api.EditorReadBufferResult, error)
	PatchBuffer(ctx context.Context, sessionID api.SessionID, p api.EditorPatchBufferParams) (api.EditorPatchBufferResult, error)
}

// approver gates a mutating action on a session. *approvals.Gate satisfies it.
type approver interface {
	Request(ctx context.Context, sess *session.Session, kind string, detail json.RawMessage) (approvals.Outcome, error)
}

// Emitter publishes events. *events.Store satisfies it.
type Emitter interface {
	Publish(api.Event) (api.Event, error)
}

// TurnContexts resolves the context of a session's in-flight agent turn (the
// same lookup acp.PermissionRouter uses), so a gated write's pending approval is
// evicted when the turn is cancelled or stopped (G-0004 R2).
type TurnContexts interface {
	TurnContext(id api.SessionID) (context.Context, bool)
}

// SnapshotRecorder registers a gated write's before/after snapshot as a change
// set reviewable through file.diff. *files.Service satisfies it.
type SnapshotRecorder interface {
	RecordExternalSnapshot(id api.ChangeSetID, sessionID api.SessionID, uri, before, after, unified string)
	MarkExternalApplied(id api.ChangeSetID, uri string)
}

// Options configures a Service. The zero value is valid.
type Options struct {
	// NewID returns a fresh proposal/comment id; nil uses random hex.
	NewID func() string
	// ReadFile reads a document from disk when no live content is supplied; nil
	// uses os.ReadFile.
	ReadFile func(path string) ([]byte, error)
	// TurnContexts, when set, binds a gated write's approval to the writing
	// session's in-flight turn, so agent.cancel/stop evicts it.
	TurnContexts TurnContexts
	// Snapshots, when set, records each gated write's snapshot for file.diff.
	Snapshots SnapshotRecorder
}

// Service is the collab coordinator. It is safe for concurrent use; editor and
// approval calls are made without holding its lock.
type Service struct {
	sessions *session.Registry
	editors  editorClient
	gate     approver
	emit     Emitter
	newID    func() string
	readFile func(string) ([]byte, error)
	turns    TurnContexts
	snaps    SnapshotRecorder

	mu   sync.Mutex
	docs map[string]*doc // canonical path -> document
}

// doc is one open collaborative document. Guarded by Service.mu. Each open
// instance is distinct: in-flight writes hold the *doc they started on and
// abandon their result if it was closed (or closed and reopened as a new doc).
type doc struct {
	ctx          context.Context // cancelled by Close, aborting in-flight writes
	cancel       context.CancelFunc
	closed       bool
	uri          string // as opened (what the editor knows the buffer by)
	path         string // canonical, symlink-resolved path (the map key)
	workspaceID  api.WorkspaceID
	worktreeRoot string
	stream       api.StreamID
	applyMode    string
	triggerMode  string
	anchors      []api.CollabAnchor
	proposals    []*api.CollabProposal
	comments     []api.CollabComment
	resolving    map[string]bool // proposal ids with an accept in flight
}

// NewService returns a coordinator. gate may be nil when gated mode is never
// used; emit may be nil to skip event publication.
func NewService(sessions *session.Registry, editors editorClient, gate approver, emit Emitter, opts Options) *Service {
	newID := opts.NewID
	if newID == nil {
		newID = randomID
	}
	readFile := opts.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	return &Service{
		sessions: sessions,
		editors:  editors,
		gate:     gate,
		emit:     emit,
		newID:    newID,
		readFile: readFile,
		turns:    opts.TurnContexts,
		snaps:    opts.Snapshots,
		docs:     make(map[string]*doc),
	}
}

// Open opens (or refreshes) a document for collaboration.
func (s *Service) Open(_ context.Context, p api.CollabOpenParams) (api.CollabDocState, error) {
	if p.WorkspaceID == "" || p.WorktreeRoot == "" {
		return api.CollabDocState{}, fmt.Errorf("%w: workspace_id and worktree_root are required", ErrInvalidParams)
	}
	if p.ApplyMode != "" && !validApplyMode(p.ApplyMode) {
		return api.CollabDocState{}, fmt.Errorf("%w: apply_mode %q", ErrInvalidMode, p.ApplyMode)
	}
	if p.TriggerMode != "" && p.TriggerMode != api.CollabTriggerManual && p.TriggerMode != api.CollabTriggerOnSave {
		return api.CollabDocState{}, fmt.Errorf("%w: trigger_mode %q", ErrInvalidMode, p.TriggerMode)
	}
	path, err := worktree.ResolvePath(p.URI, p.WorktreeRoot)
	if err != nil {
		return api.CollabDocState{}, err
	}
	anchors, err := s.initialAnchors(p, path)
	if err != nil {
		return api.CollabDocState{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.docs[path]
	if !ok {
		dctx, cancel := context.WithCancel(context.Background())
		d = &doc{
			ctx:          dctx,
			cancel:       cancel,
			uri:          p.URI,
			path:         path,
			workspaceID:  p.WorkspaceID,
			worktreeRoot: p.WorktreeRoot,
			stream:       api.DocStream(p.WorkspaceID, docHash(path)),
			applyMode:    api.CollabApplyStaged,
			triggerMode:  api.CollabTriggerManual,
			resolving:    map[string]bool{},
		}
		s.docs[path] = d
	}
	if p.ApplyMode != "" {
		d.applyMode = p.ApplyMode
	}
	if p.TriggerMode != "" {
		d.triggerMode = p.TriggerMode
	}
	d.mergeAnchors(anchors)
	return d.state(), nil
}

// initialAnchors picks Open's section source: supplied anchors, else the
// parsed live content, else the parsed disk file (a missing file is empty).
// Anchors or Content that are present but empty describe an empty live buffer
// and are honored rather than falling back to disk.
func (s *Service) initialAnchors(p api.CollabOpenParams, path string) ([]api.CollabAnchor, error) {
	if p.Anchors != nil {
		return p.Anchors, nil
	}
	if p.Content != nil {
		return Parse(*p.Content), nil
	}
	b, err := s.readFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("collab: read %s: %w", path, err)
	}
	return Parse(string(b)), nil
}

// Close stops collaboration on a document.
func (s *Service) Close(_ context.Context, p api.CollabCloseParams) (api.CollabCloseResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.lookup("", p.URI)
	if errors.Is(err, ErrNotOpen) {
		return api.CollabCloseResult{}, nil
	}
	if err != nil {
		return api.CollabCloseResult{}, err
	}
	delete(s.docs, d.path)
	d.closed = true
	d.cancel()
	return api.CollabCloseResult{Closed: true}, nil
}

// Status returns an open document's snapshot.
func (s *Service) Status(_ context.Context, p api.CollabStatusParams) (api.CollabDocState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.lookup(p.SessionID, p.URI)
	if err != nil {
		return api.CollabDocState{}, err
	}
	return d.state(), nil
}

// SetMode changes a document's default apply mode.
func (s *Service) SetMode(_ context.Context, p api.CollabSetModeParams) (api.CollabDocState, error) {
	if !validApplyMode(p.ApplyMode) {
		return api.CollabDocState{}, fmt.Errorf("%w: apply_mode %q", ErrInvalidMode, p.ApplyMode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.lookup("", p.URI)
	if err != nil {
		return api.CollabDocState{}, err
	}
	d.applyMode = p.ApplyMode
	return d.state(), nil
}

// SyncAnchors replaces a document's section geometry with the editor's view.
func (s *Service) SyncAnchors(_ context.Context, p api.CollabSyncAnchorsParams) (api.CollabSyncAnchorsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.lookup("", p.URI)
	if err != nil {
		return api.CollabSyncAnchorsResult{}, err
	}
	d.mergeAnchors(p.Anchors)
	return api.CollabSyncAnchorsResult{Anchors: cloneAnchors(d.anchors)}, nil
}

// WriteSection lands an agent's section rewrite per the effective apply mode.
func (s *Service) WriteSection(ctx context.Context, p api.CollabWriteSectionParams) (api.CollabWriteSectionResult, error) {
	if p.SectionID == "" {
		return api.CollabWriteSectionResult{}, fmt.Errorf("%w: section_id is required", ErrInvalidParams)
	}
	s.mu.Lock()
	d, err := s.lookup(p.SessionID, p.URI)
	if err != nil {
		s.mu.Unlock()
		return api.CollabWriteSectionResult{}, err
	}
	a := d.anchor(p.SectionID)
	if a == nil {
		s.mu.Unlock()
		return api.CollabWriteSectionResult{}, fmt.Errorf("%w: %q", ErrUnknownSection, p.SectionID)
	}
	if holder, held := s.leasedByOther(a, p.SessionID); held {
		s.mu.Unlock()
		return api.CollabWriteSectionResult{
			Reason: fmt.Sprintf("section %q is being worked on by session %s; not written", p.SectionID, holder),
		}, nil
	}
	mode := d.applyMode
	if a.Mode != "" && validApplyMode(a.Mode) {
		mode = a.Mode
	}
	base := p.BaseSectionHash
	if base == "" {
		base = a.SectionHash
	}
	uri := d.uri
	prev := *a
	if mode != api.CollabApplyStaged {
		// Hold the lease while the patch (or approval) is in flight, so another
		// session's write to this section is refused rather than racing it.
		s.setStateLocked(d, a, p.SessionID, api.CollabStateWorking, "applying")
	}
	s.mu.Unlock()

	// NewText lands verbatim (split on "\n" literally, like the editor), so a
	// read → write round trip preserves trailing blank lines and hashes match.
	w := write{sessionID: p.SessionID, uri: uri, doc: d, sectionID: p.SectionID,
		base: base, newText: p.NewText, summary: p.Summary}
	// Closing the document aborts the in-flight patch or approval.
	ctx, stop := mergeCancel(ctx, d.ctx)
	defer stop()
	switch mode {
	case api.CollabApplyDirect:
		return s.writeDirect(ctx, w, prev)
	case api.CollabApplyGated:
		return s.writeGated(ctx, w, prev)
	default:
		return s.stage(ctx, w, "")
	}
}

// write carries one section write through its mode's path.
type write struct {
	sessionID api.SessionID
	uri       string
	doc       *doc // the open instance the write started on
	sectionID string
	base      string
	newText   string
	summary   string
}

func (s *Service) writeDirect(ctx context.Context, w write, prev api.CollabAnchor) (api.CollabWriteSectionResult, error) {
	if !s.live(w.doc) {
		return api.CollabWriteSectionResult{}, errClosed()
	}
	res, err := s.patch(ctx, w.sessionID, w)
	switch {
	case err == nil:
		return api.CollabWriteSectionResult{Applied: true, SectionHash: s.applied(w, res, "")}, nil
	case !s.live(w.doc):
		return api.CollabWriteSectionResult{}, errClosed()
	case isConflict(err):
		return s.stage(ctx, w, "the section changed while the agent worked; staged as a proposal instead")
	case isEditorUnavailable(err):
		return s.stage(ctx, w, "no editor is bound to apply it directly; staged as a proposal instead")
	default:
		s.restore(w, prev)
		return api.CollabWriteSectionResult{}, err
	}
}

// writeGated asks the approval gate before patching. The approval is raised
// only after the live buffer is read and the section verified to still hash to
// the write's base, so the user never approves a diff computed from stale text.
// It is bound to the RPC, the document's open instance, and the writing
// session's in-flight turn: cancelling any of them evicts the pending approval.
func (s *Service) writeGated(ctx context.Context, w write, prev api.CollabAnchor) (api.CollabWriteSectionResult, error) {
	sess, ok := s.sessions.Get(w.sessionID)
	if !ok {
		s.restore(w, prev)
		return api.CollabWriteSectionResult{}, ErrNoSession
	}
	if s.gate == nil {
		s.restore(w, prev)
		return api.CollabWriteSectionResult{}, fmt.Errorf("%w: gated mode has no approval gate", ErrInvalidMode)
	}
	if s.turns != nil {
		if tctx, ok := s.turns.TurnContext(w.sessionID); ok {
			var stop func()
			ctx, stop = mergeCancel(ctx, tctx)
			defer stop()
		}
	}

	rb, err := s.editors.ReadBuffer(ctx, w.sessionID, api.EditorReadBufferParams{URI: w.uri})
	if err != nil || !rb.Open {
		s.restore(w, prev)
		if err != nil && !isEditorUnavailable(err) {
			return api.CollabWriteSectionResult{}, err
		}
		return api.CollabWriteSectionResult{
			Reason: "not applied: gated writes need the document open in the bound editor",
		}, nil
	}
	lines := SplitLines(rb.Content)
	start, end, found := s.locate(w, lines, rb.Content)
	switch {
	case !found:
		s.restore(w, prev)
		return api.CollabWriteSectionResult{
			Reason: fmt.Sprintf("not applied: section %q is no longer in the live buffer", w.sectionID),
		}, nil
	case SectionHash(lines[start:end]) != w.base:
		s.restore(w, prev)
		return api.CollabWriteSectionResult{
			Reason: "conflict: the section changed since it was read; re-read it (doc_read_section) and retry",
		}, nil
	}

	after := spliceLines(rb.Content, lines, start, end, w.newText)
	unified := diff.Unified(rb.Content, after)
	csid := api.ChangeSetID("collab-" + s.newID())
	if s.snaps != nil {
		s.snaps.RecordExternalSnapshot(csid, w.sessionID, w.uri, rb.Content, after, unified)
	}
	detail, _ := json.Marshal(api.ApprovalDetail{
		Kind: api.ApprovalFileEdit,
		FileEdit: &api.FileEditApproval{
			ChangeSetID: csid,
			Targets:     []api.FileEditTarget{{URI: w.uri, Diff: unified}},
		},
	})
	outcome, err := s.gate.Request(ctx, sess, api.ApprovalFileEdit, detail)
	if err != nil {
		if !s.live(w.doc) {
			return api.CollabWriteSectionResult{}, errClosed()
		}
		s.restore(w, prev)
		return api.CollabWriteSectionResult{}, err
	}
	if !outcome.Approved {
		s.restore(w, prev)
		reason := outcome.Reason
		if reason == "" {
			reason = "denied"
		}
		return api.CollabWriteSectionResult{Reason: "not applied: " + reason}, nil
	}
	res, err := s.writeDirect(ctx, w, prev)
	if err == nil && res.Applied && s.snaps != nil {
		s.snaps.MarkExternalApplied(csid, w.uri)
	}
	return res, err
}

// locate finds w's section in the live lines: the stored range when it still
// hashes to the stored section hash, else the section re-parsed by id.
func (s *Service) locate(w write, lines []string, content string) (start, end int, ok bool) {
	s.mu.Lock()
	var a api.CollabAnchor
	if p := w.doc.anchor(w.sectionID); p != nil {
		a, ok = *p, true
	}
	s.mu.Unlock()
	if ok && a.StartLine >= 0 && a.StartLine <= a.EndLine && a.EndLine <= len(lines) &&
		SectionHash(lines[a.StartLine:a.EndLine]) == a.SectionHash {
		return a.StartLine, a.EndLine, true
	}
	for _, pa := range Parse(content) {
		if pa.ID == w.sectionID {
			return pa.StartLine, pa.EndLine, true
		}
	}
	return 0, 0, false
}

// spliceLines returns content with lines[start:end] replaced by newText (split
// on "\n" literally, as the editor does), keeping the trailing newline.
func spliceLines(content string, lines []string, start, end int, newText string) string {
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:start]...)
	out = append(out, strings.Split(newText, "\n")...)
	out = append(out, lines[end:]...)
	joined := strings.Join(out, "\n")
	if content == "" || strings.HasSuffix(content, "\n") {
		joined += "\n"
	}
	return joined
}

// patch applies w's text to its section through sid's bound editor.
func (s *Service) patch(ctx context.Context, sid api.SessionID, w write) (api.EditorPatchBufferResult, error) {
	return s.editors.PatchBuffer(ctx, sid, api.EditorPatchBufferParams{
		URI:             w.uri,
		AnchorID:        w.sectionID,
		BaseSectionHash: w.base,
		NewText:         w.newText,
	})
}

// applied records a successful patch: the section's new hash and geometry, its
// lease released (done), and collab_section_applied. It returns the new hash.
func (s *Service) applied(w write, res api.EditorPatchBufferResult, proposalID string) string {
	hash := res.SectionHash
	if hash == "" {
		hash = SectionHash(strings.Split(w.newText, "\n"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveLocked(w.doc) {
		return hash // closed meanwhile; the buffer still has the text
	}
	d := w.doc
	if i := d.anchorIndex(w.sectionID); i >= 0 {
		d.resize(i, len(strings.Split(w.newText, "\n")))
		a := &d.anchors[i]
		a.SectionHash = hash
		// A lease another session took meanwhile is theirs; only release ours.
		if _, held := s.leasedByOther(a, w.sessionID); !held {
			s.setStateLocked(d, a, w.sessionID, api.CollabStateDone, "")
		}
	}
	s.publishLocked(d, EventSectionApplied, api.CollabSectionAppliedEvent{
		URI: d.uri, SectionID: w.sectionID, SessionID: w.sessionID, SectionHash: hash, ProposalID: proposalID,
	})
	return hash
}

// stage stores w as a pending proposal (with a diff against the section's
// current text) and emits collab_proposal_created. note, when set, explains a
// fallback from direct mode.
func (s *Service) stage(ctx context.Context, w write, note string) (api.CollabWriteSectionResult, error) {
	old, _ := s.sectionText(ctx, w)
	prop := &api.CollabProposal{
		ProposalID:      s.newID(),
		URI:             w.uri,
		SectionID:       w.sectionID,
		SessionID:       w.sessionID,
		BaseSectionHash: w.base,
		NewText:         w.newText,
		Diff:            diff.Unified(old, w.newText),
		Summary:         w.summary,
		Status:          api.ProposalStatusPending,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveLocked(w.doc) {
		return api.CollabWriteSectionResult{}, errClosed()
	}
	d := w.doc
	a := d.anchor(w.sectionID)
	// Another session may have taken the lease while the section was read;
	// staging must not overwrite its working state.
	if a != nil {
		if holder, held := s.leasedByOther(a, w.sessionID); held {
			return api.CollabWriteSectionResult{
				Reason: fmt.Sprintf("section %q is being worked on by session %s; not staged", w.sectionID, holder),
			}, nil
		}
	}
	d.proposals = append(d.proposals, prop)
	if a != nil {
		s.setStateLocked(d, a, w.sessionID, api.CollabStateStaged, "proposal "+prop.ProposalID)
	}
	s.publishLocked(d, EventProposalCreated, api.CollabProposalEvent{URI: d.uri, Proposal: *prop})
	return api.CollabWriteSectionResult{Staged: true, ProposalID: prop.ProposalID, Reason: note}, nil
}

// restore puts a section's lease/progress back to prev after a write that did
// not land (denied or failed).
func (s *Service) restore(w write, prev api.CollabAnchor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveLocked(w.doc) {
		return
	}
	if a := w.doc.anchor(w.sectionID); a != nil {
		s.setStateLocked(w.doc, a, prev.OwnerSessionID, prev.State, prev.StatusMessage)
	}
}

// sectionText returns the section's current text for a proposal diff, read
// editor-aware (the session's live buffer, else disk). The stored line range is
// trusted when it still hashes to the stored section hash; otherwise the
// content is re-parsed and the section found by id. Best-effort: a diff is a
// review aid, so failure yields "".
func (s *Service) sectionText(ctx context.Context, w write) (string, bool) {
	res, err := s.editors.ReadBuffer(ctx, w.sessionID, api.EditorReadBufferParams{URI: w.uri})
	content := res.Content
	if err != nil {
		b, rerr := s.readFile(w.doc.path)
		if rerr != nil {
			return "", false
		}
		content = string(b)
	}
	lines := SplitLines(content)
	start, end, ok := s.locate(w, lines, content)
	if !ok {
		return "", false
	}
	return strings.Join(lines[start:end], "\n"), true
}

// ResolveProposal accepts or rejects a pending proposal.
func (s *Service) ResolveProposal(ctx context.Context, p api.CollabResolveProposalParams) (api.CollabResolveProposalResult, error) {
	if p.Action != api.ProposalActionAccept && p.Action != api.ProposalActionReject {
		return api.CollabResolveProposalResult{}, fmt.Errorf("%w: %q", ErrInvalidAction, p.Action)
	}
	s.mu.Lock()
	d, err := s.lookup(p.SessionID, p.URI)
	if err != nil {
		s.mu.Unlock()
		return api.CollabResolveProposalResult{}, err
	}
	prop := d.proposal(p.ProposalID)
	switch {
	case prop == nil:
		s.mu.Unlock()
		return api.CollabResolveProposalResult{}, fmt.Errorf("%w: %q", ErrUnknownProposal, p.ProposalID)
	case prop.Status != api.ProposalStatusPending:
		s.mu.Unlock()
		return api.CollabResolveProposalResult{}, fmt.Errorf("%w: %q is %s", ErrProposalResolved, p.ProposalID, prop.Status)
	case d.resolving[p.ProposalID]:
		s.mu.Unlock()
		return api.CollabResolveProposalResult{}, fmt.Errorf("%w: %q", ErrProposalBusy, p.ProposalID)
	}

	if p.Action == api.ProposalActionReject {
		defer s.mu.Unlock()
		prop.Status = api.ProposalStatusRejected
		prop.Feedback = p.Feedback
		if a := d.anchor(prop.SectionID); a != nil && a.State == api.CollabStateStaged && !d.hasPending(prop.SectionID) {
			msg := "proposal rejected"
			if p.Feedback != "" {
				msg += ": " + p.Feedback
			}
			a.State, a.StatusMessage = "", msg
		}
		s.publishLocked(d, EventProposalResolved, api.CollabProposalResolvedEvent{
			URI: d.uri, ProposalID: prop.ProposalID, SectionID: prop.SectionID, SessionID: prop.SessionID,
			Status: prop.Status, Feedback: p.Feedback,
		})
		return api.CollabResolveProposalResult{}, nil
	}

	// Accepting must not clobber a section another live session is working on;
	// the proposal stays pending until that lease is released.
	if a := d.anchor(prop.SectionID); a != nil {
		if _, held := s.leasedByOther(a, prop.SessionID); held {
			s.mu.Unlock()
			return api.CollabResolveProposalResult{
				Reason: "section is currently leased by another session",
			}, nil
		}
	}
	d.resolving[p.ProposalID] = true
	w := write{sessionID: prop.SessionID, uri: d.uri, doc: d, sectionID: prop.SectionID,
		base: prop.BaseSectionHash, newText: prop.NewText}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(d.resolving, p.ProposalID)
		s.mu.Unlock()
	}()

	editorSession := p.SessionID
	if editorSession == "" {
		editorSession = prop.SessionID
	}
	ctx, stop := mergeCancel(ctx, d.ctx)
	defer stop()
	res, err := s.patch(ctx, editorSession, w)
	switch {
	case !s.live(d):
		return api.CollabResolveProposalResult{}, errClosed()
	case isConflict(err):
		return api.CollabResolveProposalResult{
			Reason: "conflict: the section changed since the proposal was made; it stays pending (re-request or reject it)",
		}, nil
	case isEditorUnavailable(err):
		return api.CollabResolveProposalResult{
			Reason: "no editor is bound to apply it; it stays pending",
		}, nil
	case err != nil:
		return api.CollabResolveProposalResult{}, err
	}

	s.mu.Lock()
	if !s.liveLocked(d) {
		s.mu.Unlock()
		return api.CollabResolveProposalResult{}, errClosed()
	}
	prop.Status = api.ProposalStatusAccepted
	s.publishLocked(d, EventProposalResolved, api.CollabProposalResolvedEvent{
		URI: d.uri, ProposalID: prop.ProposalID, SectionID: prop.SectionID, SessionID: prop.SessionID,
		Status: prop.Status, Applied: true,
	})
	s.mu.Unlock()
	hash := s.applied(w, res, prop.ProposalID)
	return api.CollabResolveProposalResult{Applied: true, SectionHash: hash}, nil
}

// PostComment records an agent's review comment on a section.
func (s *Service) PostComment(_ context.Context, p api.CollabPostCommentParams) (api.CollabComment, error) {
	if strings.TrimSpace(p.Body) == "" {
		return api.CollabComment{}, fmt.Errorf("%w: body is required", ErrInvalidParams)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.lookup(p.SessionID, p.URI)
	if err != nil {
		return api.CollabComment{}, err
	}
	if d.anchor(p.SectionID) == nil {
		return api.CollabComment{}, fmt.Errorf("%w: %q", ErrUnknownSection, p.SectionID)
	}
	c := api.CollabComment{
		CommentID: s.newID(),
		URI:       d.uri,
		SectionID: p.SectionID,
		SessionID: p.SessionID,
		Body:      p.Body,
		Severity:  p.Severity,
	}
	d.comments = append(d.comments, c)
	s.publishLocked(d, EventCommentAdded, api.CollabCommentEvent{URI: d.uri, Comment: c})
	return c, nil
}

// SetStatus records an agent's progress on a section, taking or releasing its
// soft lease.
func (s *Service) SetStatus(_ context.Context, p api.CollabSetStatusParams) (api.CollabSetStatusResult, error) {
	if !validState(p.State) {
		return api.CollabSetStatusResult{}, fmt.Errorf("%w: %q", ErrInvalidState, p.State)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.lookup(p.SessionID, p.URI)
	if err != nil {
		return api.CollabSetStatusResult{}, err
	}
	a := d.anchor(p.SectionID)
	if a == nil {
		return api.CollabSetStatusResult{}, fmt.Errorf("%w: %q", ErrUnknownSection, p.SectionID)
	}
	if holder, held := s.leasedByOther(a, p.SessionID); held {
		return api.CollabSetStatusResult{}, fmt.Errorf("%w: section %q is held by session %s", ErrLeaseHeld, p.SectionID, holder)
	}
	s.setStateLocked(d, a, p.SessionID, p.State, p.Message)
	return api.CollabSetStatusResult{Anchor: *a}, nil
}

// setStateLocked updates a section's owner/state/message and emits
// collab_agent_status. Caller holds s.mu.
func (s *Service) setStateLocked(d *doc, a *api.CollabAnchor, owner api.SessionID, state, msg string) {
	a.OwnerSessionID, a.State, a.StatusMessage = owner, state, msg
	s.publishLocked(d, EventAgentStatus, api.CollabAgentStatusEvent{
		URI: d.uri, SectionID: a.ID, SessionID: owner, State: state, Message: msg,
	})
}

// publishLocked publishes a doc-stream event. Best-effort: a nil emitter or a
// publish failure never fails the collab operation. Caller holds s.mu.
func (s *Service) publishLocked(d *doc, typ string, payload any) {
	if s.emit == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = s.emit.Publish(api.Event{StreamID: d.stream, Scope: api.ScopeDoc, Type: typ, Payload: raw})
}

// lookup finds an open document by uri. With a session id, the session must
// exist and the uri must resolve inside its worktree, so an agent cannot reach
// a document outside its own worktree. Without one (an editor/UI call), the uri
// is resolved against each open document's own worktree root, so it matches
// only a document it canonically names. Caller holds s.mu.
func (s *Service) lookup(sid api.SessionID, uri string) (*doc, error) {
	if sid != "" {
		sess, ok := s.sessions.Get(sid)
		if !ok {
			return nil, ErrNoSession
		}
		path, err := worktree.ResolvePath(uri, sess.WorktreeRoot)
		if err != nil {
			return nil, err
		}
		if d, ok := s.docs[path]; ok {
			return d, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrNotOpen, uri)
	}
	if u, err := url.Parse(uri); err != nil || u.Scheme != "file" || u.Path == "" {
		return nil, ErrBadURI
	}
	for _, d := range s.docs {
		if path, err := worktree.ResolvePath(uri, d.worktreeRoot); err == nil && path == d.path {
			return d, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNotOpen, uri)
}

// --- doc helpers (caller holds Service.mu) ---

func (d *doc) state() api.CollabDocState {
	props := make([]api.CollabProposal, len(d.proposals))
	for i, p := range d.proposals {
		props[i] = *p
	}
	return api.CollabDocState{
		URI:         d.uri,
		WorkspaceID: d.workspaceID,
		StreamID:    d.stream,
		ApplyMode:   d.applyMode,
		TriggerMode: d.triggerMode,
		Anchors:     cloneAnchors(d.anchors),
		Proposals:   props,
		Comments:    append([]api.CollabComment{}, d.comments...),
	}
}

func (d *doc) anchorIndex(id string) int {
	for i := range d.anchors {
		if d.anchors[i].ID == id {
			return i
		}
	}
	return -1
}

func (d *doc) anchor(id string) *api.CollabAnchor {
	if i := d.anchorIndex(id); i >= 0 {
		return &d.anchors[i]
	}
	return nil
}

func (d *doc) proposal(id string) *api.CollabProposal {
	for _, p := range d.proposals {
		if p.ProposalID == id {
			return p
		}
	}
	return nil
}

func (d *doc) hasPending(sectionID string) bool {
	for _, p := range d.proposals {
		if p.SectionID == sectionID && p.Status == api.ProposalStatusPending {
			return true
		}
	}
	return false
}

// mergeAnchors replaces the section list with incoming (geometry + directive
// fields), carrying over the daemon-owned lease/progress state of sections
// whose id persists.
func (d *doc) mergeAnchors(incoming []api.CollabAnchor) {
	prev := make(map[string]api.CollabAnchor, len(d.anchors))
	for _, a := range d.anchors {
		prev[a.ID] = a
	}
	next := make([]api.CollabAnchor, 0, len(incoming))
	for _, a := range incoming {
		if old, ok := prev[a.ID]; ok {
			a.OwnerSessionID, a.State, a.StatusMessage = old.OwnerSessionID, old.State, old.StatusMessage
		} else {
			a.OwnerSessionID, a.State, a.StatusMessage = "", "", ""
		}
		next = append(next, a)
	}
	d.anchors = next
}

// resize sets section i to span newLen lines and shifts the sections after it,
// mirroring the editor's splice so the daemon's geometry stays current until
// the next sync.
func (d *doc) resize(i, newLen int) {
	a := &d.anchors[i]
	oldEnd := a.EndLine
	delta := newLen - (a.EndLine - a.StartLine)
	a.EndLine = a.StartLine + newLen
	if delta == 0 {
		return
	}
	for j := range d.anchors {
		if j == i {
			continue
		}
		b := &d.anchors[j]
		if b.StartLine >= oldEnd {
			b.StartLine += delta
			b.EndLine += delta
		}
	}
}

// --- predicates ---

// leasedByOther reports whether a session other than sid holds the section's
// soft lease (an owner in a working or needs_input state). A lease whose owner
// session is gone or has ended counts as expired, so a stopped or crashed agent
// never locks a section for good. Caller holds s.mu.
func (s *Service) leasedByOther(a *api.CollabAnchor, sid api.SessionID) (api.SessionID, bool) {
	if a.OwnerSessionID == "" || a.OwnerSessionID == sid {
		return "", false
	}
	if a.State != api.CollabStateWorking && a.State != api.CollabStateNeedsInput {
		return "", false
	}
	if s.sessions != nil {
		if owner, ok := s.sessions.Get(a.OwnerSessionID); !ok || owner.Status() == api.StatusEnded {
			return "", false
		}
	}
	return a.OwnerSessionID, true
}

// live reports whether d is still the open instance for its path.
func (s *Service) live(d *doc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked(d)
}

// liveLocked is live with s.mu held.
func (s *Service) liveLocked(d *doc) bool {
	return !d.closed && s.docs[d.path] == d
}

// errClosed reports a write abandoned because its document was closed.
func errClosed() error {
	return fmt.Errorf("%w: the document was closed while the write was in flight", ErrNotOpen)
}

// mergeCancel returns a context derived from ctx that is also cancelled when
// other is, and a stop func releasing the link.
func mergeCancel(ctx, other context.Context) (context.Context, func()) {
	merged, cancel := context.WithCancel(ctx)
	unlink := context.AfterFunc(other, cancel)
	return merged, func() {
		unlink()
		cancel()
	}
}

func validApplyMode(m string) bool {
	return m == api.CollabApplyStaged || m == api.CollabApplyDirect || m == api.CollabApplyGated
}

func validState(st string) bool {
	switch st {
	case api.CollabStateQueued, api.CollabStateWorking, api.CollabStateStaged,
		api.CollabStateNeedsInput, api.CollabStateDone, api.CollabStateError:
		return true
	}
	return false
}

// isConflict reports whether err is the editor's ErrConflict (the section's
// hash no longer matches).
func isConflict(err error) bool {
	var re *rpc.Error
	return errors.As(err, &re) && re.Code == api.ErrConflict
}

// isEditorUnavailable reports whether err means no editor can serve the
// session (headless, unknown session, or the editor reported unavailable).
func isEditorUnavailable(err error) bool {
	if errors.Is(err, editor.ErrEditorUnavailable) || errors.Is(err, editor.ErrNoSession) {
		return true
	}
	var re *rpc.Error
	return errors.As(err, &re) && re.Code == api.ErrEditorUnavailable
}

func cloneAnchors(in []api.CollabAnchor) []api.CollabAnchor {
	return append([]api.CollabAnchor{}, in...)
}

// docHash is the stable short id of a document within its workspace stream.
func docHash(path string) string {
	return hashString(path)[:16]
}

func randomID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
