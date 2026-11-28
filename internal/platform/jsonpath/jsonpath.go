package jsonpath

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// Package jsonpath strictly decodes bundle declarations and reports the exact
// key path of the first problem. The platform's parsers share it so that every
// configuration error names the file and the key (backend/forms.json,
// forms[0].fields.name.type) instead of a bare field name. It depends on the
// standard library only.
//
// MaxJSONPathDepth bounds how deep the path probe walks. It is far above the
// deepest declared document (forms, manifest, collections) and keeps a
// hostile declaration from making validation expensive.
const MaxJSONPathDepth = 32

// CodeTrailingContent is returned when a document holds more than one JSON
// value; the caller maps it to its own "must contain exactly one object" code.
const CodeTrailingContent = "trailing_content"

// JSONProblem is one precise, path-addressed declaration error. Path is a key
// path inside the document ("forms[0].fields.name.type", or "" when the
// problem is the document itself); File is the bundle-relative file name. The
// path is relative to File, so callers can join them as they present them.
type JSONProblem struct {
	Code    string
	File    string
	Path    string
	Message string
}

// DecodeStrictJSON decodes exactly one JSON object into v, rejects unknown
// fields and reports the exact key path of the first problem instead of the
// decoder's bare field name. Paths use the same notation as the declarations
// (forms[0].fields.name.type), so an error points at the offending key and a
// reader can tell a field problem from an action problem.
//
// Bundle declarations are untrusted: messages never echo document values.
func Decode(body []byte, file, code string, target any) JSONProblem {
	var document any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return JSONProblem{Code: code, File: file, Message: "declaration must contain exactly one JSON object"}
		}
		return syntaxProblem(body, file, code, err)
	}
	if _, ok := document.(map[string]any); !ok {
		return JSONProblem{Code: code, File: file, Message: "declaration must contain exactly one JSON object"}
	}
	// Problem paths are relative to the file; the file is carried separately.
	qualify := func(problem JSONProblem) JSONProblem {
		problem.File = file
		return problem
	}

	// The walk against the declaration type is the source of truth for the
	// message and path; encoding/json's strict decode only proves acceptance.
	path, message, problem := firstProblem(document, reflect.TypeOf(target))
	if !problem {
		strict := json.NewDecoder(bytes.NewReader(body))
		strict.DisallowUnknownFields()
		if err := strict.Decode(target); err != nil {
			return JSONProblem{Code: code, File: file, Message: "declaration is not valid JSON"}
		}
		if trailing, ok := secondValue(body); ok {
			return qualify(JSONProblem{Code: CodeTrailingContent, Path: trailing,
				Message: "declaration must contain exactly one JSON object"})
		}
		return JSONProblem{}
	}
	return qualify(JSONProblem{Code: code, Path: path, Message: message})
}

// firstProblem walks the decoded document against the declaration type and
// returns the key path of the first unknown member or wrong value type, in
// document order.
func firstProblem(document any, target reflect.Type) (string, string, bool) {
	path, problem, found := walkValue(document, target, "")
	switch {
	case !found:
		return "", "", false
	case problem == problemUnknown:
		return path, problemUnknown, true
	default:
		return path, problem, true
	}
}

const problemUnknown = "unknown field"

// walkValue returns the first problem inside value, which must decode as t.
func walkValue(value any, t reflect.Type, path string) (string, string, bool) {
	if t == nil {
		return "", "", false
	}
	switch value.(type) {
	case nil:
		// null is accepted by encoding/json for pointers, maps, slices and
		// interface values; it is only a problem for plain scalars/structs.
		switch t.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
			return "", "", false
		default:
			return path, "expected " + typeLabel(t) + ", got null", true
		}
	}

	// Custom unmarshalling (json.RawMessage, custom types) is the receiver's
	// business; the walk stops here.
	if implementsUnmarshaler(t) {
		return "", "", false
	}
	// json.Number is a string type in Go but a JSON number on the wire
	// (collections min/max are declared as numbers).
	if t == jsonNumberType {
		if _, ok := value.(json.Number); !ok {
			return path, "expected a number, got " + valueName(actualKind(value)), true
		}
		return "", "", false
	}

	switch t.Kind() {
	case reflect.Interface:
		return "", "", false
	case reflect.Pointer:
		return walkValue(value, t.Elem(), path)
	case reflect.String:
		if _, ok := value.(string); !ok {
			return path, typeMismatch(t, value), true
		}
	case reflect.Bool:
		if _, ok := value.(bool); !ok {
			return path, typeMismatch(t, value), true
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		if _, ok := value.(json.Number); !ok {
			return path, typeMismatch(t, value), true
		}
	case reflect.Struct:
		object, ok := value.(map[string]any)
		if !ok {
			return path, typeMismatch(t, value), true
		}
		members, anyKeys := structMembers(t)
		known := make(map[string]bool, len(members))
		for _, member := range members {
			known[member.name] = true
		}
		// encoding/json reads keys in document order, so report the first key.
		for _, key := range sortedKeys(object) {
			if anyKeys || known[key] {
				continue
			}
			return joinPath(path, key), problemUnknown, true
		}
		for _, member := range members {
			child, present := object[member.name]
			if !present {
				continue
			}
			if childPath, problem, found := walkValue(child, member.typ, joinPath(path, member.name)); found {
				return childPath, problem, true
			}
		}
	case reflect.Slice, reflect.Array:
		items, ok := value.([]any)
		if !ok {
			return path, typeMismatch(t, value), true
		}
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return "", "", false
		}
		for index, item := range items {
			itemPath := path + "[" + strconv.Itoa(index) + "]"
			if childPath, problem, found := walkValue(item, t.Elem(), itemPath); found {
				return childPath, problem, true
			}
		}
	case reflect.Map:
		entries, ok := value.(map[string]any)
		if !ok {
			return path, typeMismatch(t, value), true
		}
		for _, key := range sortedKeys(entries) {
			if childPath, problem, found := walkValue(entries[key], t.Elem(), joinPath(path, key)); found {
				return childPath, problem, true
			}
		}
	}
	return "", "", false
}

