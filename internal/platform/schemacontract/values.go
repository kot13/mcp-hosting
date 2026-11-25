package schemacontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Value is a validated field value ready for storage and API output.
type Value struct {
	// Store is the SQLite representation (string, int64, nil, or bool as int64).
	Store any
	// API is the JSON representation returned by the API.
	API any
	// Sort is the optional sort key for values that cannot be compared as text
	// (decimal and datetime use text; decimal additionally uses a numeric key).
	Sort any
}

// DecimalScale returns the effective scale of a decimal field.
func DecimalScale(field Field) int {
	if field.Scale != nil {
		return *field.Scale
	}
	return 2
}

var decimalPattern = regexp.MustCompile(`^-?\d{1,18}(\.\d{1,9})?$`)

// CoerceValue validates a raw JSON value against a field and normalizes it.
func CoerceValue(field Field, raw json.RawMessage) (Value, *Error) {
	if len(raw) == 0 || string(raw) == "null" {
		if field.Required {
			return Value{}, &Error{Code: "field_required", Message: "field is required and cannot be null"}
		}
		return Value{Store: nil, API: nil}, nil
	}
	switch field.Type {
	case TypeString, TypeText:
		return coerceString(field, raw)
	case TypeInteger:
		return coerceInteger(field, raw)
	case TypeDecimal:
		return coerceDecimal(field, raw)
	case TypeBoolean:
		return coerceBoolean(raw)
	case TypeDatetime:
		return coerceDatetime(raw)
	case TypeJSON:
		return coerceJSON(raw)
	case TypeFile:
		return coerceIdentifier(field, raw, "invalid_media_id")
	case TypeRelation:
		return coerceIdentifier(field, raw, "invalid_relation")
	default:
		return Value{}, &Error{Code: "unsupported_field_type", Message: "unknown field type " + field.Type}
	}
}

func coerceString(field Field, raw json.RawMessage) (Value, *Error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return Value{}, &Error{Code: "invalid_type", Message: "expected a JSON string"}
	}
	if !utf8.ValidString(value) {
		return Value{}, &Error{Code: "invalid_utf8", Message: "string is not valid UTF-8"}
	}
	if strings.ContainsRune(value, 0) {
		return Value{}, &Error{Code: "invalid_string", Message: "NUL characters are not allowed"}
	}
	limit := DefaultStringMaxLength
	if field.Type == TypeText {
		limit = DefaultTextMaxLength
	}
	if field.MaxLength != nil {
		limit = *field.MaxLength
	}
	if utf8.RuneCountInString(value) > limit {
		return Value{}, &Error{Code: "max_length_exceeded", Message: fmt.Sprintf("string exceeds %d characters", limit)}
	}
	for _, r := range value {
		if r < 0x20 && r != '\n' && r != '\t' && r != '\r' {
			return Value{}, &Error{Code: "invalid_string", Message: "control characters are not allowed"}
		}
	}
	return Value{Store: value, API: value}, nil
}

func coerceInteger(field Field, raw json.RawMessage) (Value, *Error) {
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return Value{}, &Error{Code: "invalid_type", Message: "expected an integer"}
	}
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return Value{}, &Error{Code: "invalid_type", Message: "expected an integer, got a fractional number"}
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return Value{}, &Error{Code: "invalid_integer", Message: "integer is out of the 64-bit range"}
	}
	if problem := checkNumberBounds(field, big.NewInt(value)); problem != nil {
		return Value{}, problem
	}
	return Value{Store: value, API: value, Sort: value}, nil
}

func coerceDecimal(field Field, raw json.RawMessage) (Value, *Error) {
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return Value{}, &Error{Code: "invalid_type", Message: "expected a decimal number or decimal string"}
	}
	return coerceDecimalString(field, number.String())
}

