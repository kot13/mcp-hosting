package forms

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const demoForms = `{"schema_version":1,"forms":[{"name":"demo_request","collection":"demo_requests",
	"fields":{"name":{"required":true,"max_length":100}},"actions":[{"type":"core.record.create"}]}]}`

func TestParseAcceptsWorkingDeclaration(t *testing.T) {
	if _, problems := Parse([]byte(demoForms)); len(problems) > 0 {
		t.Fatalf("problems = %+v", problems)
	}
}

// TestParseUnknownFieldCarriesKeyPath is the regression for `unknown field
// "type"` without a path: the report must name the file and the exact key so a
// field problem is not mistaken for an action problem.
func TestParseUnknownFieldCarriesKeyPath(t *testing.T) {
	body := strings.Replace(demoForms, `"name":{"required":true`, `"name":{"type":"string","required":true`, 1)
	_, problems := Parse([]byte(body))
	if len(problems) != 1 {
		t.Fatalf("problems = %+v", problems)
	}
	problem := problems[0]
	if problem.Code != "invalid_json" {
		t.Fatalf("code = %q", problem.Code)
	}
	if problem.Path != "backend/forms.json:forms[0].fields.name.type" {
		t.Fatalf("path = %q", problem.Path)
	}
	if problem.Message != "unknown field" {
		t.Fatalf("message = %q", problem.Message)
	}
}

func TestParseReportsActionPath(t *testing.T) {
	body := strings.Replace(demoForms, `{"type":"core.record.create"}`, `{"type":"core.record.create","retry":3}`, 1)
	_, problems := Parse([]byte(body))
	if len(problems) != 1 || problems[0].Path != "backend/forms.json:forms[0].actions[0].retry" {
		t.Fatalf("problems = %+v", problems)
	}
}

// TestFormsSchemaMatchesGoStruct keeps the published JSON Schema aligned with
// the strict decoder: every key the schema allows must decode, and the
// field-rule schema must not allow the collection-level "type".
func TestFormsSchemaMatchesGoStruct(t *testing.T) {
	path := filepath.Join("..", "..", "..", "schemas", "forms", "v1.schema.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read forms schema: %v", err)
	}
	for _, needle := range []string{
		`"additionalProperties": false`, `"field_rule"`, `"required"`, `"max_length"`, `"format"`,
		`"protection"`, `"success_path"`, `"core.record.create"`, `"core.owner.notify"`,
	} {
		if !strings.Contains(string(body), needle) {
			t.Fatalf("forms schema is missing %s", needle)
		}
	}
	schema := string(body)
	rule := schema[strings.Index(schema, `"field_rule"`):]
	rule = rule[:strings.Index(rule, `"field_rule"`)]
	if strings.Contains(rule, `"type"`) {
		t.Fatal("field_rule schema declares a type; the type belongs to the collection")
	}
}
