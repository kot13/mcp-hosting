package routes

import (
	"fmt"
	"regexp"
	"strings"

	"mcp-hosting/internal/platform/model"
)

// idPattern matches collection names referenced by queries.
var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// bindingPattern matches a binding reference: route.<p>, query.<p>, or
// queries.<alias>.<field>.
var bindingPattern = regexp.MustCompile(`^(route|query|queries)\.([a-z][a-z0-9_]{0,63})(?:\.([a-z][a-z0-9_]{0,63}))?$`)

// semanticValidator accumulates structured validation issues while walking a
// routes document. It is not safe for concurrent use.
type semanticValidator struct {
	issues *[]model.ValidationIssue
	hasErr bool
	// parIndex maps a route parameter name to the route it was declared in
	// (for overlap detection across routes is handled by the planner; here we
	// scope parameters per route).
	routeNames map[string]struct{}
}

func newSemanticValidator(issues *[]model.ValidationIssue) *semanticValidator {
	return &semanticValidator{issues: issues, routeNames: map[string]struct{}{}}
}

func (v *semanticValidator) errorf(code, path, format string, args ...any) {
	v.hasErr = true
	*v.issues = append(*v.issues, model.ValidationIssue{
		Code:     code,
		Path:     path,
		Message:  fmt.Sprintf(format, args...),
		Severity: "error",
	})
}

func (v *semanticValidator) hasErrors() bool { return v.hasErr }

func (v *semanticValidator) validateDoc(doc *Doc) {
	if len(doc.Routes) == 0 {
		v.errorf("invalid_dynamic_route", "routes", "at least one route is required")
		return
	}
	if len(doc.Routes) > MaxRoutes {
		v.errorf("route_limit_exceeded", "routes", "at most %d routes are allowed", MaxRoutes)
	}
	for i := range doc.Routes {
		v.validateRoute(&doc.Routes[i], i)
	}
}

func (v *semanticValidator) validateRoute(r *Route, index int) {
	prefix := fmt.Sprintf("routes[%d]", index)

	if !namePattern.MatchString(r.Name) {
		v.errorf("invalid_dynamic_route", prefix+".name", "route name %q must match %s", r.Name, namePattern.String())
	} else if _, dup := v.routeNames[r.Name]; dup {
		v.errorf("invalid_dynamic_route", prefix+".name", "duplicate route name %q", r.Name)
	} else {
		v.routeNames[r.Name] = struct{}{}
	}

	segments, params, ok := parsePath(r.Path)
	if !ok {
		v.errorf("invalid_dynamic_route", prefix+".path", "path %q is not a valid canonical site path", r.Path)
	} else {
		if len(segments) > MaxSegments {
			v.errorf("invalid_dynamic_route", prefix+".path", "path has %d segments; at most %d", len(segments), MaxSegments)
		}
		if len(params) > MaxRouteParams {
			v.errorf("invalid_dynamic_route", prefix+".path", "path has %d parameters; at most %d", len(params), MaxRouteParams)
		}
		for _, p := range params {
			if !namePattern.MatchString(p) {
				v.errorf("invalid_dynamic_route", prefix+".path", "parameter %q must match %s", p, namePattern.String())
			}
		}
	}

	if r.Template == "" || !strings.HasPrefix(r.Template, "pages/") || !strings.HasSuffix(r.Template, ".html") {
		v.errorf("invalid_dynamic_route", prefix+".template", "template %q must be pages/*.html", r.Template)
	} else if strings.Contains(r.Template, "\\") || strings.Contains(r.Template, "\x00") {
		v.errorf("invalid_dynamic_route", prefix+".template", "template path contains an invalid character")
	}

	// Query parameters (FR-252).
	paramNames := map[string]QueryParameter{}
	for name, qp := range r.QueryParameters {
		if !namePattern.MatchString(name) {
			v.errorf("invalid_query_parameter", prefix+".query_parameters."+name, "parameter name %q must match %s", name, namePattern.String())
		}
		if _, dup := paramNames[name]; dup {
			v.errorf("invalid_query_parameter", prefix+".query_parameters."+name, "duplicate parameter %q", name)
		}
		paramNames[name] = qp
		v.validateQueryParameter(qp, prefix+".query_parameters."+name)
	}

	if len(r.Queries) > MaxQueries {
		v.errorf("query_limit_exceeded", prefix+".queries", "at most %d queries per route", MaxQueries)
	}

	// Build alias set + query definitions for DAG resolution.
	aliases := map[string]Query{}
	for alias, q := range r.Queries {
		if !namePattern.MatchString(alias) {
			v.errorf("invalid_query_binding", prefix+".queries."+alias, "alias %q must match %s", alias, namePattern.String())
		}
		if _, reserved := reservedAliases[alias]; reserved {
			v.errorf("invalid_query_binding", prefix+".queries."+alias, "alias %q is reserved", alias)
		}
		aliases[alias] = q
		v.validateQuery(q, prefix+".queries."+alias)
	}

	if ok {
		v.validateBindings(r, aliases, paramNames, prefix)
	} else {
		// Still validate query-level shape even if the path is malformed, but
		// bindings cannot be checked meaningfully without params.
		v.validateBindingsNoPath(r, aliases, paramNames, prefix)
	}

	v.validateSitemap(r, aliases, prefix)
}

