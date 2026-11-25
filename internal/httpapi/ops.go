package httpapi

import (
	"net/http"
	"strconv"
	"strings"
)

// handleUsage returns the installation usage snapshot.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusOK, map[string]any{"usage": s.deps.Ops.Usage(r.Context())})
}

// handleSiteLogs returns bounded, sanitized operational events for one site.
func (s *Server) handleSiteLogs(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 1 && parsed <= 200 {
			limit = parsed
		} else {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 200"))
			return
		}
	}
	entries, err := s.deps.Ops.Logs(r.Context(), siteID, limit)
	if err != nil {
		s.writeError(w, r, errUnavailable("audit_unavailable"))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "items": entries})
}
