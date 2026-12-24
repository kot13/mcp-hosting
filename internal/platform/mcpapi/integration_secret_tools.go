package mcpapi

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/security"
)

const SecretSetupPortalPath = "/portal/integrations/secret-setup"

type integrationSecretPrepareInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Name   string `json:"name" jsonschema:"name from the secret:<name> reference"`
	Kind   string `json:"kind" jsonschema:"telegram or webhook"`
}

type integrationSecretStatusInput struct {
	SiteID    string `json:"site_id" jsonschema:"site identifier"`
	RequestID string `json:"request_id" jsonschema:"request identifier from integrations_secret_prepare"`
}

func (s *Service) registerIntegrationSecretTools(server *mcp.Server, actor security.Principal) {
	setup := s.deps.SecretSetup
	if setup == nil {
		return
	}
	addTool(s, server, actor, security.ScopeIntegrationSecretsWrite, &mcp.Tool{
		Name:        "integrations_secret_prepare",
		Description: "Start Telegram bot token or webhook signing key setup for an owned site. Give the user the portal URL to enter the secret there. Use integrations_secret_status afterwards. Requires an OAuth grant with integrations:secrets:write.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in integrationSecretPrepareInput) (map[string]any, error) {
		portal, ok := secretSetupPortal(s.deps.Config.OAuthIssuer)
		if !ok {
			return nil, newError("capability_unavailable", "secret setup requires an HTTPS management origin or a loopback development origin")
		}
		request, err := setup.Prepare(ctx, actor, in.SiteID, in.Name, in.Kind)
		if err != nil {
			return nil, integrationSecretSetupError(err)
		}
		portal.RawQuery = url.Values{"request_id": {request.ID}}.Encode()
		return map[string]any{
			"request_id": request.ID, "setup_url": portal.String(),
			"expires_at": request.ExpiresAt.UTC().Format(time.RFC3339),
			"secret_ref": request.Reference(), "status": request.Status(),
		}, nil
	})
	addTool(s, server, actor, security.ScopeIntegrationSecretsWrite, &mcp.Tool{
		Name:        "integrations_secret_status",
		Description: "Check whether the user finished the portal step. Returns the setup status and the secret:<name> reference.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in integrationSecretStatusInput) (map[string]any, error) {
		request, err := setup.Status(ctx, actor, in.SiteID, in.RequestID)
		if err != nil {
			return nil, integrationSecretSetupError(err)
		}
		return map[string]any{"secret_ref": request.Reference(), "status": request.Status()}, nil
	})
}

func secretSetupPortal(issuer string) (url.URL, bool) {
	origin, err := url.Parse(issuer)
	if err != nil || origin.Hostname() == "" || origin.User != nil ||
		(origin.Scheme != "https" && !(origin.Scheme == "http" && security.IsLoopbackHost(origin.Hostname()))) {
		return url.URL{}, false
	}
	return url.URL{Scheme: origin.Scheme, Host: origin.Host, Path: SecretSetupPortalPath}, true
}

func integrationSecretSetupError(err error) error {
	switch {
	case errors.Is(err, integrations.ErrSecretSetupNotFound):
		return newError("not_found", "site or secret setup request is not available")
	case errors.Is(err, integrations.ErrInvalidSecretInput):
		return newError("validation_failed", "site_id and a valid secret name are required; kind must be telegram or webhook")
	case errors.Is(err, integrations.ErrSecretSetupConflict):
		return newError("invalid_state", "the secret name is reserved by the operator or bound to a different integration type")
	case errors.Is(err, integrations.ErrSecretSetupLimit):
		return &apiError{Code: "rate_limit", Message: "too many active secret setup requests; try after they expire", Retryable: true}
	default:
		return err
	}
}