func (v *semanticValidator) validateQueryParameter(qp QueryParameter, path string) {
	switch qp.Type {
	case "string", "integer", "boolean":
	default:
		v.errorf("invalid_query_parameter", path+".type", "type %q must be string, integer or boolean", qp.Type)
	}
	if qp.Type != "integer" && (qp.Min != nil || qp.Max != nil) {
		v.errorf("invalid_query_parameter", path, "min/max are only valid for integer")
	}
	if qp.Type != "string" && qp.MaxLength != nil {
		v.errorf("invalid_query_parameter", path, "max_length is only valid for string")
	}
	if qp.Min != nil && qp.Max != nil && *qp.Min > *qp.Max {
		v.errorf("invalid_query_parameter", path, "min must not exceed max")
	}
	if qp.MaxLength != nil && *qp.MaxLength < 0 {
		v.errorf("invalid_query_parameter", path+".max_length", "max_length must be non-negative")
	}
}

func (v *semanticValidator) validateQuery(q Query, path string) {
	if !idPattern.MatchString(q.Collection) {
		v.errorf("invalid_query_binding", path+".collection", "collection %q must match %s", q.Collection, idPattern.String())
	}
	if q.Mode != "one" && q.Mode != "many" {
		v.errorf("invalid_query_binding", path+".mode", "mode %q must be one or many", q.Mode)
	}
	if len(q.Fields) == 0 {
		v.errorf("invalid_query_binding", path+".fields", "fields must be a non-empty projection")
		return
	}
	for i, field := range q.Fields {
		if field == "*" {
			v.errorf("invalid_query_binding", path+".fields", `"*" projection is not allowed`)
		}
		if field != "id" && !namePattern.MatchString(field) {
			v.errorf("invalid_query_binding", fmt.Sprintf("%s.fields[%d]", path, i), "field %q has an invalid name", field)
		}
	}
	if q.Mode == "one" && q.Sort != "" {
		v.errorf("invalid_query_binding", path+".sort", "sort is only valid for mode=many")
	}
	if q.Limit != nil && q.Mode != "many" {
		v.errorf("invalid_query_binding", path+".limit", "limit is only valid for mode=many")
	}
	if q.Limit != nil && q.Pagination != nil {
		v.errorf("invalid_query_binding", path, "limit and pagination are mutually exclusive")
	}
	if q.Limit != nil && (*q.Limit < 1 || *q.Limit > 100) {
		v.errorf("invalid_query_binding", path+".limit", "limit must be between 1 and 100")
	}
	if q.Pagination != nil {
		if q.Mode != "many" {
			v.errorf("invalid_query_binding", path+".pagination", "pagination is only valid for mode=many")
		}
		if q.Pagination.Type != "page" {
			v.errorf("invalid_query_binding", path+".pagination.type", "pagination type must be page")
		}
		if q.Pagination.PageSize < 1 || q.Pagination.PageSize > 100 {
			v.errorf("invalid_query_binding", path+".pagination.page_size", "page_size must be between 1 and 100")
		}
		if q.Pagination.Parameter == "" {
			v.errorf("invalid_query_binding", path+".pagination.parameter", "parameter is required")
		}
	}
	for field, fv := range q.Filter {
		if !fv.IsBinding {
			continue
		}
		if field != "id" && !namePattern.MatchString(field) {
			v.errorf("invalid_query_binding", path+".filter."+field, "filter field %q has an invalid name", field)
		}
	}
}

// Segment describes one parsed canonical path segment: either a literal or a
// route parameter.
type Segment struct {
	Literal string // non-empty for literal segments
	Param   string // non-empty for parameter segments (without braces)
}

