package deploy

import (
	"context"
	"mcp-hosting/internal/platform/capabilities"
	"os"
	"path/filepath"

	"mcp-hosting/internal/platform/model"
)

// RecoveryReport summarizes startup repair work.
type RecoveryReport struct {
	Expired             int
	Failed              int
	Repaired            int
	SitesWithoutRelease int
}

// activatable reports whether a release may be selected as the site's active
// release. Integrity is not enough: a dynamic release whose capability is
// switched off would answer 503 for its pages, so recovery must prefer a
// release that can actually be served (review P1).
func (s *Service) activatable(dep model.Deployment) bool {
	routesJSON, err := s.releaseRoutes(dep)
	if err != nil {
		return false
	}
	if len(routesJSON) == 0 {
		return true
	}
	return !s.cfg.Limits.DisableDynamicPages && capabilities.DynamicPagesAvailable()
}

// CleanupReport summarizes garbage collection.
type CleanupReport struct {
	Deleted int
}

// Recover repairs interrupted deployments and verifies active releases on
// startup. It never leaves sites.active pointing at a missing or corrupt release
// (A002-05, ADR-0010).
func (s *Service) Recover(ctx context.Context) (RecoveryReport, error) {
	var report RecoveryReport
	now := s.now().UTC()
	s.opMu.Lock()
	defer s.opMu.Unlock()

	expiredIDs, err := s.store.ExpireStaleDeployments(ctx, now, s.cfg.UploadTTL)
	if err != nil {
		return report, err
	}
	for _, id := range expiredIDs {
		if dep, err := s.store.GetDeploymentByID(ctx, id); err == nil {
			s.removeDeploymentFiles(dep, true)
		}
		report.Expired++
	}

	unfinished, err := s.store.ListUnfinishedDeployments(ctx)
	if err != nil {
		return report, err
	}
	for _, dep := range unfinished {
		if dep.State == model.DeploymentStatePublishing {
			site, siteErr := s.store.GetSite(ctx, dep.SiteID)
			if siteErr == nil && site.ActiveDeploymentID == dep.ID {
				if err := s.store.ConfirmPublishing(ctx, dep.ID, now); err == nil {
					if s.integrator != nil {
						_ = s.integrator.CompleteSchemaTransition(ctx, dep.SiteID, dep.ID)
					}
					report.Repaired++
					continue
				}
			}
			if s.integrator != nil {
				_ = s.integrator.AbandonSchemaTransition(ctx, dep.SiteID, dep.ID)
			}
			_ = s.store.MarkFailed(ctx, dep.ID, model.DeploymentStatePublishing,
				"interrupted_publish", "publishing was interrupted before the active switch", "", now)
			s.removeDeploymentFiles(dep, true)
			report.Failed++
			continue
		}
		if s.integrator != nil {
			_ = s.integrator.AbandonSchemaTransition(ctx, dep.SiteID, dep.ID)
		}
		_ = s.store.MarkFailed(ctx, dep.ID, dep.State, "stale_after_restart",
			"deployment was interrupted by a restart", "", now)
		s.removeDeploymentFiles(dep, true)
		report.Failed++
	}

	sites, err := s.store.ListSites(ctx, "", true)
	if err != nil {
		return report, err
	}
	// A crash between activating a deployment and completing its schema journal
	// must not hide the new schema forever: heal the active release on startup.
	// This runs BEFORE the sweep: a journal that recovery is about to complete is
	// not debris, and abandoning it would undo a successful activation.
	if s.integrator != nil {
		for _, site := range sites {
			if site.ActiveDeploymentID == "" {
				continue
			}
			if err := s.integrator.CompleteSchemaTransition(ctx, site.ID, site.ActiveDeploymentID); err != nil {
				s.logger.Warn("schema_transition_recovery_failed", "site_id", site.ID,
					"deployment_id", site.ActiveDeploymentID, "error", err.Error())
			}
		}
	}
	s.SweepOrphanJournals(ctx, sites)
	for _, site := range sites {
		// A validated (ready) deployment carries no schema journal: validation is
		// plan-only and publish applies the migration atomically. Abandon any
		// journal left behind by an older version so it cannot linger forever.
		if deployments, listErr := s.store.ListDeployments(ctx, site.ID, 25); listErr == nil && s.integrator != nil {
			for _, candidate := range deployments {
				if candidate.State == model.DeploymentStateReady {
					_ = s.integrator.AbandonSchemaTransition(ctx, site.ID, candidate.ID)
				}
			}
		}
		if site.ActiveDeploymentID == "" {
			continue
		}
		dep, depErr := s.store.GetDeploymentByID(ctx, site.ActiveDeploymentID)
		broken := depErr != nil || dep.SiteID != site.ID || dep.State != model.DeploymentStateActive
		if !broken {
			broken = s.verifyRelease(dep) != nil
		}
		if !broken {
			continue
		}
		s.logger.Error("active_release_broken", "site_id", site.ID, "deployment_id", site.ActiveDeploymentID)

		if site.PreviousDeploymentID != "" {
			previous, previousErr := s.store.GetDeploymentByID(ctx, site.PreviousDeploymentID)
			if previousErr == nil && previous.SiteID == site.ID && materialized(previous.State) &&
				s.verifyRelease(previous) == nil && s.activatable(previous) {
				if err := s.store.PatchSiteReleasePointers(ctx, site.ID, previous.ID, "", now); err == nil {
					if depErr == nil {
						_ = s.store.MarkFailed(ctx, dep.ID, dep.State, "release_corrupted",
							"active release failed integrity check and was replaced by the previous release", "", now)
					}
					report.Repaired++
					continue
				}
			}
		}
		if err := s.store.PatchSiteReleasePointers(ctx, site.ID, "", "", now); err == nil {
			if depErr == nil {
				_ = s.store.MarkFailed(ctx, dep.ID, dep.State, "release_corrupted",
					"active release failed integrity check; no valid previous release", "", now)
			}
			report.SitesWithoutRelease++
		}
	}
	return report, nil
}

