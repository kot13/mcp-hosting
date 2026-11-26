package mcpapi

import (
	"testing"

	"mcp-hosting/internal/platform/agentknowledge"
)

// TestBootstrapWithinBudget proves the initialize/server bootstrap stays within
// the 4 KiB target (FR-219 / AC-10).
func TestBootstrapWithinBudget(t *testing.T) {
	const budget = 4 * 1024
	bootstrap := agentknowledge.New().Bootstrap()
	if len(bootstrap) > budget {
		t.Fatalf("bootstrap = %d bytes, exceeds %d", len(bootstrap), budget)
	}
	if len(bootstrap) == 0 {
		t.Fatal("bootstrap is empty")
	}
}
