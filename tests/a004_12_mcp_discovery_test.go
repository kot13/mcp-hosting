package tests

import (
	"net/http"
	"strings"
	"testing"
)

// TestA004_12_MCPUnauthorizedAdvertisesResourceMetadata verifies that an
// unauthenticated request to the MCP endpoint returns 401 with an RFC 9728
// WWW-Authenticate pointing at the protected-resource metadata, so a client can
// discover OAuth/DCR without guessing (A004-11 extension).
func TestA004_12_MCPUnauthorizedAdvertisesResourceMetadata(t *testing.T) {
	h := newHarness(t)

	response := h.request(http.MethodPost, managementHost, "/mcp", nil)
	if response.Status != http.StatusUnauthorized {
		t.Fatalf("MCP unauthenticated status = %d body=%s", response.Status, response.String())
	}
	challenge := response.Header.Get("WWW-Authenticate")
	if challenge == "" {
		t.Fatalf("MCP 401 has no WWW-Authenticate header: %v", response.Header)
	}
	if !strings.Contains(challenge, "resource_metadata=") {
		t.Fatalf("WWW-Authenticate lacks resource_metadata: %q", challenge)
	}
	if !strings.Contains(challenge, "/.well-known/oauth-protected-resource") {
		t.Fatalf("WWW-Authenticate lacks protected-resource path: %q", challenge)
	}

	// The advertised metadata endpoint is actually reachable and describes /mcp.
	metadata := h.request(http.MethodGet, managementHost, "/.well-known/oauth-protected-resource", nil)
	if metadata.Status != http.StatusOK {
		t.Fatalf("protected-resource metadata status = %d", metadata.Status)
	}
	if !strings.Contains(metadata.String(), "authorization_servers") {
		t.Fatalf("protected-resource metadata incomplete: %s", metadata.String())
	}
}
