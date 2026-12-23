package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcp-hosting/internal/platform/audit"
	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
	"mcp-hosting/internal/storage/sqlite"
)

// Release is a materialized immutable release ready for serving.
type Release struct {
	SiteID        string
	DeploymentID  string
	ContentDigest string
	PublicDir     string
	OverlayDir    string
	Manifest      bundle.Manifest
	Index         model.DeploymentFileIndex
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
	if s.integrator != nil {
		unlock, err := s.integrator.LockDeliveryChange(ctx, siteID)
		if err != nil {
			return model.Deployment{}, model.Site{}, err
		}
		defer unlock()
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	site, err = s.store.GetSite(ctx, siteID)
	if err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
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

	if site.ActiveDeploymentID != expectedActive {
		return model.Deployment{}, model.Site{}, ErrStaleActive
	}

	if s.integrator != nil {
		unlock, err := s.integrator.LockSchemaChange(ctx, siteID)
		if err != nil {
			return model.Deployment{}, model.Site{}, err
		}
		defer unlock()
	}
	// The bundle's collections declaration is applied here, atomically with the
	// activation, never during validation (ADR-0021 §4).
	desiredSchema, desiredForms, desiredCommerce, desiredIntegrations, schemaErr := s.bundleDeclarations(dep)
	if schemaErr != nil {
		if errors.Is(schemaErr, ErrDynamicUnavailable) {
			return model.Deployment{}, model.Site{}, schemaErr
		}
		_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "schema_conflict",
			"bundle backend declarations could not be read", "", s.now().UTC())
		return model.Deployment{}, model.Site{}, schemaErr
	}
	// Dynamic releases are re-checked against the CURRENT schema and public ACL
	// before activation (FR-270, FR-272). An incompatible release is rejected
	// and the active release is untouched.
	routesJSON, routesErr := s.releaseRoutes(dep)
	if routesErr != nil {
		_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "integrity_failed",
			"release routes declaration could not be read", "", s.now().UTC())
		return model.Deployment{}, model.Site{}, routesErr
	}
	if len(routesJSON) > 0 {
		if err := s.checkDynamicRoutes(ctx, siteID, routesJSON, desiredSchema); err != nil {
			if errors.Is(err, ErrDynamicUnavailable) {
				// The capability is not available in this build. The release is
				// not damaged: refuse to activate it and leave it ready, so it can
				// be published once the capability returns.
				return model.Deployment{}, model.Site{}, err
			}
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
	if len(desiredForms) > 0 && s.integrator != nil {
		if err := s.integrator.StoreReleaseForms(ctx, siteID, dep.ID, desiredForms); err != nil {
			if len(desiredSchema) > 0 {
				s.abandonSchemaTransition(siteID, dep.ID)
			}
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "forms_conflict",
				"bundle forms declaration is invalid for the effective schema", "", s.now().UTC())
			return model.Deployment{}, model.Site{}, err
		}
	}
	if len(desiredCommerce) > 0 && s.integrator != nil {
		if err := s.integrator.StoreReleaseCommerce(ctx, siteID, dep.ID, desiredCommerce); err != nil {
			if len(desiredSchema) > 0 {
				s.abandonSchemaTransition(siteID, dep.ID)
			}
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "commerce_conflict",
				"bundle commerce declaration is invalid for the effective schema", "", s.now().UTC())
			return model.Deployment{}, model.Site{}, err
		}
	}
	if len(desiredIntegrations) > 0 && s.integrator != nil {
		if err := s.integrator.StoreReleaseIntegrations(ctx, siteID, dep.ID, desiredIntegrations); err != nil {
			if len(desiredSchema) > 0 {
				s.abandonSchemaTransition(siteID, dep.ID)
			}
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStateReady, "integrations_conflict",
				"bundle integrations declaration is invalid", "", s.now().UTC())
			return model.Deployment{}, model.Site{}, err
		}
	}
	event := s.deploymentEvent(actor, dep, audit.ActionDeploymentPublish, model.AuditResultSuccess, requestID)
	if err := s.store.ActivateDeployment(ctx, siteID, dep.ID, expectedActive, "", event, s.now().UTC()); err != nil {
		if s.integrator != nil && len(desiredSchema) != 0 {
			checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), schemaCleanupTimeout)
			committed, checkErr := s.ReleaseCommitted(checkCtx, siteID, dep.ID)
			cancel()
			if checkErr == nil && !committed {
				s.abandonSchemaTransition(siteID, dep.ID)
			}
		}
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	if s.integrator != nil {
		journalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), schemaCleanupTimeout)
		defer cancel()
		if err := s.integrator.CompleteSchemaTransition(journalCtx, siteID, dep.ID); err != nil {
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
func (s *Service) bundleDeclarations(dep model.Deployment) ([]byte, []byte, []byte, []byte, error) {
	if dep.BundlePath == "" {
		return nil, nil, nil, nil, nil
	}
	bundlePath := filepath.Join(s.siteDir(dep.SiteID), filepath.FromSlash(dep.BundlePath))
	report, _, err := bundle.ValidateArchive(bundlePath, s.cfg.Limits)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if !report.Valid {
		for _, issue := range report.Errors {
			if issue.Code == "capability_unavailable" {
				return nil, nil, nil, nil, ErrDynamicUnavailable
			}
		}
		return nil, nil, nil, nil, ErrDynamicIncompatible
	}
	return report.DesiredSchema, report.DesiredForms, report.DesiredCommerce, report.DesiredIntegrations, nil
}

// RegenerateSEO re-runs SEO processing for the active release (for example
// after the primary domain changed). Failures are logged, not fatal.
func (s *Service) RegenerateSEO(ctx context.Context, siteID string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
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
	if s.integrator != nil {
		unlock, err := s.integrator.LockDeliveryChange(ctx, siteID)
		if err != nil {
			return model.Deployment{}, model.Site{}, err
		}
		defer unlock()
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	site, err = s.store.GetSite(ctx, siteID)
	if err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	dep, err := s.store.GetDeployment(ctx, siteID, deploymentID)
	if err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	if site.ActiveDeploymentID != "" && strings.TrimSpace(expectedActive) == "" {
		return model.Deployment{}, model.Site{}, ErrMissingExpectedActive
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

	if site.ActiveDeploymentID != expectedActive {
		return model.Deployment{}, model.Site{}, ErrStaleActive
	}

	if s.integrator != nil {
		unlock, err := s.integrator.LockSchemaChange(ctx, siteID)
		if err != nil {
			return model.Deployment{}, model.Site{}, err
		}
		defer unlock()
	}
	current := site.ActiveDeploymentID
	_, rollbackForms, rollbackCommerce, rollbackIntegrations, formsErr := s.bundleDeclarations(dep)
	if formsErr != nil {
		return model.Deployment{}, model.Site{}, formsErr
	}
	// A rollback must re-validate its dynamic routes against the CURRENT schema
	// and ACL; an incompatible rollback is rejected as a conflict and never
	// restores access rights automatically (FR-273).
	rollbackRoutes, routesErr := s.releaseRoutes(dep)
	if routesErr != nil {
		return model.Deployment{}, model.Site{}, routesErr
	}
	if len(rollbackRoutes) > 0 {
		if err := s.checkDynamicRoutes(ctx, siteID, rollbackRoutes, nil); err != nil {
			return model.Deployment{}, model.Site{}, fmt.Errorf("%w: %v", ErrDynamicIncompatible, err)
		}
	}
	// The rollback target's forms are already stored per release, so switching
	// the active pointer is enough: nothing is written before the switch, which
	// is why a rejected rollback can no longer change public forms (review P1).
	if s.integrator != nil && len(rollbackForms) > 0 {
		if err := s.integrator.StoreReleaseForms(ctx, siteID, dep.ID, rollbackForms); err != nil {
			return model.Deployment{}, model.Site{}, err
		}
	}
	if s.integrator != nil && len(rollbackCommerce) > 0 {
		if err := s.integrator.StoreReleaseCommerce(ctx, siteID, dep.ID, rollbackCommerce); err != nil {
			return model.Deployment{}, model.Site{}, err
		}
	}
	if s.integrator != nil && len(rollbackIntegrations) > 0 {
		if err := s.integrator.StoreReleaseIntegrations(ctx, siteID, dep.ID, rollbackIntegrations); err != nil {
			return model.Deployment{}, model.Site{}, err
		}
	}
	event := s.deploymentEvent(actor, dep, audit.ActionDeploymentRollback, model.AuditResultSuccess, requestID)
	if err := s.store.ActivateDeployment(ctx, siteID, dep.ID, expectedActive, current, event, s.now().UTC()); err != nil {
		return model.Deployment{}, model.Site{}, s.mapStoreError(err)
	}
	// A release without a forms declaration exposes no form endpoints: the active
	// release has no stored declaration, so nothing is served. No cleanup write is
	// needed, and none can be lost to a cancelled request.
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

// ReleaseCommitted is the durable decision for the corresponding site DB journal.
func (s *Service) ReleaseCommitted(ctx context.Context, siteID, deploymentID string) (bool, error) {
	dep, err := s.store.GetDeployment(ctx, siteID, deploymentID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return dep.PublishedAt != nil || dep.State == model.DeploymentStateActive, nil
}

// ActiveDynamicSites lists installations that need a static release before a
// downgrade to an older runtime. A damaged release fails the inspection.
func (s *Service) ActiveDynamicSites(ctx context.Context) ([]string, error) {
	sites, err := s.store.ListSites(ctx, "", true)
	if err != nil {
		return nil, err
	}
	var dynamic []string
	for _, site := range sites {
		if site.ActiveDeploymentID == "" {
			continue
		}
		dep, err := s.store.GetDeployment(ctx, site.ID, site.ActiveDeploymentID)
		if err != nil {
			return nil, err
		}
		body, err := s.releaseRoutes(dep)
		if err != nil {
			return nil, err
		}
		if len(body) != 0 {
			dynamic = append(dynamic, site.Slug)
		}
	}
	return dynamic, nil
}

// ActiveDeploymentID reads the committed pointer for an internal site ID.
func (s *Service) ActiveDeploymentID(ctx context.Context, siteID string) string {
	site, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		return ""
	}
	return site.ActiveDeploymentID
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
	// The recorded checksum also covers the integrity manifest. A release
	// written before the manifest existed is static and keeps the bare
	// files.json checksum it recorded (see verifyRelease).
	legacy := false
	if _, statErr := os.Stat(filepath.Join(releaseDir, integrityManifestFilename)); errors.Is(statErr, fs.ErrNotExist) {
		legacy = true
	}
	if err := s.checkReleaseChecksum(releaseDir, checksum, legacy, dep.FilesChecksum); err != nil {
		return nil, err
	}
	var manifest bundle.Manifest
	if dep.ManifestJSON != "" {
		if err := json.Unmarshal([]byte(dep.ManifestJSON), &manifest); err != nil {
			manifest = bundle.Manifest{}
		}
	}
	release := &Release{
		SiteID:        dep.SiteID,
		DeploymentID:  dep.ID,
		ContentDigest: dep.FilesChecksum,
		PublicDir:     publicDir,
		OverlayDir:    filepath.Join(s.siteDir(dep.SiteID), "deployments", dep.ID, "seo"),
		Manifest:      manifest,
		Index:         index,
	}

	// Dynamic releases materialize their private templates and routes alongside
	// the public files (FR-246). Absence of backend.routes means a static
	// release: no templates register is built.
	if manifest.Backend != nil && strings.TrimSpace(manifest.Backend.Routes) != "" {
		integrity, err := readIntegrityManifest(releaseDir)
		if err != nil {
			return nil, err
		}
		if !integrity.Dynamic {
			return nil, fmt.Errorf("%w: integrity manifest disagrees with the release manifest", ErrIntegrity)
		}
		// One shared check with publish/rollback: the manifest's recorded hashes
		// must match the files the runtime is about to read.
		if _, err := verifyPrivateRelease(releaseDir, integrity); err != nil {
			return nil, err
		}
		templatesDir := filepath.Join(releaseDir, "templates")
		if info, statErr := os.Stat(templatesDir); statErr == nil && info.IsDir() {
			release.TemplatesDir = templatesDir
		}
		routes, routesErr := readReleaseRoutes(releaseDir)
		if routesErr != nil {
			return nil, routesErr
		}
		release.RoutesJSON = routes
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
	// The integrity manifest is the authority for the private part of a release:
	// it says whether routes.json must be present and what its hash is, so a
	// missing declaration can no longer be read as "static release".
	//
	// Releases materialized before the manifest existed are, by construction,
	// static: dynamic pages did not exist then. They are verified by the
	// checksum they recorded, exactly as they always were — requiring the new
	// file would have taken every pre-upgrade site offline.
	if _, statErr := os.Stat(filepath.Join(releaseDir, integrityManifestFilename)); errors.Is(statErr, fs.ErrNotExist) {
		if dep.FilesChecksum != "" && checksum != dep.FilesChecksum {
			return ErrIntegrity
		}
		return verifyLegacyStaticRelease(publicDir, index)
	}
	integrity, err := readIntegrityManifest(releaseDir)
	if err != nil {
		return err
	}
	if err := s.checkReleaseChecksum(releaseDir, checksum, false, dep.FilesChecksum); err != nil {
		return err
	}
	routesRoot := false
	routes, err := readReleaseRoutes(releaseDir)
	if err != nil {
		return err
	}
	// One shared check for the files the runtime will read.
	if _, err := verifyPrivateRelease(releaseDir, integrity); err != nil {
		return err
	}
	if integrity.Dynamic && len(routes) == 0 {
		return fmt.Errorf("%w: routes declaration is missing", ErrIntegrity)
	}
	_ = routes
	if len(routes) > 0 {
		if !json.Valid(routes) {
			// A declaration we cannot parse would silently change the home-page
			// rule and drop the dynamic pages: treat it as corruption (F5).
			return fmt.Errorf("%w: routes declaration is malformed", ErrIntegrity)
		}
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

// verifyPrivateRelease verifies the private part of a release against its
// integrity manifest: the routes declaration and the template index must match
// the recorded hashes, and every template must match the index. Publishing and
// loading use this same check, so the files the runtime reads are exactly the
// files that were verified (review P1).
//
// It returns the template hashes so the caller does not have to read and
// re-hash the index.
func verifyPrivateRelease(releaseDir string, integrity releaseIntegrity) (map[string]string, error) {
	if integrity.Dynamic {
		routesPath := filepath.Join(releaseDir, releaseRoutesFilename)
		hash, size, err := hashFile(routesPath)
		if err != nil {
			return nil, fmt.Errorf("%w: routes declaration is missing", ErrIntegrity)
		}
		if hash != integrity.RoutesHash || size != integrity.RoutesSize {
			return nil, fmt.Errorf("%w: routes declaration does not match the integrity manifest", ErrIntegrity)
		}
	} else if _, err := os.Stat(filepath.Join(releaseDir, releaseRoutesFilename)); err == nil {
		return nil, fmt.Errorf("%w: a static release carries a routes declaration", ErrIntegrity)
	}

	if integrity.TemplateCount == 0 {
		return map[string]string{}, nil
	}
	indexHash, _, err := hashFile(filepath.Join(releaseDir, templateIndexFilename))
	if err != nil {
		return nil, fmt.Errorf("%w: template index is missing", ErrIntegrity)
	}
	if indexHash != integrity.TemplatesHash {
		return nil, fmt.Errorf("%w: template index does not match the integrity manifest", ErrIntegrity)
	}
	recorded, err := readTemplateIndex(releaseDir, integrity.TemplateCount)
	if err != nil {
		return nil, err
	}
	if err := verifyTemplateIndex(filepath.Join(releaseDir, "templates"), recorded); err != nil {
		return nil, err
	}
	return recorded, nil
}

// verifyLegacyStaticRelease checks a release written before the integrity
// manifest existed. Such a release is static: it carries a public tree with a
// home page and nothing private. The recorded FilesChecksum (bare files.json
// hash) was verified by the caller.
func verifyLegacyStaticRelease(publicDir string, index model.DeploymentFileIndex) error {
	return bundle.VerifyRelease(publicDir, index)
}

// releaseRoutesFilename is the materialized routes declaration inside a release
// directory (sibling of public/ and files.json), matching the templates dir.
const releaseRoutesFilename = "routes.json"

// readReleaseRoutes returns the raw routes declaration materialized during
// validation. A release without the file is static and yields (nil, nil); any
// other read failure is an integrity error. Treating every error as "static"
// let a mixed release with a damaged declaration pass verification and lose
// its dynamic pages (F5).
func readReleaseRoutes(releaseDir string) ([]byte, error) {
	body, err := os.ReadFile(filepath.Join(releaseDir, releaseRoutesFilename))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: routes declaration is unreadable", ErrIntegrity)
	}
	return body, nil
}

// readReleaseRoutesFile is the load-time variant used by releaseFor: a release
// whose declaration cannot be read is reported to the caller instead of being
// silently downgraded to a static one.
func readReleaseRoutesFile(releaseDir string) ([]byte, error) {
	return readReleaseRoutes(releaseDir)
}

// templateIndexFilename records the sha256 of every materialized template.
const templateIndexFilename = "templates.json"

// integrityManifestFilename records the private, non-public part of a release:
// the routes declaration and the template index. It is the authority for what a
// dynamic release must contain, so a missing routes.json cannot be mistaken for
// a static release and a missing index cannot skip verification (F5/R5).
const integrityManifestFilename = "integrity.json"

// releaseIntegrity is the recorded integrity manifest of one release.
type releaseIntegrity struct {
	Version int `json:"version"`
	// Dynamic reports whether the release declared dynamic routes.
	Dynamic bool `json:"dynamic"`
	// RoutesHash is the sha256 of routes.json, empty for a static release.
	RoutesHash string `json:"routes_sha256,omitempty"`
	// RoutesSize is the recorded size of routes.json.
	RoutesSize int64 `json:"routes_size,omitempty"`
	// TemplatesHash is the sha256 of templates.json, empty when the release
	// carries no templates.
	TemplatesHash string `json:"templates_sha256,omitempty"`
	// TemplateCount is the number of templates the release must contain.
	TemplateCount int `json:"template_count,omitempty"`
}

// writeIntegrityManifest records the integrity manifest and returns its hash.
func writeIntegrityManifest(releaseDir string, integrity releaseIntegrity) (string, error) {
	integrity.Version = 1
	payload, err := json.Marshal(integrity)
	if err != nil {
		return "", fmt.Errorf("deploy: encode integrity manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(releaseDir, integrityManifestFilename), payload, 0o640); err != nil {
		return "", fmt.Errorf("deploy: write integrity manifest: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// readIntegrityManifest loads the recorded integrity manifest. A release
// without one is not a release this build produced.
func readIntegrityManifest(releaseDir string) (releaseIntegrity, error) {
	payload, err := os.ReadFile(filepath.Join(releaseDir, integrityManifestFilename))
	if err != nil {
		return releaseIntegrity{}, fmt.Errorf("%w: integrity manifest is missing", ErrIntegrity)
	}
	var integrity releaseIntegrity
	if err := json.Unmarshal(payload, &integrity); err != nil || integrity.Version != 1 {
		return releaseIntegrity{}, fmt.Errorf("%w: integrity manifest is malformed", ErrIntegrity)
	}
	return integrity, nil
}

// hashFile returns the sha256 and size of a release file.
func hashFile(path string) (string, int64, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", 0, err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), int64(len(body)), nil
}

// templateHashes computes the sha256 of every template file under templatesDir,
// keyed by its canonical path relative to templates/ (pages/*.html,
// partials/*.html).
func templateHashes(templatesDir string) (map[string]string, error) {
	hashes := map[string]string{}
	if templatesDir == "" {
		return hashes, nil
	}
	info, err := os.Stat(templatesDir)
	if err != nil || !info.IsDir() {
		return hashes, nil
	}
	err = filepath.WalkDir(templatesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(templatesDir, path)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		hashes[filepath.ToSlash(relative)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: templates could not be hashed", ErrIntegrity)
	}
	return hashes, nil
}

// writeTemplateIndex persists the template hashes next to the release index.
func writeTemplateIndex(releaseDir string, hashes map[string]string) error {
	body, err := json.Marshal(map[string]any{"templates": hashes})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(releaseDir, templateIndexFilename), body, 0o640)
}

// readTemplateIndex loads the recorded template hashes. A missing file with a
// non-empty manifest count is an integrity failure: the index is part of the
// release, not optional.
func readTemplateIndex(releaseDir string, expectedCount int) (map[string]string, error) {
	body, err := os.ReadFile(filepath.Join(releaseDir, templateIndexFilename))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && expectedCount == 0 {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("%w: template index is missing", ErrIntegrity)
	}
	var doc struct {
		Templates map[string]string `json:"templates"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("%w: template index is malformed", ErrIntegrity)
	}
	if doc.Templates == nil {
		doc.Templates = map[string]string{}
	}
	if len(doc.Templates) != expectedCount {
		return nil, fmt.Errorf("%w: template index does not match the integrity manifest", ErrIntegrity)
	}
	return doc.Templates, nil
}

// verifyTemplateIndex checks that every recorded template is present with its
// recorded hash. Templates that carry dynamic pages are as immutable as public
// files: losing or swapping one must fail the release.
func verifyTemplateIndex(templatesDir string, recorded map[string]string) error {
	if len(recorded) == 0 {
		return nil
	}
	actual, err := templateHashes(templatesDir)
	if err != nil {
		return err
	}
	if len(actual) != len(recorded) {
		return fmt.Errorf("%w: template set does not match the release record", ErrIntegrity)
	}
	for name, want := range recorded {
		got, ok := actual[name]
		if !ok {
			return fmt.Errorf("%w: template %q is missing", ErrIntegrity, name)
		}
		if got != want {
			return fmt.Errorf("%w: template %q was modified", ErrIntegrity, name)
		}
	}
	return nil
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
func (s *Service) releaseRoutes(dep model.Deployment) ([]byte, error) {
	releaseDir := filepath.Join(s.siteDir(dep.SiteID), "deployments", dep.ID)
	return readReleaseRoutes(releaseDir)
}

// checkReleaseChecksum verifies a release's recorded checksum.
//
// A static release records the bare files.json hash, exactly the format v0.1.8
// used, so an older binary can still verify and serve the data directory. A
// dynamic release folds the integrity manifest hash in, because it carries a
// private part that must be covered.
func (s *Service) checkReleaseChecksum(releaseDir, fileIndexChecksum string, legacy bool, recorded string) error {
	if recorded == "" {
		return nil
	}
	if legacy {
		if fileIndexChecksum != recorded {
			return ErrIntegrity
		}
		return nil
	}
	integrity, err := readIntegrityManifest(releaseDir)
	if err != nil {
		// A release without a manifest is static: compare the bare hash.
		if fileIndexChecksum == recorded {
			return nil
		}
		return ErrIntegrity
	}
	if integrity.Dynamic || integrity.TemplateCount > 0 {
		manifestHash, _, hashErr := hashFile(filepath.Join(releaseDir, integrityManifestFilename))
		if hashErr != nil {
			return fmt.Errorf("%w: integrity manifest is unreadable", ErrIntegrity)
		}
		if sha256OfChecksum(fileIndexChecksum, manifestHash) != recorded {
			return ErrIntegrity
		}
		return nil
	}
	if fileIndexChecksum != recorded {
		return ErrIntegrity
	}
	return nil
}

// sha256OfChecksum combines the file index checksum with the integrity manifest
// hash, so the deployment's FilesChecksum covers both.
func sha256OfChecksum(fileIndexHash, integrityHash string) string {
	sum := sha256.Sum256([]byte(fileIndexHash + ":" + integrityHash))
	return hex.EncodeToString(sum[:])
}

// ForgetCachedReleasesForTest drops the in-memory release cache so a test can
// exercise the cold-load path without restarting the process.
func (s *Service) ForgetCachedReleasesForTest() {
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()
	s.releases = make(map[string]*Release)
}

// schemaCleanupTimeout bounds journal cleanup. Cleanup runs on a context of its
// own: it must finish when the publish fails, and the request context is often
// already cancelled at that point. A journal left open blocks every schema
// change on the site until recovery (review P1).
const schemaCleanupTimeout = 30 * time.Second

// abandonSchemaTransition rolls back a publish's schema journal with a bounded
// context that does not inherit the request's cancellation.
func (s *Service) abandonSchemaTransition(siteID, deploymentID string) {
	if s.integrator == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), schemaCleanupTimeout)
	defer cancel()
	if err := s.integrator.AbandonSchemaTransition(ctx, siteID, deploymentID); err != nil {
		// Recovery picks the journal up on the next start; log it so the cause
		// is visible before then.
		s.logger.Error("schema_transition_abandon_failed", "site_id", siteID,
			"deployment_id", deploymentID, "error", err.Error())
	}
}
