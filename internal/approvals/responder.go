package approvals

import (
	"context"
	"errors"
	"log/slog"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/rpc"
)

// Approval responder method names.
const (
	MethodList    = "approval.list"
	MethodRespond = "approval.respond"
)

// Responder is the capability a connection must have to resolve a prompt, plus
// its identity for logging and approval_resolved.responder. *client.Client
// satisfies it.
type Responder interface {
	CanRespondToPrompts() bool
	ClientID() api.ClientID
}

// SelfFunc returns the calling connection's responder identity, and whether one
// is registered. It is per-connection, so the responder can capability-gate the
// caller.
type SelfFunc func() (Responder, bool)

// LastLineFunc returns a session's most recent agent message line ("" if none),
// shown as an approval's display context.
type LastLineFunc func(api.SessionID) string

// RegisterResponder installs approval.list and approval.respond on m. Listing is
// open to any client (read-only clients may review prompts); responding is gated
// on the caller being a prompt-capable registered client. lastLine may be nil.
func RegisterResponder(m *dispatch.Mux, gate *Gate, self SelfFunc, lastLine LastLineFunc) error {
	h := &responder{gate: gate, self: self, lastLine: lastLine}
	if err := dispatch.Handle(m, MethodList, h.list); err != nil {
		return err
	}
	return dispatch.Handle(m, MethodRespond, h.respond)
}

type responder struct {
	gate     *Gate
	self     SelfFunc
	lastLine LastLineFunc
}

func (h *responder) list(_ context.Context, p api.ApprovalListParams) (api.ApprovalListResult, error) {
	pending := h.gate.List()
	out := make([]api.ApprovalSummary, 0, len(pending))
	for _, x := range pending {
		if p.SessionID != "" && x.SessionID != p.SessionID {
			continue
		}
		var line string
		if h.lastLine != nil {
			line = h.lastLine(x.SessionID)
		}
		out = append(out, api.ApprovalSummary{
			ApprovalID: x.ID,
			SessionID:  x.SessionID,
			Kind:       x.Kind,
			Display:    BuildDisplay(x, line),
			Detail:     x.Detail,
		})
	}
	return api.ApprovalListResult{Approvals: out}, nil
}

func (h *responder) respond(_ context.Context, p api.ApprovalRespondParams) (api.ApprovalRespondResult, error) {
	res, err := h.resolve(p)
	var client api.ClientID
	if who, ok := h.self(); ok {
		client = who.ClientID()
	}
	// Every respond is logged, success or not, so a decision that "didn't take
	// effect" can be traced from the daemon log alone (G-0015 R3).
	if err != nil {
		slog.Info("approvals: respond", "client", client, "approval", p.ApprovalID, "approved", p.Approved, "choice", p.Choice, "result", "error", "err", err)
	} else {
		slog.Info("approvals: respond", "client", client, "approval", p.ApprovalID, "approved", p.Approved, "choice", p.Choice, "result", "ok")
	}
	return res, err
}

func (h *responder) resolve(p api.ApprovalRespondParams) (api.ApprovalRespondResult, error) {
	who, ok := h.self()
	if !ok || !who.CanRespondToPrompts() {
		return api.ApprovalRespondResult{}, &rpc.Error{Code: api.ErrNotPromptCapable, Message: "approvals: client is not prompt-capable"}
	}
	pend, ok := h.gate.Get(p.ApprovalID)
	if !ok {
		return api.ApprovalRespondResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: ErrUnknownApproval.Error()}
	}
	choice, err := ResolveChoice(p.Approved, p.Choice, Choices(pend.Kind, pend.Detail))
	if err != nil {
		return api.ApprovalRespondResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "approvals: " + err.Error()}
	}
	err = h.gate.Resolve(p.ApprovalID, Decision{Approved: p.Approved, Reason: p.Reason, Responder: who.ClientID(), Choice: choice})
	switch {
	case err == nil:
		return api.ApprovalRespondResult{}, nil
	case errors.Is(err, ErrUnknownApproval):
		return api.ApprovalRespondResult{}, &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
	default:
		return api.ApprovalRespondResult{}, &rpc.Error{Code: rpc.CodeInternalError, Message: err.Error()}
	}
}
