package schemacontract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validSchema() string {
	return `{
		"schema_version": 1,
		"collections": [{
			"name": "products",
			"fields": {
				"title": {"type":"string","required":true,"max_length":200},
				"price": {"type":"decimal","scale":2},
				"stock": {"type":"integer","min":0},
				"published": {"type":"boolean","default":false},
				"meta": {"type":"json"},
				"photo": {"type":"file"}
			},
			"access": {"public_read": {"fields":["title","price"],"where":{"published":true},
				"filterable":["title"],"sortable":["price"]},"public_write":false}
		}]
	}`
}

func TestParseSchema(t *testing.T) {
	schema, problems := Parse([]byte(validSchema()))
	if len(problems) > 0 {
		t.Fatalf("valid schema rejected: %v", problems)
	}
	collection, ok := schema.Find("products")
	if !ok || len(collection.Fields) != 6 {
		t.Fatalf("collection = %+v", collection)
	}

	cases := map[string]struct {
		body string
		code string
	}{
		"wrong version":  {`{"schema_version":2,"collections":[]}`, "unsupported_schema_version"},
		"unknown field":  {`{"schema_version":1,"collections":[],"extra":1}`, "invalid_schema_json"},
		"reserved name":  {`{"schema_version":1,"collections":[{"name":"media","fields":{"a":{"type":"string"}},"access":{}}]}`, "reserved_collection_name"},
		"bad name":       {`{"schema_version":1,"collections":[{"name":"Products","fields":{"a":{"type":"string"}},"access":{}}]}`, "invalid_collection_name"},
		"system field":   {`{"schema_version":1,"collections":[{"name":"x","fields":{"id":{"type":"string"}},"access":{}}]}`, "reserved_field_name"},
		"unknown type":   {`{"schema_version":1,"collections":[{"name":"x","fields":{"a":{"type":"float"}},"access":{}}]}`, "unsupported_field_type"},
		"public write":   {`{"schema_version":1,"collections":[{"name":"x","fields":{"a":{"type":"string"}},"access":{"public_write":true}}]}`, "capability_unavailable"},
		"unknown public": {`{"schema_version":1,"collections":[{"name":"x","fields":{"a":{"type":"string"}},"access":{"public_read":{"fields":["b"]}}}]}`, "unknown_public_field"},
		"unknown filter": {`{"schema_version":1,"collections":[{"name":"x","fields":{"a":{"type":"string"}},"access":{"public_read":{"fields":["a"],"filterable":["z"]}}}]}`, "unknown_filterable_field"},
		"relation":       {`{"schema_version":1,"collections":[{"name":"x","fields":{"a":{"type":"relation","relation":"missing"}},"access":{}}]}`, "unknown_relation_target"},
		"duplicate":      {`{"schema_version":1,"collections":[{"name":"x","fields":{"a":{"type":"string"}},"access":{}},{"name":"x","fields":{"b":{"type":"string"}},"access":{}}]}`, "duplicate_collection"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, problems := Parse([]byte(testCase.body))
			if len(problems) == 0 {
				t.Fatal("schema accepted")
			}
			found := false
			for _, problem := range problems {
				if problem.Code == testCase.code {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected %q, got %+v", testCase.code, problems)
			}
		})
	}
}

