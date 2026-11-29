package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/dynamic/planner"
	"mcp-hosting/internal/platform/dynamic/render"
	"mcp-hosting/internal/platform/dynamic/resolver"
	"mcp-hosting/internal/platform/dynamic/routes"
)

// DynamicPagesLimits are the effective operator limits for dynamic pages
// (FR-266). Defaults mirror the contract; stricter Data/HTTP/ZIP limits win.
type DynamicPagesLimits struct {
	MaxQueryBytes  int
	MaxQueryParams int
	RequestTimeout time.Duration
	MaxRows        int
	SitemapMaxURLs int
}

// DefaultDynamicPagesLimits returns the documented defaults.
func DefaultDynamicPagesLimits() DynamicPagesLimits {
	return DynamicPagesLimits{
		MaxQueryBytes:  8 << 10,
		MaxQueryParams: 32,
		RequestTimeout: 2 * time.Second,
		MaxRows:        500,
		SitemapMaxURLs: 10000,
	}
}

// dynamicSite bundles a release's compiled dynamic state (route table +
// template registry), built lazily once per release and cached immutably.
type dynamicSite struct {
	table     *planner.Table
	registry  *render.Registry
	routesDoc routes.Doc
	// sources are the release templates as shipped, sent to a render worker
	// when one is configured.
	sources []render.Source
}

// errDynamicUnavailable marks a dynamic release that cannot be served because
// the capability is switched off in this build.
var errDynamicUnavailable = errors.New("dynamic pages are not available in this build")

// dynamicRequestError reports a non-leaking status for a dynamic request.
type dynamicRequestError struct {
	status int
	reason string
}

func (e *dynamicRequestError) Error() string { return e.reason }

// dynamicSiteFor lazily builds and caches the compiled dynamic state of a
// release. It returns nil when the release is static (no routes).
func (s *Server) dynamicSiteFor(ctx context.Context, release *deploy.Release) (*dynamicSite, error) {
	if len(release.RoutesJSON) == 0 {
		return nil, nil
	}
	// The serving path honours the runtime switch too: a dynamic release that
	// exists on disk (published preview, prepared deployment) must not reach
	// template compilation while the capability is unavailable (review P1).
	if !capabilities.DynamicPagesAvailable() {
		return nil, errDynamicUnavailable
	}
	if s.deps.DataAPI == nil {
		return nil, errors.New("dynamic_pages requires the public data service")
	}
	if cached, ok := s.dynamicCache.load(release.DeploymentID); ok {
		return cached, nil
	}
	return s.dynamicCache.getOrBuild(ctx, release.DeploymentID, func() (*dynamicSite, error) {
		return s.buildDynamicSite(release)
	})
}

// buildDynamicSite parses the routes declaration, compiles the route table and
// the template registry of one release.
func (s *Server) buildDynamicSite(release *deploy.Release) (*dynamicSite, error) {
	doc, issues := routes.Parse(release.RoutesJSON, 64<<10)
	for _, issue := range issues {
		if issue.Severity == "error" {
			return nil, fmt.Errorf("dynamic release is invalid: %s", issue.Code)
		}
	}
	table, conflicts := planner.Compile(doc, nil)
	for _, conflict := range conflicts {
		if conflict.Severity == "error" {
			return nil, fmt.Errorf("dynamic release has route conflicts: %s", conflict.Code)
		}
	}
	sources, err := readReleaseTemplates(release.TemplatesDir)
	if err != nil {
		return nil, err
	}
	registry, err := render.Build(sources)
	if err != nil {
		return nil, err
	}
	return &dynamicSite{table: table, registry: registry, routesDoc: doc, sources: sources}, nil
}

