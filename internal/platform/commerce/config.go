// Package commerce implements the declarative Commerce module: a catalog
// projection over Data Engine, anonymous server-side carts, transactional
// checkout and order management. Bundle code is never executed here.
package commerce

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"mcp-hosting/internal/platform/jsonpath"
	"mcp-hosting/internal/platform/schemacontract"
)

const (
	// SchemaVersion is the only accepted backend/commerce.json version.
	SchemaVersion = 1
	// File is the fixed bundle-relative declaration path.
	File = "backend/commerce.json"

	DefaultTTLDays         = 30
	MaxTTLDays             = 365
	MaxQuantityScale       = 6
	DefaultMaxQuantity     = "1000"
	MaxQuantityWhole       = 1_000_000_000
	MaxCartItems           = 50
	MaxCheckoutFields      = 32
	MaxSafeJSONInteger     = int64(1<<53 - 1)
	MaxCheckoutStringBytes = 1000
	MaxCheckoutTextBytes   = 10000
)

var (
	ErrInvalidDeclaration = errors.New("commerce: invalid declaration")
	namePattern           = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	currencyPattern       = regexp.MustCompile(`^[A-Z]{3}$`)
	fieldNamePattern      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	phonePattern          = regexp.MustCompile(`^\+?[0-9][0-9 ()-]{3,31}$`)
)

// Definition is a parsed backend/commerce.json document.
type Definition struct {
	SchemaVersion int      `json:"schema_version"`
	Currency      string   `json:"currency"`
	Catalog       Catalog  `json:"catalog"`
	Cart          Cart     `json:"cart"`
	Checkout      Checkout `json:"checkout"`
}

// Catalog selects one collections collection and the semantic fields exposed
// by Commerce. external_id is descriptive only; product_id is the record id.
type Catalog struct {
	Collection string        `json:"collection"`
	Fields     CatalogFields `json:"fields"`
}

// CatalogFields maps semantic Commerce fields to collection fields.
type CatalogFields struct {
	Title      string `json:"title"`
	PriceMinor string `json:"price_minor"`
	Image      string `json:"image,omitempty"`
	Available  string `json:"available"`
	ExternalID string `json:"external_id,omitempty"`
}

// Cart configures expiry and exact quantity precision.
type Cart struct {
	TTLDays       int    `json:"ttl_days,omitempty"`
	QuantityScale int    `json:"quantity_scale,omitempty"`
	MaxQuantity   string `json:"max_quantity,omitempty"`
}

// Checkout is the ordered set of fields shown by a storefront.
type Checkout struct {
	Fields []CheckoutField `json:"fields"`
}

// CheckoutField validates one customer input. It carries no HTML, regex or
// client-side expression.
type CheckoutField struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Required  bool   `json:"required,omitempty"`
	MaxLength int    `json:"max_length,omitempty"`
}

// Problem is a declaration or value validation issue with an exact key path.
type Problem struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) Error() string { return p.Code + " (" + p.Path + "): " + p.Message }

func declarationPath(key string) string {
	if key == "" {
		return File
	}
	return File + ":" + key
}

