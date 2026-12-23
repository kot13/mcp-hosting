package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// --- management: collections and schema -----------------------------------

func (s *Server) handleListCollections(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	revision, err := s.deps.Content.Schema(r.Context(), siteID)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	type collectionDTO struct {
		Name        string   `json:"name"`
		Fields      []string `json:"fields"`
		PublicRead  bool     `json:"public_read"`
		PublicWrite bool     `json:"public_write"`
	}
	items := make([]collectionDTO, 0, len(revision.Schema.Collections))
	for _, collection := range revision.Schema.Collections {
		fields := make([]string, 0, len(collection.Fields))
		for name := range collection.Fields {
			fields = append(fields, name)
		}
		sortStrings(fields)
		items = append(items, collectionDTO{
			Name:        collection.Name,
			Fields:      fields,
			PublicRead:  collection.Access.PublicRead != nil,
			PublicWrite: collection.Access.PublicWrite,
		})
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id":  siteID,
		"revision": revision.Revision,
		"source":   revision.Source,
		"items":    items,
	})
}

func (s *Server) handleGetSchema(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	revision, err := s.deps.Content.Schema(r.Context(), siteID)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"revision":    revision.Revision,
		"source":      revision.Source,
		"updated_at":  revision.UpdatedAt,
		"collections": revision.Schema.Collections,
	})
}

func (s *Server) handleGetCollectionSchema(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("collection"))
	collection, revision, err := s.deps.Content.Collection(r.Context(), siteID, name)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"revision":   revision,
		"collection": collection,
	})
}

func (s *Server) handlePlanSchema(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	var request struct {
		ExpectedRevision int             `json:"expected_revision"`
		Schema           json.RawMessage `json:"schema"`
	}
	if _, apiErr := s.readJSONBody(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if len(request.Schema) == 0 {
		s.writeError(w, r, errValidation("schema", "a full schema declaration is required"))
		return
	}
	plan, err := s.deps.Content.PlanChange(r.Context(), siteID, request.ExpectedRevision, request.Schema)
	if err != nil {
		var conflict *content.SchemaConflictError
		if errors.As(err, &conflict) {
			apiErr := newAPIError(http.StatusUnprocessableEntity, CodeUnsupportedChange, "schema change is not supported")
			apiErr.Details = map[string]any{
				"rejected":        changeDTOs(conflict.Destructive),
				"base_revision":   conflict.BaseRevision,
				"target_revision": plan.TargetRevision,
			}
			s.writeError(w, r, apiErr)
			return
		}
		if errors.Is(err, content.ErrDestroyedChange) {
			apiErr := newAPIError(http.StatusUnprocessableEntity, CodeUnsupportedChange, "schema change is not supported")
			apiErr.Details = map[string]any{
				"rejected":        changeDTOs(plan.Diff.Destructive),
				"base_revision":   plan.BaseRevision,
				"target_revision": plan.TargetRevision,
			}
			s.writeError(w, r, apiErr)
			return
		}
		if errors.Is(err, content.ErrAccessChange) {
			apiErr := newAPIError(http.StatusUnprocessableEntity, CodeAccessChange,
				"public access must be changed explicitly")
			apiErr.Details = map[string]any{
				"access_changes": changeDTOs(plan.Diff.AccessChanges),
				"endpoint":       "/management/v1/sites/{site_id}/collections/{collection}/access",
			}
			s.writeError(w, r, apiErr)
			return
		}
		if errors.Is(err, content.ErrNoChanges) {
			s.writeJSON(w, r, http.StatusOK, map[string]any{"status": "no_changes"})
			return
		}
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, planDTO(plan))
}

func (s *Server) handleApplySchema(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	var request struct {
		PlanID           string `json:"plan_id"`
		ExpectedRevision int    `json:"expected_revision"`
	}
	if _, apiErr := s.readJSONBody(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if strings.TrimSpace(request.PlanID) == "" {
		s.writeError(w, r, errValidation("plan_id", "must not be empty"))
		return
	}
	revision, diff, err := s.deps.Content.ApplyPlan(r.Context(), siteID, request.PlanID, request.ExpectedRevision)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.deps.Logger.Info("schema_plan_applied", "site_id", siteID, "plan_id", request.PlanID, "revision", revision.Revision)
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"applied":     true,
		"revision":    revision.Revision,
		"source":      revision.Source,
		"diff":        diff,
		"collections": revision.Schema.Collections,
	})
}

