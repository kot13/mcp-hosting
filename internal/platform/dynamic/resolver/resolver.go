// Package resolver turns a compiled dynamic route plus typed path/query
// parameters into a bounded presentation context for the template renderer
// (FR-253..FR-257, ADR-0033). It performs all reads through an ACL-aware public
// read backend so SSR, the public Data API and the dynamic sitemap share one
// projection + predicate + media policy path. It never receives site IDs, SQL,
// table names or rights from the URL or template; those come from a trusted
// site/release context.
package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"mcp-hosting/internal/platform/dynamic/routes"
)

// ReadBackend is the ACL-aware read service the resolver builds on. It is
// satisfied by the public Data API service (dataapi.Service): every read
// already applies public_read.where, the projection `fields` allowlist, and
// public media resolution.
type ReadBackend interface {
	// List returns a public page of records subject to the current policy.
	List(ctx context.Context, siteID, collection string, params ListParams) (ListPage, error)
	// ListKeyset returns a bounded, stable-ordered page of public records
	// starting after cursor. Used by the dynamic sitemap iterator (FR-258).
	ListKeyset(ctx context.Context, siteID, collection string, filter map[string]string, afterID string, limit int, fields []string) ([]KeysetRecord, error)
}

// KeysetRecord is one projected public record plus its stable id.
type KeysetRecord struct {
	ID     string
	Values map[string]any
}

// ListParams mirrors the public bounded list request.
type ListParams struct {
	Filter map[string]string
	Sort   string
	Desc   bool
	Limit  int
	Offset int
	// Fields is the projection a query declared. The backend still applies the
	// public allowlist; this only narrows it, so a template never sees a
	// public field the query did not ask for (FR-254).
	Fields []string
}

// ListPage is a bounded public page.
type ListPage struct {
	Items   []map[string]any
	HasMore bool
}

// Context carries the trusted per-request inputs. None of these come from the
// URL or template except the typed route/query parameters.
type SiteContext struct {
	SiteID      string // trusted, from the resolved release, never the URL
	Title       string
	Language    string
	BaseURL     string // verified site origin, never Host/X-Forwarded-Host
	RouteName   string
	Canonical   string
	Path        string
	Preview     bool
	RouteParams map[string]string     // typed, slug-validated path parameters
	QueryParams map[string]QueryValue // typed, declared query parameters
}

// QueryValue is a typed, declared query-parameter value. The Type field carries
// the declared type so zero values (false, 0, "") are preserved distinctly from
// absence.
type QueryValue struct {
	Type    string // "string" | "integer" | "boolean"
	Present bool
	Value   any // typed: string, int64, bool
}

// Result is the resolved presentation context for one page.
type Result struct {
	Rows int
	// Data holds the top-level template context: .site, .page, .route, .query
	// and one key per query alias (.alias or .alias.items/.alias.pagination).
	Data map[string]any
	// Status is the HTTP status to serve (200, 404, 400).
	Status int
	// NotFound is the stable, non-leaking reason description (management only).
	NotFound string
}

// ErrNotFound is returned when a required one query has no public result.
var ErrNotFound = errors.New("resolver: not found")

// ErrBadRequest is returned when a declared query parameter is missing/invalid.
var ErrBadRequest = errors.New("resolver: invalid request")

// pageParameterMax returns the declared maximum of the pagination parameter.
func pageParameterMax(route *routes.Route, parameter string) (int64, bool) {
	if route == nil || parameter == "" {
		return 0, false
	}
	param, ok := route.QueryParameters[parameter]
	if !ok || param.Max == nil {
		return 0, false
	}
	return *param.Max, true
}

// maxLimit is the backend's configured maximum list limit.
func (e *Evaluator) maxLimit() int {
	if e.backendLimit > 0 {
		return e.backendLimit
	}
	return MaxBackendLimit
}

// MaxBackendLimit is the highest per-query limit the public Data API accepts
// (DATA_MAX_LIMIT default). The resolver must never request more than this.
const MaxBackendLimit = 100

// MaxPageOffset bounds the offset a page query may compute. It mirrors the
// public Data API offset window so a request outside it is a 400, not 503.
const MaxPageOffset = 10000