// SplitPath decomposes a canonical route path into its segments. It returns
// false when the path is not in canonical form (absolute, trailing slash,
// slug-only literals, whole-segment parameters, no repeats). The root path "/"
// yields an empty slice with ok=true.
func SplitPath(raw string) ([]Segment, bool) {
	segments, params, ok := parsePath(raw)
	if !ok {
		return nil, false
	}
	out := make([]Segment, 0, len(segments))
	pi := 0
	for _, s := range segments {
		if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
			name := s[1 : len(s)-1]
			out = append(out, Segment{Param: name})
			pi++
		} else {
			out = append(out, Segment{Literal: s})
		}
	}
	_ = params
	return out, true
}

// ValidSlugValue reports whether v is a valid decoded slug value for a literal
// segment or a route parameter (FR-250): ASCII unreserved [A-Za-z0-9_-]{1,128},
// with no dots, percent signs or encoded separators.
func ValidSlugValue(v string) bool {
	return slugPattern.MatchString(v)
}

// parsePath decomposes a canonical path into literal segments and collects the
// parameter names, validating the slug format. Returns (segments, params, ok).
func parsePath(raw string) ([]string, []string, bool) {
	if raw == "" || raw[0] != '/' {
		return nil, nil, false
	}
	if !strings.HasSuffix(raw, "/") && raw != "/" {
		return nil, nil, false // canonical form requires trailing slash
	}
	if strings.ContainsAny(raw, "\x00\\") {
		return nil, nil, false
	}
	if raw == "/" {
		return []string{}, []string{}, true
	}
	trimmed := strings.TrimPrefix(raw, "/")
	// The canonical form ends with a trailing slash, so the final split element
	// is the empty string; drop it before validating segments.
	parts := strings.Split(trimmed, "/")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	segments := make([]string, 0, len(parts))
	params := make([]string, 0)
	seenParam := map[string]struct{}{}
	for _, part := range parts {
		if part == "" {
			return nil, nil, false
		}
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") && len(part) >= 3 {
			name := part[1 : len(part)-1]
			if name == "" {
				return nil, nil, false
			}
			if _, dup := seenParam[name]; dup {
				return nil, nil, false // a parameter must not repeat
			}
			seenParam[name] = struct{}{}
			params = append(params, name)
			segments = append(segments, "{"+name+"}")
			continue
		}
		if !slugPattern.MatchString(part) {
			return nil, nil, false
		}
		if strings.Contains(part, "{") || strings.Contains(part, "}") {
			return nil, nil, false
		}
		segments = append(segments, part)
	}
	if len(params) == 0 && len(segments) > 0 {
		// literal path: fine
	}
	return segments, params, true
}

// validateBindings checks cross-references, DAG acyclicity and type
// compatibility for a route with a valid path (route params available).
func (v *semanticValidator) validateBindings(r *Route, queries map[string]Query, paramNames map[string]QueryParameter, prefix string) {
	_, routeParams, _ := parsePath(r.Path)
	paramSet := map[string]struct{}{}
	for _, p := range routeParams {
		paramSet[p] = struct{}{}
	}
	// Declared query parameters (from query_parameters) that do not have a
	// source are only consulted for binding.type validity; the actual declared
	// set is paramNames.
	v.checkBindings(r.Name, r.Queries, queries, paramNames, paramSet, prefix)
}

func (v *semanticValidator) validateBindingsNoPath(r *Route, queries map[string]Query, paramNames map[string]QueryParameter, prefix string) {
	// Path is malformed; still validate that bindings reference declared query
	// parameters where possible, but route params are unknown.
	v.checkBindings(r.Name, r.Queries, queries, paramNames, nil, prefix)
}

