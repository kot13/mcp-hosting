package mcpapi

import (
	"encoding/json"
	"testing"

	"mcp-hosting/internal/platform/agentknowledge"
	"mcp-hosting/internal/platform/config"
)

// TestResponseTooLargeListsAllowedSelections proves that when an inline
// response exceeds the transport limit, the returned response_too_large error
// carries a list of smaller selections that actually fit (FR-222), and that it
// never offers an empty inline topics list (which re-selects the bootstrap set).
func TestResponseTooLargeListsAllowedSelections(t *testing.T) {
	s := &Service{
		deps: Deps{
			Config:    config.Config{MCPMaxResponseBytes: 256 << 10},
			Knowledge: agentknowledge.New(),
		},
	}
	kg := s.deps.Knowledge
	sel := kg.Select(agentknowledge.SelectRequest{Topics: []string{"security"}})

	// Measure the manifest-mode floor (same shape responseTooLarge measures),
	// then set the limit just above it so manifest/agents_md fit but any inline
	// topic body overflows.
	base := s.buildContract("manifest", agentknowledge.Profile, sel.Topics, false, false)
	baseBytes, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal base: %v", err)
	}
	s.deps.Config.MCPMaxResponseBytes = len(baseBytes) + 32

	_, err = s.developmentContractFor(contractInput{ResponseMode: "inline", Topics: []string{"security"}})
	if err == nil {
		t.Fatal("expected response_too_large error")
	}
	apiErr, ok := err.(*apiError)
	if !ok {
		t.Fatalf("expected *apiError, got %T", err)
	}
	if apiErr.Code != "response_too_large" {
		t.Fatalf("code = %q, want response_too_large", apiErr.Code)
	}

	raw, _ := apiErr.Details["allowed_selections"]
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal allowed_selections: %v", err)
	}
	var allowed []map[string]any
	if err := json.Unmarshal(encoded, &allowed); err != nil {
		t.Fatalf("unmarshal allowed_selections: %v", err)
	}
	if len(allowed) == 0 {
		t.Fatalf("allowed_selections is empty: %s", encoded)
	}

	var sawManifest, sawAgentsMd bool
	for _, entry := range allowed {
		topics, hasTopics := entry["topics"].([]any)
		if hasTopics && len(topics) == 0 && entry["response_mode"] == nil {
			t.Fatalf("bogus empty-topics inline selection must not be offered: %+v", entry)
		}
		switch entry["response_mode"] {
		case "manifest":
			sawManifest = true
		case "agents_md":
			sawAgentsMd = true
		}
	}
	if !sawManifest || !sawAgentsMd {
		t.Fatalf("allowed_selections must offer manifest and agents_md fallbacks: %s", encoded)
	}
}