// serveDynamic attempts to serve a dynamic route for the request path. It
// returns true when the request was handled (including 404/405/400), false when
// the path is not a dynamic route and static 404 handling should proceed.
func (s *Server) serveDynamic(w http.ResponseWriter, r *http.Request, release *deploy.Release, sitePath string, preview bool) bool {
	if len(release.RoutesJSON) == 0 {
		return false // static release
	}
	site, err := s.dynamicSiteFor(r.Context(), release)
	if err != nil {
		// A dynamic release that cannot be compiled must fail closed, never
		// fall through to a misleading static 404 (FR-269/273).
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventReleaseFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: err, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return true
	}

	// Canonical redirect: /products/bike → /products/bike/ preserving query. In
	// preview the target must stay inside the signed prefix, otherwise the
	// redirect jumps the reviewer to the published release (F9).
	if !strings.HasSuffix(sitePath, "/") && sitePath != "/" {
		if cr, _, ok := site.table.Match(sitePath + "/"); ok && !cr.Literal() {
			target := previewPrefix(preview, r) + sitePath + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return true
		}
	}
	cr, params, ok := site.table.Match(sitePath)
	if !ok {
		return false
	}

	// Methods: only GET/HEAD on a matched dynamic route (FR-252). The route is
	// matched first, so a matched URL answers 405 with Allow instead of the 404
	// an unmatched one gets.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.writeDynamicError(w, r, http.StatusMethodNotAllowed, preview)
		return true
	}

	s.renderDynamicPage(w, r, release, site, cr, params, sitePath, preview)
	return true
}

func (s *Server) renderDynamicPage(w http.ResponseWriter, r *http.Request, release *deploy.Release, site *dynamicSite, cr *planner.CompiledRoute, params map[string]string, sitePath string, preview bool) {
	limits := s.dynamicLimits()

	queryValues, reqErr := parseQueryParameters(cr.QueryParameters, r.URL.RawQuery, limits)
	if reqErr != nil {
		s.writeDynamicError(w, r, reqErr.status, preview)
		return
	}

	ctx, cancel := contextWithTimeout(r.Context(), limits.RequestTimeout)
	defer cancel()

	baseURL := s.siteBaseURL(release, r)
	siteCtx := resolver.SiteContext{
		SiteID:      release.SiteID,
		Title:       manifestTitle(release),
		Language:    manifestLanguage(release),
		BaseURL:     baseURL,
		RouteName:   cr.Name,
		Canonical:   canonicalURL(baseURL, sitePath, cr, queryValues),
		Path:        sitePath,
		Preview:     preview,
		RouteParams: params,
		QueryParams: queryValues,
	}

	// One consistent snapshot for the whole page: every query, the access
	// policy and the media lookups read the same schema revision (F4).
	backend, closeBackend, backendErr := s.newDataAPIBackend(ctx, release.SiteID)
	if backendErr != nil {
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventSnapshotFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Route: cr.Name, Error: backendErr, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return
	}
	// All page queries run inside this closure, and the session is released the
	// moment the data is read: the renderer and the response never hold a
	// connection or keep the read transaction open.
	evaluator := resolver.NewWithLimits(backend, limits.MaxRows, int64(s.deps.Config.DataMaxOffset))
	evaluator.SetBackendLimit(s.deps.Config.DataMaxLimit)
	result, err := func() (resolver.Result, error) {
		return evaluator.Eval(ctx, siteCtx, &cr.Route)
	}()
	publicMedia := backend.publicMedia()
	closeBackend()
	if err != nil {
		if errors.Is(err, resolver.ErrBadRequest) {
			s.writeDynamicError(w, r, http.StatusBadRequest, preview)
			return
		}
		if errors.Is(err, resolver.ErrNotFound) {
			s.serveNotFound(w, r, release, preview)
			return
		}
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventQueryFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Route: cr.Name, Error: err, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return
	}
	if result.Status == http.StatusNotFound {
		s.serveNotFound(w, r, release, preview)
		return
	}

	helper := &render.HelperContext{
		SiteLanguage: siteCtx.Language,
		RouteName:    cr.Name,
		Routes:       site.routesDoc.Routes,
		// The allowlist is what the read session confirmed as public, never
		// inferred from the shape of strings in the context: that context also
		// carries visitor input (review R4, FR-265).
		PublicMedia:     publicMedia,
		PreviewPrefix:   previewPrefix(preview, r),
		PaginationParam: paginationParam(cr),
		QueryValues:     rawQueryValues(queryValues),
		RouteParams:     params,
	}
	html, err := s.renderDynamicHTML(ctx, site, cr.Template, result.Data, helper)
	if err != nil {
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventRenderFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Route: cr.Name, Error: err, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusInternalServerError, preview)
		return
	}

	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	if preview {
		header.Set("X-Robots-Tag", "noindex, nofollow")
		header.Set("Referrer-Policy", "no-referrer")
	}
	header.Set("Content-Length", strconv.Itoa(len(html)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(html)
	}
}

