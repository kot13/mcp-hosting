package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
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
	"mcp-hosting/internal/platform/dynamic/renderworker"
	"mcp-hosting/internal/platform/dynamic/resolver"
	"mcp-hosting/internal/platform/dynamic/routes"
	"mcp-hosting/internal/platform/sitedb"
)

// DynamicPagesLimits are the effective operator limits for dynamic pages
// (FR-266). Defaults mirror the contract; stricter Data/HTTP/ZIP limits win.
type DynamicPagesLimits struct {
	MaxQueryBytes   int
	MaxQueryParams  int
	RequestTimeout  time.Duration
	MaxRows         int
	MaxContextBytes int
	SitemapMaxBytes int
	SitemapMaxURLs  int
}

// DefaultDynamicPagesLimits returns the documented defaults.
func DefaultDynamicPagesLimits() DynamicPagesLimits {
	return DynamicPagesLimits{
		MaxQueryBytes:   8 << 10,
		MaxQueryParams:  32,
		RequestTimeout:  2 * time.Second,
		MaxRows:         500,
		MaxContextBytes: 2 << 20,
		SitemapMaxBytes: 10 << 20,
		SitemapMaxURLs:  10000,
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
	sources []renderworker.Template
	key     renderworker.RegistryKey
	weight  int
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
	if !capabilities.DynamicPagesAvailable() || (s.renderPool == nil && !s.deps.AllowInProcessRenderForTests) {
		return nil, errDynamicUnavailable
	}
	if s.deps.DataAPI == nil {
		return nil, errors.New("dynamic_pages requires the public data service")
	}
	key := release.SiteID + "/" + release.DeploymentID + "/" + routes.TemplateEngine + "/" + release.ContentDigest
	if cached, ok := s.dynamicCache.load(key); ok {
		s.deps.Metrics.observeDynamic("cache_hit", http.StatusOK, 0, 0)
		return cached, nil
	}
	s.deps.Metrics.observeDynamic("cache_miss", http.StatusOK, 0, 0)
	return s.dynamicCache.getOrBuild(ctx, key, func() (*dynamicSite, error) {
		return s.buildDynamicSite(release)
	})
}

// buildDynamicSite parses the routes declaration, compiles the route table and
// the template registry of one release.
func (s *Server) buildDynamicSite(release *deploy.Release) (*dynamicSite, error) {
	doc, issues := routes.Parse(release.RoutesJSON, 64<<10)
	for _, issue := range issues {
		if issue.Severity == "error" {
			return nil, fmt.Errorf("%w: %s", errDynamicReleaseInvalid, issue.Code)
		}
	}
	table, conflicts := planner.Compile(doc, nil)
	for _, conflict := range conflicts {
		if conflict.Severity == "error" {
			return nil, fmt.Errorf("%w: %s", errDynamicReleaseInvalid, conflict.Code)
		}
	}
	sources, err := readReleaseTemplates(release.TemplatesDir)
	if err != nil {
		return nil, err
	}
	weight := len(release.RoutesJSON) * 8
	for _, source := range sources {
		weight += len(source.Body) + len(source.Path)
	}
	var registry *render.Registry
	if s.renderPool == nil && s.deps.AllowInProcessRenderForTests {
		registry, err = render.Build(sources)
		if err != nil {
			return nil, err
		}
		weight *= 8
	}
	templates := make([]renderworker.Template, 0, len(sources))
	for _, source := range sources {
		templates = append(templates, renderworker.Template{Path: source.Path, Body: source.Body})
	}
	return &dynamicSite{
		table: table, registry: registry, routesDoc: doc, sources: templates, weight: weight,
		key: renderworker.RegistryKey{SiteID: release.SiteID, ReleaseID: release.DeploymentID, Engine: routes.TemplateEngine, Digest: release.ContentDigest},
	}, nil
}

// serveDynamic attempts to serve a dynamic route for the request path. It
// returns true when the request was handled (including 404/405/400), false when
// the path is not a dynamic route and static 404 handling should proceed.
func (s *Server) serveDynamic(w http.ResponseWriter, r *http.Request, release *deploy.Release, sitePath string, preview bool) bool {
	if len(release.RoutesJSON) == 0 {
		return false // static release
	}
	if state := stateFrom(r.Context()); state != nil {
		state.dynamicSite, state.dynamicRelease = release.SiteID, release.DeploymentID
	}
	r, finish, status := s.admitDynamic(r, release.SiteID)
	if status != 0 {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		s.writeDynamicError(w, r, status, preview)
		return true
	}
	defer finish()
	site, err := s.dynamicSiteFor(r.Context(), release)
	if err != nil {
		// A dynamic release that cannot be compiled must fail closed, never
		// fall through to a misleading static 404 (FR-269/273).
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventReleaseFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: err, StatusClass: "5xx",
		})
		status := http.StatusInternalServerError
		if errors.Is(err, errDynamicUnavailable) || r.Context().Err() != nil {
			status = http.StatusServiceUnavailable
		}
		s.writeDynamicError(w, r, status, preview)
		return true
	}

	cr, params, ok := site.table.Match(sitePath)
	redirect := false
	if !ok && sitePath != "/" && !strings.HasSuffix(sitePath, "/") {
		cr, params, ok = site.table.Match(sitePath + "/")
		redirect = ok
	}
	if !ok {
		return false
	}
	if state := stateFrom(r.Context()); state != nil {
		state.dynamicRoute = cr.Name
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.writeDynamicError(w, r, http.StatusMethodNotAllowed, preview)
		return true
	}
	if redirect {
		target := previewPrefix(preview, r) + sitePath + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return true
	}

	started := time.Now()
	s.renderDynamicPage(w, r, release, site, cr, params, sitePath, preview)
	s.observeDynamicRequest("page", r, started, 0)
	return true
}

