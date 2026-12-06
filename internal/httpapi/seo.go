package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/url"

	"mcp-hosting/internal/platform/seo"
)

// handleSEOReport audits the active release of a site (read-only).
func (s *Server) handleSEOReport(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	site, err := s.deps.Sites.Get(r.Context(), principalFrom(r.Context()), siteID, requestIDFrom(r.Context()))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	release, err := s.deps.Deployments.ResolveActive(r.Context(), site.Slug)
	if err != nil {
		s.writeError(w, r, errNotFound("site is not published"))
		return
	}
	unpin, ok := s.deps.Deployments.PinRelease(release)
	if !ok {
		s.writeError(w, r, errUnavailable("release_unavailable"))
		return
	}
	defer unpin()
	report, err := seo.AuditEffective(release.PublicDir, release.OverlayDir)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	response := map[string]any{"site_id": siteID, "deployment_id": release.DeploymentID}
	if len(release.RoutesJSON) != 0 {
		path := r.URL.Query().Get("path")
		if path == "" {
			path = "/"
		}
		parsed, err := url.ParseRequestURI(path)
		clean, trailing, valid := parseSitePath(path)
		if err != nil || !valid || parsed.Host != "" || parsed.RawQuery != "" ||
			parsed.EscapedPath() != path || clean != "/" && !trailing {
			s.writeError(w, r, newAPIError(http.StatusBadRequest, CodeValidation, "SEO path must be a canonical site path"))
			return
		}
		origin, err := url.Parse(s.potentialURL(site))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		ctx := context.WithValue(r.Context(), seoAuditKey{}, true)
		ctx = withRequestState(ctx, &requestState{})
		ctx = withHostInfo(ctx, HostInfo{Origin: OriginSite, Host: origin.Hostname(), Slug: site.Slug, SiteID: siteID})
		auditRequest := &http.Request{Method: http.MethodGet, URL: parsed}
		capture := &seoPageCapture{header: make(http.Header)}
		if s.serveDynamic(capture, auditRequest.WithContext(ctx), release, path, false) {
			response["dynamic_page_status"] = capture.status
			if capture.status == http.StatusOK {
				page, jsonld := seo.AuditDynamicPage(path, capture.body.Bytes())
				report.Pages = append(report.Pages, page)
				report.Errors += len(page.Errors)
				report.Warnings += len(page.Warnings)
				report.JSONLD += jsonld
				report.Valid = report.Valid && len(page.Errors) == 0
			}
		}
	}
	response["report"] = report
	s.writeJSON(w, r, http.StatusOK, response)
}

type seoAuditKey struct{}

type seoPageCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *seoPageCapture) Header() http.Header            { return w.header }
func (w *seoPageCapture) WriteHeader(status int)         { w.status = status }
func (w *seoPageCapture) Write(data []byte) (int, error) { return w.body.Write(data) }
