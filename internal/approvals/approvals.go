// Package approvals implements the approval gate and pending-approval state. A
// mutating tool calls Request before it executes; the gate marks the owning
// session waiting_approval, raises an approval_requested event, and blocks the
// turn until the approval is resolved. Resolve (driven by a prompt-capable
// client) unblocks the turn with the decision, raises approval_resolved, and
// returns the session to running. The decision context carried in an approval
// payload is supplied by the caller, so the gate is agnostic to the operation
// kind (file edit, pane run, code action).
//
// Approval events are published on the repo-wide workspace stream (ScopeWorkspace),
// not the owning session's stream: any client — the editor, or a future TUI/GUI
// approval console — receives every pending approval live by subscribing to one
// channel, without following each session. The live event is a lightweight signal
// (session/approval id, kind); approval.list is the durable, self-contained
// snapshot a client syncs from on connect and reconnect.
package approvals

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/session"
)

// ErrUnknownApproval is returned by Resolve when no pending approval has the id
// (it was never created, already resolved, or its turn was cancelled).
var ErrUnknownApproval = errors.New("approvals: unknown or already-resolved approval")

// Decision resolves a pending approval. Responder is the answering client's id,
// carried on approval_resolved so every surface can show who decided.
//
// Choice is the answer kind (api.Choice*), already validated against the
// approval's offered choices; "" lets the caller pick its default.
type Decision struct {
	Approved  bool
	Reason    string
	Responder api.ClientID
	Choice    string
}

// Outcome is what Request returns once an approval is resolved: the decision the
// turn should act on.
type Outcome struct {
	Approved bool
	Reason   string
	Choice   string
}

// Emitter publishes events. *events.Store satisfies it.
type Emitter interface {
	Publish(api.Event) (api.Event, error)
}

// Pending is a snapshot of an approval still awaiting a decision. Approvals have
// no deadline: they persist until answered or their turn is cancelled (see the
// no-TTL ADR), so Created is the only timestamp.
//
// Label and Root are the owning session's user-assigned label and worktree
// root, for the daemon-built display.
type Pending struct {
	ID        api.ApprovalID
	SessionID api.SessionID
	Kind      string
	Detail    json.RawMessage
	Created   time.Time
	Label     string
	Root      string
}

type pending struct {
	id      api.ApprovalID
	sess    *session.Session
	kind    string
	detail  json.RawMessage
	created time.Time
	resolve chan Outcome
}

// Gate owns the set of pending approvals and the block/resolve handshake. It is
// safe for concurrent use.
type Gate struct {
	emit  Emitter
	newID func() api.ApprovalID
	now   func() time.Time

	mu      sync.Mutex
	pending map[api.ApprovalID]*pending
}

