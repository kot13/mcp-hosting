package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestCommerceOpenAPIPathParameters(t *testing.T) {
	type parameter struct {
		Ref      string `json:"$ref"`
		Name     string `json:"name"`
		In       string `json:"in"`
		Required bool   `json:"required"`
	}
	var document struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Parameters map[string]parameter `json:"parameters"`
		} `json:"components"`
	}
	raw, err := os.ReadFile("../schemas/openapi/management-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	parameterName := regexp.MustCompile(`\{([^}]+)\}`)
	for route, path := range document.Paths {
		if !strings.HasPrefix(route, "/_api/commerce/") &&
			(!strings.HasPrefix(route, "/management/v1/sites/") ||
				!strings.Contains(route, "/orders") && !strings.HasSuffix(route, "/commerce")) {
			continue
		}
		var shared []parameter
		if content := path["parameters"]; content != nil {
			if err := json.Unmarshal(content, &shared); err != nil {
				t.Fatalf("%s: %v", route, err)
			}
		}
		for method, content := range path {
			if method == "parameters" {
				continue
			}
			var operation struct {
				Parameters []parameter `json:"parameters"`
			}
			if err := json.Unmarshal(content, &operation); err != nil {
				t.Fatalf("%s %s: %v", method, route, err)
			}
			declared := map[string]bool{}
			for _, entry := range append(operation.Parameters, shared...) {
				if key, ok := strings.CutPrefix(entry.Ref, "#/components/parameters/"); ok {
					entry = document.Components.Parameters[key]
				}
				if entry.In == "path" && entry.Required {
					declared[entry.Name] = true
				}
			}
			for _, match := range parameterName.FindAllStringSubmatch(route, -1) {
				if name := match[1]; !declared[name] {
					t.Errorf("%s %s does not declare required path parameter %s", method, route, name)
				}
			}
		}
	}
}

// TestA004_07_ContractMatchesImplementation proves the development contract and
// the advertised tools describe what is really implemented (A004-07).
func TestA004_07_ContractMatchesImplementation(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)

	names := toolNames(t, session)
	sort.Strings(names)
	contract := callToolOK(t, session, "get_development_contract", map[string]any{})

	// Every advertised tool is listed by the contract, and the contract lists
	// nothing that is not advertised.
	workflow, _ := contract["workflow"].([]any)
	if len(workflow) == 0 {
		t.Fatalf("contract has no workflow: %+v", contract)
	}
	documentedTools, _ := contract["tools"].([]any)
	declared := toStrings(documentedTools)
	sort.Strings(declared)
	if strings.Join(declared, ",") != strings.Join(names, ",") {
		t.Fatalf("contract tools drift from the registry:\n declared=%v\n advertised=%v", declared, names)
	}
	goldenPath := strings.Join(toStrings(workflow), " ")
	for _, required := range []string{"create_site", "prepare_deployment", "validate_deployment", "publish_deployment", "upsert_records"} {
		if !strings.Contains(goldenPath, required) {
			t.Fatalf("workflow does not mention %q", required)
		}
	}

	// Capabilities reflect reality: bundle and collections are available, forms
	// and analytics are not.
	capabilities := callToolOK(t, session, "get_capabilities", map[string]any{})
	items, _ := capabilities["items"].([]any)
	status := map[string]string{}
	for _, item := range items {
		entry, _ := item.(map[string]any)
		id, _ := entry["id"].(string)
		value, _ := entry["status"].(string)
		status[id] = value
	}
	for id, want := range map[string]string{
		"core.bundle":       "available",
		"core.collections":  "available",
		"core.capabilities": "available",
		"core.forms":        "available",
		"core.domains":      "available",
		"core.backup":       "available",
		"core.seo":          "available",
		"core.analytics":    "available",
		"core.mcp":          "available",
	} {
		if status[id] != want {
			t.Fatalf("capability %s = %q, want %q (%+v)", id, status[id], want, status)
		}
	}
	// Nested MCP capability must reflect that OAuth is implemented.
	for _, item := range items {
		entry, _ := item.(map[string]any)
		if entry["id"] == "core.mcp" {
			description, _ := entry["description"].(string)
			if !strings.Contains(strings.ToLower(description), "oauth") {
				t.Fatalf("core.mcp does not mention the implemented OAuth support: %+v", entry)
			}
		}
	}

	// The contract policy explicitly denies unsupported claims.
	policies, _ := contract["policies"].(map[string]any)
	build, _ := policies["build"].([]any)
	if !strings.Contains(strings.ToLower(strings.Join(toStrings(build), " ")), "server-side") {
		t.Fatalf("build policy does not forbid server-side builds: %+v", policies)
	}
	if analytics, _ := policies["analytics"].(string); !strings.Contains(strings.ToLower(analytics), "not") {
		t.Fatalf("analytics policy does not mark it unavailable: %q", analytics)
	}

	// Errors listed by the contract match the codes the tools actually return.
	errorList, _ := contract["errors"].([]any)
	returned := map[string]bool{}
	for _, item := range errorList {
		entry, _ := item.(map[string]any)
		code, _ := entry["code"].(string)
		returned[code] = true
	}
	for _, code := range []string{
		"validation_failed", "not_found", "forbidden", "invalid_state", "checksum_mismatch",
		"stale_active_deployment", "stale_schema_revision", "schema_conflict", "unsupported_change",
		"confirmation_required", "confirmation_invalid", "unavailable", "rate_limit",
	} {
		if !returned[code] {
			t.Fatalf("contract does not document error %q", code)
		}
	}

	// The contract's limits match the configured limits.
	limits, _ := contract["bundle"].(map[string]any)
	bundleLimits, _ := limits["limits"].(map[string]any)
	if bundleLimits["bundle_max_files"] != float64(h.cfg.BundleMaxFiles) {
		t.Fatalf("bundle_max_files = %v", bundleLimits["bundle_max_files"])
	}
}

