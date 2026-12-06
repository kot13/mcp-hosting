package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/forms"
	"mcp-hosting/internal/platform/formsapi"
)

// submittedValues exposes only the fields declared by the form.
func submittedValues(form forms.Form, record map[string]any) map[string]any {
	values := make(map[string]any, len(form.Fields))
	for field := range form.Fields {
		if value, ok := record[field]; ok {
			values[field] = value
		}
	}
	return values
}

var _ = context.Background

// formsSubmissionHandler accepts public submissions on a site origin
// (FR-083…FR-086). It never exposes stored records.
func (s *Server) formsSubmissionHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginSite || s.deps.Forms == nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		// Browser submissions must be same-origin; a missing Origin is allowed
		// for non-browser clients but does not replace anti-spam checks.
		if origin := r.Header.Get("Origin"); origin != "" {
			expected := s.deps.Config.PublicScheme + "://" + r.Host
			if origin != expected {
				s.writeError(w, r, newAPIError(http.StatusForbidden, CodeForbidden, "cross-origin submissions are not allowed"))
				return
			}
		}
		siteID, err := s.deps.Deployments.SiteIDBySlug(r.Context(), info.Slug)
		if err != nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/_forms/v1/")
		name = strings.TrimSuffix(name, "/")
		if name == "" || strings.Contains(name, "/") {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		active := s.deps.Deployments.ActiveDeploymentID(r.Context(), siteID)
		definition, _, err := s.deps.Content.Forms(r.Context(), siteID, active)
		if err != nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		form, ok := definition.Find(name)
		if !ok {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if limit := form.Protection.RateLimitPerMinute; limit > 0 {
			key := siteID + ":" + name
			if !s.formLimiterFor(key, limit).Allow(s.policy.ClientIP(r)) {
				s.deps.Metrics.ObserveRateLimited()
				s.writeError(w, r, errRateLimited())
				return
			}
		}

		values, idemKey, apiErr := s.readFormSubmission(w, r, form)
		if apiErr != nil {
			s.writeError(w, r, apiErr)
			return
		}
		if idemKey == "" {
			idemKey = r.Header.Get("Idempotency-Key")
		}
		result, err := s.deps.Forms.Submit(r.Context(), siteID, name, values, idemKey, requestIDFrom(r.Context()))
		if err != nil {
			switch {
			case errors.Is(err, formsapi.ErrFormNotFound):
				s.writeError(w, r, errNotFound("resource not found"))
			case errors.Is(err, formsapi.ErrValidation):
				s.writeError(w, r, errValidation("form", strings.TrimPrefix(err.Error(), formsapi.ErrValidation.Error()+": ")))
			case errors.Is(err, formsapi.ErrIdempotency):
				s.writeError(w, r, newAPIError(http.StatusConflict, CodeConflict, "idempotency key was already used with a different payload"))
			case errors.Is(err, formsapi.ErrQuotaExceeded):
				s.writeError(w, r, errUnavailable("site_storage_quota_exceeded"))
			case errors.Is(err, formsapi.ErrHoneypot):
				// Honeypot hits look successful but write nothing.
				s.writeJSON(w, r, http.StatusCreated, map[string]any{"submission_id": "sub_ignored"})
			default:
				s.deps.Logger.Error("form_submission_failed", "request_id", requestIDFrom(r.Context()),
					"site_id", siteID, "form", name, "error", err.Error())
				s.writeError(w, r, errUnavailable("forms_unavailable"))
			}
			return
		}
		if s.deps.Analytics != nil && !result.Replayed {
			s.deps.Analytics.RecordSubmission(siteID, name)
		}
		if isJSONRequest(r) {
			status := http.StatusCreated
			if result.Replayed {
				status = http.StatusOK
			}
			s.writeJSON(w, r, status, map[string]any{"submission_id": result.SubmissionID})
			return
		}
		if result.SuccessPath != "" {
			http.Redirect(w, r, result.SuccessPath, http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<!doctype html><html lang=\"ru\"><meta charset=\"utf-8\"><title>Заявка принята</title><p>Спасибо! Заявка принята.</p>")
	})
}

