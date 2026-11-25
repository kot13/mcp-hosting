package httpapi

import (
	"net/http"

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
	report, err := seo.AuditEffective(release.PublicDir, release.OverlayDir)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "deployment_id": release.DeploymentID, "report": report,
	})
}
