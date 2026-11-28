// Package schemacontract defines the collections schema v1: types, validation,
// safe migrations and revision handling. It has no SQL, HTTP or storage
// dependencies (FR-043, ADR-0017, ADR-0018).
package schemacontract

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"mcp-hosting/internal/platform/jsonpath"
)

// SchemaVersion is the only supported collections schema version.
const SchemaVersion = 1

// Field types.
const (
	TypeString   = "string"
	TypeText     = "text"
	TypeInteger  = "integer"
	TypeDecimal  = "decimal"
	TypeBoolean  = "boolean"
	TypeDatetime = "datetime"
	TypeJSON     = "json"
	TypeFile     = "file"
	TypeRelation = "relation"
)

// DefaultMaxLength and limits.
const (
	DefaultStringMaxLength = 1000
	DefaultTextMaxLength   = 65535
	MaxJSONDepth           = 8
	MaxJSONBytes           = 64 << 10
	MaxCollections         = 100
	MaxFieldsPerCollection = 100
	MaxNameLength          = 63
)

// SystemFields are implicit on every record and cannot be redefined.
var SystemFields = []string{"id", "created_at", "updated_at"}

// ReservedCollectionNames cannot be used by user collections.
var ReservedCollectionNames = map[string]struct{}{
	"sqlite_sequence": {}, "schema": {}, "media": {}, "journal": {}, "revision": {},
	"collections": {}, "records": {}, "system": {},
}

var (
	collectionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	fieldNamePattern      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
)

// Schema is the full collections declaration.
type Schema struct {
	SchemaVersion int          `json:"schema_version"`
	Collections   []Collection `json:"collections"`
}

// Collection declares one typed table.
type Collection struct {
	Name   string           `json:"name"`
	Fields map[string]Field `json:"fields"`
	Access Access           `json:"access"`
}