// pageWithinWindow reports whether page can be requested: its offset must stay
// inside the offset window. The check is done before any multiplication so it
// can never overflow.
func pageWithinWindow(page, pageSize, maxOffset int64) bool {
	if page < 1 {
		return false
	}
	if pageSize <= 0 {
		return true
	}
	return page-1 <= maxOffset/pageSize
}

// ErrSitemapLimitExceeded signals the sitemap enumeration reached its bounded
// budget without terminating (FR-277): the caller must return 503, never a
// partial 200.
var ErrSitemapLimitExceeded = errors.New("resolver: sitemap limit exceeded")

// SitemapBudget is the shared enumeration budget for one sitemap document.
// Routes contribute in sequence and draw from the same rows/URLs counters, so a
// release with many enumerable routes cannot exceed the operator limit by
// adding routes (FR-277: one budget, 503 on overflow).
type SitemapBudget struct {
	// MaxRows bounds records inspected across all routes.
	MaxRows int
	// MaxURLs bounds URLs emitted across all routes, including literal and
	// static ones the caller adds.
	MaxURLs int
	Rows    int
	URLs    int
}

// IterateResult is the outcome of a dynamic sitemap enumeration.
type IterateResult struct {
	// URLs are canonical, normalized, deduplicated absolute URLs in stable
	// order. Empty when the route is not sitemap-enumerable.
	URLs         []string
	InvalidSlugs int
	LastModified map[string]string
}

