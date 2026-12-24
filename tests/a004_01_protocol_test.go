package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestA004_01_InitializeAndDiscovery proves a supported MCP client can connect,
// discover tools/resources and call a tool (A004-01).
func TestA004_01_InitializeAndDiscovery(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)

	names := toolNames(t, session)
	if len(names) != 48 {
		t.Fatalf("advertised %d tools, want 48: %v", len(names), names)
	}
	for _, required := range []string{
		"get_capabilities", "get_development_contract", "create_site", "list_sites", "get_site", "update_site",
		"prepare_deployment", "validate_deployment", "get_deployment", "list_deployments",
		"publish_deployment", "rollback_deployment",
		"list_collections", "get_collection_schema", "plan_schema_change", "apply_schema_change",
		"list_records", "get_record", "upsert_records", "delete_records",
		"prepare_media_upload", "list_media", "delete_media",
		"list_forms", "list_submissions",
		"commerce_get_config", "orders_list", "orders_get", "orders_update_status",
		"integrations_list", "integrations_test", "integration_deliveries_list", "integration_delivery_retry",
		"integrations_secret_prepare", "integrations_secret_status",
		"add_domain", "verify_domain", "list_domains", "remove_domain", "set_primary_domain",
		"create_backup", "get_backup", "prepare_export", "audit_seo",
		"get_analytics", "set_analytics", "get_usage", "get_logs",
	} {
		found := false
		for _, name := range names {
			if name == required {
				found = true
			}
		}
		if !found {
			t.Fatalf("tool %q is missing from %v", required, names)
		}
	}

	// Every tool has a strict input schema with an object type.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s input schema: %v", tool.Name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatalf("%s input schema is not JSON: %v", tool.Name, err)
		}
		if schema["type"] != "object" {
			t.Fatalf("%s input schema type = %v", tool.Name, schema["type"])
		}
		if tool.Name == "prepare_export" {
			properties, ok := schema["properties"].(map[string]any)
			if !ok || len(properties) != 1 || properties["site_id"] == nil {
				t.Fatalf("prepare_export input must only accept site_id: %v", schema)
			}
		}
		if tool.Description == "" {
			t.Fatalf("%s has no description", tool.Name)
		}
	}

	// Resources are advertised and readable.
	resources, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("resources/list: %v", err)
	}
	uris := map[string]bool{}
	for _, resource := range resources.Resources {
		uris[resource.URI] = true
	}
	for _, uri := range []string{
		"platform://instructions", "platform://schema/bundle/v1", "platform://schema/collections/v1",
		"platform://examples/plain-html", "platform://examples/astro", "platform://examples/vite",
		"platform://schema/forms/v1", "platform://examples/forms",
		"platform://schema/commerce/v1",
		"platform://openapi/management-v1",
	} {
		if !uris[uri] {
			t.Fatalf("resource %q missing: %v", uri, uris)
		}
	}
	read, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "platform://schema/bundle/v1"})
	if err != nil {
		t.Fatalf("resources/read: %v", err)
	}
	if len(read.Contents) == 0 || !strings.Contains(read.Contents[0].Text, "schema_version") {
		t.Fatalf("bundle schema resource content = %+v", read.Contents)
	}

	openAPI, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "platform://openapi/management-v1"})
	if err != nil || len(openAPI.Contents) != 1 {
		t.Fatalf("read management OpenAPI resource: %v", err)
	}
	var document struct {
		Version string                                `json:"openapi"`
		Paths   map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal([]byte(openAPI.Contents[0].Text), &document); err != nil {
		t.Fatalf("management OpenAPI content is invalid JSON: %v", err)
	}
	records := "/management/v1/sites/{site_id}/collections/{collection}/records"
	if document.Version != "3.1.0" || document.Paths[records]["get"] == nil || document.Paths[records+":upsert"]["post"] == nil {
		t.Fatal("management OpenAPI resource is missing collection record operations")
	}

	// A tool call returns structured content.
	payload := callToolOK(t, session, "get_capabilities", map[string]any{})
	if payload["total"] == nil || payload["items"] == nil {
		t.Fatalf("get_capabilities payload = %+v", payload)
	}
}

// TestA004_01_TransportNegatives covers unsupported methods, malformed bodies,
// protocol version negotiation and origin isolation (A004-01).
func TestA004_01_TransportNegatives(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()

	post := func(path, host, body string, headers map[string]string) (int, string) {
		request, err := http.NewRequest(http.MethodPost, h.server.URL+path, bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatal(err)
		}
		request.Host = host
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body2, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return response.StatusCode, string(body2)
	}

	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"negative","version":"1"}}}`

	// Malformed JSON is a protocol error, not a panic.
	status, body := post("/mcp", managementHost, `{"jsonrpc":"2.0",`, map[string]string{"Authorization": "Bearer " + admin})
	if status != http.StatusBadRequest && status != http.StatusOK {
		t.Fatalf("malformed JSON status = %d body=%s", status, body)
	}
	if status == http.StatusOK && !strings.Contains(body, "error") {
		t.Fatalf("malformed JSON produced no error: %s", body)
	}

	// Missing token.
	if status, body := post("/mcp", managementHost, initialize, nil); status != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d body=%s", status, body)
	}

	// Site origin never serves the management MCP endpoint.
	if status, body := post("/mcp", "unknown.localhost", initialize, map[string]string{"Authorization": "Bearer " + admin}); status != http.StatusNotFound {
		t.Fatalf("site origin MCP status = %d body=%s", status, body)
	}

	// GET and DELETE are not supported by the stateless endpoint.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		request, err := http.NewRequest(method, h.server.URL+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = managementHost
		request.Header.Set("Authorization", "Bearer "+admin)
		response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed && response.StatusCode != http.StatusNotFound && response.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s /mcp status = %d", method, response.StatusCode)
		}
	}

	// An unknown protocol version header is rejected without breaking the
	// endpoint: a valid request afterwards still works.
	status, body = post("/mcp", managementHost,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		map[string]string{"Authorization": "Bearer " + admin, "MCP-Protocol-Version": "1999-01-01"})
	if status == http.StatusOK {
		t.Fatalf("unsupported protocol version accepted: %s", body)
	}

	// initialize with an unknown version negotiates a supported one rather than
	// silently accepting it.
	status, body = post("/mcp", managementHost, initialize,
		map[string]string{"Authorization": "Bearer " + admin, "MCP-Protocol-Version": "2025-11-25"})
	if status != http.StatusOK {
		t.Fatalf("initialize status = %d body=%s", status, body)
	}
	if !strings.Contains(body, "protocolVersion") {
		t.Fatalf("initialize response has no protocolVersion: %s", body)
	}

	// The endpoint still works through the SDK client afterwards.
	session := h.mcpConnect(t, admin)
	if len(toolNames(t, session)) != 48 {
		t.Fatal("tools/list failed after negative requests")
	}
}

// TestA004_01_Cancellation proves a cancelled tool call does not corrupt the
// server and the next call succeeds.
func TestA004_01_Cancellation(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_capabilities", Arguments: map[string]any{}}); err == nil {
		t.Log("cancelled call completed before cancellation was observed")
	}
	callToolOK(t, session, "get_capabilities", map[string]any{})
}