// Field declares one column.
type Field struct {
	Type        string          `json:"type"`
	Required    bool            `json:"required,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	MaxLength   *int            `json:"max_length,omitempty"`
	Min         *json.Number    `json:"min,omitempty"`
	Max         *json.Number    `json:"max,omitempty"`
	Scale       *int            `json:"scale,omitempty"`
	Unique      bool            `json:"unique,omitempty"`
	Index       bool            `json:"index,omitempty"`
	Relation    string          `json:"relation,omitempty"`
	CORSOrigins []string        `json:"-"`
}

// Access declares the public surface of a collection. Closed by default.
type Access struct {
	PublicRead  *PublicRead `json:"public_read,omitempty"`
	PublicWrite bool        `json:"public_write,omitempty"`
}

// PublicRead is an explicit allowlist plus a server-side predicate.
type PublicRead struct {
	Fields      []string                   `json:"fields"`
	Where       map[string]json.RawMessage `json:"where,omitempty"`
	Filterable  []string                   `json:"filterable,omitempty"`
	Sortable    []string                   `json:"sortable,omitempty"`
	CORSOrigins []string                   `json:"cors_origins,omitempty"`
}

// Error is a structured schema/validation problem.
type Error struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Path != "" {
		return e.Code + " at " + e.Path + ": " + e.Message
	}
	return e.Code + ": " + e.Message
}

// ErrorList is a list of problems returned by validation.
type ErrorList []Error

func (l ErrorList) Error() string {
	if len(l) == 0 {
		return ""
	}
	parts := make([]string, 0, len(l))
	for _, e := range l {
		parts = append(parts, e.Error())
	}
	return strings.Join(parts, "; ")
}

// Parse strictly decodes and validates a schema declaration. A decoding
// problem carries the exact key path (collections[0].fields.name.max_lenght),
// so an unknown or mistyped key is not reported as a generic JSON error.
func Parse(body []byte) (*Schema, ErrorList) {
	var schema Schema
	if problem := jsonpath.Decode(body, "backend/collections.json", "invalid_schema_json", &schema); problem.Code != "" {
		if problem.Code == jsonpath.CodeTrailingContent {
			return nil, ErrorList{{Code: "invalid_schema_json", Message: "declaration must contain exactly one JSON object"}}
		}
		return nil, ErrorList{{Code: problem.Code, Path: problem.Path, Message: problem.Message}}
	}
	if problems := schema.Validate(); len(problems) > 0 {
		return nil, problems
	}
	return &schema, nil
}

// Validate checks structural and semantic invariants.
func (s *Schema) Validate() ErrorList {
	var problems ErrorList
	add := func(code, path, message string) {
		problems = append(problems, Error{Code: code, Path: path, Message: message})
	}
	if s.SchemaVersion != SchemaVersion {
		add("unsupported_schema_version", "schema_version",
			fmt.Sprintf("schema_version %d is not supported; expected %d", s.SchemaVersion, SchemaVersion))
		return problems
	}
	if len(s.Collections) > MaxCollections {
		add("too_many_collections", "collections", fmt.Sprintf("at most %d collections are allowed", MaxCollections))
	}
	seen := make(map[string]struct{}, len(s.Collections))
	for index := range s.Collections {
		collection := &s.Collections[index]
		path := "collections[" + fmt.Sprint(index) + "]"
		if !collectionNamePattern.MatchString(collection.Name) {
			add("invalid_collection_name", path+".name",
				"must match ^[a-z][a-z0-9_]{0,62}$")
			continue
		}
		if _, reserved := ReservedCollectionNames[collection.Name]; reserved {
			add("reserved_collection_name", path+".name", "name is reserved by the platform")
		}
		if _, dup := seen[collection.Name]; dup {
			add("duplicate_collection", path+".name", "collection is declared more than once")
		}
		seen[collection.Name] = struct{}{}

		if len(collection.Fields) == 0 {
			add("empty_collection", path+".fields", "collection must declare at least one field")
		}
		if len(collection.Fields) > MaxFieldsPerCollection {
			add("too_many_fields", path+".fields", fmt.Sprintf("at most %d fields are allowed", MaxFieldsPerCollection))
		}
		for name, field := range collection.Fields {
			fieldPath := path + ".fields." + name
			if !fieldNamePattern.MatchString(name) {
				add("invalid_field_name", fieldPath, "must match ^[a-z][a-z0-9_]{0,62}$")
				continue
			}
			for _, system := range SystemFields {
				if name == system {
					add("reserved_field_name", fieldPath, "system field cannot be redefined")
				}
			}
			problems = append(problems, validateField(fieldPath, field, s)...)
		}
		problems = append(problems, validateAccess(path+".access", *collection, s)...)
	}
	return problems
}

func validateField(path string, field Field, schema *Schema) ErrorList {
	var problems ErrorList
	add := func(code, message string) {
		problems = append(problems, Error{Code: code, Path: path, Message: message})
	}

	switch field.Type {
	case TypeString, TypeText, TypeInteger, TypeDecimal, TypeBoolean, TypeDatetime, TypeJSON, TypeFile, TypeRelation:
	default:
		add("unsupported_field_type", "type must be one of string, text, integer, decimal, boolean, datetime, json, file, relation")
		return problems
	}
	if field.MaxLength != nil {
		if field.Type != TypeString && field.Type != TypeText {
			add("invalid_constraint", "max_length applies to string and text only")
		} else if *field.MaxLength < 1 || *field.MaxLength > 1<<20 {
			add("invalid_constraint", "max_length must be between 1 and 1048576")
		}
	}
	if field.Scale != nil {
		if field.Type != TypeDecimal {
			add("invalid_constraint", "scale applies to decimal only")
		} else if *field.Scale < 0 || *field.Scale > 9 {
			add("invalid_constraint", "scale must be between 0 and 9")
		}
	}
	if field.Min != nil || field.Max != nil {
		switch field.Type {
		case TypeInteger, TypeDecimal:
		default:
			add("invalid_constraint", "min/max apply to integer and decimal only")
		}
	}
	if field.Type == TypeRelation {
		if field.Relation == "" {
			add("missing_relation", "relation field requires a target collection")
		} else {
			found := false
			for _, candidate := range schema.Collections {
				if candidate.Name == field.Relation {
					found = true
					break
				}
			}
			if !found {
				add("unknown_relation_target", "target collection "+field.Relation+" is not declared")
			}
		}
	} else if field.Relation != "" {
		add("invalid_constraint", "relation target applies to relation fields only")
	}
	if len(field.Default) > 0 {
		if _, problem := CoerceValue(field, field.Default); problem != nil {
			problems = append(problems, Error{Code: "invalid_default", Path: path + ".default", Message: problem.Message})
		}
	}
	return problems
}

func validateAccess(path string, collection Collection, schema *Schema) ErrorList {
	var problems ErrorList
	add := func(code, message string) {
		problems = append(problems, Error{Code: code, Path: path, Message: message})
	}

	if collection.Access.PublicWrite {
		add("capability_unavailable", "public_write is not available in stage 003; visitor writes arrive with forms in stage 005")
	}
	read := collection.Access.PublicRead
	if read == nil {
		return problems
	}
	if len(read.Fields) == 0 {
		add("invalid_access", "public_read.fields must not be empty")
	}
	seen := map[string]struct{}{}
	for _, field := range read.Fields {
		if _, ok := collection.Fields[field]; !ok && field != "id" && field != "created_at" && field != "updated_at" {
			add("unknown_public_field", "public_read.fields references unknown field "+field)
		}
		if _, dup := seen[field]; dup {
			add("duplicate_public_field", "public_read.fields lists "+field+" twice")
		}
		seen[field] = struct{}{}
	}
	for field := range read.Where {
		if _, ok := collection.Fields[field]; !ok && field != "id" {
			add("unknown_where_field", "public_read.where references unknown field "+field)
		}
	}
	for _, field := range read.Filterable {
		if _, ok := collection.Fields[field]; !ok && field != "id" {
			add("unknown_filterable_field", "public_read.filterable references unknown field "+field)
		}
	}
	for _, field := range read.Sortable {
		if _, ok := collection.Fields[field]; !ok && field != "id" && field != "created_at" && field != "updated_at" {
			add("unknown_sortable_field", "public_read.sortable references unknown field "+field)
		}
	}
	for _, origin := range read.CORSOrigins {
		if !strings.HasPrefix(origin, "https://") && !strings.HasPrefix(origin, "http://") {
			add("invalid_cors_origin", "cors_origins entries must be absolute http(s) origins")
		}
	}
	return problems
}

// Find returns a collection by name.
func (s *Schema) Find(name string) (*Collection, bool) {
	for index := range s.Collections {
		if s.Collections[index].Name == name {
			return &s.Collections[index], true
		}
	}
	return nil, false
}

// SortedNames returns collection names in stable order.
func (s *Schema) SortedNames() []string {
	names := make([]string, 0, len(s.Collections))
	for _, collection := range s.Collections {
		names = append(names, collection.Name)
	}
	sort.Strings(names)
	return names
}

// Clone returns a deep copy safe for mutation.
func (s *Schema) Clone() *Schema {
	if s == nil {
		return nil
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return &Schema{SchemaVersion: SchemaVersion}
	}
	var copy Schema
	if err := json.Unmarshal(encoded, &copy); err != nil {
		return &Schema{SchemaVersion: SchemaVersion}
	}
	return &copy
}

// Encode serializes the schema canonically.
func (s *Schema) Encode() ([]byte, error) {
	return json.Marshal(s)
}

// CarryAccess copies the public access of every collection that exists in both
// schemas from src onto dst. It keeps explicitly committed access changes across
// a schema rollback or while a transition is unfinished: access is an
// independent, audited revision (ADR-0018 §4), not part of the pending change.
func CarryAccess(dst, src *Schema) {
	if dst == nil || src == nil {
		return
	}
	for index := range dst.Collections {
		if live, ok := src.Find(dst.Collections[index].Name); ok {
			dst.Collections[index].Access.PublicRead = live.Access.PublicRead
			dst.Collections[index].Access.PublicWrite = live.Access.PublicWrite
		}
	}
}
