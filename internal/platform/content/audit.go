package content

import (
	"context"

	"mcp-hosting/internal/platform/model"
)

// actorKey carries the authenticated principal and request id into domain
// operations so that audit records match the transport-level request. The
// values are set by the HTTP and MCP adapters; domain code never trusts them
// for authorization.
type actorKey struct{}

// Actor is the audit identity of the current operation.
type Actor struct {
	PrincipalID string
	RequestID   string
}

// WithActor attaches the audit identity to a context.
func WithActor(ctx context.Context, principalID, requestID string) context.Context {
	if principalID == "" {
		return ctx
	}
	return context.WithValue(ctx, actorKey{}, Actor{PrincipalID: principalID, RequestID: requestID})
}

func actorFrom(ctx context.Context) Actor {
	value, _ := ctx.Value(actorKey{}).(Actor)
	return value
}

// audit records a domain mutation. It never fails the operation: losing an audit
// row must not roll back a committed change, but the error is reported to the
// caller's logger through the configured hook.
func (s *Service) audit(ctx context.Context, action, siteID, result, note string) {
	if s.auditHook == nil {
		return
	}
	actor := actorFrom(ctx)
	event := model.AuditEvent{
		OccurredAt:       s.now().UTC(),
		ActorPrincipalID: actor.PrincipalID,
		SiteID:           siteID,
		Action:           action,
		Result:           result,
		RequestID:        actor.RequestID,
		Note:             note,
	}
	if err := s.auditHook(ctx, event); err != nil {
		s.logger.Warn("audit_write_failed", "action", action, "site_id", siteID, "error", err.Error())
	}
}