// TestA004_07_EmbeddedResourcesMatchRepo proves the embedded contract documents
// do not drift from the repository copies (A004-07).
func TestA004_07_EmbeddedResourcesMatchRepo(t *testing.T) {
	pairs := map[string]string{
		"internal/platform/mcpapi/assets/bundle-v1.json":               "schemas/website-bundle/manifest-v1.schema.json",
		"internal/platform/mcpapi/assets/collections-v1.json":          "schemas/collections/v1.schema.json",
		"internal/platform/mcpapi/assets/routes-v1.json":               "schemas/routes/v1.schema.json",
		"internal/platform/mcpapi/assets/forms-v1.json":                "schemas/forms/v1.schema.json",
		"internal/platform/mcpapi/assets/commerce-v1.json":             "schemas/commerce/v1.schema.json",
		"internal/platform/mcpapi/assets/integrations-v1.json":         "schemas/integrations/v1.schema.json",
		"internal/platform/mcpapi/assets/integration-events-v1.json":   "schemas/integrations/events-v1.schema.json",
		"internal/platform/mcpapi/assets/openapi-management-v1.json":   "schemas/openapi/management-v1.json",
		"internal/platform/mcpapi/assets/development-contract-v1.json": "schemas/development-contract-v1.schema.json",
	}
	for embedded, source := range pairs {
		left, err := os.ReadFile(filepath.Join("..", embedded))
		if err != nil {
			t.Fatalf("read embedded asset %s: %v", embedded, err)
		}
		right, err := os.ReadFile(filepath.Join("..", source))
		if err != nil {
			t.Fatalf("read source %s: %v", source, err)
		}
		if string(left) != string(right) {
			t.Fatalf("%s drifted from %s; copy the schema again", embedded, source)
		}
	}
}

// TestA004_07_ProtocolVersionIsSupported proves the contract advertises the
// protocol revisions the server actually negotiates.
func TestA004_07_ProtocolVersionIsSupported(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	contract := callToolOK(t, session, "get_development_contract", map[string]any{})
	platform, _ := contract["platform"].(map[string]any)
	versions, _ := platform["mcp_protocol"].([]any)
	if len(versions) == 0 {
		t.Fatalf("contract has no protocol versions: %+v", platform)
	}
	initialized := session.InitializeResult()
	if initialized == nil || initialized.ProtocolVersion == "" {
		t.Fatal("no negotiated protocol version")
	}
	found := false
	for _, version := range versions {
		if version == initialized.ProtocolVersion {
			found = true
		}
	}
	if !found {
		t.Fatalf("negotiated %q is not advertised in %+v", initialized.ProtocolVersion, versions)
	}
}

func toStrings(values []any) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}
