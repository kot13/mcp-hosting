package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"mcp-hosting/internal/platform/account"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/security"
)

// ErrorCode is a stable, machine-readable error code (FR-008).
type ErrorCode string

// Stable error codes. Message text may change; codes may not.
const (
	CodeValidation            ErrorCode = "validation_failed"
	CodeUnauthorized          ErrorCode = "unauthorized"
	CodeForbidden             ErrorCode = "forbidden"
	CodeNotFound              ErrorCode = "not_found"
	CodeConflict              ErrorCode = "conflict"
	CodeTooLarge              ErrorCode = "too_large"
	CodeRateLimit             ErrorCode = "rate_limit"
	CodeUnavailable           ErrorCode = "unavailable"
	CodeCapabilityUnavailable ErrorCode = "capability_unavailable"
	CodeInternal              ErrorCode = "internal"

	// Stage 003 data codes.
	CodeStaleSchemaRevision  ErrorCode = "stale_schema_revision"
	CodePlanInvalid          ErrorCode = "plan_invalid"
	CodeUnsupportedChange    ErrorCode = "unsupported_change"
	CodeAccessChange         ErrorCode = "access_change_requires_explicit_apply"
	CodeSchemaConflict       ErrorCode = "schema_conflict"
	CodeDynamicIncompatible  ErrorCode = "dynamic_incompatible"
	CodeMediaReferenced      ErrorCode = "media_referenced"
	CodeMediaQuotaExceeded   ErrorCode = "media_quota_exceeded"
	CodeUnsupportedMediaType ErrorCode = "unsupported_media_type"

	// Stage 002 deployment codes.
	CodeInvalidState     ErrorCode = "invalid_state"
	CodeChecksumMismatch ErrorCode = "checksum_mismatch"
	CodeStaleActive      ErrorCode = "stale_active_deployment"
	CodeIntegrity        ErrorCode = "integrity_failed"
	// Stage 011 Commerce codes.
	CodeConfirmationRequired ErrorCode = "confirmation_required"
	CodeCartEmpty            ErrorCode = "cart_empty"
	CodeCartIncompatible     ErrorCode = "cart_incompatible"
	CodeProductUnavailable   ErrorCode = "product_unavailable"
	CodeInvalidTransition    ErrorCode = "invalid_transition"
	CodeOrderStaleVersion    ErrorCode = "stale_order_version"
	CodeCommerceIdempotency  ErrorCode = "idempotency_conflict"
)

// APIError is an error that can be rendered with the shared contract.
type APIError struct {
	Status  int
	Code    ErrorCode
	Message string
	Details map[string]any
	// cause is logged, never sent to the client.
	cause error
}

func (e *APIError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *APIError) Unwrap() error { return e.cause }

func newAPIError(status int, code ErrorCode, message string) *APIError {
	return &APIError{Status: status, Code: code, Message: message}
}

func errValidation(field, reason string) *APIError {
	e := newAPIError(http.StatusBadRequest, CodeValidation, "request validation failed")
	e.Details = map[string]any{"field": field, "reason": reason}
	return e
}

func errNotFound(message string) *APIError {
	if message == "" {
		message = "resource not found"
	}
	return newAPIError(http.StatusNotFound, CodeNotFound, message)
}

func errUnauthorized() *APIError {
	return newAPIError(http.StatusUnauthorized, CodeUnauthorized, "valid credentials are required")
}

func errForbidden() *APIError {
	return newAPIError(http.StatusForbidden, CodeForbidden, "operation is not allowed for this credential")
}

func errRateLimited() *APIError {
	return newAPIError(http.StatusTooManyRequests, CodeRateLimit, "too many requests")
}

func errTooLarge() *APIError {
	return newAPIError(http.StatusRequestEntityTooLarge, CodeTooLarge, "request body is too large")
}

func errUnavailable(reason string) *APIError {
	e := newAPIError(http.StatusServiceUnavailable, CodeUnavailable, "service is temporarily unavailable")
	if reason != "" {
		e.Details = map[string]any{"reason": reason}
	}
	return e
}

