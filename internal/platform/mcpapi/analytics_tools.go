package mcpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/security"
)

type analyticsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Days   int    `json:"days,omitempty" jsonschema:"reporting window in days (1-90, default 7)"`
}

type analyticsSettingsInput struct {
	SiteID  string `json:"site_id" jsonschema:"site identifier"`
	Enabled *bool  `json:"enabled" jsonschema:"collection switch"`
}

func (s *Service) registerAnalyticsTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "get_analytics",
		Description: "Read bounded first-party analytics for a site: pageviews, top paths, referrer domains, accepted submissions and conversion ratio. UTC days, no personal data.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in analyticsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		report, err := s.deps.Analytics.Report(ctx, in.SiteID, in.Days)
		if err != nil {
			return nil, newError("unavailable", "analytics store is unavailable")
		}
		return map[string]any{"analytics": report}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "set_analytics",
		Description: "Enable or disable first-party analytics collection for a site. Disabling stops collection immediately; existing aggregates are retained.",
	}, func(ctx context.Context, in analyticsSettingsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		if in.Enabled == nil {
			return nil, newError("validation_failed", "enabled is required")
		}
		if err := s.deps.Analytics.SetEnabled(ctx, in.SiteID, *in.Enabled); err != nil {
			return nil, newError("unavailable", "analytics store is unavailable")
		}
		return map[string]any{"site_id": in.SiteID, "enabled": *in.Enabled}, nil
	})
}
