package httpapi

import (
	"context"
	"encoding/xml"
	"errors"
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
	if len(enumerable) == 0 {
		return false
	}

	limits := s.dynamicLimits()
	ctx, cancel := contextWithTimeout(r.Context(), limits.RequestTimeout)
	defer cancel()

	baseURL := s.siteBaseURL(release, r)
	evaluator := resolver.New(dataAPIBackend{svc: s.deps.DataAPI}, limits.MaxRows)

	urls := map[string]struct{}{}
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
		result, iterErr := evaluator.SitemapURLs(ctx, sc, rt, limits.SitemapMaxURLs)
		if iterErr != nil {
			if errors.Is(iterErr, resolver.ErrSitemapLimitExceeded) {
				// Overflow is a diagnostic 503, never a silently truncated 200.
				s.writeDynamicError(w, r, http.StatusServiceUnavailable, preview)
				return true
			}
			s.deps.Logger.Error("sitemap_iteration_failed", "request_id", requestIDFrom(r.Context()),
				"site_id", release.SiteID, "route", rt.Name, "error", iterErr.Error())
			return false
		}
		for _, u := range result.URLs {
			urls[u] = struct{}{}
		}
	}
	if len(urls) == 0 {
		return false
	}

	merged := make([]string, 0, len(urls))
	for u := range urls {
		merged = append(merged, u)
	}
	sort.Strings(merged)

	body, buildErr := buildSitemapXML(merged)
	if buildErr != nil {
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