// readFormSubmission decodes and size-limits a submission body.
func (s *Server) readFormSubmission(w http.ResponseWriter, r *http.Request, form forms.Form) (map[string]string, string, *APIError) {
	limit := s.deps.Config.FormsMaxBody
	if limit <= 0 {
		limit = 64 << 10
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	contentType := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(contentType, "application/json"):
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, "", newAPIError(http.StatusRequestEntityTooLarge, CodeTooLarge, "payload is too large")
			}
			return nil, "", errValidation("body", "body could not be read")
		}
		values, err := formsapi.ParseJSONValues(body)
		if err != nil {
			return nil, "", errValidation("body", "body is not a flat JSON object")
		}
		delete(values, "_idempotency_key")
		return values, "", nil
	case strings.HasPrefix(contentType, "application/x-www-form-urlencoded"):
		if err := r.ParseForm(); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, "", newAPIError(http.StatusRequestEntityTooLarge, CodeTooLarge, "payload is too large")
			}
			return nil, "", errValidation("body", "form body could not be parsed")
		}
		values := make(map[string]string, len(r.PostForm))
		for key, list := range r.PostForm {
			if len(list) > 1 {
				return nil, "", errValidation(key, "field may only be specified once")
			}
			values[key] = list[0]
		}
		idemKey := values["_idempotency_key"]
		delete(values, "_idempotency_key")
		if len(idemKey) > 128 {
			return nil, "", errValidation("_idempotency_key", "idempotency key is too long")
		}
		return values, idemKey, nil
	default:
		return nil, "", newAPIError(http.StatusUnsupportedMediaType, CodeValidation,
			"content type must be application/json or application/x-www-form-urlencoded")
	}
}

// formLimiterFor returns the per-form fixed-window limiter.
func (s *Server) formLimiterFor(key string, perMinute int) *rateLimiter {
	s.formMu.Lock()
	defer s.formMu.Unlock()
	limiter, ok := s.formLimiters[key]
	if !ok || limiter.limit != perMinute {
		limiter = newRateLimiter(perMinute, time.Minute, s.now)
		s.formLimiters[key] = limiter
	}
	return limiter
}

func isJSONRequest(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
}

// handleListForms returns the effective forms declaration of a site.
func (s *Server) handleListForms(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	definition, deploymentID, err := s.deps.Content.Forms(r.Context(), siteID, s.deps.Deployments.ActiveDeploymentID(r.Context(), siteID))
	if err != nil {
		if errors.Is(err, content.ErrFormsUnavailable) {
			s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "deployment_id": "", "items": []any{}})
			return
		}
		s.writeError(w, r, dataAPIError(err))
		return
	}
	items := make([]map[string]any, 0, len(definition.Forms))
	for _, form := range definition.Forms {
		items = append(items, map[string]any{
			"name": form.Name, "collection": form.Collection, "fields": form.Fields,
			"protection": form.Protection, "actions": form.Actions,
		})
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "deployment_id": deploymentID, "items": items,
	})
}

// handleListSubmissions reads submissions of one form through the record store.
func (s *Server) handleListSubmissions(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("form"))
	definition, _, err := s.deps.Content.Forms(r.Context(), siteID, s.deps.Deployments.ActiveDeploymentID(r.Context(), siteID))
	if err != nil {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	form, ok := definition.Find(name)
	if !ok {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	limit, offset := 50, 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil || parsed < 1 || parsed > 200 {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 200"))
			return
		}
		limit = parsed
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil || parsed < 0 {
			s.writeError(w, r, errValidation("offset", "must be a non-negative integer"))
			return
		}
		offset = parsed
	}
	records, total, err := s.deps.Content.ListRecords(r.Context(), siteID, form.Collection,
		content.RecordQuery{Limit: limit, Offset: offset, Sort: "created_at", Desc: true})
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		values := map[string]any{}
		for field := range form.Fields {
			if value, ok := record.Values[field]; ok {
				values[field] = value
			}
		}
		_ = values
		items = append(items, map[string]any{
			"submission_id": "sub_" + record.ID, "record_id": record.ID,
			"form": form.Name, "values": submittedValues(form, record.Values),
			"created_at": record.CreatedAt,
		})
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "form": form.Name,
		"items": items, "pagination": map[string]any{"total": total, "limit": limit, "offset": offset},
	})
}