func (s *Server) renderDynamicPage(w http.ResponseWriter, r *http.Request, release *deploy.Release, site *dynamicSite, cr *planner.CompiledRoute, params map[string]string, sitePath string, preview bool) {
	limits := s.dynamicLimits()

	queryValues, reqErr := parseQueryParameters(cr.QueryParameters, r.URL.RawQuery, limits)
	if reqErr != nil {
		s.writeDynamicError(w, r, reqErr.status, preview)
		return
	}

	ctx := r.Context()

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
	defer closeBackend()
	backend.snapshot.LimitReadBytes(limits.MaxContextBytes)
	schema, err := backend.snapshot.EffectiveSchema(ctx)
	if err != nil {
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return
	}
	for _, query := range cr.Queries {
		collection, exists := schema.Find(query.Collection)
		if !exists && preview {
			s.writeDynamicError(w, r, http.StatusServiceUnavailable, true)
			return
		}
		if !exists || collection.Access.PublicRead == nil || len(collection.Access.PublicRead.Fields) == 0 {
			s.serveDynamicNotFound(w, r, release, preview)
			return
		}
	}
	if len(routes.CheckAgainstSchema(routes.Doc{Routes: []routes.Route{cr.Route}}, schema)) > 0 {
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return
	}
	// All page queries run inside this closure, and the session is released the
	// moment the data is read: the renderer and the response never hold a
	// connection or keep the read transaction open.
	evaluator := resolver.NewWithLimits(backend, limits.MaxRows, int64(s.deps.Config.DataMaxOffset))
	evaluator.SetBackendLimit(s.deps.Config.DataMaxLimit)
	queryStart := time.Now()
	result, err := func() (resolver.Result, error) {
		return evaluator.Eval(ctx, siteCtx, &cr.Route)
	}()
	publicMedia := backend.publicMedia()
	closeBackend()
	queryStatus := result.Status
	if err != nil {
		if errors.Is(err, sitedb.ErrReadBudget) {
			s.deps.Metrics.observeDynamic("budget_rejected", http.StatusServiceUnavailable, 0, 0)
		}
		queryStatus = http.StatusServiceUnavailable
	}
	s.deps.Metrics.observeDynamic("query", queryStatus, time.Since(queryStart), result.Rows)
	if err != nil {
		if errors.Is(err, resolver.ErrBadRequest) {
			s.writeDynamicError(w, r, http.StatusBadRequest, preview)
			return
		}
		if errors.Is(err, resolver.ErrNotFound) {
			s.serveDynamicNotFound(w, r, release, preview)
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
		s.serveDynamicNotFound(w, r, release, preview)
		return
	}

	assets := make(map[string]struct{}, len(release.Index))
	for name := range release.Index {
		assets["/"+name] = struct{}{}
	}
	helper := &render.HelperContext{
		StaticAssets: assets,
		SiteLanguage: siteCtx.Language,
		RouteName:    cr.Name,
		Routes:       site.routesDoc.Routes,
		// The allowlist is what the read session confirmed as public, never
		// inferred from the shape of strings in the context: that context also
		// carries visitor input (review R4, FR-265).
		PublicMedia:     publicMedia,
		PreviewPrefix:   previewPrefix(preview, r),
		PaginationParam: paginationParam(cr),
		PaginationMax:   paginationMax(cr, int64(s.deps.Config.DataMaxOffset)),
		QueryValues:     rawQueryValues(queryValues),
		RouteParams:     params,
	}
	renderStart := time.Now()
	html, err := s.renderDynamicHTML(ctx, site, cr.Template, result.Data, helper)
	if err != nil {
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventRenderFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Route: cr.Name, Error: err, StatusClass: "5xx",
		})
		status := http.StatusInternalServerError
		if errors.Is(err, render.ErrDeadlineExceeded) || ctx.Err() != nil {
			status = http.StatusServiceUnavailable
		}
		if errors.Is(err, render.ErrBudgetExceeded) {
			s.deps.Metrics.observeDynamic("budget_rejected", status, 0, 0)
		}
		s.deps.Metrics.observeDynamic("render", status, time.Since(renderStart), 0)
		s.writeDynamicError(w, r, status, preview)
		return
	}
	s.deps.Metrics.observeDynamic("render", http.StatusOK, time.Since(renderStart), len(html))

	if !preview && r.Method == http.MethodGet && s.deps.Analytics != nil && r.Context().Value(seoAuditKey{}) == nil {
		s.deps.Analytics.RecordNavigation(release.SiteID, sitePath, r.Referer())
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
	if configured := s.deps.Config.DynamicRequestTimeout; configured > 0 {
		limits.RequestTimeout = configured
	}
	if configured := s.deps.Config.DynamicSitemapMaxBytes; configured > 0 {
		limits.SitemapMaxBytes = configured
	}
	if configured := s.deps.Config.DynamicSitemapMaxURLs; configured > 0 {
		limits.SitemapMaxURLs = configured
	}
	return limits
}