// SitemapURLs enumerates canonical URLs for a parameterized dynamic route using
// the stable-id keyset iterator (FR-258, FR-276, FR-277). It applies the same
// predicate, projection and public policy as SSR lookup, never doing a full SSR
// per record. The route draws from the shared budget; exhausting it returns
// ErrSitemapLimitExceeded, never a truncated result.
func (e *Evaluator) SitemapURLs(ctx context.Context, sc SiteContext, route *routes.Route, budget *SitemapBudget) (IterateResult, error) {
	if budget == nil {
		return IterateResult{}, errors.New("resolver: sitemap requires a budget")
	}
	if route.Sitemap == nil || !route.Sitemap.IsObject {
		return IterateResult{}, nil
	}
	spec := route.Sitemap
	src, ok := route.Queries[spec.Query]
	if !ok || src.Mode != "one" {
		return IterateResult{}, errors.New("resolver: sitemap source must be a one query")
	}

	// Literal equality filters only (route-param bindings are substituted per
	// record); query inputs and dependent queries are not supported in v1.
	literalFilters := map[string]string{}
	for field, fv := range src.Filter {
		if fv.IsBinding {
			continue
		}
		literalFilters[field] = scalarString(fv.Literal)
	}

	fields := make([]string, 0, len(spec.Params))
	for _, field := range spec.Params {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	fields = slices.Compact(fields)
	if slices.Contains(src.Fields, "updated_at") {
		fields = append(fields, "updated_at")
	}

	// The keyset page must respect the operator's list limit: a hardcoded 100
	// makes the Data API reject the request whenever DATA_MAX_LIMIT is lower,
	// turning a valid configuration into a 503 (review P1).
	chunkSize := e.maxLimit()
	afterID := ""
	urls := make([]string, 0)
	invalidSlugs := 0
	lastModified := map[string]string{}
	seen := map[string]struct{}{}

	for {
		limit := min(chunkSize, budget.MaxRows-budget.Rows+1)
		records, err := e.backend.ListKeyset(ctx, sc.SiteID, src.Collection, literalFilters, afterID, limit, fields)
		if err != nil {
			return IterateResult{}, err
		}
		if len(records) == 0 {
			break
		}
		afterID = records[len(records)-1].ID
		for _, rec := range records {
			budget.Rows++
			if budget.Rows > budget.MaxRows {
				return IterateResult{}, ErrSitemapLimitExceeded
			}
			path, ok := buildSitemapPath(route.Path, spec.Params, rec.Values)
			if !ok {
				invalidSlugs++
				continue
			}
			full := sc.BaseURL + path
			if _, dup := seen[full]; dup {
				continue
			}
			// Exceed the limit explicitly: returning the so-far URLs with a nil
			// error was a silently truncated document served as 200.
			budget.URLs++
			if budget.URLs > budget.MaxURLs {
				return IterateResult{}, ErrSitemapLimitExceeded
			}
			seen[full] = struct{}{}
			urls = append(urls, full)
			if value, ok := rec.Values["updated_at"].(string); ok {
				if ts, err := time.Parse(time.RFC3339Nano, value); err == nil {
					lastModified[full] = ts.UTC().Format(time.RFC3339)
				}
			}
		}
		if len(records) < limit {
			break
		}
	}

	return IterateResult{URLs: urls, InvalidSlugs: invalidSlugs, LastModified: lastModified}, nil
}

// buildSitemapPath substitutes route params with projected record fields and
// returns the canonical path. It rejects invalid slug values (returning ok=false)
// without including the record payload.
func buildSitemapPath(pathTemplate string, params map[string]string, values map[string]any) (string, bool) {
	out := pathTemplate
	for param, field := range params {
		v, ok := values[field]
		if !ok {
			return "", false
		}
		s, ok := v.(string)
		if !ok || !routes.ValidSlugValue(s) {
			return "", false
		}
		out = replaceParam(out, param, s)
		if out == "" {
			return "", false
		}
	}
	// Every route param must have been replaced.
	if strings.Contains(out, "{") {
		return "", false
	}
	return out, true
}

// replaceParam replaces the whole-segment parameter {name} in a canonical path.
func replaceParam(path, name, value string) string {
	return strings.Replace(path, "{"+name+"}", value, 1)
}

// Evaluator resolves one route against the backend.
type Evaluator struct {
	backend ReadBackend
	// maxRows bounds the total materialized rows across all queries of a page.
	maxRows int
	// backendLimit is the operator's public list limit (DATA_MAX_LIMIT).
	backendLimit int
	// maxOffset is the operator's public offset window. Navigation must use it,
	// not the built-in default, or "Next" can point past what the backend
	// accepts when DATA_MAX_OFFSET is configured lower (review P2).
	maxOffset int64
}

// New creates an evaluator with the default offset window.
func New(backend ReadBackend, maxRows int) *Evaluator {
	return NewWithLimits(backend, maxRows, MaxPageOffset)
}

// NewWithLimits creates an evaluator with the operator's effective offset
// window; the list limit keeps the documented default until SetBackendLimit.
func NewWithLimits(backend ReadBackend, maxRows int, maxOffset int64) *Evaluator {
	if maxRows <= 0 {
		maxRows = 500
	}
	if maxOffset <= 0 {
		maxOffset = MaxPageOffset
	}
	return &Evaluator{backend: backend, maxRows: maxRows, maxOffset: maxOffset, backendLimit: MaxBackendLimit}
}

// SetBackendLimit sets the operator's configured public list limit, which
// bounds the lookahead request.
func (e *Evaluator) SetBackendLimit(limit int) {
	if limit > 0 {
		e.backendLimit = limit
	}
}

// siteContextKey builds the reserved .site map.
func (e *Evaluator) siteContext(sc SiteContext) map[string]any {
	return map[string]any{
		"title":    sc.Title,
		"language": sc.Language,
		"base_url": sc.BaseURL,
	}
}

// pageContext builds the reserved .page map.
func (e *Evaluator) pageContext(sc SiteContext) map[string]any {
	return map[string]any{
		"route_name":    sc.RouteName,
		"canonical_url": sc.Canonical,
		"path":          sc.Path,
		"preview":       sc.Preview,
	}
}

// Eval resolves a route to a presentation context. routeParams and queryParams
// must already be typed and slug-validated by the planner/router. Queries are
// resolved in dependency (DAG) order so a `queries.<alias>.<field>` binding can
// reference an already-resolved one query.
func (e *Evaluator) Eval(ctx context.Context, sc SiteContext, route *routes.Route) (Result, error) {
	data := map[string]any{
		"site":  e.siteContext(sc),
		"page":  e.pageContext(sc),
		"route": sc.RouteParams,
		"query": e.queryContext(sc),
	}

	order, err := dependencyOrder(route.Queries)
	if err != nil {
		return Result{}, err
	}
	resolved := map[string]map[string]any{} // alias -> projected one record
	totalRows := 0
	for _, alias := range order {
		q := route.Queries[alias]
		if q.Mode == "one" {
			record, err := e.resolveOne(ctx, sc, route, q, alias, resolved)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					if q.Required == nil || *q.Required {
						return Result{Status: 404, NotFound: "required record not found"}, nil
					}
					data[alias] = nil
					// Record the absent optional result so a dependent query can
					// tell "dependency resolved to null" from "alias never
					// examined" (FR-256).
					resolved[alias] = nil
					continue
				}
				return Result{}, err
			}
			data[alias] = record
			resolved[alias] = record
			totalRows++
		} else {
			page, err := e.resolveMany(ctx, sc, route, q, alias, resolved)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					// An empty page beyond page 1 is a 404.
					return Result{Status: 404, NotFound: "page not found"}, nil
				}
				return Result{}, err
			}
			data[alias] = map[string]any{
				"items":      page.Items,
				"pagination": page.Pagination,
			}
			totalRows += len(page.Items)
		}
		if totalRows > e.maxRows {
			return Result{}, errors.New("resolver: row budget exceeded")
		}
	}

	return Result{Data: data, Status: 200, Rows: totalRows}, nil
}

