package mcpapi

import (
	"errors"
	"net/http"
	"testing"

	"mcp-hosting/internal/platform/deploy"
)

// F15: an incompatible rollback must reach the MCP agent as a conflict with a
// hint, not as an opaque internal error.
func TestRollbackIncompatibleMapsToConflict(t *testing.T) {
	err := errors.Join(deploy.ErrDynamicIncompatible,
		errors.New("resolver: queries binding references unresolved alias"))
	mapped := toAPIError(err, "req-1")
	if mapped.Code != "dynamic_incompatible" {
		t.Fatalf("code = %q, want dynamic_incompatible", mapped.Code)
	}
	if status := httpStatusOf(mapped.Code); status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", status)
	}
	if mapped.Details == nil || mapped.Details["hint"] == nil {
		t.Fatalf("no hint: %+v", mapped.Details)
	}
}