func (s *Server) handleSetAccess(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("collection"))
	var request struct {
		PublicRead *schemacontract.PublicRead `json:"public_read"`
		Confirm    bool                       `json:"confirm"`
	}
	if _, apiErr := s.readJSONBody(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if !request.Confirm {
		apiErr := newAPIError(http.StatusBadRequest, CodeValidation, "public access changes require confirm=true")
		apiErr.Details = map[string]any{"field": "confirm", "reason": "explicit confirmation is required"}
		s.writeError(w, r, apiErr)
		return
	}
	revision, err := s.deps.Content.SetAccess(r.Context(), siteID, name, request.PublicRead)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.deps.Logger.Info("access_policy_changed", "site_id", siteID, "collection", name, "revision", revision.Revision)
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"revision": revision.Revision,
		"source":   revision.Source,
	})
}

// --- management: records --------------------------------------------------

func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("collection"))
	query := r.URL.Query()
	limit := 50
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 200"))
			return
		}
		limit = parsed
	}
	offset := 0
	if raw := query.Get("offset"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			s.writeError(w, r, errValidation("offset", "must be a non-negative integer"))
			return
		}
		offset = parsed
	}
	desc := false
	sortField := query.Get("sort")
	if strings.HasPrefix(sortField, "-") {
		desc = true
		sortField = strings.TrimPrefix(sortField, "-")
	}
	filters := map[string]string{}
	for key, values := range query {
		if key == "limit" || key == "offset" || key == "sort" {
			continue
		}
		if len(values) > 1 {
			s.writeError(w, r, errValidation(key, "filter may only be specified once"))
			return
		}
		filters[key] = values[0]
	}
	records, total, err := s.deps.Content.ListRecords(r.Context(), siteID, name, content.RecordQuery{
		Filters: filters, Sort: sortField, Desc: desc, Limit: limit, Offset: offset,
	})
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		s.attachMediaURLs(r, siteID, &record)
		items = append(items, record.API())
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"items": items,
		"pagination": map[string]any{
			"limit": limit, "offset": offset, "total": total,
			"has_more": offset+len(items) < total,
		},
	})
}

func (s *Server) handleGetRecord(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("collection"))
	recordID := strings.TrimSpace(r.PathValue("record_id"))
	record, err := s.deps.Content.GetRecord(r.Context(), siteID, name, recordID)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.attachMediaURLs(r, siteID, &record)
	s.writeJSON(w, r, http.StatusOK, map[string]any{"item": record.API()})
}

func (s *Server) handleUpsertRecords(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("collection"))
	var request struct {
		Records    []recordInput `json:"records"`
		MatchField string        `json:"match_field"`
		Partial    bool          `json:"partial"`
	}
	body, apiErr := s.readJSONBody(w, r, &request)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	idempotency, apiErr := s.idempotencyFor(r, body, "collections.upsert:"+name)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	_ = idempotency
	if len(request.Records) == 0 {
		s.writeError(w, r, errValidation("records", "at least one record is required"))
		return
	}
	inputs := make([]content.UpsertRecord, 0, len(request.Records))
	for _, item := range request.Records {
		inputs = append(inputs, content.UpsertRecord{ID: item.ID, Fields: item.Fields})
	}
	if err := validateUniqueInputIDs(inputs); err != nil {
		s.writeError(w, r, err)
		return
	}
	principalID := principalFrom(r.Context()).ID
	key := ""
	hash := ""
	if idempotency != nil {
		key = idempotency.Key
		hash = idempotency.RequestHash
	}
	records, _, err := s.deps.Content.UpsertRecordsIdempotent(r.Context(), siteID, name, principalID, key, hash, inputs, request.Partial, request.MatchField)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		s.attachMediaURLs(r, siteID, &record)
		items = append(items, record.API())
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
		"site":  siteID,
	})
}

