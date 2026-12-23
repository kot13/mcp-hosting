// Package deploy implements the Website Bundle deployment pipeline: prepare,
// scoped upload, validation/materialization, atomic publish, rollback, preview
// and crash recovery. It never executes archive content (ADR-0010…0015).
package deploy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mcp-hosting/internal/platform/capabilities"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"mcp-hosting/internal/platform/audit"
	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/preview"
	"mcp-hosting/internal/security"
)

// Service errors. HTTP adapters map them to stable codes; they never carry file
// contents or credentials.
var (
	ErrNotFound              = errors.New("deploy: not found")
	ErrInvalidState          = errors.New("deploy: invalid state")
	ErrChecksumMismatch      = errors.New("deploy: checksum mismatch")
	ErrTooLarge              = errors.New("deploy: upload is too large")
	ErrUploadExpired         = errors.New("deploy: upload credential expired")
	ErrMissingExpectedActive = errors.New("deploy: expected_active_deployment_id is required")
	ErrStaleActive           = errors.New("deploy: expected active deployment differs")
	ErrUnavailable           = errors.New("deploy: insufficient storage")
	ErrBusy                  = errors.New("deploy: too many concurrent uploads")
	ErrNotPublished          = errors.New("deploy: site has no active deployment")
	ErrPreviewInvalid        = errors.New("deploy: invalid preview token")
	ErrIntegrity             = errors.New("deploy: release integrity check failed")
	ErrInvalidRequest        = errors.New("deploy: invalid request")
	// ErrDynamicUnavailable is returned when a dynamic release is published or
	// rolled back while the dynamic_pages capability is not wired.
	ErrDynamicUnavailable = errors.New("deploy: dynamic_pages is not available")
	// ErrDynamicIncompatible marks a rollback whose dynamic routes no longer fit
	// the current schema or access policy (FR-273).
	ErrDynamicIncompatible = errors.New("deploy: dynamic routes are incompatible with the current schema")
)

// Store is the persistence port of the deployment service.
type Store interface {
	GetSite(ctx context.Context, id string) (model.Site, error)
	SiteAccountActive(ctx context.Context, siteID string) (bool, error)
	SiteBySlug(ctx context.Context, slug string) (model.Site, error)
	ListSites(ctx context.Context, accountID string, all bool) ([]model.Site, error)
	PatchSiteReleasePointers(ctx context.Context, siteID, activeID, previousID string, now time.Time) error

	CreateDeployment(ctx context.Context, dep model.Deployment, audit model.AuditEvent, idem *model.IdempotencyRecord) (*model.IdempotencyRecord, error)
	GetDeployment(ctx context.Context, siteID, deploymentID string) (model.Deployment, error)
	GetDeploymentByID(ctx context.Context, deploymentID string) (model.Deployment, error)
	ListDeployments(ctx context.Context, siteID string, limit int) ([]model.Deployment, error)
	FindDeploymentByUploadToken(ctx context.Context, tokenHash []byte) (model.Deployment, error)
	MarkUploaded(ctx context.Context, id, sha256 string, size int64, now time.Time) (bool, error)
	BeginValidation(ctx context.Context, id string, now time.Time) (bool, error)
	MarkValidated(ctx context.Context, id string, release model.ReleaseMetadata) error
	MarkFailed(ctx context.Context, id, fromState, code, message, report string, now time.Time) error
	ActivateDeployment(ctx context.Context, siteID, deploymentID, expectedActive, rollbackOf string, audit model.AuditEvent, now time.Time) error
	ConfirmPublishing(ctx context.Context, id string, now time.Time) error
	ExpireStaleDeployments(ctx context.Context, now time.Time, ttl time.Duration) ([]string, error)
	ListUnfinishedDeployments(ctx context.Context) ([]model.Deployment, error)
	DeleteDeploymentRow(ctx context.Context, id string) error
	FindIdempotency(ctx context.Context, principalID, operation, key string) (model.IdempotencyRecord, error)
	InsertIdempotency(ctx context.Context, record model.IdempotencyRecord) error
	InsertAudit(ctx context.Context, e model.AuditEvent) error
}

// Metrics receives bounded deployment counters.
type Metrics interface {
	ObserveDeployment(state string)
	ObserveUpload(bytes int64, duration time.Duration)
}

