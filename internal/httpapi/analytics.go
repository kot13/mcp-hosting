package httpapi

import (
	"net/http"
	"strconv"
	"strings"
)

// handleAnalyticsReport returns bounded aggregates for a site.
func (s *Server) handleAnalyticsReport(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	days := 7
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 90 {
			s.writeError(w, r, errValidation("days", "must be between 1 and 90"))
			return
		}
		days = parsed
	}
	report, err := s.deps.Analytics.Report(r.Context(), siteID, days)
	if err != nil {
		s.writeError(w, r, errUnavailable("analytics_unavailable"))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"analytics": report})
}

// handleAnalyticsSettings enables or disables first-party collection.
func (s *Server) handleAnalyticsSettings(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	var request struct {
		Enabled *bool `json:"enabled"`
	}
	if apiErr := s.decodeJSON(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if request.Enabled == nil {
		s.writeError(w, r, errValidation("enabled", "is required"))
		return
	}
	if err := s.deps.Analytics.SetEnabled(r.Context(), siteID, *request.Enabled); err != nil {
		s.writeError(w, r, errUnavailable("analytics_unavailable"))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "enabled": *request.Enabled})
}
