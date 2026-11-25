package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestStatusOffline proves status reports a fresh installation without secrets.
func TestStatusOffline(t *testing.T) {
	environment := map[string]string{"DATA_DIR": t.TempDir()}
	result := runCLI(t, environment, "status", "--json")
	if result.code != 0 {
		t.Fatalf("status: code=%d stdout=%s stderr=%s", result.code, result.stdout, result.stderr)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(result.stdout), &report); err != nil {
		t.Fatalf("status output is not JSON: %v\n%s", err, result.stdout)
	}
	if report["backup_state"] != "none" {
		t.Fatalf("fresh status = %+v", report)
	}
	if _, present := report["sites"]; !present {
		t.Fatalf("status has no site count: %+v", report)
	}
}

// TestStatusOnline proves the live probe uses /readyz and the management host.
func TestStatusOnline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		if r.Host != "localhost" {
			t.Errorf("Host = %q", r.Host)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	result := runCLI(t, map[string]string{}, "status", "--url", server.URL, "--json")
	if result.code != 0 {
		t.Fatalf("online status: code=%d stdout=%s", result.code, result.stdout)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(result.stdout), &report); err != nil {
		t.Fatal(err)
	}
	if report["ready"] != true {
		t.Fatalf("status output = %s", result.stdout)
	}
}