func (s *Server) handleDeleteRecords(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("collection"))
	var request struct {
		IDs     []string `json:"ids"`
		Confirm bool     `json:"confirm"`
	}
	if _, apiErr := s.readJSONBody(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if err := s.deps.Content.DeleteRecords(r.Context(), siteID, name, request.IDs, request.Confirm); err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"deleted": len(request.IDs)})
}

// --- management: media ----------------------------------------------------

func (s *Server) handlePrepareMedia(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	var request struct {
		MIME   string `json:"mime"`
		Size   int64  `json:"size_bytes"`
		SHA256 string `json:"sha256"`
	}
	if _, apiErr := s.readJSONBody(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	result, err := s.deps.Media.Prepare(r.Context(), siteID, request.MIME, request.Size, request.SHA256)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusCreated, map[string]any{
		"media_id":     result.MediaID,
		"upload_url":   result.UploadURL,
		"upload_token": result.Token,
		"max_bytes":    result.MaxBytes,
		"expires_at":   result.ExpiresAt,
	})
}

func (s *Server) mediaUploadHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if s.deps.Readiness != nil {
			if ready, reason := s.deps.Readiness(); !ready {
				if reason == "" {
					reason = "not_ready"
				}
				s.writeError(w, r, errUnavailable(reason))
				return
			}
		}
		if s.limiter != nil && !s.limiter.Allow("media-upload-ip:"+s.policy.ClientIP(r)) {
			s.deps.Metrics.ObserveRateLimited()
			s.writeError(w, r, errRateLimited())
			return
		}
		token := strings.TrimSpace(r.PathValue("token"))
		if token == "" {
			s.writeError(w, r, errUnauthorized())
			return
		}
		body := http.MaxBytesReader(w, r.Body, s.deps.Config.MediaMaxBytes+1)
		object, err := s.deps.Media.Upload(r.Context(), token, body)
		if err != nil {
			s.writeError(w, r, dataAPIError(err))
			return
		}
		s.writeJSON(w, r, http.StatusOK, map[string]any{"media": object})
	})
}

func (s *Server) handleListMedia(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 200"))
			return
		}
		limit = parsed
	}
	objects, err := s.deps.Media.List(r.Context(), siteID, limit)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	items := make([]map[string]any, 0, len(objects))
	for _, object := range objects {
		items = append(items, mediaDTO(object))
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handlePublishMedia(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	mediaID := strings.TrimSpace(r.PathValue("media_id"))
	var request struct {
		Public bool `json:"public"`
	}
	if _, apiErr := s.readJSONBody(w, r, &request); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	object, err := s.deps.Media.SetPublic(r.Context(), siteID, mediaID, request.Public)
	if err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"media": mediaDTO(object)})
}

func (s *Server) handleDeleteMedia(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	mediaID := strings.TrimSpace(r.PathValue("media_id"))
	if err := s.deps.Media.Delete(r.Context(), siteID, mediaID); err != nil {
		s.writeError(w, r, dataAPIError(err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"deleted": true, "media_id": mediaID})
}

// --- public data API (site origin) ----------------------------------------

func (s *Server) publicDataHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginSite {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		siteID, err := s.deps.Deployments.SiteIDBySlug(r.Context(), info.Slug)
		if err != nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/_api/v1/collections/")
		rest = strings.TrimSuffix(rest, "/")
		parts := strings.Split(rest, "/")
		if len(parts) == 0 || parts[0] == "" || len(parts) > 2 {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		collection := parts[0]
		if origins := s.deps.DataAPI.CORSOrigins(r.Context(), siteID, collection); len(origins) > 0 {
			setCORS(w, r, origins)
		}
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if len(parts) == 2 && parts[1] != "" {
			item, err := s.deps.DataAPI.Get(r.Context(), siteID, collection, parts[1])
			if err != nil {
				s.writeError(w, r, dataAPIError(err))
				return
			}
			s.writeJSON(w, r, http.StatusOK, map[string]any{"item": item})
			return
		}
		params, apiErr := parsePublicParams(r)
		if apiErr != nil {
			s.writeError(w, r, apiErr)
			return
		}
		page, err := s.deps.DataAPI.List(r.Context(), siteID, collection, params)
		if err != nil {
			s.writeError(w, r, dataAPIError(err))
			return
		}
		s.writeJSON(w, r, http.StatusOK, page)
	})
}