// queryContext builds the reserved .query map from declared query parameters.
// Missing optional params are null; declared defaults have been applied by the
// router before this point.
func (e *Evaluator) queryContext(sc SiteContext) map[string]any {
	out := map[string]any{}
	for name, v := range sc.QueryParams {
		if !v.Present {
			out[name] = nil
			continue
		}
		// The declared type is not re-inspected here; the value is already
		// typed. We store the raw value.
		out[name] = v.rawValue()
	}
	return out
}

// rawValue returns the typed scalar for template context.
func (v QueryValue) rawValue() any {
	return v.Value
}

// resolveOne resolves a `one` query: it applies equality filters and expects at
// most one public record. Uniqueness is enforced by the schema (unique field);
// more than one match is an integrity error, never a "first match".
func (e *Evaluator) resolveOne(ctx context.Context, sc SiteContext, route *routes.Route, q routes.Query, alias string, resolved map[string]map[string]any) (map[string]any, error) {
	filters := map[string]string{}
	for field, fv := range q.Filter {
		val, present, err := e.bindFilter(sc, fv, resolved)
		if err != nil {
			return nil, err
		}
		if !present {
			if fv.IsBinding && !fv.Binding.Optional {
				// The dependency resolved to no record (an optional one query
				// returned null): this lookup cannot match anything, so the
				// required one is a 404, not a malformed request (FR-256).
				if dependentOnMissingQuery(fv) {
					return nil, ErrNotFound
				}
				return nil, ErrBadRequest
			}
			continue
		}
		filters[field] = val
	}
	if len(filters) == 0 {
		return nil, errors.New("resolver: one query without an equality filter")
	}

	page, err := e.backend.List(ctx, sc.SiteID, q.Collection, ListParams{
		Filter: filters,
		Limit:  min(2, e.maxLimit()),
		Fields: q.Fields,
	})
	if err != nil {
		return nil, err
	}
	switch len(page.Items) {
	case 0:
		return nil, ErrNotFound
	case 1:
		if page.HasMore {
			return nil, errors.New("resolver: one query matched multiple records (integrity)")
		}
		return projectOne(page.Items[0], q.Fields), nil
	default:
		return nil, errors.New("resolver: one query matched multiple records (integrity)")
	}
}

