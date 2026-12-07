// Package site implements the tenant-isolated site registry. It contains no
// transport code: the HTTP API and the CLI call the same service (FR-001,
// constitution §2.IV).
package site

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"mcp-hosting/internal/platform/audit"
	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Service errors.
var (
	// ErrNotFound is used for missing sites and for sites of other tenants; the
	// two cases must be indistinguishable (FR-004, A001-03).
	ErrNotFound = errors.New("site: not found")
	// ErrIdempotencyConflict means the key was reused with a different payload.
	ErrIdempotencyConflict = errors.New("site: idempotency key reused with a different request")
	// ErrSlugTaken means the slug is already registered (installation-wide).
	ErrSlugTaken = errors.New("site: slug already in use")
	// ErrNoChanges means a PATCH did not change anything.
	ErrNoChanges = errors.New("site: no updatable fields provided")
)

// ValidationError describes a rejected field.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("site: invalid %s: %s", e.Field, e.Reason)
}

// MaxNameLength bounds site names.
const MaxNameLength = 120

// maxSlugLength is the DNS label limit (RFC 1035).
const maxSlugLength = 63

var (
	slugPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

	// reservedSlugs cannot be registered as site subdomains. The list covers
	// platform-looking names that later stages may need; it is intentionally
	// small and can only grow (removing an entry would let a slug shadow a
	// platform endpoint).
	reservedSlugs = map[string]struct{}{
		"www": {}, "api": {}, "admin": {}, "management": {}, "app": {},
		"dashboard": {}, "status": {}, "static": {}, "assets": {}, "cdn": {},
		"mail": {}, "smtp": {}, "imap": {}, "ns1": {}, "ns2": {},
		"health": {}, "healthz": {}, "readyz": {}, "metrics": {}, "platform": {},
	}
)

// ValidateName validates a site display name.
func ValidateName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return &ValidationError{Field: "name", Reason: "must not be empty"}
	}
	if utf8.RuneCountInString(trimmed) > MaxNameLength {
		return &ValidationError{Field: "name", Reason: fmt.Sprintf("must be at most %d characters", MaxNameLength)}
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return &ValidationError{Field: "name", Reason: "must not contain control characters"}
		}
	}
	return nil
}

// ValidateSlug validates a DNS label used as the site subdomain. Slugs are part
// of site URLs but are never used as filesystem paths (FR-002).
func ValidateSlug(slug string) error {
	if slug == "" {
		return &ValidationError{Field: "slug", Reason: "must not be empty"}
	}
	if len(slug) > maxSlugLength {
		return &ValidationError{Field: "slug", Reason: fmt.Sprintf("must be at most %d characters", maxSlugLength)}
	}
	if !slugPattern.MatchString(slug) {
		return &ValidationError{Field: "slug", Reason: "must be a lowercase DNS label (a-z, 0-9, hyphen; no leading or trailing hyphen)"}
	}
	if _, reserved := reservedSlugs[slug]; reserved {
		return &ValidationError{Field: "slug", Reason: "is reserved by the platform"}
	}
	return nil
}

// Idempotency carries the idempotency contract into the service layer so the
// domain write and the key record commit atomically (ADR-0005).
type Idempotency struct {
	Key         string
	Operation   string
	RequestHash string
}

// CreateInput describes a site creation request.
type CreateInput struct {
	Name        string
	Slug        string
	RequestID   string
	Idempotency *Idempotency
}

// CreateResult is the outcome of Create. Replayed is true when the response is
// the result of an earlier request with the same idempotency key.
type CreateResult struct {
	Site     model.Site
	Replayed bool
}

// UpdateInput describes a site update. Nil fields are left unchanged.
type UpdateInput struct {
	Name        *string
	Slug        *string
	RequestID   string
	Idempotency *Idempotency
}

// UpdateResult is the outcome of Update.
type UpdateResult struct {
	Site     model.Site
	Replayed bool
}

// Store is the persistence port of the site registry. The SQLite adapter
// implements it; services depend on this interface, not on the adapter
// (FR-001). The port is declared here, by the consumer.
type Store interface {
	CreateSite(ctx context.Context, site model.Site, audit model.AuditEvent, idem *model.IdempotencyRecord) (*model.IdempotencyRecord, error)
	UpdateSite(ctx context.Context, siteID string, patch model.SitePatch, audit model.AuditEvent, idem *model.IdempotencyRecord) (*model.IdempotencyRecord, model.Site, error)
	GetSite(ctx context.Context, id string) (model.Site, error)
	ListSites(ctx context.Context, accountID string, all bool) ([]model.Site, error)
	FindIdempotency(ctx context.Context, principalID, operation, key string) (model.IdempotencyRecord, error)
	InsertAudit(ctx context.Context, e model.AuditEvent) error
}