// Config is the deployment service configuration.
type Config struct {
	DataDir              string
	Limits               bundle.Limits
	UploadTTL            time.Duration
	PreviewTTL           time.Duration
	Retention            int
	MaxConcurrentUploads int
	DiskFreeReserveBytes int64
	// CleanupGrace protects recently created deployments from GC; negative
	// disables the grace period (tests).
	CleanupGrace time.Duration
	Now          func() time.Time
	Logger       *slog.Logger
	Metrics      Metrics
	// DiskFree is injectable for fault-injection tests.
	DiskFree func(path string) (uint64, error)
	// Schema applies bundle collections to the site database (stage 003).
	Schema SchemaIntegrator
	// SEO processes the derived release after activation (stage 006C).
	SEO func(ctx context.Context, siteID string, release Release) error
}

// Service implements the deployment pipeline.
// SchemaIntegrator applies the collections schema carried by a bundle. The
// deploy service owns releases; the content service owns site databases, so the
// hand-off is an explicit port (ADR-0021 §4).
type SchemaIntegrator interface {
	LockSchemaChange(ctx context.Context, siteID string) (func(), error)
	LockDeliveryChange(ctx context.Context, siteID string) (func(), error)
	CheckBundleSchema(ctx context.Context, siteID string, desired []byte) error
	CheckBundleForms(ctx context.Context, siteID string, desiredSchema, desiredForms []byte) error
	CheckBundleCommerce(ctx context.Context, siteID string, desiredSchema, desiredCommerce []byte) error
	CheckBundleIntegrations(ctx context.Context, siteID string, desired []byte) error
	// StoreReleaseForms records a release's forms declaration without activating
	// anything.
	StoreReleaseForms(ctx context.Context, siteID, deploymentID string, payload []byte) error
	// StoreReleaseCommerce records a release's Commerce declaration without
	// activating it.
	StoreReleaseCommerce(ctx context.Context, siteID, deploymentID string, payload []byte) error
	// StoreReleaseIntegrations records a release's integrations declaration
	// without activating it.
	StoreReleaseIntegrations(ctx context.Context, siteID, deploymentID string, payload []byte) error
	ApplyBundleSchema(ctx context.Context, siteID, deploymentID string, desired []byte) error
	CompleteSchemaTransition(ctx context.Context, siteID, deploymentID string) error
	AbandonSchemaTransition(ctx context.Context, siteID, deploymentID string) error
	// AbandonOrphanJournals abandons the open journals of terminal deployments,
	// so a failed publish cannot block schema changes forever.
	AbandonOrphanJournals(ctx context.Context, siteID string, deploymentIDs []string) ([]string, error)
	// OpenSchemaJournals lists the deployment ids that still own an open schema
	// journal. Cleanup starts from this list: a deployment row must not be
	// deleted while its journal exists, because the row is the only link
	// recovery has back to it.
	OpenSchemaJournals(ctx context.Context, siteID string) ([]string, error)
}

// DynamicChecker re-validates the declarative dynamic routes of a release
// (backend/routes.json + templates) against the site's CURRENT effective schema
// and public access policy. It is consulted at publish and rollback so a
// release that no longer fits the schema/ACL is rejected (or fails closed)
// instead of serving a broken page (FR-270, FR-272, FR-273).
type DynamicChecker interface {
	// CheckRoutes returns a non-nil error describing the first incompatibility,
	// or nil when the routes/queries/templates are valid for the current state.
	// desiredSchema, when non-empty, is the bundle's collections declaration:
	// validation must check against the schema that will be effective after
	// publish (FR-270), not only the current one.
	CheckRoutes(ctx context.Context, siteID string, routes, desiredSchema []byte) error
}

// DynamicValidationError carries existing validation report entries to the deploy transport.
type DynamicValidationError struct {
	Issues []model.ValidationIssue
}

func (e *DynamicValidationError) Error() string {
	return "dynamic routes are incompatible with the effective schema"
}

type Service struct {
	store       Store
	signer      *preview.Signer
	cfg         Config
	now         func() time.Time
	logger      *slog.Logger
	uploads     chan struct{}
	validations chan struct{}
	opMu        sync.Mutex
	integrator  SchemaIntegrator
	dynamic     DynamicChecker

	releasesMu sync.Mutex
	releases   map[string]*Release
	pins       map[string]int
	collecting map[string]bool
}

