package mcpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/security"
)

type commerceGetConfigInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
}

type ordersListInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Status string `json:"status,omitempty" jsonschema:"optional order status filter"`
	From   string `json:"from,omitempty" jsonschema:"inclusive RFC 3339 lower bound for created_at"`
	To     string `json:"to,omitempty" jsonschema:"inclusive RFC 3339 upper bound for created_at"`
	Limit  int    `json:"limit,omitempty" jsonschema:"page size (default 20, max 100)"`
	Offset int    `json:"offset,omitempty" jsonschema:"pagination offset"`
}

type ordersGetInput struct {
	SiteID  string `json:"site_id" jsonschema:"site identifier"`
	OrderID string `json:"order_id" jsonschema:"order identifier"`
}

type ordersUpdateStatusInput struct {
	SiteID          string `json:"site_id" jsonschema:"site identifier"`
	OrderID         string `json:"order_id" jsonschema:"order identifier"`
	Status          string `json:"status" jsonschema:"new status: processing, completed or cancelled"`
	ExpectedVersion int64  `json:"expected_version,omitempty" jsonschema:"read version; a mismatch is rejected"`
	ConfirmToken    string `json:"confirm_token,omitempty" jsonschema:"token from the dry-run impact call"`
}

// orderStatusPayload is separate from the record-deletion confirmation so a
// token issued for ids can never authorize an order transition.
type orderStatusPayload struct {
	Version     string `json:"v"`
	PrincipalID string `json:"p"`
	SiteID      string `json:"s"`
	OrderID     string `json:"o"`
	From        string `json:"f"`
	To          string `json:"t"`
	OrderVer    int64  `json:"r"`
	ExpiresUnix int64  `json:"e"`
}

func (s *Service) commerceConfirmationMAC(payload string) []byte {
	mac := hmac.New(sha256.New, s.deps.SigningKey)
	mac.Write([]byte("mcp-commerce-status|" + payload))
	return mac.Sum(nil)
}

func (s *Service) issueCommerceConfirmation(principalID, siteID string, order commerce.Order, target string) (string, time.Time) {
	expires := s.deps.Now().UTC().Add(s.deps.Config.MCPConfirmTTL)
	payload := orderStatusPayload{
		Version: "v1", PrincipalID: principalID, SiteID: siteID, OrderID: order.ID,
		From: order.Status, To: target, OrderVer: order.Version, ExpiresUnix: expires.Unix(),
	}
	encoded, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(encoded)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.commerceConfirmationMAC(body)), expires
}

func (s *Service) verifyCommerceConfirmation(token, principalID, siteID string, order commerce.Order, target string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return newError("confirmation_invalid", "confirmation token is malformed")
	}
	actual, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(s.commerceConfirmationMAC(parts[0]), actual) {
		return newError("confirmation_invalid", "confirmation token signature is invalid")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return newError("confirmation_invalid", "confirmation token is malformed")
	}
	var payload orderStatusPayload
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return newError("confirmation_invalid", "confirmation token is malformed")
	}
	if payload.Version != "v1" || s.deps.Now().UTC().Unix() > payload.ExpiresUnix {
		return newError("confirmation_invalid", "confirmation token has expired; run the dry-run again")
	}
	switch {
	case payload.PrincipalID != principalID:
		return newError("confirmation_invalid", "confirmation token belongs to another principal")
	case payload.SiteID != siteID:
		return newError("confirmation_invalid", "confirmation token belongs to another site")
	case payload.OrderID != order.ID:
		return newError("confirmation_invalid", "confirmation token belongs to another order")
	case payload.From != order.Status:
		return newError("confirmation_invalid", "the order status changed; run the dry-run again")
	case payload.OrderVer != order.Version:
		return newError("confirmation_invalid", "the order changed; run the dry-run again")
	case payload.To != target:
		return newError("confirmation_invalid", "confirmation token was issued for another target status")
	}
	return nil
}

func (s *Service) authorizeCommerceSite(ctx context.Context, principal security.Principal, siteID string) error {
	if strings.TrimSpace(siteID) == "" {
		return newError("validation_failed", "site_id is required")
	}
	_, err := s.deps.Sites.GetOwned(ctx, principal, siteID, requestIDFromContext(ctx))
	return err
}