// siteBaseURL uses the verified, canonical site host and its configured origin.
func (s *Server) siteBaseURL(release *deploy.Release, r *http.Request) string {
	host := hostInfoFrom(r.Context()).Host
	if s.deps.Domains != nil {
		if active := s.deps.Domains.ActiveHost(r.Context(), release.SiteID); active != "" {
			host = active
		}
	}
	return s.deps.Config.HostURL(host)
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

// canonicalURL retains the declared inputs that actually affect the queries.
func canonicalURL(baseURL, sitePath string, cr *planner.CompiledRoute, values map[string]resolver.QueryValue) string {
	used := make(map[string]bool)
	for _, q := range cr.Queries {
		if q.Pagination != nil {
			used[q.Pagination.Parameter] = true
		}
		for _, filter := range q.Filter {
			if filter.IsBinding {
				if name, ok := strings.CutPrefix(filter.Binding.From, "query."); ok {
					used[name] = true
				}
			}
		}
	}
	query := url.Values{}
	for name := range used {
		value := values[name]
		if !value.Present {
			continue
		}
		param := cr.QueryParameters[name]
		if param.Default != nil {
			if defaultValue, err := convertDefault(param); err == nil && value.Value == defaultValue.Value {
				continue
			}
		}
		query.Set(name, fmt.Sprint(value.Value))
	}
	if encoded := query.Encode(); encoded != "" {
		return baseURL + sitePath + "?" + encoded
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

func paginationMax(cr *planner.CompiledRoute, maxOffset int64) int64 {
	maxPage := int64(0)
	for _, query := range cr.Queries {
		if query.Pagination == nil || query.Pagination.PageSize <= 0 {
			continue
		}
		candidate := maxOffset/int64(query.Pagination.PageSize) + 1
		param := cr.QueryParameters[query.Pagination.Parameter]
		if param.Max != nil {
			candidate = min(candidate, *param.Max)
		}
		if maxPage == 0 || candidate < maxPage {
			maxPage = candidate
		}
	}
	return maxPage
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
		if errors.Is(err, dataapi.ErrNotFound) {
			return resolver.ListPage{}, resolver.ErrNotFound
		}
		if errors.Is(err, dataapi.ErrInvalidPagination) {
			return resolver.ListPage{}, resolver.ErrBadRequest
		}
		return resolver.ListPage{}, err
	}
	return resolver.ListPage{Items: page.Items, HasMore: page.Pagination.HasMore}, nil
}

// ListKeyset serves the sitemap iterator from the same session.
func (b *dataAPIBackend) ListKeyset(ctx context.Context, _ string, collection string, filter map[string]string, afterID string, limit int, fields []string) ([]resolver.KeysetRecord, error) {
	records, err := b.snapshot.ListKeysetProjected(ctx, collection, filter, afterID, limit, fields)
	if err != nil {
		return nil, err
	}
	out := make([]resolver.KeysetRecord, 0, len(records))
	for _, record := range records {
		out = append(out, resolver.KeysetRecord{ID: record.ID, Values: record.Values})
	}
	return out, nil
}
