// Package routes implements the declarative dynamic-routes contract of stage
// 010 (ADR-0033): a strict DTO for backend/routes.json plus semantic
// validation. It has no HTTP, database or template dependencies and never
// executes anything from a bundle. The Go structs mirror
// schemas/routes/v1.schema.json; a drift test keeps them in sync.
package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"mcp-hosting/internal/platform/model"
)

// SchemaVersion is the only accepted routes schema version in stage 010.
const SchemaVersion = 1

// TemplateEngine is the single public template profile (FR-244, ADR-0033).
const TemplateEngine = "go-html-v1"

// Hard limits mirrored from the contract (FR-249, FR-250, FR-266). Existing
// Data/HTTP/ZIP limits take precedence over these where they are stricter.
const (
	MaxRoutes       = 100
	MaxQueries      = 5
	MaxQueryParams  = 32
	MaxSegments     = 8
	MaxRouteParams  = 4
	MaxSlugLen      = 128
	MaxTemplatePath = 2048
)

// namePattern matches a route name or query alias: lowercase letter followed by
// lowercase letters, digits or underscores, at most 64 characters (FR-249).
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// slugPattern matches a route literal segment or a decoded parameter value:
// ASCII unreserved slug characters only (FR-250).
var slugPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// reservedAliases are the top-level presentation-context keys that a query
// alias must never shadow (FR-249, FR-259).
var reservedAliases = map[string]struct{}{
	"site": {}, "page": {}, "route": {}, "query": {},
}

// Doc is the root of backend/routes.json.
type Doc struct {
	SchemaVersion  int     `json:"schema_version"`
	TemplateEngine string  `json:"template_engine"`
	Routes         []Route `json:"routes"`
}

// Route binds a canonical URL to a set of named queries and a template page.
type Route struct {
	Name            string                    `json:"name"`
	Path            string                    `json:"path"`
	Template        string                    `json:"template"`
	QueryParameters map[string]QueryParameter `json:"query_parameters,omitempty"`
	Queries         map[string]Query          `json:"queries,omitempty"`
	Sitemap         *Sitemap                  `json:"sitemap,omitempty"`
}

// QueryParameter declares a typed, bounded URL query parameter (FR-252).
type QueryParameter struct {
	Type      string `json:"type"`
	Default   *any   `json:"default,omitempty"`
	Min       *int64 `json:"min,omitempty"`
	Max       *int64 `json:"max,omitempty"`
	MaxLength *int   `json:"max_length,omitempty"`
}

// Query declares one named read over a single collection (FR-254/255).
type Query struct {
	Collection string                 `json:"collection"`
	Mode       string                 `json:"mode"`
	Fields     []string               `json:"fields"`
	Filter     map[string]FilterValue `json:"filter,omitempty"`
	Required   *bool                  `json:"required,omitempty"`
	Sort       string                 `json:"sort,omitempty"`
	Limit      *int                   `json:"limit,omitempty"`
	Pagination *Pagination            `json:"pagination,omitempty"`
}

// FilterValue is an equality filter: either a literal scalar (string, integer,
// boolean) or a binding to a route/query value. A single type keeps strict
// decoding unambiguous (no arbitrary "any" that could smuggle objects).
type FilterValue struct {
	IsBinding bool
	Literal   any
	Binding   Binding
}

// Binding references a declared route/query parameter or a field of a
// previously resolved one query (FR-256).
type Binding struct {
	From     string `json:"from"`
	Optional bool   `json:"optional,omitempty"`
}

// Pagination declares offset pagination bound to a shared integer parameter
// (FR-257, FR-263).
type Pagination struct {
	Type      string `json:"type"`
	PageSize  int    `json:"page_size"`
	Parameter string `json:"parameter"`
}

// Sitemap is either a boolean (literal route) or an object describing a
// parameterized enumeration (FR-276). A pointer-free wrapper preserves the JSON
// either-shape while keeping the DTO strict.
type Sitemap struct {
	Enabled  bool              `json:"-"`
	Query    string            `json:"query,omitempty"`
	Params   map[string]string `json:"params,omitempty"`
	IsObject bool              `json:"-"`
}

