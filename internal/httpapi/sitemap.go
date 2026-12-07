package httpapi

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/dynamic/resolver"
	"mcp-hosting/internal/platform/dynamic/routes"
)

// serveDynamicSitemap builds /sitemap.xml from the static derived sitemap of
// the release plus the dynamic sitemap entries of the active release, computed
// from the CURRENT public data on every request (FR-276, FR-277). It returns
// false when the release has no dynamic sitemap contribution, letting the
// static derived file be served unchanged.
func (s *Server) serveDynamicSitemap(w http.ResponseWriter, r *http.Request, release *deploy.Release, preview bool) bool {
	// Preview and non-GET never get the merged dynamic sitemap.
	if preview || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	if len(release.RoutesJSON) == 0 || !release.Manifest.DynamicSitemapAllowed() {
		return false
	}
	if state := stateFrom(r.Context()); state != nil {
		state.dynamicSite, state.dynamicRelease, state.dynamicRoute = release.SiteID, release.DeploymentID, "sitemap.xml"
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
	started := time.Now()
	urlCount := 0
	defer func() { s.observeDynamicRequest("sitemap", r, started, urlCount) }()
	fail := func(err error) {
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventSitemapFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: err, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
	}
	site, err := s.dynamicSiteFor(r.Context(), release)
	if err != nil {
		// The release declares dynamic pages but its registry cannot be built.
		// Falling through would serve the raw public/sitemap.xml with 200: a
		// document that skips the merge and the budget entirely (review P1).
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventSitemapFailed, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: err, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return true
	}
	if site == nil {
		return false
	}
	hasEntries := false
	for _, route := range site.routesDoc.Routes {
		if route.Sitemap != nil && (route.Sitemap.Enabled || route.Sitemap.IsObject) {
			hasEntries = true
			break
		}
	}
	if !hasEntries {
		return false
	}
	limits := s.dynamicLimits()
	ctx := r.Context()

	baseURL := s.siteBaseURL(release, r)
	// The sitemap has its own row budget (FR-277): it enumerates whole
	// collections, so the per-page SSR row limit would cap a normal catalogue
	// at a few hundred URLs and turn it into a 503.
	// The whole sitemap is one consistent read: all its routes and their
	// policies come from the same schema revision (F4).
	backend, closeBackend, backendErr := s.newDataAPIBackend(ctx, release.SiteID)
	if backendErr != nil {
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventSitemapSnapshot, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: backendErr, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return true
	}
	// Every early return below (budget overflow, iterator failure) must release
	// the session: the manager reference is only returned by Close, and an
	// aborted transaction does not do it. Closing twice is harmless, so the
	// success path still closes the session before building XML.
	defer closeBackend()
	schema, err := backend.snapshot.EffectiveSchema(ctx)
	if err != nil {
		fail(err)
		return true
	}
	evaluator := resolver.NewWithLimits(backend, limits.SitemapMaxURLs, int64(s.deps.Config.DataMaxOffset))
	evaluator.SetBackendLimit(s.deps.Config.DataMaxLimit)

	// One budget for the whole document (FR-277): every route, and the static
	// and literal entries charged below, draw from it.
	budget := &resolver.SitemapBudget{MaxRows: limits.SitemapMaxURLs, MaxURLs: limits.SitemapMaxURLs}

	var dynamicURLs []string
	lastModified := map[string]string{}
	invalidSlugs := 0
	compatible := routes.Doc{}
	for i := range site.routesDoc.Routes {
		rt := &site.routesDoc.Routes[i]
		if rt.Sitemap == nil || !rt.Sitemap.Enabled && !rt.Sitemap.IsObject {
			continue
		}
		if len(routes.CheckAgainstSchema(routes.Doc{Routes: []routes.Route{*rt}}, schema)) == 0 {
			compatible.Routes = append(compatible.Routes, *rt)
		}
	}
	for i := range compatible.Routes {
		rt := &compatible.Routes[i]
		if !rt.Sitemap.IsObject {
			continue
		}
		sc := resolver.SiteContext{
			SiteID:    release.SiteID,
			Title:     manifestTitle(release),
			Language:  manifestLanguage(release),
			BaseURL:   baseURL,
			RouteName: rt.Name,
			Path:      rt.Path,
			Preview:   false,
		}
		result, iterErr := evaluator.SitemapURLs(ctx, sc, rt, budget)
		if iterErr != nil {
			fail(iterErr)
			return true
		}
		dynamicURLs = append(dynamicURLs, result.URLs...)
		maps.Copy(lastModified, result.LastModified)
		invalidSlugs += result.InvalidSlugs
	}
	if invalidSlugs > 0 {
		s.deps.Logger.Warn("sitemap_invalid_slugs", "site_id", release.SiteID,
			"release_id", release.DeploymentID, "request_id", requestIDFrom(ctx), "count", invalidSlugs)
	}

	// Enumeration is complete: release the read session before building XML, so
	// no connection is held while the document is assembled and written.
	closeBackend()
	// Static pages and literal routes are part of the same document: dropping
	// them would replace a complete sitemap with a partial one (FR-276). They
	// are charged against the same budget before the document is built.
	staticURLs, staticErr := s.readStaticSitemap(release, baseURL, s.deps.Config.SiteURL(hostInfoFrom(ctx).Slug), limits.SitemapMaxBytes)
	if staticErr != nil {
		fail(staticErr)
		return true
	}
	// Entries owned by dynamic routes must come from the live public snapshot.
	staticURLs = filterStaticSitemapURLs(staticURLs, site)
	literal := literalSitemapURLs(baseURL, &compatible)
	body, err := mergeSitemap(ctx, baseURL, staticURLs, dynamicURLs, literal, sitemapOutput{
		maxBytes: limits.SitemapMaxBytes, maxURLs: limits.SitemapMaxURLs, lastModified: lastModified,
	})
	if err != nil {
		fail(err)
		return true
	}

	urlCount = len(literal) + len(dynamicURLs) + len(staticURLs)
	writeSitemapResponse(w, r, body)
	return true
}

func (s *Server) serveGeneratedSitemap(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	limits := s.dynamicLimits()
	baseURL := s.siteBaseURL(release, r)
	locations, _, err := readSitemapFile(release.OverlayDir, int64(limits.SitemapMaxBytes))
	if err == nil {
		body, buildErr := mergeSitemap(r.Context(), baseURL, rebaseSitemapURLs(locations, baseURL, ""), nil, nil,
			sitemapOutput{maxBytes: limits.SitemapMaxBytes, maxURLs: limits.SitemapMaxURLs})
		if buildErr == nil {
			writeSitemapResponse(w, r, body)
			return
		}
		err = buildErr
	}
	logDynamicFailure(s.deps.Logger, dynamicFailure{
		Event: eventSitemapFailed, RequestID: requestIDFrom(r.Context()),
		SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: err, StatusClass: "5xx",
	})
	s.writeDynamicError(w, r, http.StatusServiceUnavailable, false)
}

func writeSitemapResponse(w http.ResponseWriter, r *http.Request, body []byte) {
	header := w.Header()
	header.Set("Content-Type", "application/xml; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// readStaticSitemap merges generated and authored entries on the current origin.
func (s *Server) readStaticSitemap(release *deploy.Release, baseURL, slugURL string, maxBytes int) ([]string, error) {
	derived, size, err := readSitemapFile(release.OverlayDir, int64(maxBytes))
	if err != nil {
		return nil, err
	}
	authored, _, err := readSitemapFile(release.PublicDir, int64(maxBytes)-size)
	if err != nil {
		return nil, err
	}
	if slugURL == "" {
		slugURL = baseURL
	}
	return append(rebaseSitemapURLs(derived, baseURL, ""), rebaseSitemapURLs(authored, baseURL, slugURL)...), nil
}

func readSitemapFile(root string, limit int64) ([]string, int64, error) {
	if root == "" {
		return nil, 0, nil
	}
	file, err := os.Open(filepath.Join(root, "sitemap.xml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, 0, err
	}
	size := int64(len(body))
	if size > limit {
		return nil, 0, resolver.ErrSitemapLimitExceeded
	}
	locations, err := sitemapLocations([]string{string(body)})
	return locations, size, err
}

// rebaseSitemapURLs accepts every host in the platform-generated overlay. For
// authored entries it only accepts the current origin or this site's slug host.
func rebaseSitemapURLs(locations []string, baseURL, authoredSlugURL string) []string {
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" {
		return nil
	}
	slug, err := url.Parse(authoredSlugURL)
	if err != nil {
		return nil
	}
	filtered := locations[:0]
	for _, loc := range locations {
		u, err := url.Parse(loc)
		if err != nil || u.Host == "" || u.User != nil {
			continue
		}
		if authoredSlugURL != "" && u.Hostname() != base.Hostname() && u.Hostname() != slug.Hostname() {
			continue
		}
		u.Scheme, u.Host = base.Scheme, base.Host
		filtered = append(filtered, u.String())
	}
	return filtered
}

func filterStaticSitemapURLs(locations []string, site *dynamicSite) []string {
	filtered := locations[:0]
	for _, loc := range locations {
		u, err := url.Parse(loc)
		if err != nil {
			continue
		}
		route, _, matched := site.table.Match(u.Path)
		if !matched && !strings.HasSuffix(u.Path, "/") {
			route, _, matched = site.table.Match(u.Path + "/")
		}
		if !matched || route.Sitemap == nil {
			filtered = append(filtered, loc)
		}
	}
	return filtered
}

// sitemapLocations extracts the <loc> values of one or more sitemap documents.
func sitemapLocations(documents []string) ([]string, error) {
	var out []string
	for _, document := range documents {
		if strings.TrimSpace(document) == "" {
			continue
		}
		var doc struct {
			XMLName xml.Name `xml:"urlset"`
			URLs    []struct {
				Loc string `xml:"loc"`
			} `xml:"url"`
		}
		if err := xml.Unmarshal([]byte(document), &doc); err != nil {
			return nil, err
		}
		for _, u := range doc.URLs {
			if loc := strings.TrimSpace(u.Loc); loc != "" {
				out = append(out, loc)
			}
		}
	}
	return out, nil
}

// literalSitemapURLs lists the absolute canonical URLs of routes whose path has
// no parameters and which declare sitemap: true. Parameterized routes are
// enumerated from data and must never be emitted as a literal.
func literalSitemapURLs(baseURL string, doc *routes.Doc) []string {
	if doc == nil {
		return nil
	}
	var out []string
	for i := range doc.Routes {
		rt := &doc.Routes[i]
		if rt.Sitemap == nil || !rt.Sitemap.Enabled || rt.Sitemap.IsObject {
			continue
		}
		if strings.Contains(rt.Path, "{") {
			continue
		}
		out = append(out, strings.TrimSuffix(baseURL, "/")+rt.Path)
	}
	return out
}

type sitemapOutput struct {
	maxBytes     int
	maxURLs      int
	lastModified map[string]string
}

// mergeSitemap combines the static document with the dynamic and literal URLs
// into one deduplicated, stably ordered urlset. A malformed static document is
// an error: silently dropping it would publish a partial sitemap.
func mergeSitemap(ctx context.Context, baseURL string, staticURLs, dynamicURLs, literalURLs []string, output sitemapOutput) ([]byte, error) {
	urls := map[string]struct{}{}
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	for _, loc := range staticURLs {
		u, err := url.Parse(strings.TrimSpace(loc))
		if err != nil || u.Hostname() != base.Hostname() || u.User != nil {
			continue
		}
		if _, _, valid := parseSitePath(u.Path); !valid {
			continue
		}
		u.Scheme, u.Host = base.Scheme, base.Host
		u.RawPath, u.RawQuery, u.Fragment, u.ForceQuery = "", "", "", false
		urls[u.String()] = struct{}{}
	}
	for _, u := range literalURLs {
		if u != "" {
			urls[u] = struct{}{}
		}
	}
	for _, u := range dynamicURLs {
		if u != "" {
			urls[u] = struct{}{}
		}
	}
	if len(urls) > output.maxURLs {
		return nil, resolver.ErrSitemapLimitExceeded
	}
	merged := make([]string, 0, len(urls))
	for u := range urls {
		merged = append(merged, u)
	}
	sort.Strings(merged)
	return buildSitemapXML(ctx, merged, output)
}

// buildSitemapXML renders a urlset with XML-escaped, verified base URLs.
func buildSitemapXML(ctx context.Context, urls []string, output sitemapOutput) ([]byte, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, u := range urls {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if u == "" || strings.ContainsAny(u, "\x00") {
			continue
		}
		var escaped strings.Builder
		if err := xml.EscapeText(&escaped, []byte(u)); err != nil {
			return nil, err
		}
		lastmod := ""
		if t := output.lastModified[u]; t != "" {
			lastmod = "<lastmod>" + t + "</lastmod>"
		}
		if b.Len()+escaped.Len()+len(lastmod)+len("  <url><loc></loc></url>\n</urlset>\n") > output.maxBytes {
			return nil, resolver.ErrSitemapLimitExceeded
		}
		b.WriteString("  <url><loc>" + escaped.String() + "</loc>" + lastmod + "</url>\n")
	}
	b.WriteString("</urlset>\n")
	if b.Len() > output.maxBytes {
		return nil, resolver.ErrSitemapLimitExceeded
	}
	return []byte(b.String()), nil
}

// staticSitemapExists reports whether the release ships a derived sitemap.
func staticSitemapExists(release *deploy.Release) bool {
	for _, root := range []string{release.OverlayDir, release.PublicDir} {
		if root == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(root, "sitemap.xml")); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}