// registerCommerceTools adds the four agent-facing Commerce tools. Reading
// orders and seeing customer data are deliberately different permissions.
func (s *Service) registerCommerceTools(server *mcp.Server, principal security.Principal) {
	if s.deps.Commerce == nil {
		return
	}
	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "commerce_get_config",
		Description: "Read the active Commerce declaration: currency, catalog mappings, quote quantities and checkout fields. Does not read orders or customer data.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in commerceGetConfigInput) (map[string]any, error) {
		site, err := s.authorizeSite(ctx, principal, in.SiteID)
		if err != nil {
			return nil, err
		}
		definition, err := s.deps.Commerce.Definition(ctx, in.SiteID, site.ActiveDeploymentID)
		if errors.Is(err, commerce.ErrNotActive) {
			return map[string]any{"site_id": in.SiteID, "enabled": false, "deployment_id": "", "config": nil}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"site_id": in.SiteID, "enabled": true, "deployment_id": site.ActiveDeploymentID, "config": definition}, nil
	})

	addTool(s, server, principal, security.ScopeCommerceOrdersRead, &mcp.Tool{
		Name:        "orders_list",
		Description: "List order summaries newest first. Never returns customer data; use orders_get with commerce:pii:read to read it.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in ordersListInput) (map[string]any, error) {
		if err := s.authorizeCommerceSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		filter := commerce.OrderFilter{Status: commerce.NormalizeStatus(in.Status), Limit: in.Limit, Offset: in.Offset}
		if in.From != "" {
			value, err := time.Parse(time.RFC3339Nano, in.From)
			if err != nil {
				return nil, newError("validation_failed", "from must be an RFC 3339 timestamp")
			}
			filter.From = value
		}
		if in.To != "" {
			value, err := time.Parse(time.RFC3339Nano, in.To)
			if err != nil {
				return nil, newError("validation_failed", "to must be an RFC 3339 timestamp")
			}
			filter.To = value
		}
		page, err := s.deps.Commerce.ListOrders(ctx, in.SiteID, filter)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "items": page.Items,
			"pagination": map[string]any{"limit": page.Limit, "offset": page.Offset, "has_more": page.HasMore},
		}, nil
	})

	addTool(s, server, principal, security.ScopeCommerceOrdersRead, &mcp.Tool{
		Name:        "orders_get",
		Description: "Read one order with immutable items and totals. Customer data is included only when the credential also has commerce:pii:read; otherwise the response marks it as restricted.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in ordersGetInput) (map[string]any, error) {
		if err := s.authorizeCommerceSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		includePII := principal.Can(security.ScopeCommercePIIRead)
		order, err := s.deps.Commerce.GetOrder(ctx, in.SiteID, in.OrderID, includePII)
		if err != nil {
			return nil, err
		}
		if includePII && order.CustomerData != nil {
			s.deps.Commerce.RecordAudit(ctx, "commerce.pii.read", in.SiteID, principal.ID, requestIDFromContext(ctx), order.ID)
		}
		return map[string]any{"site_id": in.SiteID, "order": order}, nil
	})

	addTool(s, server, principal, security.ScopeCommerceOrdersWrite, &mcp.Tool{
		Name:        "orders_update_status",
		Description: "Change an order status. Without confirm_token this is a dry-run returning a short-lived token bound to the principal, site, order, old/new status and order version. Repeating the same status is idempotent.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in ordersUpdateStatusInput) (map[string]any, error) {
		if err := s.authorizeCommerceSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		target := commerce.NormalizeStatus(in.Status)
		if !commerce.ValidStatus(target) {
			return nil, newError("validation_failed", "unknown order status")
		}
		order, err := s.deps.Commerce.GetOrder(ctx, in.SiteID, in.OrderID, false)
		if err != nil {
			return nil, err
		}
		if order.Status == target {
			return map[string]any{"site_id": in.SiteID, "order": order, "changed": false}, nil
		}
		if in.ExpectedVersion > 0 && in.ExpectedVersion != order.Version {
			return nil, newError("stale_order_version", "the order changed; read it again")
		}
		if !commerce.ValidTransition(order.Status, target) {
			return nil, newError("invalid_transition", "the requested order status transition is not allowed")
		}
		if strings.TrimSpace(in.ConfirmToken) == "" {
			token, expires := s.issueCommerceConfirmation(principal.ID, in.SiteID, order, target)
			return map[string]any{
				"site_id": in.SiteID, "order_id": order.ID, "confirmation_required": true,
				"impact": map[string]any{
					"from_status": order.Status, "to_status": target, "version": order.Version,
				},
				"confirmation_token": token, "expires_at": expires.UTC().Format(time.RFC3339),
				"hint": "review the impact, then repeat the call with confirm_token",
			}, nil
		}
		if err := s.verifyCommerceConfirmation(in.ConfirmToken, principal.ID, in.SiteID, order, target); err != nil {
			return nil, err
		}
		updated, _, err := s.deps.Commerce.UpdateOrderStatus(ctx, in.SiteID, in.OrderID, target, order.Version)
		if err != nil {
			return nil, err
		}
		// A status mutation never becomes a customer-data read path.
		updated.CustomerData = nil
		updated.CustomerDataRestricted = true
		s.deps.Commerce.RecordAudit(ctx, "commerce.order.status", in.SiteID, principal.ID, requestIDFromContext(ctx), updated.ID+" "+updated.Status)
		return map[string]any{"site_id": in.SiteID, "order": updated, "confirmation_required": false}, nil
	})
}
