// Package forms implements the declarative form contract (backend/forms.json):
// strict parsing, validation against the effective collection schema and
// server-side submission validation. It never executes bundle code and never
// stores anything itself (FR-081…FR-083).
package forms

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"mcp-hosting/internal/platform/jsonpath"
	"mcp-hosting/internal/platform/schemacontract"
)

// SchemaVersion is the only accepted forms declaration version.
const SchemaVersion = 1

// Action identifiers are namespaced and statically registered (FR-087).
const (
	ActionRecordCreate = "core.record.create"
	ActionOwnerNotify  = "core.owner.notify"
)

// ErrInvalidDeclaration marks a bundle declaration that cannot be activated.
var ErrInvalidDeclaration = errors.New("forms: invalid declaration")

// Errors returned by submission validation.
var (
	ErrUnknownForm = errors.New("forms: unknown form")
	ErrValidation  = errors.New("forms: validation failed")
	ErrHoneypot    = errors.New("forms: honeypot triggered")
)

// Definition is the parsed backend/forms.json document.
type Definition struct {
	SchemaVersion int    `json:"schema_version"`
	Forms         []Form `json:"forms"`
}

// Form is one declarative form.
type Form struct {
	Name        string               `json:"name"`
	Collection  string               `json:"collection"`
	Fields      map[string]FieldRule `json:"fields"`
	Protection  Protection           `json:"protection,omitempty"`
	Actions     []Action             `json:"actions"`
	SuccessPath string               `json:"success_path,omitempty"`
}

// FieldRule narrows a collection field for public input.
type FieldRule struct {
	Required  bool   `json:"required,omitempty"`
	MaxLength *int   `json:"max_length,omitempty"`
	Format    string `json:"format,omitempty"`
}

// Protection carries anti-spam limits.
type Protection struct {
	RateLimitPerMinute int    `json:"rate_limit_per_minute,omitempty"`
	Honeypot           string `json:"honeypot,omitempty"`
}

// Action is a statically registered backend action.
type Action struct {
	Type string `json:"type"`
}

// Problem describes one declaration error.
type Problem struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) Error() string { return p.Code + " (" + p.Path + "): " + p.Message }

// File is the bundle-relative path of the declaration. Every reported
// Problem.Path is prefixed with it, so an error names the file and the key
// together: "backend/forms.json:forms[0].fields.name.type".
const File = "backend/forms.json"

// declarationPath prefixes a key path with the declaration file.
func declarationPath(key string) string {
	if key == "" {
		return File
	}
	return File + ":" + key
}

// Parse decodes the declaration strictly and validates its internal shape.
// Decoding problems carry the exact key path (forms[0].fields.name.type), so a
// wrong field rule is not confused with a wrong form or action.
func Parse(body []byte) (Definition, []Problem) {
	var definition Definition
	if problem := jsonpath.Decode(body, File, "invalid_json", &definition); problem.Code != "" {
		return Definition{}, []Problem{{Code: problem.Code, Path: declarationPath(problem.Path), Message: problem.Message}}
	}
	if definition.SchemaVersion != SchemaVersion {
		return Definition{}, []Problem{{Code: "unsupported_version", Path: File + ":schema_version", Message: "only schema_version 1 is supported"}}
	}
	if len(definition.Forms) == 0 {
		return Definition{}, []Problem{{Code: "forms_empty", Path: File + ":forms", Message: "at least one form is required"}}
	}
	var problems []Problem
	seen := map[string]struct{}{}
	for index, form := range definition.Forms {
		path := fmt.Sprintf("%s:forms[%d]", File, index)
		if !formNamePattern.MatchString(form.Name) {
			problems = append(problems, Problem{Code: "invalid_name", Path: path + ".name", Message: "name must be a lowercase slug"})
		}
		if _, duplicate := seen[form.Name]; duplicate {
			problems = append(problems, Problem{Code: "duplicate_name", Path: path + ".name", Message: "form names must be unique"})
		}
		seen[form.Name] = struct{}{}
		if form.Collection == "" {
			problems = append(problems, Problem{Code: "collection_required", Path: path + ".collection", Message: "collection is required"})
		}
		if len(form.Fields) == 0 {
			problems = append(problems, Problem{Code: "fields_required", Path: path + ".fields", Message: "at least one field is required"})
		}
		for name, rule := range form.Fields {
			fieldPath := path + ".fields." + name
			if name == "id" || name == "created_at" || name == "updated_at" {
				problems = append(problems, Problem{Code: "system_field", Path: fieldPath, Message: "system fields cannot be submitted"})
			}
			if rule.MaxLength != nil && *rule.MaxLength <= 0 {
				problems = append(problems, Problem{Code: "invalid_max_length", Path: fieldPath + ".max_length", Message: "max_length must be positive"})
			}
			switch rule.Format {
			case "", "text", "email", "tel", "url":
			default:
				problems = append(problems, Problem{Code: "invalid_format", Path: fieldPath + ".format", Message: "unsupported format"})
			}
		}
		createCount := 0
		notifyCount := 0
		for actionIndex, action := range form.Actions {
			actionPath := fmt.Sprintf("%s.actions[%d]", path, actionIndex)
			switch action.Type {
			case ActionRecordCreate:
				createCount++
			case ActionOwnerNotify:
				notifyCount++
			default:
				problems = append(problems, Problem{Code: "unknown_action", Path: actionPath, Message: "action is not registered"})
			}
		}
		if createCount != 1 {
			problems = append(problems, Problem{Code: "create_action_required", Path: path + ".actions",
				Message: "exactly one core.record.create action is required"})
		}
		if notifyCount > 1 {
			problems = append(problems, Problem{Code: "duplicate_action", Path: path + ".actions",
				Message: "core.owner.notify may appear at most once"})
		}
		if form.Protection.RateLimitPerMinute < 0 || form.Protection.RateLimitPerMinute > 600 {
			problems = append(problems, Problem{Code: "invalid_rate_limit", Path: path + ".protection.rate_limit_per_minute",
				Message: "rate limit must be between 0 and 600"})
		}
		if form.Protection.Honeypot != "" && !formNamePattern.MatchString(form.Protection.Honeypot) {
			problems = append(problems, Problem{Code: "invalid_honeypot", Path: path + ".protection.honeypot",
				Message: "honeypot must be a simple field name"})
		}
		if form.SuccessPath != "" && !safeSuccessPath(form.SuccessPath) {
			problems = append(problems, Problem{Code: "invalid_success_path", Path: path + ".success_path",
				Message: "success_path must be a same-origin absolute path"})
		}
	}
	return definition, problems
}