// New creates the service. The preview signer key is installation-wide.
func New(store Store, signer *preview.Signer, cfg Config) (*Service, error) {
	if store == nil || signer == nil {
		return nil, errors.New("deploy: store and preview signer are required")
	}
	if cfg.DataDir == "" {
		return nil, errors.New("deploy: data dir is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.DiskFree == nil {
		cfg.DiskFree = diskFree
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxConcurrentUploads < 1 {
		cfg.MaxConcurrentUploads = 1
	}
	if cfg.Retention < 2 {
		cfg.Retention = 2
	}
	if cfg.CleanupGrace == 0 {
		cfg.CleanupGrace = cfg.UploadTTL
		if cfg.PreviewTTL > cfg.CleanupGrace {
			cfg.CleanupGrace = cfg.PreviewTTL
		}
	}
	if cfg.CleanupGrace < 0 {
		cfg.CleanupGrace = 0
	}
	return &Service{
		store:       store,
		signer:      signer,
		cfg:         cfg,
		integrator:  cfg.Schema,
		now:         cfg.Now,
		logger:      cfg.Logger,
		uploads:     make(chan struct{}, cfg.MaxConcurrentUploads),
		validations: make(chan struct{}, 2),
		releases:    make(map[string]*Release),
		pins:        make(map[string]int),
		collecting:  make(map[string]bool),
	}, nil
}

// SetSchemaIntegrator attaches the collections schema integration after both
// services exist (app wiring order: deploy, then content).
func (s *Service) SetSchemaIntegrator(integrator SchemaIntegrator) {
	s.integrator = integrator
}

// SetDynamicChecker installs the port that re-validates dynamic routes against
// the current schema/ACL at publish and rollback.
func (s *Service) SetDynamicChecker(checker DynamicChecker) {
	s.dynamic = checker
}

// checkDynamicRoutes validates a release's routes against the current schema
// when the port is installed. A dynamic release is refused when the runtime
// switch is closed or the port is missing (fail closed).
//
// The switch is checked here, not only in bundle validation, because publish
// and rollback can act on a release prepared before the switch was closed
// (review P1): a dynamic release must never be activated while the capability
// is not available, even if it was validated earlier.
func (s *Service) checkDynamicRoutes(ctx context.Context, siteID string, routesJSON, desiredSchema []byte) error {
	if len(routesJSON) == 0 {
		return nil
	}
	if s.cfg.Limits.DisableDynamicPages || !capabilities.DynamicPagesAvailable() {
		return ErrDynamicUnavailable
	}
	if s.dynamic == nil {
		return ErrDynamicUnavailable
	}
	return s.dynamic.CheckRoutes(ctx, siteID, routesJSON, desiredSchema)
}

// Idempotency carries the idempotency contract into the domain layer.
type Idempotency struct {
	PrincipalID string
	Key         string
	Operation   string
	RequestHash string
}

// PrepareInput describes a new deployment attempt.
type PrepareInput struct {
	SizeBytes   int64
	SHA256      string
	RequestID   string
	Idempotency *Idempotency
}

// PrepareResult contains the one-time upload credential.
type PrepareResult struct {
	Deployment  model.Deployment
	UploadToken string
}

var sha256Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Prepare validates limits and creates a pending_upload deployment with a scoped
// credential (FR-023/FR-024).
func (s *Service) Prepare(ctx context.Context, actor security.Principal, siteID string, in PrepareInput) (PrepareResult, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return PrepareResult{}, err
	}
	site, err := s.authorizedSite(ctx, actor, siteID)
	if err != nil {
		return PrepareResult{}, err
	}
	if in.SizeBytes <= 0 || in.SizeBytes > s.cfg.Limits.MaxBytes {
		return PrepareResult{}, fmt.Errorf("%w: size must be between 1 and %d bytes", ErrInvalidRequest, s.cfg.Limits.MaxBytes)
	}
	digest := strings.ToLower(strings.TrimSpace(in.SHA256))
	if !sha256Pattern.MatchString(digest) {
		return PrepareResult{}, fmt.Errorf("%w: sha256 must be 64 lowercase hex characters", ErrInvalidRequest)
	}
	if err := s.checkDisk(in.SizeBytes); err != nil {
		return PrepareResult{}, err
	}

	now := s.now().UTC()
	deploymentID, err := ids.New("dep")
	if err != nil {
		return PrepareResult{}, err
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return PrepareResult{}, fmt.Errorf("deploy: generate upload token: %w", err)
	}
	uploadToken := base64.RawURLEncoding.EncodeToString(tokenBytes)
	uploadHash := sha256.Sum256([]byte(uploadToken))
	uploadExpires := now.Add(s.cfg.UploadTTL)

	dep := model.Deployment{
		ID:                 deploymentID,
		SiteID:             site.ID,
		State:              model.DeploymentStatePendingUpload,
		RequestedSizeBytes: in.SizeBytes,
		RequestedSHA256:    digest,
		CreatedBy:          actor.ID,
		CreatedAt:          now,
		UpdatedAt:          now,
		UploadTokenHash:    uploadHash[:],
		UploadTokenPrefix:  uploadToken[:8],
		UploadExpiresAt:    &uploadExpires,
		UploadMaxBytes:     in.SizeBytes,
		LastStep:           "prepared",
	}

	event := audit.Event(actor, site.ID, audit.ActionDeploymentPrepare, model.AuditResultSuccess, in.RequestID, "", now)
	var idem *model.IdempotencyRecord
	if in.Idempotency != nil {
		idem = &model.IdempotencyRecord{
			PrincipalID: actor.ID,
			Operation:   in.Idempotency.Operation,
			Key:         in.Idempotency.Key,
			RequestHash: in.Idempotency.RequestHash,
			StatusCode:  201,
			ResourceID:  deploymentID,
			CreatedAt:   now,
		}
	}
	replay, err := s.store.CreateDeployment(ctx, dep, event, idem)
	if err != nil {
		if idem != nil && errors.Is(err, model.ErrConflict) {
			record, findErr := s.store.FindIdempotency(ctx, idem.PrincipalID, idem.Operation, idem.Key)
			if findErr != nil {
				return PrepareResult{}, findErr
			}
			return s.replayPrepare(ctx, actor, in, &record)
		}
		return PrepareResult{}, err
	}
	if replay != nil {
		return s.replayPrepareRecord(ctx, actor, in.Idempotency, replay)
	}
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.ObserveDeployment(model.DeploymentStatePendingUpload)
	}
	return PrepareResult{Deployment: dep, UploadToken: uploadToken}, nil
}

