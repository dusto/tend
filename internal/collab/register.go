package collab

import (
	"context"
	"errors"

	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/rpc"
)

// Register installs all collab.* methods on m, backed by s.
func Register(m *dispatch.Mux, s *Service) error {
	return errors.Join(
		handle(m, MethodOpen, s.Open),
		handle(m, MethodClose, s.Close),
		handle(m, MethodStatus, s.Status),
		handle(m, MethodSetMode, s.SetMode),
		handle(m, MethodSyncAnchors, s.SyncAnchors),
		handle(m, MethodWriteSection, s.WriteSection),
		handle(m, MethodResolveProposal, s.ResolveProposal),
		handle(m, MethodPostComment, s.PostComment),
		handle(m, MethodSetStatus, s.SetStatus),
	)
}

// RegisterWorker installs only the agent-facing collab.* methods on a scoped
// worker mux (backing tend mcp's doc_* tools). Editor/human-only control
// methods (collab.open, collab.close, collab.set_mode, collab.sync_anchors, and
// especially collab.resolve_proposal) are deliberately omitted so a sandboxed
// agent can never change a document's apply mode or self-accept staged
// proposals.
func RegisterWorker(m *dispatch.Mux, s *Service) error {
	return errors.Join(
		handle(m, MethodStatus, s.Status),
		handle(m, MethodWriteSection, s.WriteSection),
		handle(m, MethodPostComment, s.PostComment),
		handle(m, MethodSetStatus, s.SetStatus),
	)
}

// handle registers fn, mapping its errors to JSON-RPC errors.
func handle[P, R any](m *dispatch.Mux, method string, fn func(context.Context, P) (R, error)) error {
	return dispatch.Handle(m, method, func(ctx context.Context, p P) (R, error) {
		res, err := fn(ctx, p)
		if err != nil {
			var zero R
			return zero, toRPCError(err)
		}
		return res, nil
	})
}

// toRPCError maps a collab error to the JSON-RPC error sent to the client:
// caller mistakes (bad uri, unknown document/section/proposal, invalid mode or
// state, a held lease, a resolved proposal) are invalid-params; an editor
// conflict passes through as-is; anything else is internal.
func toRPCError(err error) error {
	var re *rpc.Error
	switch {
	case errors.As(err, &re):
		return re
	case errors.Is(err, ErrNoSession), errors.Is(err, ErrBadURI), errors.Is(err, ErrOutsideWorkspace),
		errors.Is(err, ErrNotOpen), errors.Is(err, ErrUnknownSection), errors.Is(err, ErrUnknownProposal),
		errors.Is(err, ErrProposalResolved), errors.Is(err, ErrProposalBusy), errors.Is(err, ErrInvalidMode),
		errors.Is(err, ErrInvalidState), errors.Is(err, ErrInvalidAction), errors.Is(err, ErrInvalidParams),
		errors.Is(err, ErrLeaseHeld):
		return &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
	default:
		return &rpc.Error{Code: rpc.CodeInternalError, Message: err.Error()}
	}
}