// Options configures a Gate. The zero value is valid: crypto/rand ids and
// time.Now.
type Options struct {
	// NewID returns a fresh approval id; nil uses a random hex generator.
	NewID func() api.ApprovalID
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// NewGate returns a Gate that raises events through emit (which may be nil to
// skip emission).
func NewGate(emit Emitter, opts Options) *Gate {
	newID := opts.NewID
	if newID == nil {
		newID = randomID
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Gate{emit: emit, newID: newID, now: now, pending: make(map[api.ApprovalID]*pending)}
}

// Request gates a mutating action on sess: it marks the session waiting_approval
// with a fresh approval id, raises approval_requested with the supplied decision
// context, and blocks until the approval is resolved or ctx is done. The session
// must be running (a turn is in flight); Request returns the session-state error
// otherwise. On ctx cancellation the pending approval is evicted (and its
// eviction signalled to clients) and ctx.Err is returned; the caller owns the
// session's status in that case.
func (g *Gate) Request(ctx context.Context, sess *session.Session, kind string, detail json.RawMessage) (Outcome, error) {
	id := g.newID()
	p := &pending{
		id:      id,
		sess:    sess,
		kind:    kind,
		detail:  detail,
		created: g.now(),
		resolve: make(chan Outcome, 1),
	}
	// Register and enter waiting_approval under g.mu so a concurrent Resolve on
	// the same session sees this approval when deciding whether the session may
	// return to running. A session already waiting on another approval (parallel
	// tool calls) stays waiting, with its pending marker on the newest.
	g.mu.Lock()
	if err := sess.SetStatus(api.StatusWaitingApproval, &session.Pending{Kind: api.PendingApproval, ID: string(id)}); err != nil {
		g.mu.Unlock()
		return Outcome{}, err
	}
	g.pending[id] = p
	g.mu.Unlock()

	g.emit2(api.WorkspaceStream(sess.WorkspaceID), "approval_requested", api.ApprovalRequested{
		SessionID:  sess.ID,
		ApprovalID: id,
		Kind:       kind,
	})

	select {
	case <-ctx.Done():
		// If we still own the pending, the turn was cancelled before a decision;
		// otherwise a resolve raced in and we take its outcome.
		if g.claim(id) != nil {
			// The turn died before the approval was answered (provider crash,
			// agent.cancel, or session end — all reach here as ctx cancellation).
			// The pending is now unanswerable, so signal its eviction to clients:
			// a subscribed UI clears the stale approval live instead of waiting for
			// the next approval.list sync. Approved=false with the cause in Reason;
			// this is not a user denial. The session's status is owned by whoever
			// cancelled the turn, so we do not touch it here.
			g.emit2(api.WorkspaceStream(sess.WorkspaceID), "approval_resolved", api.ApprovalResolved{
				SessionID:  sess.ID,
				ApprovalID: id,
				Approved:   false,
				Reason:     "cancelled: turn ended before the approval was answered",
			})
			return Outcome{}, ctx.Err()
		}
		return <-p.resolve, nil
	case out := <-p.resolve:
		return out, nil
	}
}

// Resolve settles the pending approval id with d: it returns the session to
// running, raises approval_resolved, and unblocks the waiting Request. It returns
// ErrUnknownApproval if no such pending approval exists.
//
// If the session has already left waiting_approval (for example it was ended or
// cancelled through another path), the approval is stale: Resolve does not apply
// the decision. It unblocks the waiting Request with a denial so the gated tool
// cannot proceed, and returns an error. Because Resolve claimed the id, the
// Request ctx-cancel path can no longer emit the eviction, so Resolve emits it
// here: the stale approval is now unanswerable, so it signals the same
// eviction-shaped approval_resolved(Approved=false) to clear subscribed clients
// live. The session's terminal status is left as it is.
func (g *Gate) Resolve(id api.ApprovalID, d Decision) error {
	p, err := g.claimAndSettle(id)
	if p == nil {
		return ErrUnknownApproval
	}
	if err != nil {
		g.emit2(api.WorkspaceStream(p.sess.WorkspaceID), "approval_resolved", api.ApprovalResolved{
			SessionID:  p.sess.ID,
			ApprovalID: id,
			Approved:   false,
			Reason:     "cancelled: session no longer awaiting approval",
		})
		p.resolve <- Outcome{Approved: false, Reason: "session no longer awaiting approval"}
		return fmt.Errorf("approvals: resolve %s: %w", id, err)
	}

	out := Outcome{Approved: d.Approved, Reason: d.Reason, Choice: d.Choice}
	g.emit2(api.WorkspaceStream(p.sess.WorkspaceID), "approval_resolved", api.ApprovalResolved{
		SessionID:  p.sess.ID,
		ApprovalID: id,
		Approved:   d.Approved,
		Reason:     d.Reason,
		Responder:  d.Responder,
		Choice:     d.Choice,
	})
	p.resolve <- out
	return nil
}

// List returns a snapshot of the approvals still awaiting a decision, in
// unspecified order.
func (g *Gate) List() []Pending {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Pending, 0, len(g.pending))
	for _, p := range g.pending {
		out = append(out, p.snapshot())
	}
	return out
}

// Get returns a snapshot of one pending approval.
func (g *Gate) Get(id api.ApprovalID) (Pending, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pending[id]
	if !ok {
		return Pending{}, false
	}
	return p.snapshot(), true
}

// claim removes and returns the pending approval id, or nil if it is gone. It is
// the single authority for ownership: only the caller that claims an id may
// resolve or cancel it, so a decision and a cancellation cannot both fire.
func (g *Gate) claim(id api.ApprovalID) *pending {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.pending[id]
	if p != nil {
		delete(g.pending, id)
	}
	return p
}

// claimAndSettle claims id and moves its session to the status that follows the
// resolution, atomically with respect to Request. It returns nil when id is not
// pending. A resolved approval (approved or denied) returns the turn to running —
// unless another approval of the same session is still pending, in which case the
// session stays waiting_approval with its pending marker on that one. A non-nil
// error means the session had already left waiting_approval (stale approval).
func (g *Gate) claimAndSettle(id api.ApprovalID) (*pending, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.pending[id]
	if p == nil {
		return nil, nil
	}
	delete(g.pending, id)
	for _, other := range g.pending {
		if other.sess != p.sess {
			continue
		}
		if st := p.sess.Status(); st != api.StatusWaitingApproval {
			return p, fmt.Errorf("session %s: not awaiting approval (status %s)", p.sess.ID, st)
		}
		return p, p.sess.SetStatus(api.StatusWaitingApproval, &session.Pending{Kind: api.PendingApproval, ID: string(other.id)})
	}
	return p, p.sess.SetStatus(api.StatusRunning, nil)
}

// emit2 publishes an approval event on stream, tagging it with the event scope
// the stream id belongs to (workspace, for the approval channel).
func (g *Gate) emit2(stream api.StreamID, typ string, payload any) {
	if g.emit == nil {
		return
	}
	scope, _ := stream.Scope()
	raw, _ := json.Marshal(payload)
	_, _ = g.emit.Publish(api.Event{
		StreamID: stream,
		Scope:    scope,
		Type:     typ,
		Payload:  raw,
	})
}

func (p *pending) snapshot() Pending {
	return Pending{
		ID:        p.id,
		SessionID: p.sess.ID,
		Kind:      p.kind,
		Detail:    append(json.RawMessage(nil), p.detail...),
		Created:   p.created,
		Label:     p.sess.Label(),
		Root:      p.sess.WorktreeRoot,
	}
}

// randomID returns a fresh approval id: a random hex string.
func randomID() api.ApprovalID {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return api.ApprovalID(hex.EncodeToString(b[:]))
}