// Service implements the site registry.
type Service struct {
	store Store
	now   func() time.Time
}

// NewService creates the service. now may be nil (time.Now).
func NewService(store Store, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, now: now}
}

// Create registers a site owned by the principal's account.
func (s *Service) Create(ctx context.Context, actor security.Principal, in CreateInput) (CreateResult, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return CreateResult{}, err
	}
	if actor.SiteID != "" {
		// A credential scoped to one site must not create additional sites.
		return CreateResult{}, fmt.Errorf("%w: site-scoped credential cannot create sites", security.ErrForbidden)
	}
	name := strings.TrimSpace(in.Name)
	slug := strings.TrimSpace(in.Slug)
	if err := ValidateName(name); err != nil {
		return CreateResult{}, err
	}
	if err := ValidateSlug(slug); err != nil {
		return CreateResult{}, err
	}

	now := s.now().UTC()
	siteID, err := ids.New("site")
	if err != nil {
		return CreateResult{}, err
	}
	site := model.Site{
		ID:        siteID,
		AccountID: actor.AccountID,
		Slug:      slug,
		Name:      name,
		Status:    model.SiteStatusUnpublished,
		CreatedAt: now,
		UpdatedAt: now,
	}

	event := audit.Event(actor, siteID, audit.ActionSiteCreate, model.AuditResultSuccess, in.RequestID, "", now)
	var idem *model.IdempotencyRecord
	if in.Idempotency != nil {
		idem = &model.IdempotencyRecord{
			PrincipalID: actor.ID,
			Operation:   in.Idempotency.Operation,
			Key:         in.Idempotency.Key,
			RequestHash: in.Idempotency.RequestHash,
			StatusCode:  201,
			ResourceID:  siteID,
			CreatedAt:   now,
		}
	}

	replay, err := s.store.CreateSite(ctx, site, event, idem)
	if err != nil {
		if idem != nil && errors.Is(err, model.ErrConflict) {
			// A concurrent request with the same key won the race; replay its
			// result if the payload matches.
			return s.replayCreate(ctx, actor, in, idem)
		}
		if errors.Is(err, model.ErrUniqueViolation) {
			return CreateResult{}, fmt.Errorf("%w: %q", ErrSlugTaken, slug)
		}
		return CreateResult{}, err
	}
	if replay != nil {
		return s.replayFromRecord(ctx, actor, in.Idempotency, replay)
	}
	return CreateResult{Site: site}, nil
}

func (s *Service) replayCreate(ctx context.Context, actor security.Principal, in CreateInput, idem *model.IdempotencyRecord) (CreateResult, error) {
	record, err := s.store.FindIdempotency(ctx, idem.PrincipalID, idem.Operation, idem.Key)
	if err != nil {
		return CreateResult{}, err
	}
	return s.replayFromRecord(ctx, actor, in.Idempotency, &record)
}

func (s *Service) replayFromRecord(ctx context.Context, actor security.Principal, idem *Idempotency, record *model.IdempotencyRecord) (CreateResult, error) {
	if idem == nil || record.RequestHash != idem.RequestHash {
		return CreateResult{}, ErrIdempotencyConflict
	}
	site, err := s.store.GetSite(ctx, record.ResourceID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return CreateResult{}, ErrNotFound
		}
		return CreateResult{}, err
	}
	if err := s.authorize(actor, site); err != nil {
		return CreateResult{}, err
	}
	return CreateResult{Site: site, Replayed: true}, nil
}