// ValidateAgainstSchema checks the declaration against the effective collections
// schema: fields must exist and be compatible, and required columns must be
// covered by the form or by a server-side default (FR-081).
func ValidateAgainstSchema(definition Definition, collections []schemacontract.Collection) []Problem {
	byName := make(map[string]*schemacontract.Collection, len(collections))
	for index := range collections {
		byName[collections[index].Name] = &collections[index]
	}
	var problems []Problem
	for index, form := range definition.Forms {
		path := fmt.Sprintf("%s:forms[%d]", File, index)
		collection, ok := byName[form.Collection]
		if !ok {
			problems = append(problems, Problem{Code: "unknown_collection", Path: path + ".collection",
				Message: "collection is not declared in the bundle schema"})
			continue
		}
		for name, rule := range form.Fields {
			field, declared := collection.Fields[name]
			if !declared {
				problems = append(problems, Problem{Code: "unknown_field", Path: path + ".fields." + name,
					Message: "field is not declared in the collection schema"})
				continue
			}
			if rule.MaxLength != nil && field.MaxLength != nil && *rule.MaxLength > *field.MaxLength {
				problems = append(problems, Problem{Code: "max_length_exceeds_collection", Path: path + ".fields." + name,
					Message: "form max_length exceeds the collection constraint"})
			}
			if rule.Format == "email" && field.Type != schemacontract.TypeText && field.Type != schemacontract.TypeString {
				problems = append(problems, Problem{Code: "incompatible_format", Path: path + ".fields." + name,
					Message: "email format requires a text field"})
			}
			if field.Relation != "" {
				problems = append(problems, Problem{Code: "relation_field", Path: path + ".fields." + name,
					Message: "relation fields cannot be filled from a public form"})
			}
		}
		for name, field := range collection.Fields {
			if !field.Required {
				continue
			}
			if _, covered := form.Fields[name]; covered {
				continue
			}
			if len(field.Default) > 0 {
				continue
			}
			problems = append(problems, Problem{Code: "required_field_not_covered", Path: path + ".fields",
				Message: "required collection field " + name + " is not covered by the form"})
		}
	}
	return problems
}

// Input is a raw submission after decoding JSON or form-urlencoded data.
type Input map[string]string

// Validate checks one submission against the form rules and returns fields ready
// for the record store. Unknown, duplicated or honeypot fields are rejected.
func (f Form) Validate(input Input) (map[string]json.RawMessage, error) {
	if f.Protection.Honeypot != "" && strings.TrimSpace(input[f.Protection.Honeypot]) != "" {
		return nil, ErrHoneypot
	}
	fields := make(map[string]json.RawMessage, len(f.Fields))
	for name, rule := range f.Fields {
		value, provided := input[name]
		if !provided || strings.TrimSpace(value) == "" {
			if rule.Required {
				return nil, fmt.Errorf("%w: field %s is required", ErrValidation, name)
			}
			continue
		}
		if rule.MaxLength != nil && len([]rune(value)) > *rule.MaxLength {
			return nil, fmt.Errorf("%w: field %s is too long", ErrValidation, name)
		}
		if rule.Format == "email" {
			if _, err := mail.ParseAddress(value); err != nil {
				return nil, fmt.Errorf("%w: field %s is not a valid e-mail", ErrValidation, name)
			}
		}
		if rule.Format == "url" && !strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://") {
			return nil, fmt.Errorf("%w: field %s is not a valid URL", ErrValidation, name)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[name] = encoded
	}
	for name := range input {
		if name == f.Protection.Honeypot {
			continue
		}
		if _, declared := f.Fields[name]; !declared {
			return nil, fmt.Errorf("%w: unknown field %s", ErrValidation, name)
		}
	}
	return fields, nil
}

// Find returns a form by name.
func (d Definition) Find(name string) (Form, bool) {
	for _, form := range d.Forms {
		if form.Name == name {
			return form, true
		}
	}
	return Form{}, false
}

var formNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

func safeSuccessPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && !strings.ContainsAny(path, "\r\n")
}
