package httpapi

import (
	"context"
	"errors"
	"log/slog"

	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/resolver"
	"mcp-hosting/internal/platform/sitedb"
)

// Stable dynamic-page log codes. The operator log records these codes plus
// allowed metadata only: a render or query error message can quote record
// values (money quotes a rejected currency) and request data (pageURL quotes a
// route parameter), so messages must never be logged at the default level
// (FR-281, F6).
const (
	eventQueryFailed     = "dynamic_query_failed"
	eventRenderFailed    = "dynamic_render_failed"
	eventSnapshotFailed  = "dynamic_snapshot_failed"
	eventReleaseFailed   = "dynamic_release_unavailable"
	eventSitemapFailed   = "sitemap_iteration_failed"
	eventSitemapSnapshot = "sitemap_snapshot_failed"
	eventSitemapMerge    = "sitemap_merge_failed"
)

// dynamicFailure is one diagnostic event about a dynamic request.
type dynamicFailure struct {
	Event       string
	RequestID   string
	SiteID      string
	ReleaseID   string
	Route       string
	StatusClass string
	Error       error
}

// logDynamicFailure records an event with a stable code and no payload. Even
// at Debug the message is omitted: it may quote a record value, and the logs
// must not carry data at any level.
func logDynamicFailure(logger *slog.Logger, f dynamicFailure) {
	if logger == nil {
		return
	}
	attrs := []any{
		"request_id", f.RequestID,
		"site_id", f.SiteID,
	}
	if f.ReleaseID != "" {
		attrs = append(attrs, "release_id", f.ReleaseID)
	}
	if f.Route != "" {
		attrs = append(attrs, "route", f.Route)
	}
	if f.StatusClass != "" {
		attrs = append(attrs, "status_class", f.StatusClass)
	}
	attrs = append(attrs, "error_code", errorCode(f.Error))
	logger.Error(f.Event, attrs...)
}

// errorCode maps an error to a stable, non-identifying code. Only the class of
// the failure is reported, never its message. Storage and context failures are
// classified by their own sentinels; everything left is an internal error.
func errorCode(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, render.ErrDeadlineExceeded):
		return "render_deadline_exceeded"
	case errors.Is(err, render.ErrBudgetExceeded), errors.Is(err, sitedb.ErrReadBudget):
		return "render_budget_exceeded"
	case errors.Is(err, render.ErrUnsafeTemplate), errors.Is(err, render.ErrUnknownCurrency),
		errors.Is(err, render.ErrUnknownRoute):
		return "render_failed"
	case errors.Is(err, resolver.ErrSitemapLimitExceeded):
		return "sitemap_limit_exceeded"
	case errors.Is(err, errDynamicUnavailable):
		return "capability_unavailable"
	case errors.Is(err, errDynamicReleaseInvalid):
		return "release_invalid"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "storage_timeout"
	case errors.Is(err, dataapi.ErrUnavailable):
		return "storage_timeout"
	case errors.Is(err, sitedb.ErrBusy):
		return "storage_busy"
	default:
		return "internal_error"
	}
}

// errDynamicReleaseInvalid marks a release whose routes cannot be compiled.
var errDynamicReleaseInvalid = errors.New("httpapi: dynamic release is invalid")
