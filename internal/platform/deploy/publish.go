package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcp-hosting/internal/platform/audit"
	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Release is a materialized immutable release ready for serving.
type Release struct {
	SiteID       string
	DeploymentID string
	PublicDir    string
	OverlayDir   string
	Manifest     bundle.Manifest
	Index        model.DeploymentFileIndex
	// TemplatesDir is the private directory holding the release's declarative
	// templates (pages/*.html, partials/*.html), empty for static releases. It
	// is never served via HTTP (FR-247).
	TemplatesDir string
	// RoutesJSON is the raw backend/routes.json of this release, empty for
	// static releases (FR-246).
	RoutesJSON []byte
}

// PreviewLink is an issued preview capability.
type PreviewLink struct {
	Token     string
	ExpiresAt time.Time
}

// List returns the newest deployments of a site visible to the actor.
func (s *Service) List(ctx context.Context, actor security.Principal, siteID string, limit int) ([]model.Deployment, error) {
	if err := actor.Require(security.ScopeSitesRead); err != nil {
		return nil, err
	}
	if _, err := s.authorizedSite(ctx, actor, siteID); err != nil {
		return nil, err
	}
	return s.store.ListDeployments(ctx, siteID, limit)
}

// Get returns one deployment visible to the actor.
func (s *Service) Get(ctx context.Context, actor security.Principal, siteID, deploymentID string) (model.Deployment, error) {
	if err := actor.Require(security.ScopeSitesRead); err != nil {
		return model.Deployment{}, err
	}
	return s.authorizedDeployment(ctx, actor, siteID, deploymentID)
}

// Publish activates a ready deployment with CAS on the expected active release
// (FR-027, ADR-0010).
func (s *Service) Publish(ctx context.Context, actor security.Principal, siteID, deploymentID, expectedActive, requestID string, idem *Idempotency) (model.Deployment, model.Site, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return model.Deployment{}, model.Site{}, err
	}
	site, err := s.authorizedSite(ctx, actor, siteID)
	if err != nil {
		return model.Deployment{}, model.Site{}, err
	}
	dep, err := s.store.GetDeployment(ctx, siteID, deploymentID)
	if err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	if replay, err := s.idempotentReplay(ctx, site.ID, idem); err != nil {
		return model.Deployment{}, model.Site{}, err
	} else if replay != nil {
		return *replay, site, nil
	}
	if dep.State == model.DeploymentStateActive && site.ActiveDeploymentID == dep.ID {
		return dep, site, nil
	}
	if dep.State != model.DeploymentStateReady {
		return model.Deployment{}, model.Site{}, fmt.Errorf("%w: deployment is %s, expected ready", ErrInvalidState, dep.State)
	}
	if err := s.verifyRelease(dep); err != nil {
		_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "integrity_failed", "release integrity check failed before publish", "", s.now().UTC())
		return model.Deployment{}, model.Site{}, ErrIntegrity
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	// The bundle's collections declaration is applied here, atomically with the
	// activation, never during validation (ADR-0021 §4).
	desiredSchema, desiredForms, schemaErr := s.bundleDeclarations(dep)
	if schemaErr != nil {
		_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "schema_conflict",
			"bundle backend declarations could not be read", "", s.now().UTC())
		return model.Deployment{}, model.Site{}, schemaErr
	}
	// Dynamic releases are re-checked against the CURRENT schema and public ACL
	// before activation (FR-270, FR-272). An incompatible release is rejected
	// and the active release is untouched.
	if routesJSON := s.releaseRoutes(dep); len(routesJSON) > 0 {
		if err := s.checkDynamicRoutes(ctx, siteID, routesJSON, desiredSchema); err != nil {
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "dynamic_incompatible",
				"dynamic routes are incompatible with the current schema or access policy", "", s.now().UTC())
			return model.Deployment{}, model.Site{}, err
		}
	}
	if len(desiredSchema) > 0 && s.integrator != nil {
		if err := s.integrator.ApplyBundleSchema(ctx, siteID, dep.ID, desiredSchema); err != nil {
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "schema_conflict",
				"bundle collections schema conflicts with the site schema", "", s.now().UTC())
			return model.Deployment{}, model.Site{}, err
		}
	}
	previousForms := []byte(nil)
	formsApplied := false
	if len(desiredForms) > 0 && s.integrator != nil {
		previous, err := s.integrator.ApplyBundleForms(ctx, siteID, dep.ID, desiredForms)
		if err != nil {
			if len(desiredSchema) > 0 {
				_ = s.integrator.AbandonSchemaTransition(ctx, siteID, dep.ID)
			}
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "forms_conflict",
				"bundle forms declaration is invalid for the effective schema", "", s.now().UTC())
			return model.Deployment{}, model.Site{}, err
		}
		previousForms = previous
		formsApplied = true
	}
	event := s.deploymentEvent(actor, dep, audit.ActionDeploymentPublish, model.AuditResultSuccess, requestID)
	if err := s.store.ActivateDeployment(ctx, siteID, dep.ID, expectedActive, "", event, s.now().UTC()); err != nil {
		if s.integrator != nil {
			_ = s.integrator.AbandonSchemaTransition(ctx, siteID, dep.ID)
			if formsApplied {
				_ = s.integrator.RestoreForms(ctx, siteID, "", previousForms)
			}
		}
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	if s.integrator != nil {
		if err := s.integrator.CompleteSchemaTransition(ctx, siteID, dep.ID); err != nil {
			s.logger.Error("schema_transition_incomplete", "site_id", siteID, "deployment_id", dep.ID, "error", err.Error())
		}
	}
	if s.cfg.SEO != nil {
		if release, releaseErr := s.releaseFor(dep); releaseErr == nil {
			if seoErr := s.cfg.SEO(ctx, siteID, *release); seoErr != nil {
				s.logger.Warn("seo_processing_failed", "site_id", siteID, "deployment_id", dep.ID, "error", seoErr.Error())
			}
		}
	}
	if idem != nil {
		s.rememberIdempotency(ctx, actor, dep.ID, idem, 200)
	}
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.ObserveDeployment(model.DeploymentStateActive)
	}
	activated, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		return s.reload(ctx, dep.ID), model.Site{}, s.mapStoreError(err)
	}
	return s.reload(ctx, dep.ID), activated, nil
}