// Parse strictly decodes and normalizes the declaration. Missing cart limits
// receive defaults; all other unknown or unsupported values are rejected.
func Parse(body []byte) (Definition, []Problem) {
	var definition Definition
	if problem := jsonpath.Decode(body, File, "invalid_json", &definition); problem.Code != "" {
		return Definition{}, []Problem{{Code: problem.Code, Path: declarationPath(problem.Path), Message: problem.Message}}
	}
	if definition.SchemaVersion != SchemaVersion {
		return Definition{}, []Problem{{Code: "unsupported_version", Path: File + ":schema_version", Message: "only schema_version 1 is supported"}}
	}
	if definition.Cart.TTLDays == 0 {
		definition.Cart.TTLDays = DefaultTTLDays
	}
	if definition.Cart.QuantityScale == 0 {
		definition.Cart.QuantityScale = 0
	}
	if strings.TrimSpace(definition.Cart.MaxQuantity) == "" {
		definition.Cart.MaxQuantity = DefaultMaxQuantity
	}
	var problems []Problem
	if !currencyPattern.MatchString(definition.Currency) {
		problems = append(problems, Problem{Code: "invalid_currency", Path: File + ":currency", Message: "currency must be a three-letter uppercase ISO 4217 code"})
	}
	if !namePattern.MatchString(definition.Catalog.Collection) {
		problems = append(problems, Problem{Code: "invalid_catalog_collection", Path: File + ":catalog.collection", Message: "catalog collection must be a collection slug"})
	}
	if definition.Catalog.Fields.Title == "" {
		problems = append(problems, Problem{Code: "catalog_field_required", Path: File + ":catalog.fields.title", Message: "title mapping is required"})
	}
	if definition.Catalog.Fields.PriceMinor == "" {
		problems = append(problems, Problem{Code: "catalog_field_required", Path: File + ":catalog.fields.price_minor", Message: "price_minor mapping is required"})
	}
	if definition.Catalog.Fields.Available == "" {
		problems = append(problems, Problem{Code: "catalog_field_required", Path: File + ":catalog.fields.available", Message: "available mapping is required"})
	}
	if definition.Cart.TTLDays < 1 || definition.Cart.TTLDays > MaxTTLDays {
		problems = append(problems, Problem{Code: "invalid_ttl_days", Path: File + ":cart.ttl_days", Message: fmt.Sprintf("ttl_days must be between 1 and %d", MaxTTLDays)})
	}
	if definition.Cart.QuantityScale < 0 || definition.Cart.QuantityScale > MaxQuantityScale {
		problems = append(problems, Problem{Code: "invalid_quantity_scale", Path: File + ":cart.quantity_scale", Message: fmt.Sprintf("quantity_scale must be between 0 and %d", MaxQuantityScale)})
	}
	if definition.Cart.QuantityScale >= 0 {
		if _, err := parseDecimal(definition.Cart.MaxQuantity, definition.Cart.QuantityScale); err != nil {
			problems = append(problems, Problem{Code: "invalid_max_quantity", Path: File + ":cart.max_quantity", Message: "max_quantity must be a positive decimal with quantity_scale precision"})
		} else if units, _ := parseDecimal(definition.Cart.MaxQuantity, definition.Cart.QuantityScale); units > MaxQuantityWhole*power10(definition.Cart.QuantityScale) {
			problems = append(problems, Problem{Code: "max_quantity_too_large", Path: File + ":cart.max_quantity", Message: "max_quantity exceeds the platform bound"})
		}
	}
	if len(definition.Checkout.Fields) == 0 {
		problems = append(problems, Problem{Code: "checkout_fields_required", Path: File + ":checkout.fields", Message: "at least one checkout field is required"})
	}
	if len(definition.Checkout.Fields) > MaxCheckoutFields {
		problems = append(problems, Problem{Code: "too_many_checkout_fields", Path: File + ":checkout.fields", Message: "too many checkout fields"})
	}
	seen := map[string]struct{}{}
	for index := range definition.Checkout.Fields {
		field := &definition.Checkout.Fields[index]
		path := fmt.Sprintf("%s:checkout.fields[%d]", File, index)
		if !fieldNamePattern.MatchString(field.Name) {
			problems = append(problems, Problem{Code: "invalid_field_name", Path: path + ".name", Message: "field name must be a lowercase identifier"})
		}
		if _, duplicate := seen[field.Name]; duplicate {
			problems = append(problems, Problem{Code: "duplicate_field_name", Path: path + ".name", Message: "checkout field names must be unique"})
		}
		seen[field.Name] = struct{}{}
		if field.MaxLength == 0 {
			switch field.Type {
			case "string":
				field.MaxLength = MaxCheckoutStringBytes
			case "text":
				field.MaxLength = MaxCheckoutTextBytes
			case "phone":
				field.MaxLength = 32
			case "email":
				field.MaxLength = 254
			}
		}
		switch field.Type {
		case "string", "text", "phone", "email":
		default:
			problems = append(problems, Problem{Code: "invalid_field_type", Path: path + ".type", Message: "supported types are string, text, phone and email"})
		}
		limit := MaxCheckoutTextBytes
		if field.Type == "string" {
			limit = MaxCheckoutStringBytes
		} else if field.Type == "phone" {
			limit = 32
		} else if field.Type == "email" {
			limit = 254
		}
		if field.MaxLength <= 0 || field.MaxLength > limit {
			problems = append(problems, Problem{Code: "invalid_max_length", Path: path + ".max_length", Message: fmt.Sprintf("max_length must be between 1 and %d", limit)})
		}
	}
	return definition, problems
}