// coerceDecimalString parses a canonical decimal string. Strings are accepted
// so agents can avoid float rounding on the wire.
func coerceDecimalString(field Field, text string) (Value, *Error) {
	text = strings.TrimSpace(text)
	scale := DecimalScale(field)
	if !decimalPattern.MatchString(text) {
		return Value{}, &Error{Code: "invalid_decimal", Message: "expected a decimal with at most 18 integer and 9 fractional digits"}
	}
	negative := strings.HasPrefix(text, "-")
	unsigned := strings.TrimPrefix(text, "-")
	integerPart, fractionPart, hasFraction := strings.Cut(unsigned, ".")
	if hasFraction && len(fractionPart) > scale {
		return Value{}, &Error{Code: "invalid_decimal_scale",
			Message: fmt.Sprintf("value has more than %d fractional digits; rounding is not performed", scale)}
	}
	if !hasFraction {
		fractionPart = ""
	}
	for len(fractionPart) < scale {
		fractionPart += "0"
	}
	canonical := integerPart
	if scale > 0 {
		canonical = integerPart + "." + fractionPart
	} else if hasFraction && strings.Trim(fractionPart, "0") != "" {
		return Value{}, &Error{Code: "invalid_decimal_scale", Message: "value has fractional digits but scale is 0"}
	}
	canonical = strings.TrimLeft(canonical, "0")
	if canonical == "" || strings.HasPrefix(canonical, ".") {
		canonical = "0" + canonical
	}
	if negative {
		canonical = "-" + canonical
	}
	if strings.HasPrefix(canonical, "-0") && strings.Trim(canonical[2:], "0.") == "" {
		canonical = strings.TrimPrefix(canonical, "-")
	}

	// Numeric sort key: signed scaled integer.
	digits := strings.ReplaceAll(strings.TrimPrefix(canonical, "-"), ".", "")
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		digits = "0"
	}
	scaled := new(big.Int)
	if _, ok := scaled.SetString(digits, 10); !ok {
		return Value{}, &Error{Code: "invalid_decimal", Message: "decimal could not be parsed"}
	}
	if strings.HasPrefix(canonical, "-") {
		scaled.Neg(scaled)
	}
	if problem := checkNumberBoundsDecimal(field, scaled, scale); problem != nil {
		return Value{}, problem
	}
	// Sort key is int64; values beyond int64 are rejected by the scale/range
	// limits (18 integer digits + 9 fractional exceeds int64, so clamp via
	// string comparison fallback).
	var sortKey any = canonical
	if scaled.IsInt64() {
		sortKey = scaled.Int64()
	}
	return Value{Store: canonical, API: canonical, Sort: sortKey}, nil
}

func checkNumberBounds(field Field, value *big.Int) *Error {
	if field.Min != nil && compareDecimalToNumber(value, 0, field.Min.String()) < 0 {
		return &Error{Code: "min_violation", Message: "value is below the configured minimum"}
	}
	if field.Max != nil && compareDecimalToNumber(value, 0, field.Max.String()) > 0 {
		return &Error{Code: "max_violation", Message: "value is above the configured maximum"}
	}
	return nil
}

func checkNumberBoundsDecimal(field Field, scaled *big.Int, scale int) *Error {
	if field.Min != nil && compareDecimalToNumber(scaled, scale, field.Min.String()) < 0 {
		return &Error{Code: "min_violation", Message: "value is below the configured minimum"}
	}
	if field.Max != nil && compareDecimalToNumber(scaled, scale, field.Max.String()) > 0 {
		return &Error{Code: "max_violation", Message: "value is above the configured maximum"}
	}
	return nil
}

// compareDecimalToNumber compares scaled/10^scale with a decimal string bound.
func compareDecimalToNumber(scaled *big.Int, scale int, bound string) int {
	boundValue, ok := new(big.Rat).SetString(bound)
	if !ok {
		return 0
	}
	left := new(big.Rat).SetFrac(scaled, pow10(scale))
	return left.Cmp(boundValue)
}

func pow10(exponent int) *big.Int {
	value := big.NewInt(1)
	ten := big.NewInt(10)
	for i := 0; i < exponent; i++ {
		value.Mul(value, ten)
	}
	return value
}

func coerceBoolean(raw json.RawMessage) (Value, *Error) {
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return Value{}, &Error{Code: "invalid_type", Message: "expected true or false"}
	}
	store := int64(0)
	if value {
		store = 1
	}
	return Value{Store: store, API: value, Sort: store}, nil
}

func coerceDatetime(raw json.RawMessage) (Value, *Error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return Value{}, &Error{Code: "invalid_type", Message: "expected an RFC3339 datetime string"}
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return Value{}, &Error{Code: "invalid_datetime", Message: "expected an RFC3339 datetime"}
	}
	normalized := parsed.UTC().Format(time.RFC3339Nano)
	if strings.HasSuffix(normalized, "Z") == false {
		normalized += "Z"
	}
	return Value{Store: normalized, API: normalized, Sort: normalized}, nil
}