func parsePublicParams(r *http.Request) (dataapi.Params, *APIError) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	params := dataapi.Params{Filters: map[string]string{}}
	if err != nil {
		return params, errValidation("query", "must be a valid URL query")
	}
	for key, values := range query {
		if len(values) != 1 {
			return params, errValidation(key, "may only be specified once")
		}
	}
	if query.Has("fields") {
		for _, name := range strings.Split(query.Get("fields"), ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				return params, errValidation("fields", "must contain comma-separated field names")
			}
			params.Fields = append(params.Fields, name)
		}
	}
	if raw := query.Get("limit"); query.Has("limit") {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return params, errValidation("limit", "must be a positive integer")
		}
		params.Limit = parsed
	}
	if raw := query.Get("offset"); query.Has("offset") {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			return params, errValidation("offset", "must be a non-negative integer")
		}
		params.Offset = parsed
	}
	if raw := query.Get("sort"); query.Has("sort") {
		if strings.HasPrefix(raw, "-") {
			params.Desc = true
			raw = strings.TrimPrefix(raw, "-")
		}
		if raw == "" {
			return params, errValidation("sort", "must contain a field name")
		}
		params.Sort = raw
	}
	for key, values := range query {
		if isReservedQueryParam(key) {
			continue
		}
		params.Filters[key] = values[0]
	}
	return params, nil
}

func (s *Server) publicMediaHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginSite {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		siteID, err := s.deps.Deployments.SiteIDBySlug(r.Context(), info.Slug)
		if err != nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		mediaID := strings.TrimPrefix(r.URL.Path, "/_media/")
		if mediaID == "" || strings.Contains(mediaID, "/") {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		object, file, err := s.deps.Media.Open(r.Context(), siteID, mediaID, true)
		if err != nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		defer func() { _ = file.Close() }()
		info2, err := file.Stat()
		if err != nil {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		w.Header().Set("Content-Type", object.MIME)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		w.Header().Set("ETag", `"sha256-`+object.SHA256+`"`)
		disposition := "attachment"
		if strings.HasPrefix(object.MIME, "image/") || object.MIME == "application/pdf" {
			disposition = "inline"
		}
		w.Header().Set("Content-Disposition", disposition)
		http.ServeContent(w, r, mediaID, info2.ModTime(), file)
	})
}

// recordInput accepts both the explicit {"id":...,"fields":{...}} form and a
// flat object whose non-id keys are the fields. The flat form keeps the API
// ergonomic for agents and the CLI.
type recordInput struct {
	ID     string
	Fields map[string]json.RawMessage
}

func (r *recordInput) UnmarshalJSON(body []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return err
	}
	if encodedID, ok := raw["id"]; ok {
		if err := json.Unmarshal(encodedID, &r.ID); err != nil {
			return errors.New("id must be a string")
		}
		delete(raw, "id")
	}
	if encodedFields, ok := raw["fields"]; ok && len(raw) == 1 {
		if err := json.Unmarshal(encodedFields, &r.Fields); err != nil {
			return errors.New("fields must be an object")
		}
		return nil
	}
	r.Fields = raw
	return nil
}

func validateUniqueInputIDs(records []content.UpsertRecord) error {
	seen := make(map[string]struct{}, len(records))
	for index, record := range records {
		if record.ID == "" {
			continue
		}
		if _, duplicate := seen[record.ID]; duplicate {
			return &APIError{Status: http.StatusBadRequest, Code: CodeValidation,
				Message: "record ids must be unique inside a batch",
				Details: map[string]any{"index": index, "id": record.ID}}
		}
		seen[record.ID] = struct{}{}
	}
	return nil
}

