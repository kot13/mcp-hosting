package mcpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/security"
)

type logsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Limit  int    `json:"limit,omitempty" jsonschema:"max events (1-200, default 50)"`
}

func (s *Service) registerOpsTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeAdmin, &mcp.Tool{
		Name:        "get_usage",
		Description: "Installation usage and degraded-state snapshot: sites, storage, open databases, latest backup age/state/external verification and dropped analytics events.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in struct{}) (map[string]any, error) {
		return map[string]any{"usage": s.deps.Ops.Usage(ctx)}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "get_logs",
		Description: "Bounded sanitized operational events (action, result, time, request id) for one site. Never returns bodies, secrets or other tenants' events.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in logsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		entries, err := s.deps.Ops.Logs(ctx, in.SiteID, in.Limit)
		if err != nil {
			return nil, newError("unavailable", "audit store is unavailable")
		}
		return map[string]any{"site_id": in.SiteID, "items": entries}, nil
	})
}