// mapError converts domain errors into the shared HTTP error contract. Unknown
// errors become a generic 500; their text is logged, never returned.
func mapError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}

	var validation *site.ValidationError
	if errors.As(err, &validation) {
		return errValidation(validation.Field, validation.Reason)
	}

	switch {
	case errors.Is(err, security.ErrUnauthenticated):
		return errUnauthorized()
	case errors.Is(err, security.ErrForbidden):
		return errForbidden()
	case errors.Is(err, site.ErrNotFound),
		errors.Is(err, account.ErrNotFound),
		errors.Is(err, model.ErrNotFound):
		return errNotFound("resource not found")
	case errors.Is(err, site.ErrIdempotencyConflict):
		e := newAPIError(http.StatusConflict, CodeConflict, "idempotency key was already used with a different request")
		e.Details = map[string]any{"reason": "idempotency_key_reused"}
		return e
	case errors.Is(err, site.ErrSlugTaken):
		e := newAPIError(http.StatusConflict, CodeConflict, "site slug is already in use")
		e.Details = map[string]any{"field": "slug", "reason": "already_in_use"}
		return e
	case errors.Is(err, account.ErrNameTaken):
		e := newAPIError(http.StatusConflict, CodeConflict, "account name is already in use")
		e.Details = map[string]any{"field": "name", "reason": "already_in_use"}
		return e
	case errors.Is(err, account.ErrAlreadyBootstrapped):
		return newAPIError(http.StatusConflict, CodeConflict, "installation was already bootstrapped")
	case errors.Is(err, model.ErrUniqueViolation), errors.Is(err, model.ErrConflict):
		return newAPIError(http.StatusConflict, CodeConflict, "conflicting state")
	case errors.Is(err, deploy.ErrNotFound):
		return errNotFound("resource not found")
	case errors.Is(err, deploy.ErrInvalidState):
		return newAPIError(http.StatusConflict, CodeInvalidState, "operation is not allowed in the current state")
	case errors.Is(err, deploy.ErrChecksumMismatch):
		return newAPIError(http.StatusConflict, CodeChecksumMismatch, "uploaded bytes do not match the requested size and SHA-256")
	case errors.Is(err, deploy.ErrMissingExpectedActive):
		return errValidation("expected_active_deployment_id", "is required when the site has an active release")
	case errors.Is(err, deploy.ErrStaleActive):
		return newAPIError(http.StatusConflict, CodeStaleActive, "active deployment changed; refresh and retry")
	case errors.Is(err, deploy.ErrIntegrity):
		return newAPIError(http.StatusConflict, CodeIntegrity, "release integrity check failed")
	case errors.Is(err, deploy.ErrDynamicUnavailable):
		// The runtime switch is closed: the same code the bundle validator and
		// the capability catalog report, so an agent sees one answer everywhere.
		e := newAPIError(http.StatusConflict, CodeCapabilityUnavailable,
			"declarative dynamic pages are not available in this build")
		e.Details = map[string]any{"capability": "core.dynamic_pages"}
		return e
	case errors.Is(err, deploy.ErrDynamicIncompatible):
		// A rollback whose dynamic routes no longer fit the current schema or
		// access policy (FR-273): a conflict the operator must resolve, never a
		// generic internal error (F15).
		e := newAPIError(http.StatusConflict, CodeDynamicIncompatible,
			"the release's dynamic routes are incompatible with the current schema or access policy")
		e.Details = map[string]any{
			"reason": "dynamic_incompatible",
			"hint":   "make the bundle's routes match the effective schema and public policy, then re-deploy",
		}
		return e
	case errors.Is(err, deploy.ErrTooLarge):
		return errTooLarge()
	case errors.Is(err, deploy.ErrUploadExpired):
		return newAPIError(http.StatusUnauthorized, CodeUnauthorized, "upload credential is invalid or expired")
	case errors.Is(err, deploy.ErrUnavailable):
		e := errUnavailable("insufficient_storage")
		return e
	case errors.Is(err, deploy.ErrBusy):
		return errRateLimited()
	case errors.Is(err, deploy.ErrNotPublished):
		return errNotFound("site is not published")
	case errors.Is(err, deploy.ErrPreviewInvalid):
		return newAPIError(http.StatusForbidden, CodeForbidden, "preview link is invalid or expired")
	case errors.Is(err, deploy.ErrInvalidRequest):
		return newAPIError(http.StatusBadRequest, CodeValidation, "request validation failed")
	case errors.Is(err, content.ErrFormsInvalid):
		return newAPIError(http.StatusUnprocessableEntity, CodeValidation, strings.TrimPrefix(err.Error(), content.ErrFormsInvalid.Error()+": "))
	case errors.Is(err, content.ErrSchemaConflict):
		rejected := []map[string]any{}
		var conflict *content.SchemaConflictError
		if errors.As(err, &conflict) {
			for _, change := range conflict.Destructive {
				rejected = append(rejected, map[string]any{
					"kind": change.Kind, "collection": change.Collection, "field": change.Field, "detail": change.Detail,
				})
			}
		}
		e := newAPIError(http.StatusConflict, CodeSchemaConflict, "bundle collections schema conflicts with the effective schema")
		e.Details = map[string]any{"rejected": rejected, "reason": "additive changes are required"}
		return e
	case errors.Is(err, content.ErrAccessChange):
		return newAPIError(http.StatusUnprocessableEntity, CodeAccessChange, "public access must be changed explicitly")
	case errors.Is(err, content.ErrStaleRevision):
		// A plan or policy built against a schema that no longer applies.
		e := newAPIError(http.StatusConflict, CodeInvalidState,
			"the change was built against a schema that no longer applies; plan it again")
		e.Details = map[string]any{"reason": "stale_revision"}
		return e
	case errors.Is(err, content.ErrSchemaTransitionOpen):
		e := newAPIError(http.StatusConflict, CodeInvalidState,
			"a release is applying a schema change; wait for it to finish or be abandoned")
		e.Details = map[string]any{"reason": "schema_transition_open"}
		return e
	case errors.Is(err, content.ErrStaleRevision):
		return newAPIError(http.StatusConflict, CodeStaleSchemaRevision, "the schema revision changed; re-plan the change")
	case errors.Is(err, content.ErrPlanInvalid):
		return newAPIError(http.StatusConflict, CodePlanInvalid, "the plan is unknown, expired or does not match")
	case errors.Is(err, content.ErrDestroyedChange):
		return newAPIError(http.StatusUnprocessableEntity, CodeUnsupportedChange, "schema change is not supported")
	case errors.Is(err, site.ErrNoChanges):
		return errValidation("body", "at least one of name or slug must be provided")
	case errors.Is(err, account.ErrInvalidName):
		return errValidation("name", "invalid account name")
	case errors.Is(err, account.ErrInvalidExpiry):
		return errValidation("expires", "invalid credential lifetime")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return errUnavailable("request cancelled")
	default:
		return &APIError{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "internal error", cause: err}
	}
}