// writeDynamicError emits a non-leaking HTML/plain error for a dynamic page.
func (s *Server) writeDynamicError(w http.ResponseWriter, r *http.Request, status int, preview bool) {
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	if preview {
		header.Set("X-Robots-Tag", "noindex, nofollow")
		header.Set("Referrer-Policy", "no-referrer")
	}
	body := "<!doctype html><html><head><meta charset=\"utf-8\"><title>" +
		strconv.Itoa(status) + "</title></head><body><h1>" + strconv.Itoa(status) + "</h1></body></html>"
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

func (s *Server) dynamicLimits() DynamicPagesLimits {
	limits := DefaultDynamicPagesLimits()
	if configured := s.deps.Config.DynamicSitemapMaxURLs; configured > 0 {
		limits.SitemapMaxURLs = configured
	}
	return limits
}

// siteBaseURL returns the verified origin for canonical URLs. It never trusts
// arbitrary Host / X-Forwarded-Host (FR-259, ADR-0004).
func (s *Server) siteBaseURL(release *deploy.Release, r *http.Request) string {
	info := hostInfoFrom(r.Context())
	scheme := "https"
	if r.TLS == nil && !info.Custom {
		if strings.HasPrefix(info.Host, "localhost") || strings.HasPrefix(info.Host, "127.0.0.1") {
			scheme = "http"
		}
	}
	if info.Custom || strings.Contains(info.Host, ".") {
		return scheme + "://" + info.Host
	}
	return scheme + "://" + info.Host
}

func manifestTitle(release *deploy.Release) string {
	if release.Manifest.Site != nil && release.Manifest.Site.Title != "" {
		return release.Manifest.Site.Title
	}
	return release.Manifest.Name
}

func manifestLanguage(release *deploy.Release) string {
	if release.Manifest.Site != nil && release.Manifest.Site.Language != "" {
		return release.Manifest.Site.Language
	}
	return "en"
}

// canonicalURL builds the canonical URL, including page>1 but omitting page=1.
func canonicalURL(baseURL, sitePath string, cr *planner.CompiledRoute, values map[string]resolver.QueryValue) string {
	param := paginationParam(cr)
	if param == "" {
		return baseURL + sitePath
	}
	if v, ok := values[param]; ok && v.Present {
		if n, ok := v.Value.(int64); ok && n > 1 {
			return baseURL + sitePath + "?" + param + "=" + strconv.FormatInt(n, 10)
		}
	}
	return baseURL + sitePath
}

func paginationParam(cr *planner.CompiledRoute) string {
	for _, q := range cr.Queries {
		if q.Pagination != nil {
			return q.Pagination.Parameter
		}
	}
	return ""
}

// previewPrefix reconstructs the signed preview prefix from the request path so
// helpers produce preview-scoped URLs (FR-263). The preview handler stripped
// the prefix before routing, so it is read back from the original URL:
// "/_platform/preview/<token>/<path>" yields "/_platform/preview/<token>".
// Without it, links built during preview navigation would silently point at the
// published release.
func previewPrefix(preview bool, r *http.Request) string {
	if !preview {
		return ""
	}
	rest, ok := strings.CutPrefix(r.URL.Path, deploy.PreviewPathPrefix)
	if !ok {
		return ""
	}
	token, _, _ := strings.Cut(rest, "/")
	if token == "" {
		return ""
	}
	return deploy.PreviewPathPrefix + token
}

func rawQueryValues(values map[string]resolver.QueryValue) map[string]string {
	out := make(map[string]string, len(values))
	for k, v := range values {
		if v.Present {
			out[k] = fmt.Sprint(v.Value)
		}
	}
	return out
}

// parseQueryParameters types and bounds the declared query parameters
// (FR-252). Unknown keys are ignored; a repeated declared key, an invalid
// value or an oversized count is a 400.
func parseQueryParameters(declared map[string]routes.QueryParameter, rawQuery string, limits DynamicPagesLimits) (map[string]resolver.QueryValue, *dynamicRequestError) {
	// Bound the raw query before parsing (FR-252).
	if len(rawQuery) > limits.MaxQueryBytes {
		return nil, &dynamicRequestError{status: http.StatusBadRequest, reason: "query too large"}
	}
	out := make(map[string]resolver.QueryValue, len(declared))
	for name, param := range declared {
		out[name] = resolver.QueryValue{Type: param.Type}
	}
	if rawQuery == "" {
		return applyDefaults(out, declared), nil
	}
	pairs := strings.Split(rawQuery, "&")
	if len(pairs) > limits.MaxQueryParams {
		return nil, &dynamicRequestError{status: http.StatusBadRequest, reason: "too many query parameters"}
	}
	seen := make(map[string]struct{}, len(pairs))
	for _, pair := range pairs {
		if pair == "" {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		decodedKey, err := urlQueryUnescape(key)
		if err != nil {
			return nil, &dynamicRequestError{status: http.StatusBadRequest, reason: "malformed query"}
		}
		param, isDeclared := declared[decodedKey]
		if !isDeclared {
			continue // unknown keys are ignored (e.g. UTM)
		}
		if _, dup := seen[decodedKey]; dup {
			return nil, &dynamicRequestError{status: http.StatusBadRequest, reason: "repeated query parameter"}
		}
		seen[decodedKey] = struct{}{}
		decodedValue, err := urlQueryUnescape(value)
		if err != nil {
			return nil, &dynamicRequestError{status: http.StatusBadRequest, reason: "malformed query"}
		}
		converted, convErr := convertQueryValue(param, decodedValue)
		if convErr != nil {
			return nil, &dynamicRequestError{status: http.StatusBadRequest, reason: "invalid query parameter"}
		}
		out[decodedKey] = converted
	}
	return applyDefaults(out, declared), nil
}

// applyDefaults fills missing parameters that declare a default.
func applyDefaults(out map[string]resolver.QueryValue, declared map[string]routes.QueryParameter) map[string]resolver.QueryValue {
	for name, param := range declared {
		if v := out[name]; v.Present {
			continue
		}
		if param.Default == nil {
			continue
		}
		if converted, err := convertDefault(param); err == nil {
			out[name] = converted
		}
	}
	return out
}

// convertQueryValue validates and types a single declared parameter value.
func convertQueryValue(param routes.QueryParameter, raw string) (resolver.QueryValue, error) {
	switch param.Type {
	case "string":
		if param.MaxLength != nil && len([]rune(raw)) > *param.MaxLength {
			return resolver.QueryValue{}, errors.New("too long")
		}
		return resolver.QueryValue{Type: "string", Present: true, Value: raw}, nil
	case "integer":
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return resolver.QueryValue{}, err
		}
		if param.Min != nil && n < *param.Min {
			return resolver.QueryValue{}, errors.New("below min")
		}
		if param.Max != nil && n > *param.Max {
			return resolver.QueryValue{}, errors.New("above max")
		}
		return resolver.QueryValue{Type: "integer", Present: true, Value: n}, nil
	case "boolean":
		switch raw {
		case "true":
			return resolver.QueryValue{Type: "boolean", Present: true, Value: true}, nil
		case "false":
			return resolver.QueryValue{Type: "boolean", Present: true, Value: false}, nil
		default:
			return resolver.QueryValue{}, errors.New("invalid boolean")
		}
	default:
		return resolver.QueryValue{}, errors.New("unknown parameter type")
	}
}

func convertDefault(param routes.QueryParameter) (resolver.QueryValue, error) {
	if param.Default == nil {
		return resolver.QueryValue{}, errors.New("no default")
	}
	return convertQueryValue(param, fmt.Sprint(*param.Default))
}

// urlQueryUnescape decodes a query component with + as space.
func urlQueryUnescape(s string) (string, error) {
	s = strings.ReplaceAll(s, "+", " ")
	return urlUnescape(s)
}

func urlUnescape(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", errors.New("truncated escape")
		}
		hi := unhex(s[i+1])
		lo := unhex(s[i+2])
		if hi < 0 || lo < 0 {
			return "", errors.New("invalid escape")
		}
		b.WriteByte(byte(hi<<4 | lo))
		i += 2
	}
	return b.String(), nil
}

