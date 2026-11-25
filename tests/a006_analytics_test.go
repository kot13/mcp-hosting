package tests

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// waitForReport polls the analytics report until the expected pageviews appear.
func waitForReport(t *testing.T, h *harness, admin, siteID string, wantViews int64) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response := h.request(http.MethodGet, managementHost,
			"/management/v1/sites/"+siteID+"/analytics?days=7", nil, withToken(admin))
		if response.Status == http.StatusOK {
			var envelope struct {
				Analytics map[string]any `json:"analytics"`
			}
			response.decode(t, &envelope)
			if views, _ := envelope.Analytics["pageviews"].(float64); int64(views) >= wantViews {
				return envelope.Analytics
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("analytics never reached %d pageviews", wantViews)
	return nil
}

// TestA006_08_AnalyticsCollection covers navigation, submissions, opt-out,
// preview exclusion and tenant isolation.
func TestA006_08_AnalyticsCollection(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "analytics-site", leadsSchema, contactForms)
	otherID := h.publishFormsSite(admin, "analytics-other", leadsSchema, contactForms)

	// Two navigations with different referrers, one asset request.
	for _, referrer := range []string{"https://news.example/article?utm=1", ""} {
		options := []requestOption{}
		if referrer != "" {
			options = append(options, withHeader("Referer", referrer))
		}
		h.request(http.MethodGet, "analytics-site.localhost", "/", nil, options...)
	}
	h.request(http.MethodGet, "analytics-site.localhost", "/index.html", nil)

	// One accepted form submission.
	if response := h.submitForm("analytics-site", map[string]any{
		"name": "Ada", "email": "ada@example.com", "message": "Hello",
	}, withHeader("Content-Type", "application/json")); response.Status != http.StatusCreated {
		t.Fatalf("submission: %s", response)
	}

	report := waitForReport(t, h, admin, siteID, 3)
	if views, _ := report["pageviews"].(float64); views != 3 {
		t.Fatalf("pageviews = %v, want 3", views)
	}
	if submissions, _ := report["submissions"].(float64); submissions != 1 {
		t.Fatalf("submissions = %v", submissions)
	}
	top, _ := report["top_paths"].([]any)
	if len(top) == 0 || top[0].(map[string]any)["path"] != "/" {
		t.Fatalf("top paths = %+v", top)
	}
	referrers, _ := report["referrers"].([]any)
	foundReferrer := false
	for _, item := range referrers {
		entry := item.(map[string]any)
		if entry["referrer"] == "news.example" {
			foundReferrer = true
		}
		if strings.Contains(entry["referrer"].(string), "?") || strings.Contains(entry["referrer"].(string), "/") {
			t.Fatalf("referrer was not reduced to a domain: %v", entry)
		}
	}
	if !foundReferrer {
		t.Fatalf("referrer domain is missing: %+v", referrers)
	}

	// Tenant isolation: another site has no events.
	other := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+otherID+"/analytics", nil, withToken(admin))
	var otherEnvelope struct {
		Analytics map[string]any `json:"analytics"`
	}
	other.decode(t, &otherEnvelope)
	if views, _ := otherEnvelope.Analytics["pageviews"].(float64); views != 0 {
		t.Fatalf("other site saw %v pageviews", views)
	}

	// Opt-out stops collection immediately.
	disabled := h.request(http.MethodPatch, managementHost,
		"/management/v1/sites/"+siteID+"/analytics", map[string]any{"enabled": false}, withToken(admin))
	if disabled.Status != http.StatusOK {
		t.Fatalf("disable analytics: %s", disabled)
	}
	h.request(http.MethodGet, "analytics-site.localhost", "/", nil)
	time.Sleep(150 * time.Millisecond)
	after := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/analytics", nil, withToken(admin))
	var afterEnvelope struct {
		Analytics map[string]any `json:"analytics"`
	}
	after.decode(t, &afterEnvelope)
	if views, _ := afterEnvelope.Analytics["pageviews"].(float64); views != 3 {
		t.Fatalf("pageviews after opt-out = %v, want 3", views)
	}
	if enabled, _ := afterEnvelope.Analytics["enabled"].(bool); enabled {
		t.Fatal("report does not reflect the disabled state")
	}

	// Preview pages never count.
	active := h.activeDeployment(admin, siteID)
	preview := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+active+"/preview", nil, withToken(admin))
	var link previewEnvelope
	preview.decode(t, &link)
	parsed, err := urlParse(link.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}
	h.request(http.MethodGet, "analytics-site.localhost", parsed.Path, nil)

	// MCP report agrees with the HTTP report.
	session := h.mcpConnect(t, admin)
	mcpReport := callToolOK(t, session, "get_analytics", map[string]any{"site_id": siteID, "days": 7})
	analytics := mcpReport["analytics"].(map[string]any)
	if analytics["pageviews"].(float64) != 3 {
		t.Fatalf("mcp pageviews = %v", analytics["pageviews"])
	}
}

func urlParse(raw string) (*url.URL, error) { return url.Parse(raw) }