// ValidateAgainstSchema verifies catalog mappings and that every mapped field
// is part of the current public read allowlist. Commerce never bypasses the
// Data Engine public policy.
func ValidateAgainstSchema(definition Definition, collections []schemacontract.Collection) []Problem {
	byName := make(map[string]*schemacontract.Collection, len(collections))
	for index := range collections {
		byName[collections[index].Name] = &collections[index]
	}
	collection, ok := byName[definition.Catalog.Collection]
	if !ok {
		return []Problem{{Code: "unknown_collection", Path: File + ":catalog.collection", Message: "collection is not declared in the effective schema"}}
	}
	var problems []Problem
	if collection.Access.PublicRead == nil || len(collection.Access.PublicRead.Fields) == 0 {
		problems = append(problems, Problem{Code: "catalog_not_public", Path: File + ":catalog.collection", Message: "catalog collection must have an explicit public_read allowlist"})
	}
	public := map[string]struct{}{}
	if collection.Access.PublicRead != nil {
		for _, name := range collection.Access.PublicRead.Fields {
			public[name] = struct{}{}
		}
	}
	check := func(semantic, fieldName, expected string) {
		if fieldName == "" {
			return
		}
		field, exists := collection.Fields[fieldName]
		if !exists {
			problems = append(problems, Problem{Code: "unknown_field", Path: File + ":catalog.fields." + semantic, Message: "mapped collection field does not exist"})
			return
		}
		if _, allowed := public[fieldName]; !allowed {
			problems = append(problems, Problem{Code: "catalog_field_not_public", Path: File + ":catalog.fields." + semantic, Message: "mapped collection field is not publicly readable"})
		}
		switch expected {
		case "title":
			if field.Type != schemacontract.TypeString && field.Type != schemacontract.TypeText {
				problems = append(problems, Problem{Code: "incompatible_field_type", Path: File + ":catalog.fields." + semantic, Message: "title must be a string or text field"})
			}
		case "price":
			if field.Type != schemacontract.TypeInteger {
				problems = append(problems, Problem{Code: "incompatible_field_type", Path: File + ":catalog.fields." + semantic, Message: "price_minor must be an integer field"})
			}
		case "available":
			if field.Type != schemacontract.TypeBoolean {
				problems = append(problems, Problem{Code: "incompatible_field_type", Path: File + ":catalog.fields." + semantic, Message: "available must be a boolean field"})
			}
		case "image":
			if field.Type != schemacontract.TypeFile {
				problems = append(problems, Problem{Code: "incompatible_field_type", Path: File + ":catalog.fields." + semantic, Message: "image must be a file field"})
			}
		case "external_id":
			if field.Type != schemacontract.TypeString && field.Type != schemacontract.TypeInteger {
				problems = append(problems, Problem{Code: "incompatible_field_type", Path: File + ":catalog.fields." + semantic, Message: "external_id must be a string or integer field"})
			}
		}
	}
	check("title", definition.Catalog.Fields.Title, "title")
	check("price_minor", definition.Catalog.Fields.PriceMinor, "price")
	check("available", definition.Catalog.Fields.Available, "available")
	check("image", definition.Catalog.Fields.Image, "image")
	check("external_id", definition.Catalog.Fields.ExternalID, "external_id")
	return problems
}

// Fingerprint identifies the semantic catalog interpretation. A cart that was
// created under another interpretation is never silently repriced as new goods.
func (d Definition) Fingerprint() string {
	payload := struct {
		Collection string
		Fields     CatalogFields
		Scale      int
	}{d.Catalog.Collection, d.Catalog.Fields, d.Cart.QuantityScale}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (d Definition) MaxQuantityUnits() int64 {
	units, err := parseDecimal(d.Cart.MaxQuantity, d.Cart.QuantityScale)
	if err != nil {
		return 0
	}
	return units
}

func (d Definition) Field(name string) (CheckoutField, bool) {
	for _, field := range d.Checkout.Fields {
		if field.Name == name {
			return field, true
		}
	}
	return CheckoutField{}, false
}

// ValidateCustomer validates an untrusted checkout object and returns the
// normalized values. Unknown keys are rejected, not ignored.
func ValidateCustomer(d Definition, raw json.RawMessage) (map[string]string, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, errors.New("customer must be a JSON object")
	}
	for name := range object {
		if _, ok := d.Field(name); !ok {
			return nil, fmt.Errorf("unknown customer field %q", name)
		}
	}
	values := make(map[string]string, len(d.Checkout.Fields))
	for _, field := range d.Checkout.Fields {
		valueRaw, present := object[field.Name]
		if !present {
			if field.Required {
				return nil, fmt.Errorf("field %s is required", field.Name)
			}
			continue
		}
		var value string
		if err := json.Unmarshal(valueRaw, &value); err != nil {
			return nil, fmt.Errorf("field %s must be a string", field.Name)
		}
		value = strings.TrimSpace(value)
		if !utf8.ValidString(value) {
			return nil, fmt.Errorf("field %s is not valid UTF-8", field.Name)
		}
		if field.Type != "text" && strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("field %s must be a single line", field.Name)
		}
		if strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("field %s contains a forbidden character", field.Name)
		}
		if value == "" {
			if field.Required {
				return nil, fmt.Errorf("field %s is required", field.Name)
			}
			continue
		}
		if utf8.RuneCountInString(value) > field.MaxLength {
			return nil, fmt.Errorf("field %s is too long", field.Name)
		}
		switch field.Type {
		case "phone":
			if !phonePattern.MatchString(value) {
				return nil, fmt.Errorf("field %s is not a valid phone", field.Name)
			}
			digits := 0
			for _, r := range value {
				if r >= '0' && r <= '9' {
					digits++
				}
			}
			if digits < 5 {
				return nil, fmt.Errorf("field %s is not a valid phone", field.Name)
			}
		case "email":
			if !strings.Contains(value, "@") || strings.ContainsAny(value, "\r\n\t ") {
				return nil, fmt.Errorf("field %s is not a valid e-mail", field.Name)
			}
		}
		values[field.Name] = value
	}
	return values, nil
}

