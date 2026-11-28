package httpapi

import (
	"errors"
	"net/http"
	"testing"

	"mcp-hosting/internal/platform/deploy"
)

// F15: an incompatible rollback must reach the operator as a conflict with a
// diagnostic, not as a 500 "internal error".
func TestDynamicIncompatibleMapsToConflict(t *testing.T) {
	cause := errors.New("resolver: queries binding references unresolved alias")
	err := errors.Join(deploy.ErrDynamicIncompatible, cause)

	mapped := mapError(err)
	if mapped.Status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", mapped.Status)
	}
	if mapped.Code == CodeInternal {
		t.Fatalf("code = %q, want a specific conflict code", mapped.Code)
	}
	if mapped.Message == "" || mapped.Details == nil {
		t.Fatalf("no diagnostic: %+v", mapped)
	}
	// The detail names the reason without exposing internals to the client.
	if _, ok := mapped.Details["reason"]; !ok {
		t.Fatalf("details = %v, want a reason", mapped.Details)
	}
}