// resolveMany resolves a `many` query with pagination metadata.
func (e *Evaluator) resolveMany(ctx context.Context, sc SiteContext, route *routes.Route, q routes.Query, alias string, resolved map[string]map[string]any) (*manyPage, error) {
	filters := map[string]string{}
	for field, fv := range q.Filter {
		val, present, err := e.bindFilter(sc, fv, resolved)
		if err != nil {
			return nil, err
		}
		if !present {
			// A missing dependency must not broaden the query: an empty filter
			// would return the whole collection. FR-256: a dependent many
			// returns an empty array when its dependency is absent.
			if dependentOnMissingQuery(fv) {
				return emptyManyPage(), nil
			}
			// A missing optional binding must not broaden the query; a missing
			// required binding is an error (validated by the router too).
			if fv.IsBinding && !fv.Binding.Optional {
				return nil, ErrBadRequest
			}
			continue
		}
		filters[field] = val
	}

	pageSize := 20
	parameter := ""
	if q.Limit != nil {
		pageSize = *q.Limit
	} else if q.Pagination != nil {
		pageSize = q.Pagination.PageSize
		parameter = q.Pagination.Parameter
	}

	// Determine the requested page from the declared pagination parameter.
	page := int64(1)
	if parameter != "" {
		if pv, ok := sc.QueryParams[parameter]; ok && pv.Present {
			if n, ok := pv.Value.(int64); ok {
				page = n
			}
		}
	}
	if page < 1 {
		return nil, ErrBadRequest
	}
	// Reject a page whose offset leaves the supported window before computing
	// it, so the multiplication cannot overflow and the client gets a 400
	// instead of a storage error (F12).
	if !pageWithinWindow(page, int64(pageSize), e.maxOffset) {
		return nil, ErrBadRequest
	}
	offset := (page - 1) * int64(pageSize)
	if offset < 0 || offset > e.maxOffset {
		return nil, ErrBadRequest
	}

	// The declared page parameter may cap the page itself; a page beyond its max
	// is out of range even when the offset window would allow it (review P2).
	if max, ok := pageParameterMax(route, parameter); ok && page > max {
		return nil, ErrBadRequest
	}

	// Lookahead one row to detect the next page. The backend caps the limit at
	// its configured maximum; when page_size is already at that cap we must not
	// request page_size+1, so has_next falls back to the backend's own
	// truncation signal. The cap is the operator's data limit, not a constant.
	lookahead := pageSize + 1
	hasNext := false
	items := []map[string]any(nil)
	if lookahead <= e.maxLimit() {
		pageResp, err := e.backend.List(ctx, sc.SiteID, q.Collection,
			ListParams{Filter: filters, Sort: q.Sort, Limit: lookahead, Offset: int(offset), Fields: q.Fields})
		if err != nil {
			return nil, err
		}
		hasNext = len(pageResp.Items) > pageSize
		items = pageResp.Items
		if hasNext {
			items = items[:pageSize]
		}
	} else {
		pageResp, err := e.backend.List(ctx, sc.SiteID, q.Collection,
			ListParams{Filter: filters, Sort: q.Sort, Limit: pageSize, Offset: int(offset), Fields: q.Fields})
		if err != nil {
			return nil, err
		}
		items = pageResp.Items
		hasNext = pageResp.HasMore
	}
	// Never advertise a next page the request could not ask for: page+1 must
	// stay inside the offset window, otherwise the "Next" link leads to a 400.
	if hasNext && !pageWithinWindow(page+1, int64(pageSize), e.maxOffset) {
		hasNext = false
	}
	if hasNext {
		if max, ok := pageParameterMax(route, parameter); ok && page+1 > max {
			hasNext = false
		}
	}
	if page > 1 && len(items) == 0 {
		return nil, ErrNotFound // an empty page beyond the first is a 404
	}

	return &manyPage{
		Items: items,
		Pagination: map[string]any{
			"page":         page,
			"page_size":    pageSize,
			"has_next":     hasNext,
			"has_previous": page > 1,
		},
	}, nil
}

type manyPage struct {
	Items      []map[string]any
	Pagination map[string]any
}

// dependentOnMissingQuery reports whether a filter value is bound to a
// queries.<alias>.<field> whose one query resolved to no record. Such a
// binding can never produce a value, and the dependent query must answer
// empty/null rather than widen (FR-256).
func dependentOnMissingQuery(fv routes.FilterValue) bool {
	if !fv.IsBinding {
		return false
	}
	return strings.HasPrefix(fv.Binding.From, "queries.")
}

// emptyManyPage is the result of a many query whose dependency is absent: an
// empty array with pagination metadata, never null and never an unfiltered
// read.
func emptyManyPage() *manyPage {
	return &manyPage{
		Items: []map[string]any{},
		Pagination: map[string]any{
			"page":         int64(1),
			"page_size":    int64(0),
			"has_next":     false,
			"has_previous": false,
		},
	}
}