// filterValueDTO mirrors the JSON shape of FilterValue for strict decoding.
type filterValueDTO struct {
	From     *string `json:"from"`
	Optional bool    `json:"optional"`
}

// UnmarshalJSON strictly decodes a filter value: a binding object (with
// optional from/optional) or a scalar literal (string/number/boolean). Nested
// objects and null are rejected.
func (f *FilterValue) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty filter value")
	}
	if trimmed[0] == '{' {
		var dto filterValueDTO
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&dto); err != nil {
			return err
		}
		if dto.From == nil {
			return errors.New("binding object requires from")
		}
		f.IsBinding = true
		f.Binding = Binding{From: *dto.From, Optional: dto.Optional}
		return nil
	}
	var lit any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&lit); err != nil {
		return err
	}
	switch lit.(type) {
	case string, json.Number, bool:
		f.IsBinding = false
		f.Literal = lit
		return nil
	default:
		return errors.New("filter literal must be string, integer or boolean")
	}
}

// UnmarshalJSON strictly decodes a sitemap that is either a boolean or an
// object {query, params}.
func (s *Sitemap) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty sitemap")
	}
	if trimmed[0] == 't' || trimmed[0] == 'f' {
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return err
		}
		s.Enabled = b
		s.IsObject = false
		return nil
	}
	if trimmed[0] == '{' {
		type sitemapObj struct {
			Query  string            `json:"query"`
			Params map[string]string `json:"params"`
		}
		var o sitemapObj
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&o); err != nil {
			return err
		}
		if o.Query == "" || o.Params == nil {
			return errors.New("sitemap object requires query and params")
		}
		s.IsObject = true
		s.Enabled = true
		s.Query = o.Query
		s.Params = o.Params
		return nil
	}
	return errors.New("sitemap must be a boolean or an object")
}

// Parse strictly decodes a routes document and runs semantic validation. It
// returns structured issues with stable codes; warnings do not block.
func Parse(body []byte, maxBytes int64) (Doc, []model.ValidationIssue) {
	var issues []model.ValidationIssue
	fail := func(code, path, message string) (Doc, []model.ValidationIssue) {
		issues = append(issues, model.ValidationIssue{Code: code, Path: path, Message: message, Severity: "error"})
		return Doc{}, issues
	}

	if int64(len(body)) > maxBytes {
		return fail("quota_exceeded", "backend/routes.json", fmt.Sprintf("routes declaration exceeds %d bytes", maxBytes))
	}
	if !utf8.Valid(body) {
		return fail("invalid_routes", "backend/routes.json", "routes declaration is not valid UTF-8")
	}

	var doc Doc
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return fail("unsupported_field", "backend/routes.json", "invalid or unknown fields: "+safeJSONError(err))
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fail("invalid_routes", "backend/routes.json", "routes declaration must contain exactly one JSON object")
	}

	if doc.SchemaVersion != SchemaVersion {
		return fail("unsupported_schema_version", "backend/routes.json", fmt.Sprintf("schema_version %d is not supported; expected %d", doc.SchemaVersion, SchemaVersion))
	}
	if doc.TemplateEngine != TemplateEngine {
		return fail("unsupported_template_engine", "backend/routes.json", fmt.Sprintf("template_engine %q is not supported; only %q", doc.TemplateEngine, TemplateEngine))
	}

	sv := newSemanticValidator(&issues)
	sv.validateDoc(&doc)
	if sv.hasErrors() {
		return Doc{}, issues
	}
	return doc, issues
}

// safeJSONError strips decoder output to a stable non-echoing message.
func safeJSONError(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "unknown field"):
		quoted := ""
		if parts := strings.Split(message, "\""); len(parts) >= 2 {
			quoted = parts[1]
		}
		if quoted != "" {
			return "unknown field " + quoted
		}
		return "unknown field"
	case strings.Contains(message, "cannot unmarshal"):
		return "field has the wrong type"
	default:
		return "invalid JSON"
	}
}