func (s *Service) replayPrepare(ctx context.Context, actor security.Principal, in PrepareInput, record *model.IdempotencyRecord) (PrepareResult, error) {
	return s.replayPrepareRecord(ctx, actor, in.Idempotency, record)
}

func (s *Service) replayPrepareRecord(ctx context.Context, actor security.Principal, idem *Idempotency, record *model.IdempotencyRecord) (PrepareResult, error) {
	if idem == nil || record.RequestHash != idem.RequestHash {
		return PrepareResult{}, fmt.Errorf("%w: idempotency key reused", ErrInvalidRequest)
	}
	dep, err := s.store.GetDeploymentByID(ctx, record.ResourceID)
	if err != nil {
		return PrepareResult{}, s.mapStoreError(err)
	}
	site, err := s.store.GetSite(ctx, dep.SiteID)
	if err != nil {
		return PrepareResult{}, s.mapStoreError(err)
	}
	if err := s.authorizeSite(actor, site); err != nil {
		return PrepareResult{}, err
	}
	// The plaintext upload token is not recoverable; replay returns the existing
	// deployment without a new credential.
	return PrepareResult{Deployment: dep}, nil
}

// Upload streams bytes for a deployment identified by its scoped credential
// (FR-024). Repeating identical bytes is safe and idempotent.
func (s *Service) Upload(ctx context.Context, uploadToken string, body io.Reader, contentLength int64) (model.Deployment, error) {
	token := strings.TrimSpace(uploadToken)
	if token == "" || len(token) > 128 {
		return model.Deployment{}, ErrUploadExpired
	}
	hash := sha256.Sum256([]byte(token))
	dep, err := s.store.FindDeploymentByUploadToken(ctx, hash[:])
	if err != nil {
		return model.Deployment{}, ErrUploadExpired
	}
	if active, err := s.store.SiteAccountActive(ctx, dep.SiteID); err != nil || !active {
		return model.Deployment{}, ErrUploadExpired
	}
	now := s.now().UTC()
	if dep.UploadExpiresAt != nil && !dep.UploadExpiresAt.After(now) {
		return model.Deployment{}, ErrUploadExpired
	}

	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	default:
		return model.Deployment{}, ErrBusy
	}
	if err := s.checkDisk(s.cfg.Limits.MaxBytes); err != nil {
		return model.Deployment{}, err
	}
	if contentLength > 0 && contentLength > dep.UploadMaxBytes {
		return model.Deployment{}, ErrTooLarge
	}

	uploadDir := filepath.Join(s.siteDir(dep.SiteID), "uploads")
	if err := os.MkdirAll(uploadDir, 0o750); err != nil {
		return model.Deployment{}, fmt.Errorf("deploy: create upload dir: %w", err)
	}
	temp, err := os.CreateTemp(uploadDir, dep.ID+".*.part")
	if err != nil {
		return model.Deployment{}, fmt.Errorf("deploy: create upload temp file: %w", err)
	}
	tempName := temp.Name()
	cleanupTemp := func() {
		_ = temp.Close()
		_ = os.Remove(tempName)
	}

	started := s.now()
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(temp, hasher), io.LimitReader(body, dep.UploadMaxBytes+1))
	if copyErr != nil {
		cleanupTemp()
		return model.Deployment{}, fmt.Errorf("deploy: write upload: %w", copyErr)
	}
	if written > dep.UploadMaxBytes {
		cleanupTemp()
		return model.Deployment{}, ErrTooLarge
	}
	if err := temp.Sync(); err != nil {
		cleanupTemp()
		return model.Deployment{}, fmt.Errorf("deploy: sync upload: %w", err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempName)
		return model.Deployment{}, fmt.Errorf("deploy: close upload: %w", err)
	}
	actualSum := hex.EncodeToString(hasher.Sum(nil))
	if written != dep.RequestedSizeBytes || actualSum != dep.RequestedSHA256 {
		_ = os.Remove(tempName)
		return model.Deployment{}, ErrChecksumMismatch
	}

	finalPath := filepath.Join(uploadDir, dep.ID+".zip")
	if err := os.Rename(tempName, finalPath); err != nil {
		_ = os.Remove(tempName)
		return model.Deployment{}, fmt.Errorf("deploy: finalize upload: %w", err)
	}
	moved, err := s.store.MarkUploaded(ctx, dep.ID, actualSum, written, now)
	if err != nil {
		return model.Deployment{}, err
	}
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.ObserveUpload(written, s.now().Sub(started))
	}
	if !moved {
		current, err := s.store.GetDeploymentByID(ctx, dep.ID)
		if err != nil {
			return model.Deployment{}, err
		}
		if current.UploadedSHA256 == actualSum && current.UploadedSizeBytes == written {
			return current, nil
		}
		_ = os.Remove(finalPath)
		return model.Deployment{}, ErrInvalidState
	}
	event := audit.Event(security.Principal{}, dep.SiteID, audit.ActionDeploymentUpload,
		model.AuditResultSuccess, "", "", now)
	event.ActorPrincipalID = dep.CreatedBy
	_ = s.store.InsertAudit(ctx, event)
	return s.store.GetDeploymentByID(ctx, dep.ID)
}