// bindFilter converts a filter value (literal or binding) to its string form
// for the ACL-aware backend. It resolves route.*, query.* and queries.*.<field>
// references. The second result is false when the binding has no value (and may
// be skipped only for explicitly optional bindings).
func (e *Evaluator) bindFilter(sc SiteContext, fv routes.FilterValue, resolved map[string]map[string]any) (string, bool, error) {
	if !fv.IsBinding {
		return scalarString(fv.Literal), true, nil
	}
	from := fv.Binding.From
	if len(from) > 6 && from[:6] == "route." {
		if v, ok := sc.RouteParams[from[6:]]; ok {
			return v, true, nil
		}
		return "", false, nil
	}
	if len(from) > 6 && from[:6] == "query." {
		if v, ok := sc.QueryParams[from[6:]]; ok && v.Present {
			return scalarString(v.rawValue()), true, nil
		}
		return "", false, nil
	}
	if len(from) > 8 && from[:8] == "queries." {
		rest := from[8:]
		dot := indexOfDot(rest)
		if dot < 0 {
			return "", false, errors.New("resolver: invalid queries binding")
		}
		alias, field := rest[:dot], rest[dot+1:]
		rec, ok := resolved[alias]
		if !ok {
			return "", false, errors.New("resolver: queries binding references unresolved alias")
		}
		if v, present := rec[field]; present && v != nil {
			return scalarString(v), true, nil
		}
		return "", false, nil
	}
	return "", false, errors.New("resolver: invalid binding reference")
}

func indexOfDot(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

func scalarString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return fmt.Sprintf("%d", t)
	case float64:
		return fmt.Sprintf("%v", t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("%v", t)
	}
}

// projectOne reduces a record to the declared projection, preserving a stable
// shape for the template. The backend already projected to public fields; this
// is a defensive subset to the route's declared projection.
func projectOne(record map[string]any, fields []string) map[string]any {
	if len(fields) == 0 {
		return record
	}
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		if v, ok := record[f]; ok {
			out[f] = v
		}
	}
	return out
}

// dependencyOrder returns query aliases in dependency (topological) order with
// a deterministic lexicographic tie-break. It is the runtime counterpart of the
// validator's DAG check; the resolver additionally detects cycles defensively.
func dependencyOrder(queries map[string]routes.Query) ([]string, error) {
	edges := map[string][]string{}
	for alias, q := range queries {
		for _, fv := range q.Filter {
			if !fv.IsBinding {
				continue
			}
			from := fv.Binding.From
			if len(from) > 8 && from[:8] == "queries." {
				dep := aliasOf(from)
				if dep != "" {
					edges[alias] = append(edges[alias], dep)
				}
			}
		}
	}
	// Deterministic DFS topological sort.
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	order := make([]string, 0, len(queries))
	var visit func(n string) error
	visit = func(n string) error {
		color[n] = gray
		deps := edges[n]
		sort.Strings(deps)
		for _, d := range deps {
			switch color[d] {
			case gray:
				return errors.New("resolver: query dependency cycle")
			case white:
				if err := visit(d); err != nil {
					return err
				}
			}
		}
		color[n] = black
		order = append(order, n)
		return nil
	}
	names := sortedAliases(queries)
	for _, n := range names {
		if color[n] == white {
			if err := visit(n); err != nil {
				return nil, err
			}
		}
	}
	return order, nil
}

// aliasOf extracts the alias from a queries.<alias>.<field> binding.
func aliasOf(from string) string {
	rest := from[8:]
	dot := indexOfDot(rest)
	if dot < 0 {
		return ""
	}
	return rest[:dot]
}

// sortedAliases returns query aliases sorted lexicographically.
func sortedAliases(queries map[string]routes.Query) []string {
	names := make([]string, 0, len(queries))
	for name := range queries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DataAPI is the minimal surface of the public Data API the adapter needs. It
// is satisfied by *dataapi.Service without importing it here, which keeps the
// resolver free of the transport package.
type DataAPI interface {
	List(ctx context.Context, siteID, collection string, params DataAPIParams) (DataAPIPage, error)
	ListKeyset(ctx context.Context, siteID, collection string, filter map[string]string, afterID string, limit int) ([]DataAPIKeysetRecord, error)
}

// DataAPIParams mirrors dataapi.Params.
type DataAPIParams struct {
	Limit   int
	Offset  int
	Sort    string
	Desc    bool
	Filters map[string]string
}

// DataAPIPage mirrors dataapi.Page.
type DataAPIPage struct {
	Items   []map[string]any
	HasMore bool
}

// DataAPIKeysetRecord mirrors dataapi.KeysetRecord.
type DataAPIKeysetRecord struct {
	ID     string
	Values map[string]any
}
