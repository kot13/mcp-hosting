package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/model"
)

// Idempotency operation names for deployment endpoints.
const (
	routePrepareDeployment  = "POST /management/v1/sites/{site_id}/deployments"
	routeValidateDeployment = "POST /management/v1/sites/{site_id}/deployments/{deployment_id}/validate"
	routePublishDeployment  = "POST /management/v1/sites/{site_id}/deployments/{deployment_id}/publish"
	routeRollbackDeployment = "POST /management/v1/sites/{site_id}/deployments/{deployment_id}/rollback"
)

type deploymentErrorDTO struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type validationDTO struct {
	Valid    bool                    `json:"valid"`
	Errors   []model.ValidationIssue `json:"errors"`
	Warnings []model.ValidationIssue `json:"warnings"`
}

type deploymentDTO struct {
	ID                 string              `json:"id"`
	SiteID             string              `json:"site_id"`
	State              string              `json:"state"`
	RequestedSizeBytes int64               `json:"requested_size_bytes"`
	RequestedSHA256    string              `json:"requested_sha256"`
	UploadedSizeBytes  int64               `json:"uploaded_size_bytes"`
	UploadedSHA256     string              `json:"uploaded_sha256,omitempty"`
	ManifestName       string              `json:"manifest_name,omitempty"`
	FileCount          int                 `json:"file_count"`
	TotalBytes         int64               `json:"total_bytes"`
	CreatedAt          string              `json:"created_at"`
	UpdatedAt          string              `json:"updated_at"`
	ValidatedAt        string              `json:"validated_at,omitempty"`
	PublishedAt        string              `json:"published_at,omitempty"`
	Error              *deploymentErrorDTO `json:"error,omitempty"`
	Validation         *validationDTO      `json:"validation,omitempty"`
}

type deploymentEnvelope struct {
	Deployment deploymentDTO `json:"deployment"`
}

type deploymentsEnvelope struct {
	Deployments []deploymentDTO `json:"deployments"`
}