// ValidateResult is the outcome of bundle validation.
type ValidateResult struct {
	Deployment model.Deployment
	Report     bundle.Report
}

// Validate unpacks and validates the uploaded bundle and materializes the
// immutable release. Invalid bundles become failed with a structured report.
func (s *Service) Validate(ctx context.Context, actor security.Principal, siteID, deploymentID, requestID string) (ValidateResult, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return ValidateResult{}, err
	}
	dep, err := s.authorizedDeployment(ctx, actor, siteID, deploymentID)
	if err != nil {
		return ValidateResult{}, err
	}
	switch dep.State {
	case model.DeploymentStateReady:
		return ValidateResult{Deployment: dep, Report: s.storedReport(dep)}, nil
	case model.DeploymentStateFailed:
		return ValidateResult{Deployment: dep, Report: s.storedReport(dep)}, nil
	case model.DeploymentStateUploaded:
		select {
		case s.validations <- struct{}{}:
			defer func() { <-s.validations }()
		default:
			return ValidateResult{}, ErrBusy
		}
		moved, err := s.store.BeginValidation(ctx, dep.ID, s.now().UTC())
		if err != nil {
			return ValidateResult{}, err
		}
		if !moved {
			return ValidateResult{}, fmt.Errorf("%w: validation already started", ErrInvalidState)
		}
	case model.DeploymentStateValidating:
		return ValidateResult{}, fmt.Errorf("%w: validation is in progress", ErrInvalidState)
	default:
		return ValidateResult{}, fmt.Errorf("%w: deployment is %s", ErrInvalidState, dep.State)
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	dep, err = s.store.GetDeploymentByID(ctx, dep.ID)
	if err != nil {
		return ValidateResult{}, err
	}
	siteDir := s.siteDir(dep.SiteID)
	uploadPath := filepath.Join(siteDir, "uploads", dep.ID+".zip")
	releaseDir := filepath.Join(siteDir, "deployments", dep.ID)
	stagingDir := filepath.Join(siteDir, "staging", dep.ID)

	report, plan, err := bundle.ValidateArchive(uploadPath, s.cfg.Limits)
	if err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "validation_failed", "bundle could not be read", nil, siteDir)
		return ValidateResult{}, err
	}
	if !report.Valid {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "bundle_invalid", firstErrorMessage(report), report, siteDir)
		return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, nil
	}

	stagingPublic := filepath.Join(stagingDir, "public")
	index, err := bundle.Extract(uploadPath, stagingPublic, plan, s.cfg.Limits)
	if err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "extract_failed", "bundle could not be extracted safely", report, siteDir)
		return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, nil
	}

	if err := os.MkdirAll(releaseDir, 0o750); err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "release directory could not be created", report, siteDir)
		return ValidateResult{}, err
	}
	publicDir := filepath.Join(releaseDir, "public")
	if err := os.Rename(stagingPublic, publicDir); err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "release could not be materialized", report, siteDir)
		return ValidateResult{}, err
	}
	// Dynamic templates and routes are part of the immutable release (FR-246,
	// FR-247): templates materialize into a private dir, routes into a sibling
	// file, both re-verified on load and never served via HTTP.
	if len(plan.Templates) > 0 {
		templatesDir := filepath.Join(releaseDir, "templates")
		if _, err := bundle.ExtractTemplates(templatesDir, plan); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "template materialization failed", report, siteDir)
			return ValidateResult{}, err
		}
		// Record the template hashes with the release so load and rollback can
		// verify that the private templates are the ones that were validated
		// (F5). Without it a mixed release could lose its templates unnoticed.
		hashes, err := templateHashes(templatesDir)
		if err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "template hashing failed", report, siteDir)
			return ValidateResult{}, err
		}
		if err := writeTemplateIndex(releaseDir, hashes); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "template index could not be written", report, siteDir)
			return ValidateResult{}, err
		}
	}
	if len(plan.Routes) > 0 {
		routesPath := filepath.Join(releaseDir, releaseRoutesFilename)
		if err := os.WriteFile(routesPath, plan.Routes, 0o640); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "routes materialization failed", report, siteDir)
			return ValidateResult{}, err
		}
	}
	bundlePath := filepath.Join(releaseDir, "bundle.zip")
	if err := os.Rename(uploadPath, bundlePath); err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "original bundle could not be preserved", report, siteDir)
		return ValidateResult{}, err
	}
	// Record what the private part of the release must contain and hash it, so
	// verification never has to guess whether a missing file means "static"
	// (review R5). The manifest hash joins the file index checksum below.
	integrity := releaseIntegrity{Dynamic: len(plan.Routes) > 0}
	if integrity.Dynamic {
		hash, size, err := hashFile(filepath.Join(releaseDir, releaseRoutesFilename))
		if err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "routes could not be hashed", report, siteDir)
			return ValidateResult{}, err
		}
		integrity.RoutesHash, integrity.RoutesSize = hash, size
	}
	if len(plan.Templates) > 0 {
		indexHash, _, err := hashFile(filepath.Join(releaseDir, templateIndexFilename))
		if err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "template index could not be hashed", report, siteDir)
			return ValidateResult{}, err
		}
		integrity.TemplatesHash = indexHash
		integrity.TemplateCount = len(plan.Templates)
	}
	manifestHash, err := writeIntegrityManifest(releaseDir, integrity)
	if err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "integrity manifest could not be written", report, siteDir)
		return ValidateResult{}, err
	}
	checksum, err := bundle.WriteFileIndex(releaseDir, index)
	if err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "release index could not be written", report, siteDir)
		return ValidateResult{}, err
	}
	// Only a dynamic release folds the manifest into the recorded checksum: it
	// carries a private part that must be covered. A static release keeps the
	// bare files.json hash that v0.1.8 recorded and compares, so an older binary
	// can still run startup recovery over this data directory (rollback).
	if integrity.Dynamic || integrity.TemplateCount > 0 {
		checksum = sha256OfChecksum(checksum, manifestHash)
	}
	if err := bundle.VerifyDynamicRelease(publicDir, index, report.RoutesRoot); err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "integrity_failed", "release integrity check failed", report, siteDir)
		return ValidateResult{}, err
	}
	_ = os.RemoveAll(stagingDir)

	// Validation only checks the declaration against the effective schema; the
	// migration itself is applied atomically at publish (ADR-0021 §4).
	if len(report.DesiredSchema) > 0 && s.integrator != nil {
		if err := s.integrator.CheckBundleSchema(ctx, dep.SiteID, report.DesiredSchema); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "schema_conflict",
				"bundle collections schema conflicts with the site schema", report, siteDir)
			return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, err
		}
	}
	if len(report.DesiredForms) > 0 && s.integrator != nil {
		if err := s.integrator.CheckBundleForms(ctx, dep.SiteID, report.DesiredSchema, report.DesiredForms); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "forms_conflict",
				"bundle forms declaration is invalid for the effective schema", report, siteDir)
			return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, err
		}
	}
	if len(report.DesiredCommerce) > 0 && s.integrator != nil {
		if err := s.integrator.CheckBundleCommerce(ctx, dep.SiteID, report.DesiredSchema, report.DesiredCommerce); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "commerce_conflict",
				"bundle commerce declaration is invalid for the effective schema", report, siteDir)
			return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, err
		}
	}
	if len(report.DesiredIntegrations) > 0 && s.integrator != nil {
		if err := s.integrator.CheckBundleIntegrations(ctx, dep.SiteID, report.DesiredIntegrations); err != nil {
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "integrations_conflict",
				"bundle integrations declaration is invalid", report, siteDir)
			return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, err
		}
	}
	// Dynamic routes are validated against the effective schema/ACL so the
	// agent gets a diagnostic report before publish (FR-270).
	if len(report.DesiredRoutes) > 0 {
		if err := s.checkDynamicRoutes(ctx, dep.SiteID, report.DesiredRoutes, report.DesiredSchema); err != nil {
			var problems *DynamicValidationError
			if errors.As(err, &problems) {
				report.Errors = append(report.Errors, problems.Issues...)
			} else {
				report.Errors = append(report.Errors, model.ValidationIssue{
					Code: "query_not_public", Path: "backend/routes.json",
					Message: "dynamic routes are incompatible with the effective schema or access policy", Severity: "error"})
			}
			report.Valid = false
			s.failDeployment(ctx, dep, model.DeploymentStateValidating, "dynamic_incompatible",
				"dynamic routes are incompatible with the effective schema", report, siteDir)
			return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, nil
		}
		if len(report.DesiredSchema) != 0 && s.checkDynamicRoutes(ctx, dep.SiteID, report.DesiredRoutes, nil) != nil {
			report.Warnings = append(report.Warnings, model.ValidationIssue{
				Code: "preview_schema_not_applied", Path: "backend/routes.json", Severity: "warning",
				Message: "Apply the compatible schema using schema plan/apply to preview these routes before publishing.",
			})
		}

	}

	manifestJSON, _ := json.Marshal(plan.Manifest)
	reportJSON, _ := json.Marshal(report)
	err = s.store.MarkValidated(ctx, dep.ID, model.ReleaseMetadata{
		ManifestName:  plan.Manifest.Name,
		BundlePath:    filepath.ToSlash(filepath.Join("deployments", dep.ID, "bundle.zip")),
		PublicPath:    filepath.ToSlash(filepath.Join("deployments", dep.ID, "public")),
		FilesChecksum: checksum,
		FileCount:     len(index),
		TotalBytes:    report.TotalBytes,
		Report:        string(reportJSON),
		ManifestJSON:  string(manifestJSON),
		Now:           s.now().UTC(),
	})
	if err != nil {
		s.failDeployment(ctx, dep, model.DeploymentStateValidating, "storage_error", "release metadata could not be stored", report, siteDir)
		return ValidateResult{}, err
	}
	_ = s.store.InsertAudit(ctx, s.deploymentEvent(actor, dep, audit.ActionDeploymentValidate, model.AuditResultSuccess, requestID))
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.ObserveDeployment(model.DeploymentStateReady)
	}
	return ValidateResult{Deployment: s.reload(ctx, dep.ID), Report: *report}, nil
}