func unhex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// readReleaseTemplates loads the materialized private templates of a release
// into render sources. Templates are read from the immutable release directory
// only, never from a mutable staging area (FR-268). Nested directories under
// pages/ and partials/ are allowed by the contract (FR-249), so the walk is
// recursive, exactly like validation and serving must agree.
func readReleaseTemplates(templatesDir string) ([]render.Source, error) {
	if templatesDir == "" {
		return nil, errors.New("dynamic release has no materialized templates")
	}
	var sources []render.Source
	for _, root := range []string{"pages", "partials"} {
		dir := filepath.Join(templatesDir, root)
		if _, err := os.Stat(dir); err != nil {
			if root == "partials" && os.IsNotExist(err) {
				continue
			}
			return nil, errors.New("dynamic release templates unavailable")
		}
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".html") {
				return nil
			}
			relative, err := filepath.Rel(templatesDir, path)
			if err != nil {
				return err
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sources = append(sources, render.Source{Path: filepath.ToSlash(relative), Body: string(body)})
			return nil
		})
		if err != nil {
			return nil, errors.New("dynamic release template unreadable")
		}
	}
	return sources, nil
}

// contextWithTimeout is a thin wrapper used by dynamic rendering.
func contextWithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, d)
}

// dataAPIBackend adapts the public Data API service to resolver.ReadBackend so
// SSR, the public API and the sitemap share one ACL-aware read path (FR-253).
// All reads of one page go through a single Snapshot: the queries, the access
// policy and the media lookups must observe one schema revision (FR-254, F4).
type dataAPIBackend struct {
	snapshot *dataapi.Snapshot
}