type errorEnvelope struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code      ErrorCode      `json:"code"`
	Message   string         `json:"message"`
	RequestID string         `json:"request_id"`
	Details   map[string]any `json:"details,omitempty"`
}

// writeJSON writes a JSON response with the management security headers.
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		s.writeError(w, r, &APIError{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "internal error", cause: err})
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Request-Id", requestIDFrom(r.Context()))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeError renders any error with the shared contract.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	apiErr := mapError(err)
	if apiErr.Status >= http.StatusInternalServerError {
		s.deps.Logger.Error("request_failed",
			"request_id", requestIDFrom(r.Context()),
			"code", string(apiErr.Code),
			"error", err.Error(),
		)
	}
	body := errorEnvelope{Error: errorPayload{
		Code:      apiErr.Code,
		Message:   apiErr.Message,
		RequestID: requestIDFrom(r.Context()),
		Details:   apiErr.Details,
	}}
	encoded, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		http.Error(w, `{"error":{"code":"internal","message":"internal error","request_id":""}}`, http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Request-Id", requestIDFrom(r.Context()))
	w.WriteHeader(apiErr.Status)
	_, _ = w.Write(encoded)
}

const requestIDKey contextKey = "request_id"

var inboundRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`)

// newRequestID accepts a well-formed inbound X-Request-Id for correlation and
// generates a fresh one otherwise.
func newRequestID(inbound string) string {
	if inboundRequestIDPattern.MatchString(inbound) {
		return inbound
	}
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "req_0000000000000000"
	}
	return "req_" + hex.EncodeToString(buf)
}

func requestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

func withRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// readJSONBody reads a size-limited body and decodes it strictly.
func (s *Server) readJSONBody(w http.ResponseWriter, r *http.Request, dst any) ([]byte, *APIError) {
	if r.Body == nil {
		return nil, errValidation("body", "request body is required")
	}
	contentType := r.Header.Get("Content-Type")
	if contentType != "" && !strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		return nil, errValidation("Content-Type", "must be application/json")
	}

	limited := http.MaxBytesReader(w, r.Body, s.deps.Config.HTTPMaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errTooLarge()
		}
		return nil, errValidation("body", "could not be read")
	}
	if len(body) == 0 {
		return nil, errValidation("body", "request body is required")
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return body, errValidation("body", "is not a valid JSON object for this endpoint")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return body, errValidation("body", "must contain exactly one JSON object")
	}
	return body, nil
}
