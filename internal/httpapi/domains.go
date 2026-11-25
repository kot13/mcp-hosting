package httpapi

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/platform/model"
)

// handleAddDomain registers a custom domain for a site.
func (s *Server) handleAddDomain(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	var request struct {
		Hostname string `json:"hostname"`
	}
	if apiErr := s.decodeJSON(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	record, err := s.deps.Domains.Add(r.Context(), principalFrom(r.Context()), siteID, request.Hostname)
	if err != nil {
		s.writeError(w, r, domainError(err))
		return
	}
	s.writeJSON(w, r, http.StatusCreated, map[string]any{
		"domain": domainDTO(record),
		"dns": map[string]string{
			"txt_name":  "_mch." + record.Hostname,
			"txt_value": "mch-verify=" + record.Challenge,
		},
	})
}

// handleListDomains lists the domains of a site.
func (s *Server) handleListDomains(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	records, err := s.deps.Domains.List(r.Context(), principalFrom(r.Context()), siteID)
	if err != nil {
		s.writeError(w, r, domainError(err))
		return
	}
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		items = append(items, domainDTO(record))
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "items": items})
}

// handleVerifyDomain runs DNS verification and the TLS readiness probe.
func (s *Server) handleVerifyDomain(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	hostname := strings.TrimSpace(r.PathValue("hostname"))
	record, err := s.deps.Domains.Verify(r.Context(), principalFrom(r.Context()), siteID, hostname)
	if err != nil {
		s.writeError(w, r, domainError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"domain": domainDTO(record)})
}

// handleRemoveDomain deletes a domain and its TLS eligibility.
func (s *Server) handleRemoveDomain(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	hostname := strings.TrimSpace(r.PathValue("hostname"))
	if err := s.deps.Domains.Remove(r.Context(), principalFrom(r.Context()), siteID, hostname); err != nil {
		s.writeError(w, r, domainError(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSetPrimaryDomain promotes a verified domain to canonical.
func (s *Server) handleSetPrimaryDomain(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	hostname := strings.TrimSpace(r.PathValue("hostname"))
	record, err := s.deps.Domains.SetPrimary(r.Context(), principalFrom(r.Context()), siteID, hostname)
	if err != nil {
		s.writeError(w, r, domainError(err))
		return
	}
	// Canonical URLs and sitemap must follow the new primary domain.
	if seoErr := s.deps.Deployments.RegenerateSEO(r.Context(), siteID); seoErr != nil {
		s.deps.Logger.Warn("seo_regeneration_failed", "site_id", siteID, "error", seoErr.Error())
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"domain": domainDTO(record)})
}

// tlsAskHandler answers Caddy on-demand TLS. It is fail-closed: anything other
// than an explicitly allowed active domain is denied. Reachable from both the
// management origin and the internal origin (Caddy sends Host "<service>:8080");
// authorization is the constant-time shared token plus an optional trusted-peer
// check, never the host alone.
func (s *Server) tlsAskHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if (info.Origin != OriginManagement && info.Origin != OriginInternal) || s.deps.Domains == nil {
			http.NotFound(w, r)
			return
		}
		expected := s.deps.Config.TLSAskToken
		if expected == "" {
			http.NotFound(w, r)
			return
		}
		provided := r.Header.Get("X-TLS-Ask-Token")
		if provided == "" {
			provided = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			http.NotFound(w, r)
			return
		}
		if s.deps.Config.TLSAskRequireProxy && !s.policy.PeerTrusted(r) {
			http.NotFound(w, r)
			return
		}
		hostname := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
		if hostname == "" || !s.deps.Domains.AskAllowed(r.Context(), hostname) {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

func domainDTO(record domain.DomainRecord) map[string]any {
	dto := map[string]any{
		"id": record.ID, "site_id": record.SiteID, "hostname": record.Hostname,
		"status": record.Status, "is_primary": record.IsPrimary, "revision": record.Revision,
		"target": record.Target, "last_error": record.LastError,
		"created_at": record.CreatedAt, "updated_at": record.UpdatedAt,
	}
	if record.VerifiedAt != nil {
		dto["verified_at"] = record.VerifiedAt
	}
	if record.Status != domain.StatusActive {
		dto["url"] = ""
		return dto
	}
	dto["url"] = "https://" + record.Hostname
	return dto
}

func domainError(err error) error {
	switch {
	case errors.Is(err, domain.ErrInvalidHostname):
		return errValidation("hostname", "hostname is not a valid DNS name")
	case errors.Is(err, domain.ErrReserved):
		return errValidation("hostname", "hostname is reserved by the platform")
	case errors.Is(err, domain.ErrAlreadyExists):
		return newAPIError(http.StatusConflict, CodeConflict, "hostname is already assigned")
	case errors.Is(err, domain.ErrTooMany):
		return newAPIError(http.StatusConflict, CodeConflict, "too many domains for this site")
	case errors.Is(err, domain.ErrVerification):
		return newAPIError(http.StatusUnprocessableEntity, CodeValidation, err.Error())
	case errors.Is(err, domain.ErrNotVerified):
		return newAPIError(http.StatusConflict, CodeInvalidState, "domain must be verified first")
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, model.ErrNotFound):
		return errNotFound("domain not found")
	default:
		return err
	}
}
