package tests

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestA006_09_OperationalVisibility proves usage/degraded state and sanitized
// logs are available without leaking PII or credentials.
func TestA006_09_OperationalVisibility(t *testing.T) {
	h, _ := newBackupHarness(t, true)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "ops-site", leadsSchema, contactForms)
	if response := h.submitForm("ops-site", map[string]any{
		"name": "Ada", "email": "ada@example.com", "message": "secret body",
	}, withHeader("Content-Type", "application/json")); response.Status != http.StatusCreated {
		t.Fatalf("submission: %s", response)
	}
	if _, err := h.app.Backup.Create(context.Background()); err != nil {
		t.Fatalf("backup: %v", err)
	}

	usage := h.request(http.MethodGet, managementHost, "/management/v1/usage", nil, withToken(admin))
	if usage.Status != http.StatusOK {
		t.Fatalf("usage: %s", usage)
	}
	var envelope struct {
		Usage struct {
			Sites          int      `json:"sites"`
			StorageBytes   int64    `json:"storage_bytes"`
			BackupState    string   `json:"backup_state"`
			BackupExternal string   `json:"backup_external_state"`
			BackupAge      int64    `json:"backup_age_seconds"`
			Degraded       []string `json:"degraded"`
		} `json:"usage"`
	}
	usage.decode(t, &envelope)
	if envelope.Usage.Sites < 1 || envelope.Usage.StorageBytes <= 0 {
		t.Fatalf("usage = %+v", envelope.Usage)
	}
	if envelope.Usage.BackupState != "ready" || envelope.Usage.BackupExternal != "verified" {
		t.Fatalf("backup visibility = %+v", envelope.Usage)
	}
	if envelope.Usage.BackupAge < 0 {
		t.Fatalf("backup age = %d", envelope.Usage.BackupAge)
	}

	logs := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/logs?limit=20", nil, withToken(admin))
	if logs.Status != http.StatusOK {
		t.Fatalf("logs: %s", logs)
	}
	body := string(logs.Body)
	if !strings.Contains(body, "form.submitted") && !strings.Contains(body, "deployment.publish") {
		t.Fatalf("logs contain no operational events: %s", body)
	}
	for _, forbidden := range []string{"ada@example.com", "secret body", "mch_", "token_hash"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("logs leaked %q: %s", forbidden, body)
		}
	}

	session := h.mcpConnect(t, admin)
	mcpUsage := callToolOK(t, session, "get_usage", map[string]any{})
	usageMap := mcpUsage["usage"].(map[string]any)
	if usageMap["backup_state"] != "ready" {
		t.Fatalf("mcp usage = %+v", usageMap)
	}
	mcpLogs := callToolOK(t, session, "get_logs", map[string]any{"site_id": siteID, "limit": 10})
	if len(mcpLogs["items"].([]any)) == 0 {
		t.Fatal("mcp logs are empty")
	}

	// A missing external target is visible as a degraded state.
	plain := newHarness(t)
	plainAdmin := plain.bootstrapAdmin()
	plainSite := plain.publishFormsSite(plainAdmin, "degraded-site", leadsSchema, contactForms)
	degraded := plain.request(http.MethodGet, managementHost, "/management/v1/usage", nil, withToken(plainAdmin))
	var degradedEnvelope struct {
		Usage struct {
			Degraded []string `json:"degraded"`
			Backup   string   `json:"backup_state"`
		} `json:"usage"`
	}
	degraded.decode(t, &degradedEnvelope)
	if !containsString(degradedEnvelope.Usage.Degraded, "backup_missing_or_failed") {
		t.Fatalf("degraded state not reported: %s", degraded)
	}
	_ = plainSite
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