// bundleDesiredSchema re-reads the immutable bundle of a deployment and returns
// its collections declaration, if the bundle carries one.
func (s *Service) bundleDeclarations(dep model.Deployment) ([]byte, []byte, error) {
	if dep.BundlePath == "" {
		return nil, nil, nil
	}
	bundlePath := filepath.Join(s.siteDir(dep.SiteID), filepath.FromSlash(dep.BundlePath))
	report, _, err := bundle.ValidateArchive(bundlePath, s.cfg.Limits)
	if err != nil {
		return nil, nil, err
	}
	return report.DesiredSchema, report.DesiredForms, nil
}

// RegenerateSEO re-runs SEO processing for the active release (for example
// after the primary domain changed). Failures are logged, not fatal.
func (s *Service) RegenerateSEO(ctx context.Context, siteID string) error {
	if s.cfg.SEO == nil {
		return nil
	}
	site, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		return err
	}
	release, err := s.ResolveActive(ctx, site.Slug)
	if err != nil {
		return err
	}
	if err := s.cfg.SEO(ctx, siteID, *release); err != nil {
		s.logger.Warn("seo_processing_failed", "site_id", siteID, "error", err.Error())
		return err
	}
	return nil
}

// Rollback activates a previous, fully materialized and intact release. Data is
// never touched (none exists in stage 002) (FR-028).
func (s *Service) Rollback(ctx context.Context, actor security.Principal, siteID, deploymentID, expectedActive, requestID string, idem *Idempotency) (model.Deployment, model.Site, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return model.Deployment{}, model.Site{}, err
	}
	site, err := s.authorizedSite(ctx, actor, siteID)
	if err != nil {
		return model.Deployment{}, model.Site{}, err
	}
	dep, err := s.store.GetDeployment(ctx, siteID, deploymentID)
	if err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	if replay, err := s.idempotentReplay(ctx, site.ID, idem); err != nil {
		return model.Deployment{}, model.Site{}, err
	} else if replay != nil {
		return *replay, site, nil
	}
	if dep.State == model.DeploymentStateActive && site.ActiveDeploymentID == dep.ID {
		return dep, site, nil
	}
	switch dep.State {
	case model.DeploymentStateReady, model.DeploymentStateSuperseded:
	default:
		return model.Deployment{}, model.Site{}, fmt.Errorf("%w: deployment is %s", ErrInvalidState, dep.State)
	}
	if err := s.verifyRelease(dep); err != nil {
		return model.Deployment{}, model.Site{}, ErrIntegrity
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	current := site.ActiveDeploymentID
	_, rollbackForms, formsErr := s.bundleDeclarations(dep)
	if formsErr != nil {
		return model.Deployment{}, model.Site{}, formsErr
	}
	// A rollback must re-validate its dynamic routes against the CURRENT schema
	// and ACL; an incompatible rollback is rejected as a conflict and never
	// restores access rights automatically (FR-273).
	if routesJSON := s.releaseRoutes(dep); len(routesJSON) > 0 {
		if err := s.checkDynamicRoutes(ctx, siteID, routesJSON, nil); err != nil {
			return model.Deployment{}, model.Site{}, fmt.Errorf("%w: %v", ErrDynamicIncompatible, err)
		}
	}
	if s.integrator != nil && len(rollbackForms) > 0 {
		if _, err := s.integrator.ApplyBundleForms(ctx, siteID, dep.ID, rollbackForms); err != nil {
			return model.Deployment{}, model.Site{}, err
		}
	}
	event := s.deploymentEvent(actor, dep, audit.ActionDeploymentRollback, model.AuditResultSuccess, requestID)
	if err := s.store.ActivateDeployment(ctx, siteID, dep.ID, expectedActive, current, event, s.now().UTC()); err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	// A release without a forms declaration removes public form endpoints.
	if s.integrator != nil && len(rollbackForms) == 0 {
		_ = s.integrator.RestoreForms(ctx, siteID, "", nil)
	}
	if s.cfg.SEO != nil {
		if release, releaseErr := s.releaseFor(dep); releaseErr == nil {
			if seoErr := s.cfg.SEO(ctx, siteID, *release); seoErr != nil {
				s.logger.Warn("seo_processing_failed", "site_id", siteID, "deployment_id", dep.ID, "error", seoErr.Error())
			}
		}
	}
	if idem != nil {
		s.rememberIdempotency(ctx, actor, dep.ID, idem, 200)
	}
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.ObserveDeployment(model.DeploymentStateSuperseded)
	}
	activated, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		return s.reload(ctx, dep.ID), model.Site{}, s.mapStoreError(err)
	}
	return s.reload(ctx, dep.ID), activated, nil
}

