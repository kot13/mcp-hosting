package tests

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func repoFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	path := filepath.Join(append([]string{".."}, parts...)...)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return body
}

type openAPIOperation struct {
	OperationID string                     `json:"operationId"`
	Summary     string                     `json:"summary"`
	Responses   map[string]json.RawMessage `json:"responses"`
}

type openAPIDocument struct {
	OpenAPI string                                `json:"openapi"`
	Info    map[string]any                        `json:"info"`
	Paths   map[string]map[string]json.RawMessage `json:"paths"`
}

// TestOpenAPIMatchesImplementation keeps the published contract and the routing
// table in sync: a route added without documentation (or vice versa) fails.
func TestOpenAPIMatchesImplementation(t *testing.T) {
	h := newHarness(t)

	var document openAPIDocument
	if err := json.Unmarshal(repoFile(t, "schemas", "openapi", "management-v1.json"), &document); err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}
	if !strings.HasPrefix(document.OpenAPI, "3.1") {
		t.Fatalf("openapi version = %q", document.OpenAPI)
	}

	documented := make(map[string]struct{})
	operationIDs := make(map[string]string)
	for path, pathItem := range document.Paths {
		for method, raw := range pathItem {
			switch method {
			case "get", "post", "put", "patch", "delete":
			default:
				continue
			}
			var operation openAPIOperation
			if err := json.Unmarshal(raw, &operation); err != nil {
				t.Fatalf("parse %s %s: %v", method, path, err)
			}
			key := strings.ToUpper(method) + " " + path
			documented[key] = struct{}{}
			if operation.OperationID == "" || operation.Summary == "" {
				t.Fatalf("%s misses operationId or summary", key)
			}
			if previous, dup := operationIDs[operation.OperationID]; dup {
				t.Fatalf("duplicate operationId %q in %s and %s", operation.OperationID, previous, key)
			}
			operationIDs[operation.OperationID] = key
			if len(operation.Responses) == 0 {
				t.Fatalf("%s has no responses", key)
			}
		}
	}

	implemented := make(map[string]struct{})
	for _, route := range h.app.Server.Routes() {
		key := route.Method + " " + route.Pattern
		implemented[key] = struct{}{}
	}

	if len(documented) != len(implemented) {
		t.Fatalf("OpenAPI documents %d operations, implementation has %d: %v vs %v",
			len(documented), len(implemented), sortedKeys(documented), sortedKeys(implemented))
	}
	for key := range implemented {
		if _, ok := documented[key]; !ok {
			t.Fatalf("route %q is not documented in OpenAPI", key)
		}
	}
	for key := range documented {
		if _, ok := implemented[key]; !ok {
			t.Fatalf("documented operation %q is not implemented", key)
		}
	}

	// Management endpoints must document authentication failures.
	for path, pathItem := range document.Paths {
		if !strings.HasPrefix(path, "/management/") {
			continue
		}
		for method, raw := range pathItem {
			switch method {
			case "get", "post", "put", "patch", "delete":
			default:
				continue
			}
			var operation openAPIOperation
			if err := json.Unmarshal(raw, &operation); err != nil {
				t.Fatal(err)
			}
			if _, ok := operation.Responses["401"]; !ok {
				t.Fatalf("%s %s does not document 401", strings.ToUpper(method), path)
			}
		}
	}
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func TestJSONSchemas(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "schemas", "*.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 5 {
		t.Fatalf("expected the canonical schemas, found %d", len(files))
	}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(body, &schema); err != nil {
			t.Fatalf("%s is not valid JSON: %v", file, err)
		}
		for _, key := range []string{"$schema", "title", "type"} {
			if schema[key] == nil {
				t.Fatalf("%s misses %q", file, key)
			}
		}
	}

	var siteCreate map[string]any
	if err := json.Unmarshal(repoFile(t, "schemas", "site-create.schema.json"), &siteCreate); err != nil {
		t.Fatal(err)
	}
	if siteCreate["additionalProperties"] != false {
		t.Fatal("site create schema must reject unknown fields")
	}
	required, _ := siteCreate["required"].([]any)
	if len(required) != 2 {
		t.Fatalf("site create required = %v", required)
	}

	var sitePatch map[string]any
	if err := json.Unmarshal(repoFile(t, "schemas", "site-patch.schema.json"), &sitePatch); err != nil {
		t.Fatal(err)
	}
	properties, _ := sitePatch["properties"].(map[string]any)
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "name,slug" {
		t.Fatalf("site patch may only change name/slug, got %v", keys)
	}
	if sitePatch["additionalProperties"] != false {
		t.Fatal("site patch must reject unknown fields")
	}

	var errorSchema map[string]any
	if err := json.Unmarshal(repoFile(t, "schemas", "error.schema.json"), &errorSchema); err != nil {
		t.Fatal(err)
	}
	envelopeProperties, _ := errorSchema["properties"].(map[string]any)
	errorProperty, _ := envelopeProperties["error"].(map[string]any)
	errorRequired, _ := errorProperty["required"].([]any)
	joined := ""
	for _, item := range errorRequired {
		joined += item.(string) + ","
	}
	if !strings.Contains(joined, "code") || !strings.Contains(joined, "message") || !strings.Contains(joined, "request_id") {
		t.Fatalf("error envelope required = %v", errorRequired)
	}
}

// TestSiteResponseMatchesSchema proves the JSON returned by the API uses exactly
// the documented fields.
func TestSiteResponseMatchesSchema(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()
	site := h.createSite(adminToken, "Contract Site", "contract-site")

	var schema struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(repoFile(t, "schemas", "site.schema.json"), &schema); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(site)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}

	for _, required := range schema.Required {
		if _, ok := fields[required]; !ok {
			t.Fatalf("response misses documented field %q", required)
		}
	}
	for field := range fields {
		if _, ok := schema.Properties[field]; !ok {
			t.Fatalf("response field %q is not documented in the schema", field)
		}
	}

	// Health and readiness responses are documented inline; verify their shape.
	health := h.request(http.MethodGet, managementHost, "/healthz", nil)
	var healthBody map[string]string
	health.decode(t, &healthBody)
	if healthBody["status"] != "ok" {
		t.Fatalf("health body = %v", healthBody)
	}
}