// newDataAPIBackend opens a consistent read session for one request. The caller
// must Close it once the page (including its HTML render) is done.
func (s *Server) newDataAPIBackend(ctx context.Context, siteID string) (*dataAPIBackend, func(), error) {
	snapshot, err := s.deps.DataAPI.OpenSnapshot(ctx, siteID)
	if err != nil {
		return nil, nil, err
	}
	return &dataAPIBackend{snapshot: snapshot}, func() { _ = snapshot.Close() }, nil
}

// publicMedia is the media allowlist the session confirmed for this page.
func (b *dataAPIBackend) publicMedia() map[string]struct{} { return b.snapshot.PublicMedia() }

func (b *dataAPIBackend) List(ctx context.Context, _ string, collection string, params resolver.ListParams) (resolver.ListPage, error) {
	page, err := b.snapshot.List(ctx, collection, dataapi.Params{
		Limit:   params.Limit,
		Offset:  params.Offset,
		Sort:    params.Sort,
		Desc:    params.Desc,
		Filters: params.Filter,
		Fields:  params.Fields,
	})
	if err != nil {
		// A page outside the supported offset window is the client's mistake,
		// so the page answers 400 rather than 503 (F12).
		if errors.Is(err, dataapi.ErrInvalidPagination) {
			return resolver.ListPage{}, resolver.ErrBadRequest
		}
		return resolver.ListPage{}, err
	}
	return resolver.ListPage{Items: page.Items, HasMore: page.Pagination.HasMore}, nil
}

// ListKeyset serves the sitemap iterator from the same session.
func (b *dataAPIBackend) ListKeyset(ctx context.Context, _ string, collection string, filter map[string]string, afterID string, limit int) ([]resolver.KeysetRecord, error) {
	records, err := b.snapshot.ListKeyset(ctx, collection, filter, afterID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]resolver.KeysetRecord, 0, len(records))
	for _, record := range records {
		out = append(out, resolver.KeysetRecord{ID: record.ID, Values: record.Values})
	}
	return out, nil
}