// IssuePreview returns a signed, expiring preview capability for a materialized
// deployment (FR-029, ADR-0014).
func (s *Service) IssuePreview(ctx context.Context, actor security.Principal, siteID, deploymentID, requestID string) (PreviewLink, model.Deployment, error) {
	if err := actor.Require(security.ScopeSitesRead); err != nil {
		return PreviewLink{}, model.Deployment{}, err
	}
	dep, err := s.authorizedDeployment(ctx, actor, siteID, deploymentID)
	if err != nil {
		return PreviewLink{}, model.Deployment{}, err
	}
	switch dep.State {
	case model.DeploymentStateReady, model.DeploymentStateActive, model.DeploymentStateSuperseded:
	default:
		return PreviewLink{}, model.Deployment{}, fmt.Errorf("%w: deployment is %s", ErrInvalidState, dep.State)
	}
	if err := s.verifyRelease(dep); err != nil {
		return PreviewLink{}, model.Deployment{}, ErrIntegrity
	}
	token, expires, err := s.signer.Issue(dep.SiteID, dep.ID, s.cfg.PreviewTTL)
	if err != nil {
		return PreviewLink{}, model.Deployment{}, err
	}
	_ = s.store.InsertAudit(ctx, s.deploymentEvent(actor, dep, audit.ActionDeploymentPreview, model.AuditResultSuccess, requestID))
	return PreviewLink{Token: token, ExpiresAt: expires}, dep, nil
}

