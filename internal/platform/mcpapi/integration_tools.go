package mcpapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/security"
)

type integrationsListInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
}

type integrationsTestInput struct {
	SiteID            string `json:"site_id" jsonschema:"site identifier"`
	IntegrationID     string `json:"integration_id" jsonschema:"integration identifier"`
	ConfirmationToken string `json:"confirm_token,omitempty" jsonschema:"token from the validation result; required for a real outbound probe"`
}

type integrationDeliveriesListInput struct {
	SiteID        string `json:"site_id" jsonschema:"site identifier"`
	Status        string `json:"status,omitempty" jsonschema:"optional status: pending, running, delivered or failed"`
	EventType     string `json:"event_type,omitempty" jsonschema:"optional event type filter"`
	IntegrationID string `json:"integration_id,omitempty" jsonschema:"optional integration id filter"`
	From          string `json:"from,omitempty" jsonschema:"inclusive RFC 3339 lower bound for created_at"`
	To            string `json:"to,omitempty" jsonschema:"inclusive RFC 3339 upper bound for created_at"`
	Limit         int    `json:"limit,omitempty" jsonschema:"page size (default 20, max 100)"`
	Offset        int    `json:"offset,omitempty" jsonschema:"pagination offset"`
}

type integrationDeliveryRetryInput struct {
	SiteID       string `json:"site_id" jsonschema:"site identifier"`
	DeliveryID   string `json:"delivery_id" jsonschema:"delivery identifier"`
	ConfirmToken string `json:"confirm_token,omitempty" jsonschema:"token from the dry-run impact call"`
}

func (s *Service) authorizeIntegrationSite(ctx context.Context, principal security.Principal, siteID string) (struct {
	ID                 string
	ActiveDeploymentID string
}, error) {
	var out struct {
		ID                 string
		ActiveDeploymentID string
	}
	if strings.TrimSpace(siteID) == "" {
		return out, newError("validation_failed", "site_id is required")
	}
	site, err := s.deps.Sites.GetOwned(ctx, principal, siteID, requestIDFromContext(ctx))
	if err != nil {
		return out, err
	}
	out.ID, out.ActiveDeploymentID = site.ID, site.ActiveDeploymentID
	return out, nil
}

