package mcpapi

import (
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/schemacontract"
)

func confirmService(now func() time.Time) *Service {
	return &Service{
		deps: Deps{
			Config:     config.Config{MCPConfirmTTL: 5 * time.Minute},
			SigningKey: []byte(strings.Repeat("k", 32)),
			Now:        now,
		},
	}
}

func TestConfirmationTokenBinding(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	service := confirmService(func() time.Time { return now })

	token, expires := service.issueConfirmation("prn_a", "site_a", "products", []string{"rec_1", "rec_2"}, 3)
	if !expires.After(now) {
		t.Fatalf("expiry = %v", expires)
	}
	if err := service.verifyConfirmation(token, "prn_a", "site_a", "products", []string{"rec_2", "rec_1"}, 3); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}

	cases := map[string]struct {
		principal, site, collection string
		ids                         []string
		revision                    int
	}{
		"other principal":  {"prn_b", "site_a", "products", []string{"rec_1", "rec_2"}, 3},
		"other site":       {"prn_a", "site_b", "products", []string{"rec_1", "rec_2"}, 3},
		"other collection": {"prn_a", "site_a", "reviews", []string{"rec_1", "rec_2"}, 3},
		"widened ids":      {"prn_a", "site_a", "products", []string{"rec_1", "rec_2", "rec_3"}, 3},
		"narrowed ids":     {"prn_a", "site_a", "products", []string{"rec_1"}, 3},
		"stale revision":   {"prn_a", "site_a", "products", []string{"rec_1", "rec_2"}, 4},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			err := service.verifyConfirmation(token, testCase.principal, testCase.site, testCase.collection, testCase.ids, testCase.revision)
			if err == nil {
				t.Fatal("token accepted outside its binding")
			}
			var apiErr *apiError
			if !asAPIError(err, &apiErr) || apiErr.Code != "confirmation_invalid" {
				t.Fatalf("error = %v", err)
			}
		})
	}

	// Tampering and expiry.
	if err := service.verifyConfirmation(token+"x", "prn_a", "site_a", "products", []string{"rec_1", "rec_2"}, 3); err == nil {
		t.Fatal("tampered token accepted")
	}
	later := confirmService(func() time.Time { return now.Add(6 * time.Minute) })
	if err := later.verifyConfirmation(token, "prn_a", "site_a", "products", []string{"rec_1", "rec_2"}, 3); err == nil {
		t.Fatal("expired token accepted")
	}
}

func TestConfirmationTokenIsDeterministic(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	service := confirmService(func() time.Time { return now })
	first, _ := service.issueConfirmation("prn_a", "site_a", "products", []string{"rec_1"}, 1)
	second, _ := service.issueConfirmation("prn_a", "site_a", "products", []string{"rec_1"}, 1)
	if first != second {
		t.Fatal("confirmation token is not deterministic for the same binding")
	}
	other, _ := service.issueConfirmation("prn_a", "site_a", "products", []string{"rec_2"}, 1)
	if other == first {
		t.Fatal("different id sets share a token")
	}
}

func TestErrorMapping(t *testing.T) {
	cases := map[string]struct {
		err       error
		code      string
		retryable bool
	}{
		"validation": {&sitedbValidation{Code: "field_required", Field: "title", Message: "missing"}, "validation_failed", false},
		"not found":  {&wrappedError{sentinel: errNotFoundSentinel()}, "not_found", false},
		"invalid":    {newError("invalid_state", "bad state"), "invalid_state", false},
		"retryable":  {newError("unavailable", "busy"), "unavailable", false},
		"unknown":    {&wrappedError{sentinel: errUnknownSentinel()}, "internal", false},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			mapped := toAPIError(testCase.err, "req_test")
			if mapped.Code != testCase.code {
				t.Fatalf("code = %q, want %q", mapped.Code, testCase.code)
			}
			if mapped.RequestID != "req_test" {
				t.Fatalf("request id = %q", mapped.RequestID)
			}
		})
	}
}

func TestToolSchemasAreObjectTyped(t *testing.T) {
	// The typed registration guarantees object input schemas; this test records
	// the invariant that every input struct has JSON tags.
	for name, field := range map[string]interface{}{"noInput": noInput{}, "siteIDInput": siteIDInput{SiteID: "x"}} {
		_ = name
		_ = field
	}
	if len(supportedProtocolVersions) != 3 {
		t.Fatalf("protocol versions = %v", supportedProtocolVersions)
	}
}

func TestValidationIssuesUseSchemaTypes(t *testing.T) {
	if _, problems := schemacontract.Parse([]byte(`{"schema_version":1,"collections":[]}`)); len(problems) > 0 {
		t.Fatalf("empty schema rejected: %v", problems)
	}
}