type prepareRequest struct {
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type prepareResponse struct {
	Deployment  deploymentDTO `json:"deployment"`
	UploadURL   string        `json:"upload_url,omitempty"`
	UploadToken string        `json:"upload_token,omitempty"`
	MaxBytes    int64         `json:"max_bytes"`
	ExpiresAt   string        `json:"expires_at"`
	Note        string        `json:"note,omitempty"`
}

type validateResponse struct {
	Deployment deploymentDTO `json:"deployment"`
	Validation validationDTO `json:"validation"`
}

type activeRequest struct {
	ExpectedActiveDeploymentID *string `json:"expected_active_deployment_id"`
}

type publishResponse struct {
	Deployment deploymentDTO `json:"deployment"`
	Site       siteDTO       `json:"site"`
}

type previewResponse struct {
	PreviewURL   string `json:"preview_url"`
	DeploymentID string `json:"deployment_id"`
	ExpiresAt    string `json:"expires_at"`
}

type idemValues struct {
	PrincipalID string
	Key         string
	Operation   string
	RequestHash string
}

func (s *Server) deploymentDTO(dep model.Deployment) deploymentDTO {
	dto := deploymentDTO{
		ID:                 dep.ID,
		SiteID:             dep.SiteID,
		State:              dep.State,
		RequestedSizeBytes: dep.RequestedSizeBytes,
		RequestedSHA256:    dep.RequestedSHA256,
		UploadedSizeBytes:  dep.UploadedSizeBytes,
		UploadedSHA256:     dep.UploadedSHA256,
		ManifestName:       dep.ManifestName,
		FileCount:          dep.FileCount,
		TotalBytes:         dep.TotalBytes,
		CreatedAt:          dep.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          dep.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if dep.ValidatedAt != nil {
		dto.ValidatedAt = dep.ValidatedAt.UTC().Format(time.RFC3339)
	}
	if dep.PublishedAt != nil {
		dto.PublishedAt = dep.PublishedAt.UTC().Format(time.RFC3339)
	}
	if dep.ErrorCode != "" {
		dto.Error = &deploymentErrorDTO{Code: dep.ErrorCode, Message: dep.ErrorMessage}
	}
	if dep.ValidationReport != "" {
		var report struct {
			Valid    bool                    `json:"valid"`
			Errors   []model.ValidationIssue `json:"errors"`
			Warnings []model.ValidationIssue `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(dep.ValidationReport), &report); err == nil {
			dto.Validation = &validationDTO{Valid: report.Valid, Errors: report.Errors, Warnings: report.Warnings}
		}
	}
	return dto
}

func toDeployIdempotency(values *idemValues, principalID string) *deploy.Idempotency {
	if values == nil {
		return nil
	}
	return &deploy.Idempotency{
		PrincipalID: principalID,
		Key:         values.Key,
		Operation:   values.Operation,
		RequestHash: values.RequestHash,
	}
}

// idempotencyValues validates the header and hashes the request payload.
func (s *Server) idempotencyValues(r *http.Request, body []byte, operation string) (*idemValues, *APIError) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return nil, nil
	}
	if !idempotencyKeyPattern.MatchString(key) {
		return nil, errValidation("Idempotency-Key", "must be 1-128 characters from A-Za-z0-9._:-")
	}
	sum := requestHash(r, body)
	return &idemValues{Key: key, Operation: operation, RequestHash: sum}, nil
}

func (s *Server) handlePrepareDeployment(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	siteID := strings.TrimSpace(r.PathValue("site_id"))
	if siteID == "" {
		s.writeError(w, r, errValidation("site_id", "must not be empty"))
		return
	}
	var request prepareRequest
	body, apiErr := s.readJSONBody(w, r, &request)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	idem, apiErr := s.idempotencyValues(r, body, routePrepareDeployment)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}

	result, err := s.deps.Deployments.Prepare(r.Context(), principal, siteID, deploy.PrepareInput{
		SizeBytes:   request.SizeBytes,
		SHA256:      request.SHA256,
		RequestID:   requestIDFrom(r.Context()),
		Idempotency: toDeployIdempotency(idem, principal.ID),
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	response := prepareResponse{
		Deployment: s.deploymentDTO(result.Deployment),
		MaxBytes:   result.Deployment.UploadMaxBytes,
	}
	if result.UploadToken != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		response.UploadURL = scheme + "://" + r.Host + "/management/v1/uploads/" + result.UploadToken
		response.UploadToken = result.UploadToken
		response.Note = "upload_token is shown once; PUT the exact bytes (size and sha256) to upload_url"
	}
	if result.Deployment.UploadExpiresAt != nil {
		response.ExpiresAt = result.Deployment.UploadExpiresAt.UTC().Format(time.RFC3339)
	}
	s.writeJSON(w, r, http.StatusCreated, response)
}

func (s *Server) handleListDeployments(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	siteID := strings.TrimSpace(r.PathValue("site_id"))
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 200"))
			return
		}
		limit = parsed
	}
	deployments, err := s.deps.Deployments.List(r.Context(), principal, siteID, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := deploymentsEnvelope{Deployments: make([]deploymentDTO, 0, len(deployments))}
	for _, dep := range deployments {
		out.Deployments = append(out.Deployments, s.deploymentDTO(dep))
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func (s *Server) handleGetDeployment(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	dep, err := s.deps.Deployments.Get(r.Context(), principal,
		strings.TrimSpace(r.PathValue("site_id")), strings.TrimSpace(r.PathValue("deployment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, deploymentEnvelope{Deployment: s.deploymentDTO(dep)})
}

func (s *Server) handleValidateDeployment(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	result, err := s.deps.Deployments.Validate(r.Context(), principal,
		strings.TrimSpace(r.PathValue("site_id")), strings.TrimSpace(r.PathValue("deployment_id")),
		requestIDFrom(r.Context()))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	validation := validationDTO{Valid: result.Report.Valid, Errors: result.Report.Errors, Warnings: result.Report.Warnings}
	s.writeJSON(w, r, http.StatusOK, validateResponse{
		Deployment: s.deploymentDTO(result.Deployment),
		Validation: validation,
	})
}

func (s *Server) handlePublishDeployment(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	var request activeRequest
	body, apiErr := s.readJSONBody(w, r, &request)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	expected := ""
	if request.ExpectedActiveDeploymentID != nil {
		expected = *request.ExpectedActiveDeploymentID
	}
	idem, apiErr := s.idempotencyValues(r, body, routePublishDeployment)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	dep, site, err := s.deps.Deployments.Publish(r.Context(), principal,
		strings.TrimSpace(r.PathValue("site_id")), strings.TrimSpace(r.PathValue("deployment_id")),
		expected, requestIDFrom(r.Context()), toDeployIdempotency(idem, principal.ID))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, publishResponse{Deployment: s.deploymentDTO(dep), Site: s.toSiteDTO(site)})
}

func (s *Server) handleRollbackDeployment(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	var request activeRequest
	body, apiErr := s.readJSONBody(w, r, &request)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	expected := ""
	if request.ExpectedActiveDeploymentID != nil {
		expected = *request.ExpectedActiveDeploymentID
	}
	idem, apiErr := s.idempotencyValues(r, body, routeRollbackDeployment)
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	dep, site, err := s.deps.Deployments.Rollback(r.Context(), principal,
		strings.TrimSpace(r.PathValue("site_id")), strings.TrimSpace(r.PathValue("deployment_id")),
		expected, requestIDFrom(r.Context()), toDeployIdempotency(idem, principal.ID))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, publishResponse{Deployment: s.deploymentDTO(dep), Site: s.toSiteDTO(site)})
}

func (s *Server) handleIssuePreview(w http.ResponseWriter, r *http.Request) {
	principal := principalFrom(r.Context())
	link, dep, err := s.deps.Deployments.IssuePreview(r.Context(), principal,
		strings.TrimSpace(r.PathValue("site_id")), strings.TrimSpace(r.PathValue("deployment_id")),
		requestIDFrom(r.Context()))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	previewSite, err := s.deps.Sites.Get(r.Context(), principal, dep.SiteID, requestIDFrom(r.Context()))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Preview links follow the public domain of the site like every other URL.
	previewURL := s.potentialURL(previewSite) + deploy.PreviewPathPrefix + link.Token + "/"
	s.writeJSON(w, r, http.StatusOK, previewResponse{
		PreviewURL:   previewURL,
		DeploymentID: dep.ID,
		ExpiresAt:    link.ExpiresAt.UTC().Format(time.RFC3339),
	})
}
