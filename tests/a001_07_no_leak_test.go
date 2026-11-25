package tests

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/config"
)

// A001-07: логи и ошибки не содержат сырых токенов; отсутствуют публичные
// metrics/admin ports; аудит management-операций ведётся.
func TestA001_07_NoCredentialLeaks(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()
	owner := h.newOwner("Leak Check Owner")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write")

	// Exercise success, authorization failure and authentication failure paths.
	h.createSite(ownerToken.Token, "Leak Site", "leak-site")
	_ = h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Denied", "slug": "denied"},
		withToken(h.issueToken(owner, "sites:read").Token))
	invalidToken := "mch_invalid_token_for_leak_check_0123456789"
	denied := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(invalidToken))

	if denied.Status != http.StatusUnauthorized {
		t.Fatalf("invalid token must be 401, got %d", denied.Status)
	}
	if strings.Contains(denied.String(), invalidToken) {
		t.Fatal("error body echoed the credential")
	}
	for _, header := range []string{"X-Content-Type-Options", "Cache-Control"} {
		if denied.Header.Get(header) == "" {
			t.Fatalf("%s header is missing", header)
		}
	}

	logs := h.logBuf.String()
	if logs == "" {
		t.Fatal("no logs captured")
	}
	for _, secret := range []string{adminToken, ownerToken.Token, invalidToken} {
		if strings.Contains(logs, secret) {
			t.Fatal("logs contain a raw credential")
		}
	}
	if strings.Contains(logs, "Authorization") || strings.Contains(logs, "Bearer ") {
		t.Fatal("logs contain credential headers")
	}
	if !strings.Contains(logs, "http_request") {
		t.Fatal("structured request logs are missing")
	}

	// Metrics are not exposed on the management listener.
	managementMetrics := h.request(http.MethodGet, managementHost, "/metrics", nil)
	if managementMetrics.Status != http.StatusNotFound {
		t.Fatalf("metrics reachable on management listener: %d", managementMetrics.Status)
	}
	if strings.Contains(managementMetrics.String(), "mcp_hosting") {
		t.Fatal("management listener leaked metric names")
	}

	// The internal operator listener serves metrics, including readiness.
	response, err := http.Get(h.operator.URL + "/metrics")
	if err != nil {
		t.Fatalf("operator metrics: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("operator metrics status = %d", response.StatusCode)
	}
	buffer := make([]byte, 8192)
	n, _ := response.Body.Read(buffer)
	metrics := string(buffer[:n])
	for _, metric := range []string{"mcp_hosting_up", "mcp_hosting_ready", "mcp_hosting_http_requests_total"} {
		if !strings.Contains(metrics, metric) {
			t.Fatalf("metric %q missing from the internal endpoint", metric)
		}
	}

	// Management operations are audited without payload/PII.
	events, err := h.app.Store.ListAudit(context.Background(), "", 100)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	seen := map[string]bool{}
	for _, event := range events {
		seen[event.Action] = true
		if event.Result != "success" && event.Result != "denied" && event.Result != "error" {
			t.Fatalf("unexpected audit result %q", event.Result)
		}
		if event.RequestID == "" {
			t.Fatal("audit event without request id")
		}
	}
	for _, action := range []string{"site.create", "token.create", "bootstrap"} {
		if !seen[action] {
			t.Fatalf("audit event %q missing", action)
		}
	}
}

// TestA001_07_RateLimitIsEnforced proves the management API is bounded.
func TestA001_07_RateLimitIsEnforced(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) { cfg.RateLimitPerMinute = 2 })
	adminToken := h.bootstrapAdmin()

	first := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))
	second := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))
	third := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))

	if first.Status != http.StatusOK || second.Status != http.StatusOK {
		t.Fatalf("first requests: %d %d", first.Status, second.Status)
	}
	if third.Status != http.StatusTooManyRequests || third.errorCode() != "rate_limit" {
		t.Fatalf("third request must be rate limited: status=%d body=%s", third.Status, third)
	}
}