func coerceJSON(raw json.RawMessage) (Value, *Error) {
	if len(raw) > MaxJSONBytes {
		return Value{}, &Error{Code: "json_too_large", Message: fmt.Sprintf("json value exceeds %d bytes", MaxJSONBytes)}
	}
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return Value{}, &Error{Code: "invalid_json", Message: "value is not valid JSON"}
	}
	if err := decoder.Decode(&struct{}{}); err == nil {
		return Value{}, &Error{Code: "invalid_json", Message: "value must contain exactly one JSON value"}
	}
	if depth := jsonDepth(decoded, 0); depth > MaxJSONDepth {
		return Value{}, &Error{Code: "json_too_deep", Message: fmt.Sprintf("json nesting exceeds %d levels", MaxJSONDepth)}
	}
	canonical, err := canonicalJSON(decoded)
	if err != nil {
		return Value{}, &Error{Code: "invalid_json", Message: "value could not be canonicalized"}
	}
	if len(canonical) > MaxJSONBytes {
		return Value{}, &Error{Code: "json_too_large", Message: fmt.Sprintf("json value exceeds %d bytes", MaxJSONBytes)}
	}
	var apiValue any
	if err := json.Unmarshal(canonical, &apiValue); err != nil {
		return Value{}, &Error{Code: "invalid_json", Message: "value could not be decoded"}
	}
	return Value{Store: string(canonical), API: apiValue, Sort: string(canonical)}, nil
}

func coerceIdentifier(field Field, raw json.RawMessage, code string) (Value, *Error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return Value{}, &Error{Code: "invalid_type", Message: "expected an identifier string"}
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 128 || strings.ContainsAny(text, " \t\r\n\x00") {
		return Value{}, &Error{Code: code, Message: "identifier has an invalid format"}
	}
	return Value{Store: text, API: text, Sort: text}, nil
}

func canonicalJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	if err := writeCanonical(&buffer, value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func writeCanonical(buffer *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case nil:
		buffer.WriteString("null")
	case bool:
		if typed {
			buffer.WriteString("true")
		} else {
			buffer.WriteString("false")
		}
	case string:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return err
		}
		buffer.Write(encoded)
	case json.Number:
		buffer.WriteString(typed.String())
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return fmt.Errorf("unsupported float")
		}
		buffer.WriteString(strconv.FormatFloat(typed, 'g', -1, 64))
	case []any:
		buffer.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				buffer.WriteByte(',')
			}
			if err := writeCanonical(buffer, item); err != nil {
				return err
			}
		}
		buffer.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		buffer.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				buffer.WriteByte(',')
			}
			encodedKey, err := json.Marshal(key)
			if err != nil {
				return err
			}
			buffer.Write(encodedKey)
			buffer.WriteByte(':')
			if err := writeCanonical(buffer, typed[key]); err != nil {
				return err
			}
		}
		buffer.WriteByte('}')
	default:
		return fmt.Errorf("unsupported json value %T", value)
	}
	return nil
}

func jsonDepth(value any, current int) int {
	if current > MaxJSONDepth {
		return current
	}
	switch typed := value.(type) {
	case []any:
		maximum := current
		for _, item := range typed {
			if depth := jsonDepth(item, current+1); depth > maximum {
				maximum = depth
			}
		}
		return maximum
	case map[string]any:
		maximum := current
		for _, item := range typed {
			if depth := jsonDepth(item, current+1); depth > maximum {
				maximum = depth
			}
		}
		return maximum
	default:
		return current
	}
}

// DefaultValue returns the coerced default of a field, if declared.
func DefaultValue(field Field) (Value, bool, *Error) {
	if len(field.Default) == 0 {
		return Value{}, false, nil
	}
	value, problem := CoerceValue(field, field.Default)
	if problem != nil {
		return Value{}, false, problem
	}
	return value, true, nil
}

// ParseFilterValue converts a query-string filter value to the stored
// representation of a field. Only equality filters are supported (ADR-0019).
func ParseFilterValue(field Field, raw string) (any, *Error) {
	switch field.Type {
	case TypeString, TypeText:
		return raw, nil
	case TypeInteger:
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, &Error{Code: "invalid_filter_value", Message: "expected an integer value"}
		}
		if problem := checkNumberBounds(field, big.NewInt(value)); problem != nil {
			return nil, problem
		}
		return value, nil
	case TypeDecimal:
		coerced, problem := coerceDecimalString(field, raw)
		if problem != nil {
			return nil, problem
		}
		return coerced.Store, nil
	case TypeBoolean:
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true":
			return int64(1), nil
		case "false":
			return int64(0), nil
		default:
			return nil, &Error{Code: "invalid_filter_value", Message: "expected true or false"}
		}
	case TypeDatetime:
		coerced, problem := coerceDatetime(json.RawMessage(strconv.Quote(raw)))
		if problem != nil {
			return nil, problem
		}
		return coerced.Store, nil
	case TypeFile, TypeRelation:
		return raw, nil
	case TypeJSON:
		return nil, &Error{Code: "unsupported_filter", Message: "json fields cannot be used in equality filters"}
	default:
		return nil, &Error{Code: "unsupported_filter", Message: "field type does not support filters"}
	}
}
