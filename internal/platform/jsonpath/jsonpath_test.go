package jsonpath

import (
	"encoding/json"
	"testing"
)

// pathFixture mirrors the shape of backend/forms.json.
type pathFixture struct {
	SchemaVersion int `json:"schema_version"`
	Forms         []struct {
		Name    string                      `json:"name"`
		Fields  map[string]fieldRuleFixture `json:"fields"`
		Actions []struct {
			Type string `json:"type"`
		} `json:"actions"`
	} `json:"forms"`
}

type fieldRuleFixture struct {
	Required  bool `json:"required,omitempty"`
	MaxLength *int `json:"max_length,omitempty"`
}

func TestDecodeReportsKeyPaths(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantPath string
		wantMsg  string
	}{
		{
			name:     "unknown field in a field rule",
			body:     `{"schema_version":1,"forms":[{"name":"demo_request","fields":{"name":{"type":"string","required":true}},"actions":[{"type":"core.record.create"}]}]}`,
			wantPath: "forms[0].fields.name.type",
			wantMsg:  "unknown field",
		},
		{
			name:     "unknown field in the form itself",
			body:     `{"schema_version":1,"forms":[{"name":"a","unknown":1}]}`,
			wantPath: "forms[0].unknown",
			wantMsg:  "unknown field",
		},
		{
			name:     "unknown field inside an action",
			body:     `{"schema_version":1,"forms":[{"name":"a","actions":[{"type":"core.record.create","params":{}}]}]}`,
			wantPath: "forms[0].actions[0].params",
			wantMsg:  "unknown field",
		},
		{
			name:     "unknown field at the top level",
			body:     `{"schema_version":1,"extra":true}`,
			wantPath: "extra",
			wantMsg:  "unknown field",
		},
		{
			name:     "wrong value type",
			body:     `{"schema_version":1,"forms":[{"name":"a","fields":{"name":{"max_length":"100"}}}]}`,
			wantPath: "forms[0].fields.name.max_length",
			wantMsg:  "expected an integer, got a string",
		},
		{
			name:     "trailing comma",
			body:     `{"schema_version":1,"forms":[{"name":"a",}]}`,
			wantPath: "forms[0]",
			wantMsg:  "value is not valid JSON",
		},
		{
			name:     "unexpected end",
			body:     `{"schema_version":1,"forms":[{"name":"a"}`,
			wantPath: "forms[0]",
			wantMsg:  "unexpected end of JSON",
		},
		{
			name:    "not an object",
			body:    `[{"schema_version":1}]`,
			wantMsg: "declaration must contain exactly one JSON object",
		},
		{
			name:    "empty document",
			body:    "  \n",
			wantMsg: "declaration must contain exactly one JSON object",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var target pathFixture
			problem := Decode([]byte(testCase.body), "backend/forms.json", "invalid_json", &target)
			if problem.Code != "invalid_json" || problem.File != "backend/forms.json" {
				t.Fatalf("problem = %+v", problem)
			}
			if problem.Path != testCase.wantPath {
				t.Fatalf("path = %q, want %q (message %q)", problem.Path, testCase.wantPath, problem.Message)
			}
			if problem.Message != testCase.wantMsg {
				t.Fatalf("message = %q, want %q", problem.Message, testCase.wantMsg)
			}
		})
	}
}

func TestDecodeAcceptsValidDocument(t *testing.T) {
	var target pathFixture
	body := `{"schema_version":1,"forms":[{"name":"demo_request","fields":{"name":{"required":true,"max_length":100}},"actions":[{"type":"core.record.create"}]}]}`
	if problem := Decode([]byte(body), "backend/forms.json", "invalid_json", &target); problem.Code != "" {
		t.Fatalf("valid declaration rejected: %+v", problem)
	}
	if len(target.Forms) != 1 || target.Forms[0].Fields["name"].MaxLength == nil || *target.Forms[0].Fields["name"].MaxLength != 100 {
		t.Fatalf("decoded = %+v", target)
	}
}

// TestDecodeNeverEchoesValues proves declaration values are not
// reflected back in error messages (they are untrusted input).
func TestDecodeNeverEchoesValues(t *testing.T) {
	body := `{"schema_version":"<script>alert(1)</script>","forms":[]}`
	var target pathFixture
	problem := Decode([]byte(body), "backend/forms.json", "invalid_json", &target)
	if problem.Path != "schema_version" {
		t.Fatalf("path = %q", problem.Path)
	}
	if problem.Message != "expected an integer, got a string" {
		t.Fatalf("message = %q", problem.Message)
	}
}

func TestDecodeAcceptsTrailingSupportingNumbers(t *testing.T) {
	type field struct {
		Min *json.Number `json:"min,omitempty"`
	}
	type doc struct {
		Fields map[string]field `json:"fields"`
	}
	var target doc
	if problem := Decode([]byte(`{"fields":{"p":{"min":0}}}`), "backend/collections.json", "invalid_schema_json", &target); problem.Code != "" {
		t.Fatalf("declared number rejected: %+v", problem)
	}
	problem := Decode([]byte(`{"fields":{"p":{"min":"0"}}}`), "backend/collections.json", "invalid_schema_json", &target)
	if problem.Path != "fields.p.min" || problem.Message != "expected a number, got a string" {
		t.Fatalf("problem = %+v", problem)
	}
}
