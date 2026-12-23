package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/integrations"
)

func (s *Server) writeIntegrationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, integrations.ErrIntegrationNotFound), errors.Is(err, integrations.ErrDeliveryNotFound), errors.Is(err, integrations.ErrNotActive):
		s.writeError(w, r, errNotFound("resource not found"))
	case errors.Is(err, integrations.ErrDeliveryNotRetryable):
		s.writeError(w, r, newAPIError(http.StatusConflict, CodeInvalidState, "only a failed delivery can be retried"))
	case errors.Is(err, integrations.ErrConfigurationChanged):
		s.writeError(w, r, newAPIError(http.StatusConflict, CodeInvalidState, "the integration is no longer configured for this event"))
	case errors.Is(err, integrations.ErrConfirmationInvalid):
		s.writeError(w, r, newAPIError(http.StatusConflict, "confirmation_invalid", "confirmation is invalid or the delivery target changed; preview the operation again"))
	case errors.Is(err, integrations.ErrInvalidDeclaration):
		s.writeError(w, r, errValidation("integrations", "integration declaration is invalid"))
	default:
		s.writeError(w, r, err)
	}
}

func (s *Server) handleListIntegrations(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	active := s.deps.Deployments.ActiveDeploymentID(r.Context(), siteID)
	if _, err := s.deps.Integrations.Definition(r.Context(), siteID, active); errors.Is(err, integrations.ErrNotActive) {
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"site_id": siteID, "enabled": false, "deployment_id": active, "items": []any{},
		})
		return
	} else if err != nil {
		s.writeIntegrationError(w, r, err)
		return
	}
	items, err := s.deps.Integrations.ListIntegrations(r.Context(), siteID, active)
	if err != nil {
		s.writeIntegrationError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "enabled": true, "deployment_id": active, "items": items,
	})
}

func (s *Server) handleTestIntegration(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	var input struct {
		Confirm bool `json:"confirm"`
	}
	if r.ContentLength != 0 {
		if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
			s.writeError(w, r, apiErr)
			return
		}
	}
	active := s.deps.Deployments.ActiveDeploymentID(r.Context(), siteID)
	result, err := s.deps.Integrations.TestIntegration(r.Context(), siteID, active,
		strings.TrimSpace(r.PathValue("integration_id")), input.Confirm)
	if err != nil {
		s.writeIntegrationError(w, r, err)
		return
	}
	if result.Attempted {
		principal := principalFrom(r.Context())
		s.deps.Integrations.RecordAudit(r.Context(), "integration.test", siteID, principal.ID,
			requestIDFrom(r.Context()), result.IntegrationID, result.OK)
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "result": result, "confirmation_required": !input.Confirm && result.OK,
	})
}

func (s *Server) handleListIntegrationDeliveries(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	filter := integrations.DeliveryFilter{Limit: 20}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 100 {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 100"))
			return
		}
		filter.Limit = value
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			s.writeError(w, r, errValidation("offset", "must be a non-negative integer"))
			return
		}
		filter.Offset = value
	}
	filter.Status = strings.TrimSpace(r.URL.Query().Get("status"))
	if filter.Status != "" {
		switch filter.Status {
		case "pending", "running", "delivered", "failed":
		default:
			s.writeError(w, r, errValidation("status", "must be pending, running, delivered or failed"))
			return
		}
	}
	filter.EventType = strings.TrimSpace(r.URL.Query().Get("event_type"))
	filter.IntegrationID = strings.TrimSpace(r.URL.Query().Get("integration_id"))
	for name, target := range map[string]*time.Time{"from": &filter.From, "to": &filter.To} {
		if raw := r.URL.Query().Get(name); raw != "" {
			value, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				s.writeError(w, r, errValidation(name, "must be an RFC 3339 timestamp"))
				return
			}
			*target = value
		}
	}
	page, err := s.deps.Integrations.ListDeliveries(r.Context(), siteID, filter)
	if err != nil {
		s.writeIntegrationError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "items": page.Items,
		"pagination": map[string]any{"limit": page.Limit, "offset": page.Offset, "has_more": page.HasMore},
	})
}

func (s *Server) handleRetryIntegrationDelivery(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	var input struct {
		Confirm      bool   `json:"confirm"`
		ConfirmToken string `json:"confirm_token"`
	}
	if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	deliveryID := strings.TrimSpace(r.PathValue("delivery_id"))
	principal := principalFrom(r.Context())
	if strings.TrimSpace(input.ConfirmToken) == "" {
		preview, err := s.deps.Integrations.PrepareRetry(r.Context(), siteID, deliveryID, principal.ID)
		if err != nil {
			s.writeIntegrationError(w, r, err)
			return
		}
		s.writeJSON(w, r, http.StatusConflict, map[string]any{
			"error":              map[string]any{"code": "confirmation_required", "message": "review the destination and repeat with confirm_token"},
			"impact":             map[string]any{"delivery": preview.Delivery, "target": preview.Target},
			"confirmation_token": preview.Token,
			"expires_at":         preview.ExpiresAt.Format(time.RFC3339),
		})
		return
	}
	updated, err := s.deps.Integrations.RetryDelivery(r.Context(), siteID, deliveryID, principal.ID, input.ConfirmToken)
	if err != nil {
		s.writeIntegrationError(w, r, err)
		return
	}
	s.deps.Integrations.RecordAudit(r.Context(), "integration.delivery.retry", siteID, principal.ID,
		requestIDFrom(r.Context()), deliveryID, true)
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "delivery": updated})
}