func (s *Service) failDeployment(ctx context.Context, dep model.Deployment, fromState, code, message string, report *bundle.Report, siteDir string) {
	reportJSON := ""
	if report != nil {
		if encoded, err := json.Marshal(report); err == nil {
			reportJSON = string(encoded)
		}
	}
	_ = s.store.MarkFailed(ctx, dep.ID, fromState, code, message, reportJSON, s.now().UTC())
	_ = os.RemoveAll(filepath.Join(siteDir, "staging", dep.ID))
	_ = os.RemoveAll(filepath.Join(siteDir, "deployments", dep.ID))
	_ = os.Remove(filepath.Join(siteDir, "uploads", dep.ID+".zip"))
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.ObserveDeployment(model.DeploymentStateFailed)
	}
}

func (s *Service) reload(ctx context.Context, deploymentID string) model.Deployment {
	dep, err := s.store.GetDeploymentByID(ctx, deploymentID)
	if err != nil {
		return model.Deployment{ID: deploymentID}
	}
	return dep
}

func (s *Service) storedReport(dep model.Deployment) bundle.Report {
	var report bundle.Report
	if dep.ValidationReport != "" {
		if err := json.Unmarshal([]byte(dep.ValidationReport), &report); err == nil {
			return report
		}
	}
	return bundle.Report{Valid: dep.State == model.DeploymentStateReady, Errors: []model.ValidationIssue{}, Warnings: []model.ValidationIssue{}}
}

