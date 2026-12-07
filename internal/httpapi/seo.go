package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/model"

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
	report, err := s.auditSEOLinks(r.Context(), site, release)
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

// AuditSEO uses the same release and dynamic request evaluator as public serving.
func (s *Server) AuditSEO(ctx context.Context, site model.Site, release *deploy.Release) (seo.Report, error) {
	unpin, ok := s.deps.Deployments.PinRelease(release)
	if !ok {
		return seo.Report{}, errUnavailable("release_unavailable")
	}
	defer unpin()
	return s.auditSEOLinks(ctx, site, release)
}

func (s *Server) auditSEOLinks(ctx context.Context, site model.Site, release *deploy.Release) (seo.Report, error) {
	if len(release.RoutesJSON) == 0 {
		return seo.AuditEffective(release.PublicDir, release.OverlayDir, nil)
	}
	dynamic, err := s.dynamicSiteFor(ctx, release)
	if err != nil {
		return seo.Report{}, err
	}
	origin, err := url.Parse(s.potentialURL(site))
	if err != nil {
		return seo.Report{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, seoAuditKey{}, true)
	ctx = withHostInfo(ctx, HostInfo{Origin: OriginSite, Host: origin.Hostname(), Slug: site.Slug, SiteID: site.ID})
	checked := map[string]bool{}
	skipped := 0
	report, err := seo.AuditEffective(release.PublicDir, release.OverlayDir, func(link string) bool {
		u, err := url.Parse(link)
		if err != nil || u.Host != "" || u.Scheme != "" {
			return false
		}
		path := u.Path
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		if _, _, valid := parseSitePath(path); !valid {
			return false
		}
		if _, _, matched := dynamic.table.Match(path); !matched {
			path = strings.TrimSuffix(path, "/") + "/"
			if _, _, matched := dynamic.table.Match(path); !matched {
				return false
			}
		}
		u.Path, u.RawPath, u.Fragment = path, "", ""
		key := u.RequestURI()
		if result, ok := checked[key]; ok {
			return result
		}
		if len(checked) >= 100 || ctx.Err() != nil {
			skipped++
			return true
		}
		req := (&http.Request{Method: http.MethodGet, URL: u}).WithContext(withRequestState(ctx, &requestState{}))
		capture := &seoPageCapture{header: make(http.Header), discardBody: true}
		s.serveDynamic(capture, req, release, path, false)
		if capture.status == 0 || capture.status == http.StatusTooManyRequests || capture.status >= 500 {
			skipped++
			checked[key] = true
			return true
		}
		checked[key] = capture.status == http.StatusOK
		return checked[key]
	})
	if skipped > 0 {
		report.Warnings++
		report.DynamicLinksSkipped = skipped
	}
	return report, err
}

type seoAuditKey struct{}

type seoPageCapture struct {
	header      http.Header
	status      int
	body        bytes.Buffer
	discardBody bool
}

func (w *seoPageCapture) Header() http.Header    { return w.header }
func (w *seoPageCapture) WriteHeader(status int) { w.status = status }
func (w *seoPageCapture) Write(data []byte) (int, error) {
	if w.discardBody {
		return len(data), nil
	}
	return w.body.Write(data)
}