func TestCoerceValues(t *testing.T) {
	stringField := Field{Type: TypeString, MaxLength: intPtr(5)}
	if _, problem := CoerceValue(stringField, json.RawMessage(`"abcdef"`)); problem == nil || problem.Code != "max_length_exceeded" {
		t.Fatalf("max_length: %+v", problem)
	}
	if _, problem := CoerceValue(stringField, json.RawMessage(`42`)); problem == nil || problem.Code != "invalid_type" {
		t.Fatalf("type: %+v", problem)
	}

	boolField := Field{Type: TypeBoolean}
	if _, problem := CoerceValue(boolField, json.RawMessage(`"true"`)); problem == nil {
		t.Fatal("string accepted as boolean")
	}
	value, problem := CoerceValue(boolField, json.RawMessage(`true`))
	if problem != nil || value.Store != int64(1) || value.API != true {
		t.Fatalf("boolean: %+v %+v", value, problem)
	}

	intField := Field{Type: TypeInteger, Min: numberPtr("0"), Max: numberPtr("100")}
	if _, problem := CoerceValue(intField, json.RawMessage(`-1`)); problem == nil || problem.Code != "min_violation" {
		t.Fatalf("min: %+v", problem)
	}
	if _, problem := CoerceValue(intField, json.RawMessage(`101`)); problem == nil || problem.Code != "max_violation" {
		t.Fatalf("max: %+v", problem)
	}
	if _, problem := CoerceValue(intField, json.RawMessage(`1.5`)); problem == nil {
		t.Fatal("fractional integer accepted")
	}

	requiredField := Field{Type: TypeString, Required: true}
	if _, problem := CoerceValue(requiredField, json.RawMessage(`null`)); problem == nil || problem.Code != "field_required" {
		t.Fatalf("required: %+v", problem)
	}
	optional := Field{Type: TypeString}
	value, problem = CoerceValue(optional, json.RawMessage(`null`))
	if problem != nil || value.Store != nil {
		t.Fatalf("optional null: %+v %+v", value, problem)
	}

	datetime := Field{Type: TypeDatetime}
	value, problem = CoerceValue(datetime, json.RawMessage(`"2026-11-25T10:00:00+03:00"`))
	if problem != nil || value.Store != "2026-11-25T07:00:00Z" {
		t.Fatalf("datetime normalization: %+v %+v", value, problem)
	}
	if _, problem := CoerceValue(datetime, json.RawMessage(`"2026-11-25"`)); problem == nil {
		t.Fatal("date accepted as datetime")
	}

	jsonField := Field{Type: TypeJSON}
	value, problem = CoerceValue(jsonField, json.RawMessage(`{"b":1,"a":{"c":2}}`))
	if problem != nil || value.Store != `{"a":{"c":2},"b":1}` {
		t.Fatalf("json canonicalization: %+v %+v", value, problem)
	}
	deep := strings.Repeat(`{"n":`, 9) + "1" + strings.Repeat("}", 9)
	if _, problem := CoerceValue(jsonField, json.RawMessage(deep)); problem == nil || problem.Code != "json_too_deep" {
		t.Fatalf("json depth: %+v", problem)
	}
}

func TestDecimal(t *testing.T) {
	field := Field{Type: TypeDecimal, Scale: intPtr(2)}
	cases := map[string]string{
		"0":     "0.00",
		"12":    "12.00",
		"-12.3": "-12.30",
		"0.005": "0.005",
	}
	cases["0.005"] = "" // 3 fractional digits at scale 2 must fail
	_ = cases
	ok := map[string]string{"0": "0.00", "12": "12.00", "-12.3": "-12.30", "7": "7.00"}
	for input, want := range ok {
		value, problem := CoerceValue(field, json.RawMessage(`"`+input+`"`))
		if problem != nil {
			t.Fatalf("%s: %+v", input, problem)
		}
		if value.Store != want {
			t.Fatalf("%s -> %v, want %v", input, value.Store, want)
		}
		if _, isString := value.API.(string); !isString {
			t.Fatalf("%s API type %T, decimals must be strings", input, value.API)
		}
	}
	if _, problem := CoerceValue(field, json.RawMessage(`"1.234"`)); problem == nil || problem.Code != "invalid_decimal_scale" {
		t.Fatalf("scale: %+v", problem)
	}
	if _, problem := CoerceValue(field, json.RawMessage(`"1.2.3"`)); problem == nil {
		t.Fatal("malformed decimal accepted")
	}

	zeroScale := Field{Type: TypeDecimal, Scale: intPtr(0)}
	if _, problem := CoerceValue(zeroScale, json.RawMessage(`"1.5"`)); problem == nil {
		t.Fatal("fractional value accepted at scale 0")
	}

	// Sort keys keep numeric order, unlike lexical text order.
	nine, _ := CoerceValue(field, json.RawMessage(`"9.00"`))
	ten, _ := CoerceValue(field, json.RawMessage(`"10.00"`))
	nineKey, okNine := nine.Sort.(int64)
	tenKey, okTen := ten.Sort.(int64)
	if !okNine || !okTen || nineKey >= tenKey {
		t.Fatalf("decimal sort keys are not numeric: %v %v", nine.Sort, ten.Sort)
	}
}