func typeMismatch(t reflect.Type, value any) string {
	return "expected " + typeLabel(t) + ", got " + valueName(actualKind(value))
}

func actualKind(value any) string {
	switch value.(type) {
	case string:
		return "string"
	case json.Number, float64:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "null"
	}
}

func typeLabel(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "a boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "an integer"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		return "an array"
	case reflect.Map, reflect.Struct:
		return "an object"
	default:
		return "another type"
	}
}

func valueName(actual string) string {
	switch actual {
	case "string", "number", "bool":
		return "a " + actual
	case "array":
		return "an array"
	case "object":
		return "an object"
	case "null":
		return "null"
	default:
		return "another value"
	}
}

type member struct {
	name string
	typ  reflect.Type
}

// structMembers returns the JSON members of a struct type, honoring json tags,
// embedded structs and the "-" and ",string" options.
func structMembers(t reflect.Type) ([]member, bool) {
	var members []member
	anyKey := false
	var collect func(t reflect.Type)
	collect = func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.Anonymous && field.Type.Kind() == reflect.Struct && field.Tag.Get("json") == "" {
				collect(field.Type)
				continue
			}
			if field.PkgPath != "" {
				continue // unexported
			}
			tag := field.Tag.Get("json")
			name := strings.Split(tag, ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				if field.Anonymous {
					continue
				}
				name = field.Name
			}
			if strings.Contains(tag, ",inline") {
				anyKey = true
			}
			members = append(members, member{name: name, typ: field.Type})
		}
	}
	collect(t)
	return members, anyKey
}

var jsonNumberType = reflect.TypeOf(json.Number(""))

// implementsUnmarshaler reports whether t (or its pointer) decodes itself.
func implementsUnmarshaler(t reflect.Type) bool {
	var unmarshaler json.Unmarshaler
	if t.Implements(reflect.TypeOf(&unmarshaler).Elem()) {
		return true
	}
	if t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(reflect.TypeOf(&unmarshaler).Elem()) {
		return true
	}
	// json.RawMessage and json.Number implement the interface above; this guard
	// keeps the intent explicit for future custom types.
	return false
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// secondValue reports whether a valid document is followed by more content and
// returns a short stable description of it ("{", ...).
func secondValue(body []byte) (string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	var first any
	if err := decoder.Decode(&first); err != nil {
		return "", false
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err == nil {
		return "second JSON value after the declaration", true
	} else if !errors.Is(err, io.EOF) {
		return "trailing content after the declaration", true
	}
	return "", false
}

// syntaxProblem locates a JSON syntax error: a value error reports the key
// being read, an unexpected end reports the path of the still-open structure.
func syntaxProblem(body []byte, file, code string, err error) JSONProblem {
	unexpectedEnd := errors.Is(err, io.ErrUnexpectedEOF)
	var syntax *json.SyntaxError
	if !unexpectedEnd && !errors.As(err, &syntax) {
		return JSONProblem{Code: code, File: file, Message: "declaration is not valid JSON"}
	}
	offset := int64(len(body))
	if syntax != nil {
		offset = syntax.Offset
	}
	path, ok := pathAtIndex(body, offset)
	if !ok {
		return JSONProblem{Code: code, File: file, Message: "declaration is not valid JSON"}
	}
	message := "value is not valid JSON"
	if unexpectedEnd {
		message = "unexpected end of JSON"
	}
	return JSONProblem{Code: code, File: file, Path: path, Message: message}
}

// pathAtIndex scans a document up to offset and returns the key path whose
// value is being read there ("" when the trouble is at the top level).
func pathAtIndex(body []byte, offset int64) (string, bool) {
	type frame struct {
		object bool
		key    string
		index  int
	}
	var stack []frame
	// valueStarted is false right after ':' or ',' (a value or key may begin)
	// and true after a complete value; a string while it is false is a key.
	valueStarted := false
	limit := int(offset)
	if limit > len(body) {
		limit = len(body)
	}
	path := func() string {
		var out strings.Builder
		for _, item := range stack {
			if item.object {
				if item.key != "" {
					out.WriteString(".")
					out.WriteString(item.key)
				}
				continue
			}
			out.WriteString("[")
			out.WriteString(strconv.Itoa(item.index))
			out.WriteString("]")
		}
		return strings.TrimPrefix(out.String(), ".")
	}
	for i := 0; i < limit; i++ {
		current := len(stack) - 1
		switch body[i] {
		case '"':
			end := stringEnd(body, i)
			if end < 0 {
				return path(), path() != ""
			}
			if current >= 0 && stack[current].object && !valueStarted {
				// This string is an object key.
				stack[current].key = decodeString(body[i : end+1])
			}
			i = end
			valueStarted = true
		case '{', '[':
			if current >= 0 && !stack[current].object && body[i] == '[' {
				stack[current].index++
			}
			stack = append(stack, frame{object: body[i] == '{'})
			valueStarted = false
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			valueStarted = true
		case ':', ',':
			valueStarted = false
		case ' ', '\t', '\n', '\r':
		default:
			valueStarted = true
		}
	}
	out := path()
	return out, out != ""
}

// stringEnd returns the index of the closing quote of the string starting at
// start, or -1 when the string is unterminated.
func stringEnd(body []byte, start int) int {
	for i := start + 1; i < len(body); i++ {
		switch body[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

func decodeString(raw []byte) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return strings.Trim(string(raw), `"`)
	}
	return value
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}
