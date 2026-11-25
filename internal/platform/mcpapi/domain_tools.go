package mcpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/security"
)

type domainInput struct {
	SiteID   string `json:"site_id" jsonschema:"site identifier"`
	Hostname string `json:"hostname" jsonschema:"custom hostname, e.g. example.com"`
}

type listDomainsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
}

// registerDomainTools exposes stage 006A domain management. TLS itself is
// provisioned by the platform; tools only manage eligibility and state.
func (s *Service) registerDomainTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "add_domain",
		Description: "Attach a custom domain to a site. Returns the DNS TXT record that must be published before verification. A hostname alone never authorizes routing.",
	}, func(ctx context.Context, in domainInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		record, err := s.deps.Domains.Add(ctx, principal, in.SiteID, in.Hostname)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"domain": domainToolDTO(record),
			"dns": map[string]string{
				"txt_name":  "_mch." + record.Hostname,
				"txt_value": "mch-verify=" + record.Challenge,
			},
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "verify_domain",
		Description: "Re-check the DNS TXT challenge and TLS readiness. Status becomes active only when both are true; otherwise the returned state explains what is missing.",
	}, func(ctx context.Context, in domainInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		record, err := s.deps.Domains.Verify(ctx, principal, in.SiteID, in.Hostname)
		if err != nil {
			return nil, err
		}
		return map[string]any{"domain": domainToolDTO(record)}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_domains",
		Description: "List custom domains with their provisioning status and public URL when active.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listDomainsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		records, err := s.deps.Domains.List(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(records))
		for _, record := range records {
			items = append(items, domainToolDTO(record))
		}
		return map[string]any{"site_id": in.SiteID, "items": items}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "remove_domain",
		Description: "Detach a custom domain: routing and TLS eligibility are revoked immediately.",
	}, func(ctx context.Context, in domainInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		if err := s.deps.Domains.Remove(ctx, principal, in.SiteID, in.Hostname); err != nil {
			return nil, err
		}
		return map[string]any{"removed": in.Hostname}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "set_primary_domain",
		Description: "Choose the canonical verified domain for a site.",
	}, func(ctx context.Context, in domainInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		record, err := s.deps.Domains.SetPrimary(ctx, principal, in.SiteID, in.Hostname)
		if err != nil {
			return nil, err
		}
		return map[string]any{"domain": domainToolDTO(record)}, nil
	})
}

func domainToolDTO(record domain.DomainRecord) map[string]any {
	dto := map[string]any{
		"hostname": record.Hostname, "status": record.Status, "is_primary": record.IsPrimary,
		"last_error": record.LastError, "verified_at": record.VerifiedAt,
	}
	if record.Status == "active" {
		dto["url"] = "https://" + record.Hostname
	}
	return dto
}