func TestDiffAndApply(t *testing.T) {
	current, problems := Parse([]byte(validSchema()))
	if len(problems) > 0 {
		t.Fatal(problems)
	}

	additive := strings.Replace(validSchema(),
		`"photo": {"type":"file"}`,
		`"photo": {"type":"file"}, "subtitle": {"type":"string"}, "sku": {"type":"string","unique":true}`, 1)
	desired, problems := Parse([]byte(additive))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	diff := DiffSchemas(current, desired)
	if !diff.Additive() || diff.Empty() {
		t.Fatalf("additive diff = %+v", diff)
	}
	if _, problems := ApplyAdditive(current, desired); len(problems) > 0 {
		t.Fatalf("ApplyAdditive: %v", problems)
	}

	destructive := strings.Replace(validSchema(), `"meta": {"type":"json"},`, "", 1)
	desired, problems = Parse([]byte(destructive))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	diff = DiffSchemas(current, desired)
	if diff.Additive() || len(diff.Destructive) == 0 {
		t.Fatalf("destructive diff = %+v", diff)
	}
	if _, problems := ApplyAdditive(current, desired); len(problems) == 0 {
		t.Fatal("destructive schema was accepted")
	}

	wider := strings.Replace(validSchema(), `"fields":["title","price"]`, `"fields":["title","price","stock"]`, 1)
	desired, problems = Parse([]byte(wider))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	diff = DiffSchemas(current, desired)
	if len(diff.AccessChanges) != 1 || diff.Additive() {
		t.Fatalf("access diff = %+v", diff)
	}

	// Explicit access change.
	updated, problem := ApplyAccess(current, "products", &PublicRead{Fields: []string{"title", "price", "stock"},
		Where: map[string]json.RawMessage{"published": json.RawMessage("true")}, Sortable: []string{"price"}})
	if problem != nil {
		t.Fatalf("ApplyAccess: %v", problem)
	}
	if updated.Collections[0].Access.PublicRead.Fields[2] != "stock" {
		t.Fatalf("access not applied: %+v", updated.Collections[0].Access.PublicRead)
	}
	if len(current.Collections[0].Access.PublicRead.Fields) != 2 {
		t.Fatalf("ApplyAccess mutated the input schema: %+v", current.Collections[0].Access.PublicRead.Fields)
	}
}

func TestCollectionsSchemaMatchesGoStruct(t *testing.T) {
	path := filepath.Join("..", "..", "..", "schemas", "collections", "v1.schema.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read collections schema: %v", err)
	}
	for _, needle := range []string{
		`"schema_version"`, `"collections"`, `"public_read"`, `"filterable"`, `"sortable"`,
		`"decimal"`, `"relation"`, `"scale"`, `"additionalProperties": false`,
	} {
		if !strings.Contains(string(body), needle) {
			t.Fatalf("collections schema is missing %s", needle)
		}
	}
	// Every Go field type must appear in the schema enum.
	var schema struct {
		Defs struct {
			Field struct {
				Properties struct {
					Type struct {
						Enum []string `json:"enum"`
					} `json:"type"`
				} `json:"properties"`
			} `json:"field"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(body, &schema); err != nil {
		t.Fatal(err)
	}
	declared := map[string]struct{}{}
	for _, value := range schema.Defs.Field.Properties.Type.Enum {
		declared[value] = struct{}{}
	}
	for _, value := range []string{TypeString, TypeText, TypeInteger, TypeDecimal, TypeBoolean, TypeDatetime, TypeJSON, TypeFile, TypeRelation} {
		if _, ok := declared[value]; !ok {
			t.Fatalf("schema enum is missing type %q", value)
		}
	}
}

func intPtr(value int) *int { return &value }

func numberPtr(value string) *json.Number {
	number := json.Number(value)
	return &number
}

// TestParseReportsKeyPath keeps configuration errors actionable: a mistyped or
// misplaced key names the exact collection field, not just the JSON file.
func TestParseReportsKeyPath(t *testing.T) {
	cases := map[string]struct{ path, message string }{
		`{"schema_version":1,"collections":[{"name":"c","fields":{"n":{"type":"string","max_lenght":10}}}]}`: {
			"collections[0].fields.n.max_lenght", "unknown field",
		},
		`{"schema_version":1,"collections":[{"name":"c","fields":{"n":{"type":"string","max_length":"10"}}}]}`: {
			"collections[0].fields.n.max_length", "expected an integer, got a string",
		},
		`{"schema_version":1,"collections":[{"name":"c","fields":{"p":{"type":"integer","min":0}}}]}`: {
			"", "", // declared as a number in the JSON Schema; still accepted
		},
	}
	for body, want := range cases {
		_, problems := Parse([]byte(body))
		if want.path == "" {
			if len(problems) > 0 {
				t.Fatalf("%s: problems = %+v", body, problems)
			}
			continue
		}
		if len(problems) != 1 || problems[0].Path != want.path || problems[0].Message != want.message {
			t.Fatalf("%s: problems = %+v", body, problems)
		}
	}
}