// --- helpers --------------------------------------------------------------

func (s *Server) authorizeSiteParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	siteID := strings.TrimSpace(r.PathValue("site_id"))
	if siteID == "" {
		s.writeError(w, r, errValidation("site_id", "must not be empty"))
		return "", false
	}
	if _, err := s.deps.Sites.Get(r.Context(), principalFrom(r.Context()), siteID, requestIDFrom(r.Context())); err != nil {
		s.writeError(w, r, err)
		return "", false
	}
	return siteID, true
}

func (s *Server) authorizeRecordSiteParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	siteID := strings.TrimSpace(r.PathValue("site_id"))
	if siteID == "" {
		s.writeError(w, r, errValidation("site_id", "must not be empty"))
		return "", false
	}
	if _, err := s.deps.Sites.GetOwned(r.Context(), principalFrom(r.Context()), siteID, requestIDFrom(r.Context())); err != nil {
		s.writeError(w, r, err)
		return "", false
	}
	return siteID, true
}

func isReservedQueryParam(key string) bool {
	switch key {
	case "limit", "offset", "sort", "fields":
		return true
	default:
		return false
	}
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func setCORS(w http.ResponseWriter, r *http.Request, origins []string) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	for _, allowed := range origins {
		if allowed == origin {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			return
		}
	}
}

func planDTO(plan content.Plan) map[string]any {
	return map[string]any{
		"plan_id":         plan.ID,
		"base_revision":   plan.BaseRevision,
		"target_revision": plan.TargetRevision,
		"diff":            plan.Diff,
		"impact":          plan.Impact,
		"confirmations":   plan.Confirmations,
		"expires_at":      plan.ExpiresAt,
		"status":          plan.Status,
	}
}

func changeDTOs(changes []schemacontract.Change) []map[string]any {
	out := make([]map[string]any, 0, len(changes))
	for _, change := range changes {
		out = append(out, map[string]any{
			"kind": change.Kind, "collection": change.Collection,
			"field": change.Field, "detail": change.Detail,
		})
	}
	return out
}

func mediaDTO(object media.Object) map[string]any {
	out := map[string]any{
		"id":         object.ID,
		"mime":       object.MIME,
		"size":       object.Size,
		"sha256":     object.SHA256,
		"public":     object.Public,
		"ref_count":  object.RefCount,
		"created_at": object.CreatedAt,
	}
	if object.PublishedAt != nil {
		out["published_at"] = object.PublishedAt
	}
	if object.Public {
		out["url"] = "/_media/" + object.ID
	}
	return out
}

// attachMediaURLs adds public URLs for file fields; private objects are hidden.
func (s *Server) attachMediaURLs(r *http.Request, siteID string, record *sitedb.Record) {
	for name, value := range record.Values {
		id, ok := value.(string)
		if !ok || id == "" {
			continue
		}
		if !strings.HasPrefix(id, "med_") {
			continue
		}
		object, err := s.deps.Media.Get(r.Context(), siteID, id)
		if err != nil {
			continue
		}
		record.Values[name+"_url"] = mediaLink(object)
	}
}

func mediaLink(object media.Object) any {
	if !object.Public {
		return nil
	}
	return "/_media/" + object.ID
}

