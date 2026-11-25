package mcpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/seo"
	"mcp-hosting/internal/security"
)

type auditSEOInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
}

func (s *Service) registerSEOTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "audit_seo",
		Description: "Audit the active release's HTML: titles, descriptions, canonicals, language, broken internal links, JavaScript-only shells and sitemap inclusion. Read-only; fixes require a new deployment.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in auditSEOInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		site, err := s.deps.Sites.Get(ctx, principal, in.SiteID, "")
		if err != nil {
			return nil, err
		}
		release, err := s.deps.Deployments.ResolveActive(ctx, site.Slug)
		if err != nil {
			return nil, newError("not_found", "site is not published")
		}
		report, err := seo.AuditEffective(release.PublicDir, release.OverlayDir)
		if err != nil {
			return nil, err
		}
		return map[string]any{"site_id": in.SiteID, "deployment_id": release.DeploymentID, "report": report}, nil
	})
}