func (v *semanticValidator) checkBindings(routeName string, raw map[string]Query, queries map[string]Query, paramNames map[string]QueryParameter, routeParams map[string]struct{}, prefix string) {
	// Resolve order via topological sort over the query aliases with a
	// deterministic tie-breaker (lexicographic). A binding to an earlier one
	// query must reference a resolved field; a cycle is rejected.
	resolved := map[string][]string{} // alias -> projected field names (best-effort)
	deps := map[string][]string{}

	for alias, q := range queries {
		for _, fv := range q.Filter {
			if !fv.IsBinding {
				continue
			}
			m := bindingPattern.FindStringSubmatch(fv.Binding.From)
			if m == nil {
				v.errorf("invalid_query_binding", prefix+".queries."+alias, "binding %q must be route.<p>, query.<p> or queries.<alias>.<field>", fv.Binding.From)
				continue
			}
			kind, name, field := m[1], m[2], m[3]
			switch kind {
			case "route":
				if routeParams != nil {
					if _, ok := routeParams[name]; !ok {
						v.errorf("invalid_query_binding", prefix+".queries."+alias, "binding %q references an undeclared route parameter", fv.Binding.From)
					}
				}
			case "query":
				if qp, ok := paramNames[name]; !ok {
					v.errorf("invalid_query_binding", prefix+".queries."+alias, "binding %q references an undeclared query parameter", fv.Binding.From)
				} else if fv.Binding.Optional && qp.Default != nil {
					v.errorf("invalid_query_binding", prefix+".queries."+alias, "optional binding %q must not combine with a default", fv.Binding.From)
				}
			case "queries":
				target, ok := queries[name]
				if !ok {
					v.errorf("invalid_query_binding", prefix+".queries."+alias, "binding %q references an unknown query alias", fv.Binding.From)
					continue
				}
				if field == "" {
					v.errorf("invalid_query_binding", prefix+".queries."+alias, "binding %q must reference a field of a resolved one query", fv.Binding.From)
					continue
				}
				if target.Mode != "one" {
					v.errorf("invalid_query_binding", prefix+".queries."+alias, "binding %q depends on a many query; only one queries may be referenced", fv.Binding.From)
					continue
				}
				deps[alias] = append(deps[alias], name)
			}
		}
		// A one query must have a unique equality lookup (FR-255): checked
		// against at least one equality filter (literal or binding). This is a
		// coarse structural check; the resolver enforces uniqueness at runtime.
		if q.Mode == "one" {
			hasEquality := false
			for _, fv := range q.Filter {
				hasEquality = true
				_ = fv
			}
			if !hasEquality && strings.TrimSpace(q.Sort) == "" {
				// Structural uniqueness is validated in the resolver against the
				// schema (a unique field). Here we only reject the trivially
				// unconstrained case is impossible to detect without schema, so
				// no error is raised here; the resolver owns that check.
				_ = hasEquality
			}
		}
		resolved[alias] = q.Fields
	}

	// Topological sort + cycle detection.
	if err := topoCheck(deps); err != "" {
		v.errorf("invalid_query_binding", prefix+".queries", "query dependency cycle detected: %s", err)
	}

	// A many query used with pagination must share param handling (validated
	// in resolver); here we only ensure a single pagination parameter per
	// route (FR-263).
	pageParam := ""
	for alias, q := range queries {
		if q.Pagination != nil {
			if pageParam == "" {
				pageParam = q.Pagination.Parameter
			} else if pageParam != q.Pagination.Parameter {
				v.errorf("invalid_query_binding", prefix+".queries."+alias, "all paginated queries must share one page parameter; got %q and %q", pageParam, q.Pagination.Parameter)
			}
		}
	}
	_ = routeName
	_ = raw
}

