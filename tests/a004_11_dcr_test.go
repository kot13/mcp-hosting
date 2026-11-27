package tests

import (
	"net/http"
	"strings"
	"testing"
)

// TestA004_11_DCRCodexCompatible verifies dynamic client registration accepts a
// Codex-like RFC 7591 payload and ignores unknown optional metadata fields,
// while still enforcing the public-client and redirect/PKCE invariants.
func TestA004_11_DCRCodexCompatible(t *testing.T) {
	h := newHarness(t)

	// The Codex-shaped registration must succeed (201) and echo the accepted
	// metadata back.
	payload := map[string]any{
		"client_name":                "Codex",
		"redirect_uris":              []string{"http://127.0.0.1:43123/callback"},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	response := h.request(http.MethodPost, managementHost, "/oauth/register", payload)
	if response.Status != http.StatusCreated {
		t.Fatalf("DCR status = %d body=%s", response.Status, response.String())
	}
	var registered struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		GrantTypes   []string `json:"grant_types"`
		RespTypes    []string `json:"response_types"`
		TokenAuth    string   `json:"token_endpoint_auth_method"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	response.decode(t, &registered)
	if !strings.HasPrefix(registered.ClientID, "mcpc_") || registered.ClientID == "" {
		t.Fatalf("client_id = %q", registered.ClientID)
	}
	if registered.ClientName != "Codex" {
		t.Fatalf("client_name = %q", registered.ClientName)
	}
	if registered.TokenAuth != "none" {
		t.Fatalf("token_endpoint_auth_method = %q", registered.TokenAuth)
	}
	if len(registered.GrantTypes) == 0 || strings.Join(registered.GrantTypes, ",") != "authorization_code,refresh_token" {
		t.Fatalf("grant_types = %v", registered.GrantTypes)
	}
	if len(registered.RespTypes) != 1 || registered.RespTypes[0] != "code" {
		t.Fatalf("response_types = %v", registered.RespTypes)
	}
	if len(registered.RedirectURIs) != 1 || registered.RedirectURIs[0] != "http://127.0.0.1:43123/callback" {
		t.Fatalf("redirect_uris = %v", registered.RedirectURIs)
	}

	// A registered client_id must be usable on the authorization endpoint via
	// ClientByID without error (persisted, not just echoed).
	if _, err := h.app.OAuth.ClientByID(t.Context(), registered.ClientID); err != nil {
		t.Fatalf("registered client not persisted: %v", err)
	}
}

// TestA004_11_DCRUnknownMetadataIgnores verifies RFC 7591 extensibility: unknown
// optional metadata fields are ignored rather than rejected.
func TestA004_11_DCRUnknownMetadataIgnores(t *testing.T) {
	h := newHarness(t)
	response := h.request(http.MethodPost, managementHost, "/oauth/register", map[string]any{
		"client_name":    "Extended Client",
		"redirect_uris":  []string{"https://client.example.com/callback"},
		"client_uri":     "https://client.example.com",
		"logo_uri":       "https://client.example.com/logo.png",
		"contacts":       []string{"ops@example.com"},
		"tos_uri":        "https://client.example.com/tos",
		"unknown_future": "ignored-by-rfc-7591",
	})
	if response.Status != http.StatusCreated {
		t.Fatalf("DCR with unknown metadata = %d body=%s", response.Status, response.String())
	}
}

// TestA004_11_DCRRejectsNegatives verifies the public-client invariant and the
// allowlists for grant_types, response_types and scope remain strict.
func TestA004_11_DCRRejectsNegatives(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name    string
		mutator func(map[string]any)
	}{
		{"confidential auth method", func(m map[string]any) {
			m["token_endpoint_auth_method"] = "client_secret_basic"
		}},
		{"unsupported grant type", func(m map[string]any) {
			m["grant_types"] = []string{"client_credentials"}
		}},
		{"unsupported response type", func(m map[string]any) {
			m["response_types"] = []string{"token"}
		}},
		{"unknown scope", func(m map[string]any) {
			m["scope"] = "sites:read admin"
		}},
		{"non-loopback http redirect", func(m map[string]any) {
			m["redirect_uris"] = []string{"http://evil.example.com/callback"}
		}},
		{"missing redirect_uris", func(m map[string]any) {
			m["redirect_uris"] = []string{}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := map[string]any{
				"client_name":   "Negative",
				"redirect_uris": []string{"http://127.0.0.1:9/callback"},
			}
			tc.mutator(base)
			response := h.request(http.MethodPost, managementHost, "/oauth/register", base)
			if response.Status != http.StatusBadRequest {
				t.Fatalf("status = %d (want 400) body=%s", response.Status, response.String())
			}
			if !strings.Contains(response.String(), "invalid_client_metadata") {
				t.Fatalf("missing invalid_client_metadata: %s", response.String())
			}
		})
	}
}

// TestA004_11_DCRDefaults verifies omitted optional fields fall back to safe
// public-client defaults and the response is still 201.
func TestA004_11_DCRDefaults(t *testing.T) {
	h := newHarness(t)
	response := h.request(http.MethodPost, managementHost, "/oauth/register", map[string]any{
		"client_name":   "Minimal",
		"redirect_uris": []string{"http://localhost:1234/callback"},
	})
	if response.Status != http.StatusCreated {
		t.Fatalf("minimal DCR = %d body=%s", response.Status, response.String())
	}
	var registered struct {
		TokenAuth  string   `json:"token_endpoint_auth_method"`
		GrantTypes []string `json:"grant_types"`
		RespTypes  []string `json:"response_types"`
	}
	response.decode(t, &registered)
	if registered.TokenAuth != "none" {
		t.Fatalf("default token_endpoint_auth_method = %q", registered.TokenAuth)
	}
	if len(registered.GrantTypes) == 0 || len(registered.RespTypes) == 0 {
		t.Fatalf("defaults missing: grant=%v resp=%v", registered.GrantTypes, registered.RespTypes)
	}
}