// ParseQuantity accepts a JSON integer for whole quantities and a decimal
// string for exact fractional quantities. A JSON fractional number is rejected:
// binary floating point is not an acceptable quantity representation.
func ParseQuantity(raw json.RawMessage, scale int) (int64, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0, errors.New("quantity is required")
	}
	if trimmed[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return 0, errors.New("quantity must be an integer or decimal string")
		}
		return parseDecimal(value, scale)
	}
	if !regexp.MustCompile(`^[0-9]+$`).MatchString(trimmed) {
		return 0, errors.New("quantity must be a whole JSON integer or a decimal string")
	}
	value, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || value <= 0 {
		return 0, errors.New("quantity must be positive")
	}
	for index := 0; index < scale; index++ {
		if value > (1<<62)/10 {
			return 0, errors.New("quantity exceeds the platform limit")
		}
		value *= 10
	}
	return checkQuantity(value, scale, 0)
}

func parseDecimal(value string, scale int) (int64, error) {
	if scale < 0 || scale > MaxQuantityScale {
		return 0, errors.New("invalid quantity scale")
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("quantity is empty")
	}
	if strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		return 0, errors.New("quantity must be positive")
	}
	whole, fraction, hasDot := strings.Cut(value, ".")
	if whole == "" || !regexp.MustCompile(`^[0-9]+$`).MatchString(whole) {
		return 0, errors.New("invalid decimal quantity")
	}
	if hasDot && (fraction == "" || len(fraction) > scale || !regexp.MustCompile(`^[0-9]+$`).MatchString(fraction)) {
		return 0, errors.New("quantity has more precision than quantity_scale")
	}
	if !hasDot {
		fraction = ""
	}
	normalized := whole + fraction + strings.Repeat("0", scale-len(fraction))
	units, err := strconv.ParseInt(normalized, 10, 64)
	if err != nil || units <= 0 {
		return 0, errors.New("quantity must be positive and in range")
	}
	return checkQuantity(units, scale, 0)
}

func checkQuantity(units int64, scale int, max int64) (int64, error) {
	if units <= 0 {
		return 0, errors.New("quantity must be positive")
	}
	if max > 0 && units > max {
		return 0, errors.New("quantity exceeds the limit")
	}
	hard := MaxQuantityWhole * power10(scale)
	if units > hard {
		return 0, errors.New("quantity exceeds the platform limit")
	}
	return units, nil
}

// FormatQuantity renders fixed-precision decimal text without floating point.
func FormatQuantity(units int64, scale int) string {
	if scale <= 0 {
		return strconv.FormatInt(units, 10)
	}
	sign := ""
	if units < 0 {
		sign = "-"
		units = -units
	}
	text := strconv.FormatInt(units, 10)
	if len(text) <= scale {
		text = strings.Repeat("0", scale-len(text)+1) + text
	}
	return sign + text[:len(text)-scale] + "." + text[len(text)-scale:]
}

func power10(scale int) int64 {
	value := int64(1)
	for index := 0; index < scale; index++ {
		value *= 10
	}
	return value
}

// LineTotal applies the specified half-up rounding to the exact rational
// product of a server-read price and an exact quantity.
func LineTotal(priceMinor, quantityUnits int64, scale int) (int64, error) {
	if priceMinor < 0 || quantityUnits <= 0 || scale < 0 || scale > MaxQuantityScale {
		return 0, errors.New("invalid price or quantity")
	}
	denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	product := new(big.Int).Mul(big.NewInt(priceMinor), big.NewInt(quantityUnits))
	half := new(big.Int).Quo(new(big.Int).Set(denominator), big.NewInt(2))
	product.Add(product, half)
	total := new(big.Int).Quo(product, denominator)
	if !total.IsInt64() || total.Int64() > MaxSafeJSONInteger {
		return 0, errors.New("order total exceeds the safe JSON integer range")
	}
	return total.Int64(), nil
}