// ResolveActive returns the release currently active for a site slug.
func (s *Service) ResolveActive(ctx context.Context, slug string) (*Release, error) {
	site, err := s.store.SiteBySlug(ctx, slug)
	if err != nil {
		return nil, ErrNotFound
	}
	if site.ActiveDeploymentID == "" {
		return nil, ErrNotPublished
	}
	dep, err := s.store.GetDeploymentByID(ctx, site.ActiveDeploymentID)
	if err != nil {
		s.logger.Error("active_release_missing", "site_id", site.ID, "deployment_id", site.ActiveDeploymentID)
		return nil, ErrNotPublished
	}
	if dep.SiteID != site.ID {
		return nil, ErrIntegrity
	}
	return s.releaseFor(dep)
}

// SiteIDBySlug resolves a site origin to its identifier. Public data and media
// endpoints do not accept a site_id parameter: the host is the only source
// (ADR-0019 §9).
func (s *Service) SiteIDBySlug(ctx context.Context, slug string) (string, error) {
	site, err := s.store.SiteBySlug(ctx, slug)
	if err != nil {
		return "", ErrNotFound
	}
	return site.ID, nil
}

// ResolvePreview verifies a preview capability for the given site host.
func (s *Service) ResolvePreview(ctx context.Context, token, slug string) (*Release, error) {
	verified, err := s.signer.Verify(token)
	if err != nil {
		return nil, ErrPreviewInvalid
	}
	site, err := s.store.GetSite(ctx, verified.SiteID)
	if err != nil || site.Slug != slug {
		return nil, ErrPreviewInvalid
	}
	if active, err := s.store.SiteAccountActive(ctx, verified.SiteID); err != nil || !active {
		return nil, ErrPreviewInvalid
	}
	dep, err := s.store.GetDeployment(ctx, verified.SiteID, verified.DeploymentID)
	if err != nil {
		return nil, ErrPreviewInvalid
	}
	switch dep.State {
	case model.DeploymentStateReady, model.DeploymentStateActive, model.DeploymentStateSuperseded:
	default:
		return nil, ErrPreviewInvalid
	}
	return s.releaseFor(dep)
}

// releaseFor loads (and caches) the immutable release snapshot.
func (s *Service) releaseFor(dep model.Deployment) (*Release, error) {
	s.releasesMu.Lock()
	if cached, ok := s.releases[dep.ID]; ok {
		s.releasesMu.Unlock()
		return cached, nil
	}
	s.releasesMu.Unlock()

	if dep.PublicPath == "" {
		return nil, ErrIntegrity
	}
	publicDir := filepath.Join(s.siteDir(dep.SiteID), filepath.FromSlash(dep.PublicPath))
	releaseDir := filepath.Dir(publicDir)
	index, checksum, err := bundle.ReadFileIndex(releaseDir)
	if err != nil {
		return nil, ErrIntegrity
	}
	if dep.FilesChecksum != "" && checksum != dep.FilesChecksum {
		return nil, ErrIntegrity
	}
	var manifest bundle.Manifest
	if dep.ManifestJSON != "" {
		if err := json.Unmarshal([]byte(dep.ManifestJSON), &manifest); err != nil {
			manifest = bundle.Manifest{}
		}
	}
	release := &Release{
		SiteID:       dep.SiteID,
		DeploymentID: dep.ID,
		PublicDir:    publicDir,
		OverlayDir:   filepath.Join(s.siteDir(dep.SiteID), "deployments", dep.ID, "seo"),
		Manifest:     manifest,
		Index:        index,
	}

	// Dynamic releases materialize their private templates and routes alongside
	// the public files (FR-246). Absence of backend.routes means a static
	// release: no templates register is built.
	if manifest.Backend != nil && strings.TrimSpace(manifest.Backend.Routes) != "" {
		templatesDir := filepath.Join(releaseDir, "templates")
		if info, statErr := os.Stat(templatesDir); statErr == nil && info.IsDir() {
			release.TemplatesDir = templatesDir
		}
		release.RoutesJSON = readReleaseRoutesFile(releaseDir)
	}
	s.releasesMu.Lock()
	if len(s.releases) > 128 {
		s.releases = make(map[string]*Release)
	}
	s.releases[dep.ID] = release
	s.releasesMu.Unlock()
	return release, nil
}

