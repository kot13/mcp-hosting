package httpapi

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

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
	if !release.Manifest.SitemapEnabled() {
		return false
	}
	site, err := s.dynamicSiteFor(release)
	if err != nil || site == nil {
		return false
	}
	// Only routes with a sitemap object contribute dynamic entries.
	var enumerable []*routes.Route
	for i := range site.routesDoc.Routes {
		rt := &site.routesDoc.Routes[i]
		if rt.Sitemap != nil && rt.Sitemap.IsObject {
			enumerable = append(enumerable, rt)
		}
	}
	// A release may have only literal routes flagged for the sitemap: they still
	// need the merged document, so an empty enumeration is not a reason to fall
	// back to serving the static file.

	limits := s.dynamicLimits()
	ctx, cancel := contextWithTimeout(r.Context(), limits.RequestTimeout)
	defer cancel()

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
	evaluator := resolver.NewWithLimits(backend, limits.SitemapMaxURLs, int64(s.deps.Config.DataMaxOffset))

	// One budget for the whole document (FR-277): every route, and the static
	// and literal entries charged below, draw from it.
	budget := &resolver.SitemapBudget{MaxRows: limits.SitemapMaxURLs, MaxURLs: limits.SitemapMaxURLs}

	var dynamicURLs []string
	for _, rt := range enumerable {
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
			if errors.Is(iterErr, resolver.ErrSitemapLimitExceeded) {
				// Overflow is a diagnostic 503, never a silently truncated 200.
				s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
				return true
			}
			// The merged document is the only correct answer; falling back to the
			// static file would serve a partial sitemap with 200.
			logDynamicFailure(s.deps.Logger, dynamicFailure{
				Event: eventSitemapFailed, RequestID: requestIDFrom(r.Context()),
				SiteID: release.SiteID, ReleaseID: release.DeploymentID, Route: rt.Name, Error: iterErr, StatusClass: "5xx",
			})
			s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
			return true
		}
		dynamicURLs = append(dynamicURLs, result.URLs...)
	}

	// Enumeration is complete: release the read session before building XML, so
	// no connection is held while the document is assembled and written.
	closeBackend()
	// Static pages and literal routes are part of the same document: dropping
	// them would replace a complete sitemap with a partial one (FR-276). They
	// are charged against the same budget before the document is built.
	staticXML := s.readStaticSitemap(release)
	literal := literalSitemapURLs(baseURL, &site.routesDoc)
	if err := budget.ChargeURLs(len(literal) + countSitemapLocs(staticXML)); err != nil {
		s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
		return true
	}
	body, err := mergeSitemap(baseURL, staticXML, dynamicURLs, literal)
	if err != nil {
		logDynamicFailure(s.deps.Logger, dynamicFailure{
			Event: eventSitemapMerge, RequestID: requestIDFrom(r.Context()),
			SiteID: release.SiteID, ReleaseID: release.DeploymentID, Error: err, StatusClass: "5xx",
		})
		s.writeDynamicError(w, r, http.StatusInternalServerError, preview)
		return true
	}
	header := w.Header()
	header.Set("Content-Type", "application/xml; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return true
}

// readStaticSitemap returns the release's derived sitemap.xml, or "" when the
// release ships none.
func (s *Server) readStaticSitemap(release *deploy.Release) string {
	for _, root := range []string{release.OverlayDir, release.PublicDir} {
		if root == "" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, "sitemap.xml"))
		if err == nil {
			return string(body)
		}
	}
	return ""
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

// mergeSitemap combines the static document with the dynamic and literal URLs
// into one deduplicated, stably ordered urlset. A malformed static document is
// an error: silently dropping it would publish a partial sitemap.
func mergeSitemap(baseURL, staticXML string, dynamicURLs, literalURLs []string) ([]byte, error) {
	urls := map[string]struct{}{}
	if strings.TrimSpace(staticXML) != "" {
		var doc struct {
			URLs []struct {
				Loc string `xml:"loc"`
			} `xml:"url"`
		}
		if err := xml.Unmarshal([]byte(staticXML), &doc); err != nil {
			return nil, fmt.Errorf("static sitemap is malformed: %w", err)
		}
		for _, u := range doc.URLs {
			if loc := strings.TrimSpace(u.Loc); loc != "" {
				urls[loc] = struct{}{}
			}
		}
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
	merged := make([]string, 0, len(urls))
	for u := range urls {
		merged = append(merged, u)
	}
	sort.Strings(merged)
	_ = baseURL // URLs are already absolute; kept for call-site clarity
	return buildSitemapXML(merged)
}

// buildSitemapXML renders a urlset with XML-escaped, verified base URLs.
func buildSitemapXML(urls []string) ([]byte, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, u := range urls {
		if u == "" || strings.ContainsAny(u, "\x00") {
			continue
		}
		var escaped strings.Builder
		if err := xml.EscapeText(&escaped, []byte(u)); err != nil {
			return nil, err
		}
		b.WriteString("  <url><loc>" + escaped.String() + "</loc></url>\n")
	}
	b.WriteString("</urlset>\n")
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

var _ = context.Background

// countSitemapLocs counts <loc> entries of a static sitemap. A malformed
// document counts as zero here and is reported by mergeSitemap.
func countSitemapLocs(staticXML string) int {
	if strings.TrimSpace(staticXML) == "" {
		return 0
	}
	var doc struct {
		URLs []struct {
			Loc string `xml:"loc"`
		} `xml:"url"`
	}
	if err := xml.Unmarshal([]byte(staticXML), &doc); err != nil {
		return 0
	}
	return len(doc.URLs)
}