// dataAPIError maps domain errors to the shared error contract.
func dataAPIError(err error) error {
	var parameter *dataapi.ParameterError
	if errors.As(err, &parameter) {
		return errValidation(parameter.Parameter, parameter.Reason)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var validation *sitedb.ErrValidation
	if errors.As(err, &validation) {
		details := map[string]any{"reason": validation.Message, "issue": validation.Code}
		if validation.Field != "" {
			details["field"] = validation.Field
		}
		code := ErrorCode(validation.Code)
		switch validation.Code {
		case "unknown_field", "field_required", "invalid_type", "invalid_decimal",
			"invalid_decimal_scale", "max_length_exceeded", "min_violation", "max_violation",
			"invalid_datetime", "invalid_json", "json_too_deep", "json_too_large",
			"invalid_media_id", "invalid_relation", "unknown_filter", "invalid_filter_value",
			"empty_record", "record_exists", "invalid_match_field", "duplicate_match_value":
			code = CodeValidation
		case "record_referenced", "invalid_reference", "record_referenced_by_relation", "unique_violation":
			code = CodeConflict
		}
		apiErr := &APIError{Status: http.StatusBadRequest, Code: code, Message: "record validation failed", Details: details}
		if code == CodeConflict {
			apiErr.Status = http.StatusConflict
		}
		return apiErr
	}
	var problems schemacontract.ErrorList
	if errors.As(err, &problems) {
		items := make([]map[string]any, 0, len(problems))
		for _, problem := range problems {
			items = append(items, map[string]any{"code": problem.Code, "path": problem.Path, "message": problem.Message})
		}
		return &APIError{Status: http.StatusBadRequest, Code: CodeValidation, Message: "schema validation failed",
			Details: map[string]any{"problems": items}}
	}
	var problem *schemacontract.Error
	if errors.As(err, &problem) {
		return &APIError{Status: http.StatusBadRequest, Code: CodeValidation, Message: problem.Message,
			Details: map[string]any{"code": problem.Code, "path": problem.Path}}
	}
	switch {
	case errors.Is(err, content.ErrNotFound), errors.Is(err, media.ErrNotFound), errors.Is(err, dataapi.ErrNotFound):
		return errNotFound("resource not found")
	case errors.Is(err, content.ErrIdempotencyConflict):
		return newAPIError(http.StatusConflict, CodeConflict, "idempotency key was already used with a different payload")
	case errors.Is(err, content.ErrAccessChange):
		return newAPIError(http.StatusUnprocessableEntity, CodeAccessChange, "public access must be changed explicitly")
	case errors.Is(err, content.ErrStaleRevision):
		return newAPIError(http.StatusConflict, CodeStaleSchemaRevision, "the schema revision changed; re-plan the change")
	case errors.Is(err, content.ErrPlanInvalid):
		return newAPIError(http.StatusConflict, CodePlanInvalid, "the plan is unknown, expired or does not match")
	case errors.Is(err, media.ErrReferenced):
		apiErr := newAPIError(http.StatusConflict, CodeMediaReferenced, "media object is referenced by a record")
		return apiErr
	case errors.Is(err, media.ErrQuotaExceeded), errors.Is(err, content.ErrQuotaExceeded):
		return newAPIError(http.StatusConflict, CodeMediaQuotaExceeded, "storage quota exceeded")
	case errors.Is(err, media.ErrUnsupportedType):
		return newAPIError(http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, "media type is not accepted")
	case errors.Is(err, media.ErrTooLarge):
		return newAPIError(http.StatusRequestEntityTooLarge, CodeTooLarge, "media object is too large")
	case errors.Is(err, media.ErrChecksumMismatch):
		return newAPIError(http.StatusConflict, CodeChecksumMismatch, "uploaded bytes do not match the prepared checksum")
	case errors.Is(err, media.ErrTokenInvalid):
		return errUnauthorized()
	case errors.Is(err, dataapi.ErrUnknownFilter):
		return errValidation("filter", "filter is not allowed for this collection")
	case errors.Is(err, dataapi.ErrUnknownSort):
		return errValidation("sort", "sort field is not allowed for this collection")
	case errors.Is(err, dataapi.ErrFilterValue):
		return errValidation("filter", "filter value has an invalid type")
	case errors.Is(err, dataapi.ErrInvalidPagination):
		return errValidation("limit", "pagination is out of range")
	case errors.Is(err, dataapi.ErrUnavailable), errors.Is(err, sitedb.ErrBusy):
		return errUnavailable("site_data_busy")
	}
	return err
}