func (s *Service) verifyRelease(dep model.Deployment) error {
	if dep.PublicPath == "" {
		return ErrIntegrity
	}
	publicDir := filepath.Join(s.siteDir(dep.SiteID), filepath.FromSlash(dep.PublicPath))
	releaseDir := filepath.Dir(publicDir)
	index, checksum, err := bundle.ReadFileIndex(releaseDir)
	if err != nil {
		return err
	}
	if dep.FilesChecksum != "" && checksum != dep.FilesChecksum {
		return ErrIntegrity
	}
	// A dynamic release may satisfy the home-page requirement with a "/" route.
	routesRoot := false
	if routes := readReleaseRoutesFile(releaseDir); len(routes) > 0 {
		var doc struct {
			Routes []struct {
				Path string `json:"path"`
			} `json:"routes"`
		}
		if err := json.Unmarshal(routes, &doc); err == nil {
			for _, r := range doc.Routes {
				if r.Path == "/" {
					routesRoot = true
				}
			}
		}
	}
	if err := bundle.VerifyDynamicRelease(publicDir, index, routesRoot); err != nil {
		return err
	}
	return nil
}

// releaseRoutesFilename is the materialized routes declaration inside a release
// directory (sibling of public/ and files.json), matching the templates dir.
const releaseRoutesFilename = "routes.json"

// readReleaseRoutesFile returns the raw routes declaration materialized during
// validation, or nil when this release is static.
func readReleaseRoutesFile(releaseDir string) []byte {
	body, err := os.ReadFile(filepath.Join(releaseDir, releaseRoutesFilename))
	if err != nil {
		return nil
	}
	return body
}

func (s *Service) idempotentReplay(ctx context.Context, siteID string, idem *Idempotency) (*model.Deployment, error) {
	if idem == nil {
		return nil, nil
	}
	record, err := s.store.FindIdempotency(ctx, idem.PrincipalID, idem.Operation, idem.Key)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if record.RequestHash != idem.RequestHash {
		return nil, fmt.Errorf("%w: idempotency key reused", ErrInvalidRequest)
	}
	dep, err := s.store.GetDeploymentByID(ctx, record.ResourceID)
	if err != nil {
		return nil, s.mapStoreError(err)
	}
	if dep.SiteID != siteID {
		return nil, ErrNotFound
	}
	return &dep, nil
}

func (s *Service) rememberIdempotency(ctx context.Context, actor security.Principal, deploymentID string, idem *Idempotency, status int) {
	if idem == nil {
		return
	}
	_ = s.store.InsertIdempotency(ctx, model.IdempotencyRecord{
		PrincipalID: actor.ID,
		Operation:   idem.Operation,
		Key:         idem.Key,
		RequestHash: idem.RequestHash,
		StatusCode:  status,
		ResourceID:  deploymentID,
		CreatedAt:   s.now().UTC(),
	})
}

// Materialized states can be previewed.
func materialized(state string) bool {
	switch state {
	case model.DeploymentStateReady, model.DeploymentStateActive, model.DeploymentStateSuperseded:
		return true
	}
	return false
}

// releaseDirExists is used by recovery to distinguish "files missing" from
// "deployment row missing".
func releaseDirExists(publicDir string) bool {
	info, err := os.Stat(publicDir)
	return err == nil && info.IsDir()
}

// PreviewPathPrefix is the URL path prefix used by the HTTP adapter.
const PreviewPathPrefix = "/_platform/preview/"

// releaseRoutes returns the materialized dynamic routes declaration of a
// deployment, or nil for a static release. It reads the immutable release
// directory (never a staging copy).
func (s *Service) releaseRoutes(dep model.Deployment) []byte {
	releaseDir := filepath.Join(s.siteDir(dep.SiteID), "deployments", dep.ID)
	return readReleaseRoutesFile(releaseDir)
}