// registerIntegrationTools adds the four management tools of stage 012. They
// read only metadata and never return a secret value or event payload.
func (s *Service) registerIntegrationTools(server *mcp.Server, principal security.Principal) {
	if s.deps.Integrations == nil {
		return
	}
	addTool(s, server, principal, security.ScopeIntegrationsRead, &mcp.Tool{
		Name:        "integrations_list",
		Description: "List active integrations with their event subscriptions and non-secret configuration. Secret fields are shown only as secret:<name> references. Returns no delivery payload.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in integrationsListInput) (map[string]any, error) {
		site, err := s.authorizeIntegrationSite(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		items, err := s.deps.Integrations.ListIntegrations(ctx, site.ID, site.ActiveDeploymentID)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": site.ID, "deployment_id": site.ActiveDeploymentID, "items": items,
		}, nil
	})

	addTool(s, server, principal, security.ScopeIntegrationsWrite, &mcp.Tool{
		Name:        "integrations_test",
		Description: "Validate one active integration, its secret reference and egress policy without sending. The response includes a short-lived confirmation token; repeat with confirm_token to send one synthetic probe with no site data and no delivery row.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, in integrationsTestInput) (map[string]any, error) {
		site, err := s.authorizeIntegrationSite(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		declaration, err := s.deps.Integrations.Definition(ctx, site.ID, site.ActiveDeploymentID)
		if errors.Is(err, integrations.ErrNotActive) {
			return nil, newError("not_found", "no integrations are active for this site")
		}
		if err != nil {
			return nil, err
		}
		entry, ok := declaration.Find(strings.TrimSpace(in.IntegrationID))
		if !ok {
			return nil, newError("not_found", "integration is not declared")
		}
		if strings.TrimSpace(in.ConfirmationToken) == "" {
			result, testErr := s.deps.Integrations.TestIntegration(ctx, site.ID, site.ActiveDeploymentID, entry.ID, false)
			if testErr != nil {
				return nil, testErr
			}
			response := map[string]any{"site_id": site.ID, "result": result, "confirmation_required": false}
			if result.OK {
				token, expires, err := s.deps.Integrations.IssueProbeConfirmation(principal.ID, site.ID, entry)
				if err != nil {
					return nil, err
				}
				response["confirmation_required"] = true
				response["confirmation_token"] = token
				response["expires_at"] = expires.UTC().Format(time.RFC3339)
				response["hint"] = "validation passed; repeat with confirm_token to send one synthetic probe"
			}
			return response, nil
		}
		if err := s.deps.Integrations.VerifyProbeConfirmation(in.ConfirmationToken, principal.ID, site.ID, entry); err != nil {
			return nil, integrationRetryError(err)
		}
		result, err := s.deps.Integrations.TestIntegration(ctx, site.ID, site.ActiveDeploymentID, entry.ID, true)
		if err != nil {
			return nil, err
		}
		if result.Attempted {
			s.deps.Integrations.RecordAudit(ctx, "integration.test", site.ID, principal.ID, requestIDFromContext(ctx),
				entry.ID, result.OK)
		}
		return map[string]any{"site_id": site.ID, "result": result, "confirmation_required": false}, nil
	})

	addTool(s, server, principal, security.ScopeIntegrationsRead, &mcp.Tool{
		Name:        "integration_deliveries_list",
		Description: "List the delivery journal of a site: event id, type, integration, status, attempts, next attempt and safe error. Never returns payload, secrets or lease tokens.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in integrationDeliveriesListInput) (map[string]any, error) {
		site, err := s.authorizeIntegrationSite(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		filter := integrations.DeliveryFilter{
			Status: in.Status, EventType: in.EventType, IntegrationID: in.IntegrationID,
			Limit: in.Limit, Offset: in.Offset,
		}
		if filter.Status != "" {
			switch filter.Status {
			case "pending", "running", "delivered", "failed":
			default:
				return nil, newError("validation_failed", "status must be pending, running, delivered or failed")
			}
		}
		if in.From != "" {
			value, parseErr := time.Parse(time.RFC3339Nano, in.From)
			if parseErr != nil {
				return nil, newError("validation_failed", "from must be an RFC 3339 timestamp")
			}
			filter.From = value
		}
		if in.To != "" {
			value, parseErr := time.Parse(time.RFC3339Nano, in.To)
			if parseErr != nil {
				return nil, newError("validation_failed", "to must be an RFC 3339 timestamp")
			}
			filter.To = value
		}
		page, err := s.deps.Integrations.ListDeliveries(ctx, site.ID, filter)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": site.ID, "items": page.Items,
			"pagination": map[string]any{"limit": page.Limit, "offset": page.Offset, "has_more": page.HasMore},
		}, nil
	})

	addTool(s, server, principal, security.ScopeIntegrationsWrite, &mcp.Tool{
		Name:        "integration_delivery_retry",
		Description: "Requeue one failed delivery after explicit confirmation. Keeps event_id and payload, refreshes the target from the active integration configuration and starts a new attempt series. Successful or pending deliveries cannot be retried.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: false, OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, in integrationDeliveryRetryInput) (map[string]any, error) {
		site, err := s.authorizeIntegrationSite(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.ConfirmToken) == "" {
			preview, err := s.deps.Integrations.PrepareRetry(ctx, site.ID, in.DeliveryID, principal.ID)
			if err != nil {
				return nil, integrationRetryError(err)
			}
			return map[string]any{
				"site_id": site.ID, "delivery": preview.Delivery, "confirmation_required": true,
				"impact": map[string]any{
					"event_id": preview.Delivery.EventID, "integration_id": preview.Delivery.IntegrationID,
					"attempts": preview.Delivery.TotalAttempts, "last_error": preview.Delivery.LastError,
					"target": preview.Target,
				},
				"confirmation_token": preview.Token, "expires_at": preview.ExpiresAt.Format(time.RFC3339),
				"hint": "review the destination, then repeat the call with confirm_token",
			}, nil
		}
		updated, err := s.deps.Integrations.RetryDelivery(ctx, site.ID, in.DeliveryID, principal.ID, in.ConfirmToken)
		if err != nil {
			return nil, integrationRetryError(err)
		}
		s.deps.Integrations.RecordAudit(ctx, "integration.delivery.retry", site.ID, principal.ID, requestIDFromContext(ctx), updated.ID, true)
		return map[string]any{"site_id": site.ID, "delivery": updated, "confirmation_required": false}, nil
	})
}

func integrationRetryError(err error) error {
	switch {
	case errors.Is(err, integrations.ErrDeliveryNotFound):
		return newError("not_found", "delivery is not found")
	case errors.Is(err, integrations.ErrDeliveryNotRetryable):
		return newError("invalid_state", "only failed deliveries can be retried")
	case errors.Is(err, integrations.ErrConfigurationChanged):
		return newError("invalid_state", "the integration is no longer configured for this event")
	case errors.Is(err, integrations.ErrConfirmationInvalid):
		return newError("confirmation_invalid", "confirmation is invalid or the delivery target changed; preview the operation again")
	default:
		return err
	}
}
