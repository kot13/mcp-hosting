package mcpapi

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/security"
)

type listFormsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
}

type listSubmissionsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Form   string `json:"form" jsonschema:"form name"`
	Limit  int    `json:"limit,omitempty" jsonschema:"page size (default 20, max 100)"`
	Offset int    `json:"offset,omitempty" jsonschema:"pagination offset"`
}

// registerFormTools exposes the read side of stage 005. Forms themselves are
// declared in the bundle, never created through MCP (FR-090).
func (s *Service) registerFormTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_forms",
		Description: "List the declarative forms of the active release with their fields, protection limits and actions. Forms are declared in backend/forms.json.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listFormsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		definition, deploymentID, err := s.deps.Content.Forms(ctx, in.SiteID, s.activeDeploymentID(ctx, principal, in.SiteID))
		if err != nil {
			if strings.Contains(err.Error(), "forms are not active") {
				return map[string]any{"site_id": in.SiteID, "deployment_id": "", "items": []any{}}, nil
			}
			return nil, err
		}
		items := make([]map[string]any, 0, len(definition.Forms))
		for _, form := range definition.Forms {
			items = append(items, map[string]any{
				"name": form.Name, "collection": form.Collection, "fields": form.Fields,
				"protection": form.Protection, "actions": form.Actions,
			})
		}
		return map[string]any{"site_id": in.SiteID, "deployment_id": deploymentID, "items": items}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_submissions",
		Description: "Read submissions of one form with pagination. Only fields declared by the form are returned; public read stays disabled.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listSubmissionsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		definition, _, err := s.deps.Content.Forms(ctx, in.SiteID, s.activeDeploymentID(ctx, principal, in.SiteID))
		if err != nil {
			return nil, newError("not_found", "no forms are active for this site")
		}
		form, ok := definition.Find(in.Form)
		if !ok {
			return nil, newError("not_found", "form is not declared")
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		if in.Offset < 0 {
			in.Offset = 0
		}
		records, total, err := s.deps.Content.ListRecords(ctx, in.SiteID, form.Collection, content.RecordQuery{Limit: limit, Offset: in.Offset, Sort: "created_at", Desc: true})
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(records))
		for _, record := range records {
			values := map[string]any{}
			for field := range form.Fields {
				if value, ok := record.Values[field]; ok {
					values[field] = value
				}
			}
			items = append(items, map[string]any{
				"submission_id": "sub_" + record.ID, "record_id": record.ID,
				"form": form.Name, "values": values, "created_at": record.CreatedAt,
			})
		}
		return map[string]any{
			"site_id": in.SiteID, "form": form.Name, "items": items,
			"pagination": map[string]any{"limit": limit, "offset": in.Offset, "total": total},
		}, nil
	})
}

// activeDeploymentID returns the site's active release id, which the public
// form set follows.
func (s *Service) activeDeploymentID(ctx context.Context, principal security.Principal, siteID string) string {
	site, err := s.deps.Sites.Get(ctx, principal, siteID, "")
	if err != nil {
		return ""
	}
	return site.ActiveDeploymentID
}