// Cleanup removes expired/failed/superseded releases beyond retention and grace,
// never touching the active or previous release (FR-028, A002-07).
// SweepOrphanJournals abandons journals whose deployment is no longer live.
// Such a journal can never be completed, yet it keeps guarding every schema
// change: a publish that failed after opening one would block schema/apply until
// someone removed it by hand. It runs at startup and during cleanup, and it
// deliberately ignores the deployment's state — "failed" is the case that
// matters (review P1).
func (s *Service) SweepOrphanJournals(ctx context.Context, sites []model.Site) {
	if s.integrator == nil {
		return
	}
	for _, site := range sites {
		// A FAILED deployment can never complete its journal — recovery skips it
		// precisely because it is terminal — yet the journal keeps guarding every
		// schema change. That is the case this sweep exists for.
		//
		// Nothing else is swept. A journal whose deployment is still recoverable
		// belongs to recovery, and a journal with no deployment row is not proof
		// of a failed publish: abandoning it would discard an interrupted
		// transition that A003-05 requires to be preserved.
		// Start from the OPEN JOURNALS, not from a page of deployments: a journal
		// whose deployment is older than the page would never be visited, and a
		// site with more deployments than the page size would keep its 409
		// forever (review P1).
		openIDs, err := s.integrator.OpenSchemaJournals(ctx, site.ID)
		if err != nil {
			s.logger.Warn("schema_journal_list_failed", "site_id", site.ID, "error", err.Error())
			continue
		}
		if len(openIDs) == 0 {
			continue
		}
		// The committed switch decides each journal's outcome, not the
		// deployment's state:
		//   - the journal's release IS the active one: the switch happened, so the
		//     transition completes (a later rollback may have left it superseded);
		//   - any other release: the switch never happened here, so the candidate
		//     is rolled back.
		// A journal with no deployment row is left alone: that is not proof of a
		// failed publish, and A003-05 requires an interrupted one to be preserved.
		var toAbandon, toComplete []string
		for _, id := range openIDs {
			if dep, err := s.store.GetDeployment(ctx, site.ID, id); err != nil {
				continue
			} else if site.ActiveDeploymentID == id || dep.PublishedAt != nil {
				toComplete = append(toComplete, id)
				continue
			}
			toAbandon = append(toAbandon, id)
		}
		for _, id := range toComplete {
			if err := s.integrator.CompleteSchemaTransition(ctx, site.ID, id); err != nil {
				s.logger.Warn("schema_transition_complete_failed", "site_id", site.ID,
					"deployment_id", id, "error", err.Error())
			}
		}
		abandoned, err := s.integrator.AbandonOrphanJournals(ctx, site.ID, toAbandon)
		if err != nil {
			s.logger.Warn("schema_journal_sweep_failed", "site_id", site.ID, "error", err.Error())
			continue
		}
		for _, id := range abandoned {
			s.logger.Warn("schema_journal_abandoned", "site_id", site.ID, "deployment_id", id)
		}
	}
}