// Update changes name and/or slug of a site owned by the principal's account.
func (s *Service) Update(ctx context.Context, actor security.Principal, siteID string, in UpdateInput) (UpdateResult, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return UpdateResult{}, err
	}
	if in.Name == nil && in.Slug == nil {
		return UpdateResult{}, ErrNoChanges
	}

	current, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return UpdateResult{}, ErrNotFound
		}
		return UpdateResult{}, err
	}
	if err := s.authorize(actor, current); err != nil {
		s.recordDenied(ctx, actor, siteID, audit.ActionSiteUpdate, in.RequestID)
		return UpdateResult{}, err
	}

	updatedAt := s.now().UTC()
	patch := model.SitePatch{UpdatedAt: updatedAt}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if err := ValidateName(name); err != nil {
			return UpdateResult{}, err
		}
		patch.Name = &name
	}
	if in.Slug != nil {
		slug := strings.TrimSpace(*in.Slug)
		if err := ValidateSlug(slug); err != nil {
			return UpdateResult{}, err
		}
		patch.Slug = &slug
	}

	event := audit.Event(actor, siteID, audit.ActionSiteUpdate, model.AuditResultSuccess, in.RequestID, "", updatedAt)
	var idem *model.IdempotencyRecord
	if in.Idempotency != nil {
		idem = &model.IdempotencyRecord{
			PrincipalID: actor.ID,
			Operation:   in.Idempotency.Operation,
			Key:         in.Idempotency.Key,
			RequestHash: in.Idempotency.RequestHash,
			StatusCode:  200,
			ResourceID:  siteID,
			CreatedAt:   updatedAt,
		}
	}

	replay, updated, err := s.store.UpdateSite(ctx, siteID, patch, event, idem)
	if err != nil {
		if idem != nil && errors.Is(err, model.ErrConflict) {
			record, ferr := s.store.FindIdempotency(ctx, idem.PrincipalID, idem.Operation, idem.Key)
			if ferr != nil {
				return UpdateResult{}, ferr
			}
			return s.replayUpdate(ctx, actor, in.Idempotency, &record)
		}
		if errors.Is(err, model.ErrUniqueViolation) {
			slug := ""
			if patch.Slug != nil {
				slug = *patch.Slug
			}
			return UpdateResult{}, fmt.Errorf("%w: %q", ErrSlugTaken, slug)
		}
		return UpdateResult{}, err
	}
	if replay != nil {
		return s.replayUpdate(ctx, actor, in.Idempotency, replay)
	}
	return UpdateResult{Site: updated}, nil
}

func (s *Service) replayUpdate(ctx context.Context, actor security.Principal, idem *Idempotency, record *model.IdempotencyRecord) (UpdateResult, error) {
	if idem == nil || record.RequestHash != idem.RequestHash {
		return UpdateResult{}, ErrIdempotencyConflict
	}
	site, err := s.store.GetSite(ctx, record.ResourceID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return UpdateResult{}, ErrNotFound
		}
		return UpdateResult{}, err
	}
	if err := s.authorize(actor, site); err != nil {
		return UpdateResult{}, err
	}
	return UpdateResult{Site: site, Replayed: true}, nil
}

// List returns sites visible to the principal.
func (s *Service) List(ctx context.Context, actor security.Principal) ([]model.Site, error) {
	if err := actor.Require(security.ScopeSitesRead); err != nil {
		return nil, err
	}
	if actor.SiteID != "" {
		site, err := s.store.GetSite(ctx, actor.SiteID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return []model.Site{}, nil
			}
			return nil, err
		}
		if err := s.authorize(actor, site); err != nil {
			return []model.Site{}, nil
		}
		return []model.Site{site}, nil
	}
	sites, err := s.store.ListSites(ctx, actor.AccountID, actor.IsOperator())
	if err != nil {
		return nil, err
	}
	return sites, nil
}

// Get returns one site visible to the principal. It never reveals the existence
// of another tenant's site (ErrNotFound).
func (s *Service) Get(ctx context.Context, actor security.Principal, siteID, requestID string) (model.Site, error) {
	if err := actor.Require(security.ScopeSitesRead); err != nil {
		return model.Site{}, err
	}
	return s.GetOwned(ctx, actor, siteID, requestID)
}

// GetOwned checks tenant ownership and site binding. The calling operation
// must first check the scope appropriate for its action.
func (s *Service) GetOwned(ctx context.Context, actor security.Principal, siteID, requestID string) (model.Site, error) {
	site, err := s.store.GetSite(ctx, siteID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return model.Site{}, ErrNotFound
		}
		return model.Site{}, err
	}
	if err := s.authorize(actor, site); err != nil {
		s.recordDenied(ctx, actor, siteID, audit.ActionSiteRead, requestID)
		return model.Site{}, err
	}
	return site, nil
}

func (s *Service) authorize(actor security.Principal, site model.Site) error {
	if !actor.CanAccessSite(site.ID) {
		return ErrNotFound
	}
	// Installation admin scope never bypasses tenant ownership: a site belongs
	// to its account regardless of who operates the installation.
	if actor.AccountID == "" || actor.AccountID != site.AccountID {
		return ErrNotFound
	}
	return nil
}

func (s *Service) recordDenied(ctx context.Context, actor security.Principal, siteID, action, requestID string) {
	if requestID == "" {
		requestID = "unknown"
	}
	event := audit.Event(actor, siteID, action, model.AuditResultDenied, requestID, "tenant mismatch or site-scoped credential", s.now().UTC())
	// Best effort: a failed audit write must not change the API outcome.
	_ = s.store.InsertAudit(ctx, event)
}
