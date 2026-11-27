package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/site"
)

// Idempotency operation names (ADR-0005). The key is bound to the principal and
// the operation, not to a concrete object, so a PATCH replay always targets the
// recorded resource and a different path yields a different request hash.
const (
	routeCreateSite = "POST /management/v1/sites"
	routeUpdateSite = "PATCH /management/v1/sites/{site_id}"
)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// siteDTO is the wire representation of a site.
type siteDTO struct {
	ID                 string `json:"id"`
	Slug               string `json:"slug"`
	Name               string `json:"name"`
	OwnerAccountID     string `json:"owner_account_id"`
	Status             string `json:"status"`
	ActiveDeploymentID string `json:"active_deployment_id,omitempty"`
	PotentialURL       string `json:"potential_url"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

type siteEnvelope struct {
	Site siteDTO `json:"site"`
}

type sitesEnvelope struct {
	Sites []siteDTO `json:"sites"`
}

func (s *Server) toSiteDTO(site model.Site) siteDTO {
	status := site.Status
	if site.ActiveDeploymentID != "" {
		status = "published"
	}
	return siteDTO{
		ID:                 site.ID,
		Slug:               site.Slug,
		Name:               site.Name,
		OwnerAccountID:     site.AccountID,
		Status:             status,
		ActiveDeploymentID: site.ActiveDeploymentID,
		PotentialURL:       s.potentialURL(site),
		CreatedAt:          site.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          site.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

type siteCreateRequest struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type siteUpdateRequest struct {
	Name *string `json:"name"`
	Slug *string `json:"slug"`
}

func (s *Server) handleListSites(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	sites, err := s.deps.Sites.List(r.Context(), principal)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := sitesEnvelope{Sites: make([]siteDTO, 0, len(sites))}
	for _, item := range sites {
		out.Sites = append(out.Sites, s.toSiteDTO(item))
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func (s *Server) handleCreateSite(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())

	var request siteCreateRequest
	body, apiErr := s.readJSONBody(w, r, &request)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	idempotency, apiErr := s.idempotencyFor(r, body, routeCreateSite)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}

	result, err := s.deps.Sites.Create(r.Context(), principal, site.CreateInput{
		Name:        request.Name,
		Slug:        request.Slug,
		RequestID:   requestIDFrom(r.Context()),
		Idempotency: idempotency,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, siteEnvelope{Site: s.toSiteDTO(result.Site)})
}

func (s *Server) handleGetSite(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	siteID := strings.TrimSpace(r.PathValue("site_id"))
	if siteID == "" {
		s.writeError(w, r, errValidation("site_id", "must not be empty"))
		return
	}
	found, err := s.deps.Sites.Get(r.Context(), principal, siteID, requestIDFrom(r.Context()))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, siteEnvelope{Site: s.toSiteDTO(found)})
}

func (s *Server) handleUpdateSite(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	siteID := strings.TrimSpace(r.PathValue("site_id"))
	if siteID == "" {
		s.writeError(w, r, errValidation("site_id", "must not be empty"))
		return
	}

	var request siteUpdateRequest
	body, apiErr := s.readJSONBody(w, r, &request)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	idempotency, apiErr := s.idempotencyFor(r, body, routeUpdateSite)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}

	result, err := s.deps.Sites.Update(r.Context(), principal, siteID, site.UpdateInput{
		Name:        request.Name,
		Slug:        request.Slug,
		RequestID:   requestIDFrom(r.Context()),
		Idempotency: idempotency,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, siteEnvelope{Site: s.toSiteDTO(result.Site)})
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusOK, s.deps.Catalog)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ready := true
	reason := ""
	if s.deps.Readiness != nil {
		ready, reason = s.deps.Readiness()
	}
	if ready && s.deps.PingStorage != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		err := s.deps.PingStorage(ctx)
		cancel()
		if err != nil {
			s.deps.Logger.Error("readiness_storage_ping_failed", "request_id", requestIDFrom(r.Context()), "error", err.Error())
			ready = false
			reason = "storage_unavailable"
		}
	}
	if !ready {
		if reason == "" {
			reason = "not_ready"
		}
		s.deps.Metrics.SetReady(false)
		s.writeError(w, r, errUnavailable(reason))
		return
	}
	s.deps.Metrics.SetReady(true)
	s.writeJSON(w, r, http.StatusOK, map[string]string{"status": "ready"})
}

// idempotencyFor builds the idempotency contract from the request header and the
// raw body. A missing header disables idempotency for the request.
func (s *Server) idempotencyFor(r *http.Request, body []byte, operation string) (*site.Idempotency, *APIError) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return nil, nil
	}
	if !idempotencyKeyPattern.MatchString(key) {
		return nil, errValidation("Idempotency-Key", "must be 1-128 characters from A-Za-z0-9._:-")
	}
	return &site.Idempotency{
		Key:         key,
		Operation:   operation,
		RequestHash: requestHash(r, body),
	}, nil
}

// requestHash binds an idempotency key to the method, path and exact body.
func requestHash(r *http.Request, body []byte) string {
	payload := r.Method + "\n" + r.URL.EscapedPath() + "\n"
	sum := sha256.Sum256(append([]byte(payload), body...))
	return hex.EncodeToString(sum[:])
}

// potentialURL returns the single public URL of a site: its active custom
// domain when one is active, otherwise its slug host.
func (s *Server) potentialURL(site model.Site) string {
	if s.deps.Domains != nil {
		if host := s.deps.Domains.CanonicalHost(context.Background(), site); host != "" {
			return s.deps.Config.HostURL(host)
		}
	}
	return s.deps.Config.SiteURL(site.Slug)
}