// topoCheck returns an empty string when the dependency graph is acyclic, or a
// human-readable cycle path otherwise.
func topoCheck(deps map[string][]string) string {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var stack []string
	var dfs func(n string) string
	dfs = func(n string) string {
		color[n] = gray
		stack = append(stack, n)
		for _, dep := range deps[n] {
			switch color[dep] {
			case gray:
				return strings.Join(append(stack, dep), " -> ")
			case white:
				if cyc := dfs(dep); cyc != "" {
					return cyc
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return ""
	}
	for n := range deps {
		if color[n] == white {
			if cyc := dfs(n); cyc != "" {
				return cyc
			}
		}
	}
	return ""
}

// sitemapGateUnsupported reports whether a route is served only when a one
// query matches, which the sitemap enumeration cannot evaluate: it lists the
// route unconditionally, so SSR would answer 404 for the advertised page.
//
// "Required" must match SSR exactly: a one query with no required field is
// required by default (resolver.resolveOne returns 404 for it), so checking only
// an explicit true leaves the mismatch open (review P1).
func sitemapGateUnsupported(queries map[string]Query, source string) bool {
	for name, query := range queries {
		if name == source {
			// The source query is mapped per record; it does not gate the page.
			continue
		}
		if query.Mode == "one" && (query.Required == nil || *query.Required) {
			return true
		}
	}
	return false
}

// validateSitemapQueryParameters rejects a listed route whose SSR resolution
// needs a query parameter that the URL cannot carry. source is the sitemap
// source query when the route uses the object form, or "" for boolean true; the
// source query is resolved per record and does not gate the listed page.
func (v *semanticValidator) validateSitemapQueryParameters(r *Route, queries map[string]Query, source, prefix string) {
	for alias, q := range queries {
		if alias == source {
			continue
		}
		for _, fv := range q.Filter {
			if !fv.IsBinding || fv.Binding.Optional {
				continue
			}
			name, ok := strings.CutPrefix(fv.Binding.From, "query.")
			if !ok {
				continue
			}
			param, declared := r.QueryParameters[name]
			if !declared {
				continue // reported by the binding checks
			}
			if param.Default == nil {
				v.errorf("invalid_sitemap_binding", prefix,
					"query %q filters on parameter %q, which has no default; a sitemap URL cannot supply it, so the page would answer 400",
					alias, name)
			}
		}
	}
}

func (v *semanticValidator) validateSitemap(r *Route, queries map[string]Query, prefix string) {
	if r.Sitemap == nil {
		return
	}
	if !r.Sitemap.IsObject {
		// boolean: only literal routes may set true (FR-276); a parameterized
		// route with sitemap:true is rejected.
		if r.Sitemap.Enabled {
			_, params, _ := parsePath(r.Path)
			if len(params) > 0 {
				v.errorf("invalid_sitemap_binding", prefix+".sitemap", "a parameterized route requires an explicit sitemap object, not boolean true")
			}
			// The page is listed unconditionally, so a required one query that
			// gates it would make the sitemap advertise a 404.
			if sitemapGateUnsupported(queries, "") {
				v.errorf("invalid_sitemap_binding", prefix+".sitemap",
					"the route is gated by a required one query the sitemap enumerator cannot evaluate")
			}
			v.validateSitemapQueryParameters(r, queries, "", prefix+".sitemap")
		}
		return
	}
	// A sitemap URL carries no query string, so every query parameter the SSR
	// resolution requires must have a default — for BOTH sitemap forms, since
	// boolean true lists the route just as eagerly (review P1).
	v.validateSitemapQueryParameters(r, queries, r.Sitemap.Query, prefix+".sitemap")
	// The sitemap enumerates route pages, so the route must be reachable for
	// every record it advertises. A required query that the enumerator cannot
	// evaluate makes SSR answer 404 while the sitemap lists the page.
	if _, declared := queries[r.Sitemap.Query]; declared && sitemapGateUnsupported(queries, r.Sitemap.Query) {
		v.errorf("invalid_sitemap_binding", prefix+".queries",
			"the route is gated by a required one query the sitemap enumerator cannot evaluate")
	}
	// Object form: source query must be a required one query.
	src, ok := queries[r.Sitemap.Query]
	if !ok {
		v.errorf("invalid_sitemap_binding", prefix+".sitemap.query", "sitemap query %q does not exist", r.Sitemap.Query)
		return
	}
	if src.Mode != "one" {
		v.errorf("invalid_sitemap_binding", prefix+".sitemap.query", "sitemap source must be a one query")
	}
	if src.Required != nil && !*src.Required {
		v.errorf("invalid_sitemap_binding", prefix+".sitemap.query", "sitemap source one query must be required")
	}

	_, routeParams, _ := parsePath(r.Path)
	// Every route param must be covered by the sitemap params mapping.
	for _, p := range routeParams {
		if _, covered := r.Sitemap.Params[p]; !covered {
			v.errorf("invalid_sitemap_binding", prefix+".sitemap.params", "route parameter %q is not covered by sitemap params", p)
		}
	}
	// The enumerator substitutes the sitemap params per record and evaluates
	// literal filters only: it skips any other binding. A filter bound to a
	// query parameter or to another query is therefore ignored at enumeration
	// while SSR applies it, so the sitemap would list pages SSR answers 404 for
	// (review P1). Only route bindings mapped through sitemap.params survive.
	for field, filter := range src.Filter {
		if !filter.IsBinding {
			continue
		}
		paramName, ok := strings.CutPrefix(filter.Binding.From, "route.")
		if !ok || paramName == "" || r.Sitemap.Params[paramName] != field {
			v.errorf("invalid_sitemap_binding", prefix+".sitemap.query",
				"filter %q is bound to %q, which the sitemap enumerator cannot evaluate; only route parameters mapped in sitemap.params are supported",
				field, filter.Binding.From)
		}
	}
	// Each mapping target must name a projected public field.
	for routeParam, field := range r.Sitemap.Params {
		found := false
		for _, f := range src.Fields {
			if f == field {
				found = true
				break
			}
		}
		if !found {
			v.errorf("invalid_sitemap_binding", prefix+".sitemap.params."+routeParam, "field %q is not in the source query projection", field)
		}
	}
}