func firstErrorMessage(report *bundle.Report) string {
	if len(report.Errors) == 0 {
		return "bundle validation failed"
	}
	return report.Errors[0].Code + ": " + report.Errors[0].Message
}

// authorizedSite resolves a site and enforces tenant/site scoping.
func (s *Service) authorizedSite(ctx context.Context, actor security.Principal, siteID string) (model.Site, error) {
	site, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		return model.Site{}, s.mapStoreError(err)
	}
	if err := s.authorizeSite(actor, site); err != nil {
		return model.Site{}, err
	}
	return site, nil
}

func (s *Service) authorizedDeployment(ctx context.Context, actor security.Principal, siteID, deploymentID string) (model.Deployment, error) {
	if _, err := s.authorizedSite(ctx, actor, siteID); err != nil {
		return model.Deployment{}, err
	}
	dep, err := s.store.GetDeployment(ctx, siteID, deploymentID)
	if err != nil {
		return model.Deployment{}, s.mapStoreError(err)
	}
	return dep, nil
}

func (s *Service) authorizeSite(actor security.Principal, site model.Site) error {
	if !actor.CanAccessSite(site.ID) {
		return ErrNotFound
	}
	if actor.AccountID == "" || actor.AccountID != site.AccountID {
		return ErrNotFound
	}
	return nil
}

func (s *Service) mapStoreError(err error) error {
	switch {
	case errors.Is(err, model.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, model.ErrInvalidState):
		return ErrInvalidState
	case errors.Is(err, model.ErrConflict):
		return ErrStaleActive
	default:
		return err
	}
}

func (s *Service) deploymentEvent(actor security.Principal, dep model.Deployment, action, result, requestID string) model.AuditEvent {
	return audit.Event(actor, dep.SiteID, action, result, requestID, "", s.now().UTC())
}

func (s *Service) siteDir(siteID string) string {
	return filepath.Join(s.cfg.DataDir, "sites", siteID)
}

func (s *Service) checkDisk(required int64) error {
	free, err := s.cfg.DiskFree(s.cfg.DataDir)
	if err != nil {
		// A filesystem that cannot report free space must not block uploads; real
		// write errors still fail the deployment safely.
		return nil
	}
	needed := uint64(s.cfg.DiskFreeReserveBytes)
	if required > 0 {
		needed += uint64(required)
	}
	if free < needed {
		return ErrUnavailable
	}
	return nil
}

// LockSnapshot serializes snapshot capture with publish, rollback and cleanup.
func (s *Service) LockSnapshot() func() {
	s.opMu.Lock()
	return s.opMu.Unlock
}
