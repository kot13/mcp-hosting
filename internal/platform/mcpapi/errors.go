package mcpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/platform/sitedb"
	"mcp-hosting/internal/security"
)

// apiError is the machine-readable error returned to the agent.
type apiError struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	RequestID string         `json:"request_id,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
	Retryable bool           `json:"retryable"`
}

func (e apiError) Error() string { return e.Code + ": " + e.Message }

func errorResult(err apiError) *mcp.CallToolResult {
	envelope := map[string]any{"error": err}
	encoded, marshalErr := json.Marshal(envelope)
	if marshalErr != nil {
		encoded = []byte(`{"error":{"code":"internal","message":"error could not be encoded","retryable":false}}`)
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
	}
}

func newError(code, message string) *apiError {
	return &apiError{Code: code, Message: message}
}

// toAPIError maps domain errors to the stable MCP error contract (ADR-0023 §4).
func toAPIError(err error, requestID string) apiError {
	var existing *apiError
	if errors.As(err, &existing) {
		copied := *existing
		copied.RequestID = requestID
		return copied
	}
	base := apiError{RequestID: requestID}

	var validation *sitedb.ErrValidation
	if errors.As(err, &validation) {
		base.Code = "validation_failed"
		base.Message = validation.Message
		base.Details = map[string]any{"issue": validation.Code}
		if validation.Field != "" {
			base.Details["field"] = validation.Field
		}
		return base
	}

	switch {
	case errors.Is(err, security.ErrForbidden):
		base.Code = "forbidden"
		base.Message = "the credential does not have the required scope"
	case errors.Is(err, security.ErrUnauthenticated):
		base.Code = "unauthorized"
		base.Message = "authentication is required"
	case errors.Is(err, site.ErrNotFound), errors.Is(err, deploy.ErrNotFound),
		errors.Is(err, content.ErrNotFound), errors.Is(err, media.ErrNotFound),
		errors.Is(err, model.ErrNotFound):
		base.Code = "not_found"
		base.Message = "resource not found"
	case errors.Is(err, commerce.ErrNotActive), errors.Is(err, commerce.ErrProductNotFound),
		errors.Is(err, commerce.ErrItemNotFound), errors.Is(err, commerce.ErrOrderNotFound),
		errors.Is(err, commerce.ErrCartNotFound):
		base.Code = "not_found"
		base.Message = "resource not found"
	case errors.Is(err, commerce.ErrValidation), errors.Is(err, commerce.ErrInvalidQuantity),
		errors.Is(err, commerce.ErrInvalidStatus):
		base.Code = "validation_failed"
		base.Message = "commerce request validation failed"
	case errors.Is(err, commerce.ErrInvalidTransition):
		base.Code = "invalid_transition"
		base.Message = "the requested order status transition is not allowed"
	case errors.Is(err, commerce.ErrStaleVersion):
		base.Code = "stale_order_version"
		base.Message = "the order changed; read it again"
	case errors.Is(err, commerce.ErrQuotaExceeded):
		base.Code = "unavailable"
		base.Message = "site storage quota exceeded"
	case errors.Is(err, integrations.ErrIntegrationNotFound), errors.Is(err, integrations.ErrDeliveryNotFound), errors.Is(err, integrations.ErrNotActive):
		base.Code = "not_found"
		base.Message = "resource not found"
	case errors.Is(err, integrations.ErrDeliveryNotRetryable), errors.Is(err, integrations.ErrConfigurationChanged):
		base.Code = "invalid_state"
		base.Message = "the delivery cannot be retried in its current state"
	case errors.Is(err, integrations.ErrInvalidDeclaration):
		base.Code = "validation_failed"
		base.Message = "integration declaration is invalid"
	case errors.Is(err, site.ErrSlugTaken):
		base.Code = "conflict"
		base.Message = "site slug is already in use"
		base.Details = map[string]any{"field": "slug", "reason": "already_in_use"}
	case errors.Is(err, site.ErrIdempotencyConflict):
		base.Code = "conflict"
		base.Message = "idempotency key was already used with a different request"
		base.Details = map[string]any{"reason": "idempotency_key_reused"}
		base.Retryable = false
	case errors.Is(err, deploy.ErrInvalidState):
		base.Code = "invalid_state"
		base.Message = "operation is not allowed in the current deployment state"
		base.Details = map[string]any{"hint": "call get_deployment to read the current state"}
	case errors.Is(err, deploy.ErrChecksumMismatch):
		base.Code = "checksum_mismatch"
		base.Message = "uploaded bytes do not match the requested size and SHA-256"
		base.Details = map[string]any{"hint": "recompute SHA-256 of the ZIP and prepare again"}
	case errors.Is(err, deploy.ErrMissingExpectedActive):
		base.Code = "validation_failed"
		base.Message = "expected_active_deployment_id is required"
		base.Details = map[string]any{"field": "expected_active_deployment_id"}
	case errors.Is(err, deploy.ErrStaleActive):
		base.Code = "stale_active_deployment"
		base.Message = "the active deployment changed; re-read the site and retry"
		base.Retryable = true
	case errors.Is(err, deploy.ErrIntegrity):
		base.Code = "integrity_failed"
		base.Message = "release integrity check failed"
	case errors.Is(err, deploy.ErrDynamicUnavailable):
		base.Code = "capability_unavailable"
		base.Message = "declarative dynamic pages are not available in this build"
		base.Details = map[string]any{"capability": "core.dynamic_pages"}
	case errors.Is(err, deploy.ErrDynamicIncompatible):
		// A rollback whose dynamic routes no longer fit the current schema or
		// access policy (FR-273) (F15).
		base.Code = "dynamic_incompatible"
		base.Message = "the release's dynamic routes are incompatible with the current schema or access policy"
		base.Details = map[string]any{
			"hint": "make the bundle's routes match the effective schema and public policy, then re-deploy",
		}
	case errors.Is(err, deploy.ErrTooLarge):
		base.Code = "too_large"
		base.Message = "the artifact exceeds the configured limit"
	case errors.Is(err, deploy.ErrUploadExpired):
		base.Code = "unauthorized"
		base.Message = "upload credential is invalid or expired"
		base.Details = map[string]any{"hint": "call prepare_deployment again"}
	case errors.Is(err, deploy.ErrUnavailable):
		base.Code = "unavailable"
		base.Message = "insufficient storage on the platform"
		base.Retryable = true
	case errors.Is(err, deploy.ErrBusy):
		base.Code = "rate_limit"
		base.Message = "too many concurrent uploads; retry shortly"
		base.Retryable = true
	case errors.Is(err, content.ErrSchemaConflict):
		base.Code = "schema_conflict"
		base.Message = "the bundle collections schema conflicts with the effective schema"
		base.Details = map[string]any{"hint": "read get_collection_schema and keep changes additive"}
	case errors.Is(err, content.ErrIdempotencyConflict):
		base.Code = "conflict"
		base.Message = "idempotency key was already used with a different payload"
		base.Details = map[string]any{"reason": "idempotency_key_reused"}
	case errors.Is(err, content.ErrAccessChange):
		base.Code = "access_change_requires_explicit_apply"
		base.Message = "public access changes require an explicit access call, not a schema migration"
		base.Details = map[string]any{"hint": "use the management API access endpoint"}
	case errors.Is(err, content.ErrSchemaTransitionOpen):
		base.Code = "invalid_state"
		base.Message = "a release is applying a schema change; wait for it to finish or be abandoned"
		base.Details = map[string]any{"reason": "schema_transition_open"}
		base.Retryable = true
	case errors.Is(err, content.ErrStaleRevision):
		// Covers both a moved revision and a policy that no longer fits the
		// schema; either way the change must be planned again.
		base.Code = "stale_schema_revision"
		base.Message = "the schema changed; plan the change again"
		base.Retryable = true
	case errors.Is(err, content.ErrPlanInvalid):
		base.Code = "plan_invalid"
		base.Message = "the schema plan is unknown, expired or does not match"
		base.Details = map[string]any{"hint": "call plan_schema_change again"}
	case errors.Is(err, content.ErrDestroyedChange):
		base.Code = "unsupported_change"
		base.Message = "destructive schema changes are not supported"
	case errors.Is(err, content.ErrQuotaExceeded), errors.Is(err, media.ErrQuotaExceeded):
		base.Code = "media_quota_exceeded"
		base.Message = "the site storage quota is exceeded"
	case errors.Is(err, media.ErrReferenced):
		base.Code = "media_referenced"
		base.Message = "the media object is referenced by a record"
		base.Details = map[string]any{"hint": "clear the file field on the record first"}
	case errors.Is(err, media.ErrUnsupportedType):
		base.Code = "unsupported_media_type"
		base.Message = "media type is not accepted (SVG and active content are rejected)"
	case errors.Is(err, media.ErrTooLarge):
		base.Code = "too_large"
		base.Message = "the media object is too large"
	case errors.Is(err, media.ErrChecksumMismatch):
		base.Code = "checksum_mismatch"
		base.Message = "uploaded bytes do not match the prepared checksum"
	case errors.Is(err, media.ErrTokenInvalid):
		base.Code = "unauthorized"
		base.Message = "media upload credential is invalid or expired"
	case errors.Is(err, context.DeadlineExceeded):
		base.Code = "unavailable"
		base.Message = "the operation timed out"
		base.Retryable = true
	case errors.Is(err, context.Canceled):
		base.Code = "unavailable"
		base.Message = "the operation was cancelled"
	default:
		base.Code = "internal"
		base.Message = "internal error"
	}
	return base
}

// httpStatusOf maps error codes to HTTP statuses (used by the profile endpoint).
func httpStatusOf(code string) int {
	switch code {
	case "not_found":
		return http.StatusNotFound
	case "forbidden":
		return http.StatusForbidden
	case "unauthorized":
		return http.StatusUnauthorized
	case "conflict", "invalid_state", "stale_active_deployment", "stale_schema_revision",
		"plan_invalid", "checksum_mismatch", "media_referenced", "schema_conflict",
		"dynamic_incompatible", "capability_unavailable":
		return http.StatusConflict
	case "validation_failed", "unsupported_change", "access_change_requires_explicit_apply",
		"confirmation_required", "confirmation_invalid", "unsupported_media_type":
		return http.StatusUnprocessableEntity
	case "rate_limit", "unavailable":
		return http.StatusServiceUnavailable
	case "unknown_topic", "unsupported_locale", "unsupported_profile", "response_too_large", "manual_merge_required":
		return http.StatusUnprocessableEntity
	default:
		return http.StatusInternalServerError
	}
}

var _ = strings.TrimSpace
var _ = deploymentDTO
