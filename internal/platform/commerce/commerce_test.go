package commerce

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/schemacontract"
)

const testDeclaration = `{
  "schema_version":1,"currency":"RUB",
  "catalog":{"collection":"products","fields":{"title":"name","price_minor":"price","available":"active"}},
  "cart":{"ttl_days":30,"quantity_scale":3,"max_quantity":"1000.000"},
  "checkout":{"fields":[{"name":"name","type":"string","required":true},{"name":"phone","type":"phone","required":true}]}
}`

func TestParseAndValidateDeclaration(t *testing.T) {
	def, problems := Parse([]byte(testDeclaration))
	if len(problems) != 0 {
		t.Fatalf("valid declaration rejected: %v", problems)
	}
	if def.Cart.QuantityScale != 3 || def.Cart.TTLDays != 30 || def.MaxQuantityUnits() != 1_000_000 {
		t.Fatalf("defaults were not normalized: %+v", def.Cart)
	}
	_, problems = Parse([]byte(strings.Replace(testDeclaration, `"currency":"RUB"`, `"currency":"rub"`, 1)))
	if len(problems) == 0 || problems[0].Path != File+":currency" {
		t.Fatalf("lowercase currency not rejected with path: %v", problems)
	}
	_, problems = Parse([]byte(strings.Replace(testDeclaration, `"schema_version":1`, `"schema_version":1,"unknown":true`, 1)))
	if len(problems) == 0 || !strings.HasPrefix(problems[0].Path, File+":") {
		t.Fatalf("unknown field not rejected with a path: %v", problems)
	}

	schema := &schemacontract.Schema{Collections: []schemacontract.Collection{{
		Name: "products",
		Fields: map[string]schemacontract.Field{
			"name": {Type: schemacontract.TypeString}, "price": {Type: schemacontract.TypeInteger},
			"active": {Type: schemacontract.TypeBoolean},
		},
		Access: schemacontract.Access{PublicRead: &schemacontract.PublicRead{Fields: []string{"name", "price", "active"}}},
	}}}
	if problems := ValidateAgainstSchema(def, schema.Collections); len(problems) != 0 {
		t.Fatalf("valid schema rejected: %v", problems)
	}
	schema.Collections[0].Access.PublicRead = nil
	if problems := ValidateAgainstSchema(def, schema.Collections); len(problems) == 0 {
		t.Fatal("catalog without public_read was accepted")
	}
}

func TestQuantityAndMoneyArithmetic(t *testing.T) {
	q, err := ParseQuantity(json.RawMessage(`"0.333"`), 3)
	if err != nil || q != 333 {
		t.Fatalf("decimal string: q=%d err=%v", q, err)
	}
	if _, err := ParseQuantity(json.RawMessage(`"0.3333"`), 3); err == nil {
		t.Fatal("quantity above configured scale accepted")
	}
	if _, err := ParseQuantity(json.RawMessage(`"0.5"`), 3); err != nil {
		t.Fatalf("valid fractional quantity rejected: %v", err)
	}
	if _, err := ParseQuantity(json.RawMessage(`"0.5"`), 0); err == nil {
		t.Fatal("fractional quantity accepted with zero scale")
	}
	if _, err := ParseQuantity(json.RawMessage(`1.25`), 3); err == nil {
		t.Fatal("binary-floating fractional JSON number accepted")
	}
	total, err := LineTotal(129900, 333, 3)
	if err != nil || total != 43257 {
		t.Fatalf("half-up rounding: total=%d err=%v", total, err)
	}
	if FormatQuantity(1000, 3) != "1.000" {
		t.Fatalf("fixed formatting: %s", FormatQuantity(1000, 3))
	}
	if _, err := LineTotal(MaxSafeJSONInteger, 10, 0); err == nil {
		t.Fatal("overflowing total accepted")
	}
}

func TestCustomerValidationAndFingerprint(t *testing.T) {
	def, problems := Parse([]byte(testDeclaration))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	values, err := ValidateCustomer(def, json.RawMessage(`{"name":"  Ada  ","phone":"+79991234567"}`))
	if err != nil || values["name"] != "Ada" {
		t.Fatalf("valid customer: %v %v", values, err)
	}
	if _, err := ValidateCustomer(def, json.RawMessage(`{"name":"Ada","phone":"+79991234567","extra":"x"}`)); err == nil {
		t.Fatal("unknown customer field accepted")
	}
	if _, err := ValidateCustomer(def, json.RawMessage(`{"name":"Ada","phone":"not a phone"}`)); err == nil {
		t.Fatal("invalid phone accepted")
	}
	first := def.Fingerprint()
	def.Cart.QuantityScale = 2
	if def.Fingerprint() == first {
		t.Fatal("changing quantity scale did not change the catalog fingerprint")
	}
	if !errors.Is(ErrNotActive, ErrNotActive) {
		t.Fatal("sentinel identity")
	}
}