func (s *Service) Cleanup(ctx context.Context) (CleanupReport, error) {
	var report CleanupReport
	s.opMu.Lock()
	defer s.opMu.Unlock()

	now := s.now().UTC()
	cutoff := now.Add(-s.cfg.CleanupGrace)
	sites, err := s.store.ListSites(ctx, "", true)
	if err != nil {
		return report, err
	}
	s.SweepOrphanJournals(ctx, sites)
	if s.integrator != nil {
		for _, site := range sites {
			if site.ActiveDeploymentID == "" {
				continue
			}
			if err := s.integrator.CompleteSchemaTransition(ctx, site.ID, site.ActiveDeploymentID); err != nil {
				s.logger.Warn("schema_transition_recovery_failed", "site_id", site.ID,
					"deployment_id", site.ActiveDeploymentID, "error", err.Error())
			}
		}
	}
	s.SweepOrphanJournals(ctx, sites)
	for _, site := range sites {
		deployments, err := s.store.ListDeployments(ctx, site.ID, 200)
		if err != nil {
			return report, err
		}
		openJournals := map[string]struct{}{}
		if s.integrator != nil {
			ids, journalErr := s.integrator.OpenSchemaJournals(ctx, site.ID)
			if journalErr != nil {
				// Cleanup must not delete rows while it cannot read the journals:
				// that is exactly how a journal would lose its only pointer.
				s.logger.Warn("schema_journal_list_failed", "site_id", site.ID, "error", journalErr.Error())
				continue
			}
			for _, id := range ids {
				openJournals[id] = struct{}{}
			}
		}
		protected := map[string]struct{}{}
		if site.ActiveDeploymentID != "" {
			protected[site.ActiveDeploymentID] = struct{}{}
		}
		if site.PreviousDeploymentID != "" {
			protected[site.PreviousDeploymentID] = struct{}{}
		}
		for index, dep := range deployments {
			if _, keep := protected[dep.ID]; keep {
				continue
			}
			if index < s.cfg.Retention {
				continue
			}
			switch dep.State {
			case model.DeploymentStateFailed, model.DeploymentStateExpired, model.DeploymentStateSuperseded:
			default:
				continue
			}
			if dep.CreatedAt.After(cutoff) {
				continue
			}
			// A deployment that still owns an open journal must keep its row:
			// the row is how recovery finds the journal, and deleting it would
			// leave a journal nothing can ever complete (review P1).
			if _, opened := openJournals[dep.ID]; opened {
				continue
			}
			removed, err := s.collectRelease(ctx, dep)
			if err != nil {
				return report, err
			}
			if removed {
				report.Deleted++
			}
		}
	}
	return report, nil
}

// PinRelease protects the immutable files until the public request completes.
func (s *Service) PinRelease(release *Release) (func(), bool) {
	id := release.DeploymentID
	s.releasesMu.Lock()
	if s.collecting[id] {
		s.releasesMu.Unlock()
		return nil, false
	}
	s.pins[id]++
	s.releasesMu.Unlock()
	unpin := func() {
		s.releasesMu.Lock()
		defer s.releasesMu.Unlock()
		if s.pins[id] == 1 {
			delete(s.pins, id)
		} else {
			s.pins[id]--
		}
	}
	if _, err := os.Stat(release.PublicDir); err != nil {
		unpin()
		return nil, false
	}
	return unpin, true
}

func (s *Service) collectRelease(ctx context.Context, dep model.Deployment) (bool, error) {
	s.releasesMu.Lock()
	if s.pins[dep.ID] != 0 {
		s.releasesMu.Unlock()
		return false, nil
	}
	s.collecting[dep.ID] = true
	s.releasesMu.Unlock()
	defer func() {
		s.releasesMu.Lock()
		defer s.releasesMu.Unlock()
		delete(s.collecting, dep.ID)
	}()
	if err := s.store.DeleteDeploymentRow(ctx, dep.ID); err != nil {
		return false, err
	}
	s.removeDeploymentFiles(dep, true)
	return true, nil
}

// removeDeploymentFiles deletes upload/staging/release files. The caller must
// guarantee the deployment is not active.
func (s *Service) removeDeploymentFiles(dep model.Deployment, includeRelease bool) {
	siteDir := s.siteDir(dep.SiteID)
	_ = os.Remove(filepath.Join(siteDir, "uploads", dep.ID+".zip"))
	_ = os.RemoveAll(filepath.Join(siteDir, "staging", dep.ID))
	if includeRelease {
		_ = os.RemoveAll(filepath.Join(siteDir, "deployments", dep.ID))
	}
	s.releasesMu.Lock()
	delete(s.releases, dep.ID)
	s.releasesMu.Unlock()
}
