// Package content is the management-facing service for collections, schema
// revisions, records and public projection metadata. It coordinates Site DB
// access through sitedb.Manager and never exposes SQL (FR-045, FR-048).
package content

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// Service errors.
var (
	ErrNotFound      = errors.New("content: not found")
	ErrStaleRevision = errors.New("content: stale schema revision")
	// ErrSchemaTransitionOpen is returned when a publish owns the schema: its
	// journal is open until the release activates or is abandoned.
	ErrSchemaTransitionOpen = errors.New("content: a release is applying a schema change")
	ErrPlanInvalid          = errors.New("content: plan is unknown, expired or does not match")
	ErrNoChanges            = errors.New("content: no changes")
	ErrQuotaExceeded        = errors.New("content: site database quota exceeded")
	ErrDestroyedChange      = errors.New("content: destructive schema change is not allowed")
	// ErrAccessChange means the declaration changes public access, which needs
	// an explicit, separately audited call (ADR-0021 §3).
	ErrAccessChange = errors.New("content: public access must be changed explicitly")
)

// Options configure the service.
type Options struct {
	Manager *sitedb.Manager
	Logger  *slog.Logger
	Now     func() time.Time
	Metrics Metrics
	// Audit records content mutations (records, schema, access).
	Audit func(ctx context.Context, event model.AuditEvent) error
	// Idempotency persists replay data for record upserts.
	Idempotency IdempotencyStore
}

// Metrics receives bounded counters.
type Metrics interface {
	ObserveSiteQuery(duration time.Duration, failed bool)
}

// Service implements collection, schema and record management.
type Service struct {
	manager *sitedb.Manager
	logger  *slog.Logger
	now     func() time.Time
	metrics Metrics

	auditHook   func(ctx context.Context, event model.AuditEvent) error
	idempotency IdempotencyStore
	plansMu     sync.Mutex
	plans       map[string]*planRecord
	applied     map[string]appliedResult
}

type appliedResult struct {
	revision  int
	schema    *schemacontract.Schema
	appliedAt time.Time
}

// New creates the service.
func New(options Options) (*Service, error) {
	if options.Manager == nil {
		return nil, errors.New("content: manager is required")
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Service{
		auditHook:   options.Audit,
		idempotency: options.Idempotency,
		manager:     options.Manager,
		logger:      options.Logger,
		now:         options.Now,
		metrics:     options.Metrics,
		plans:       make(map[string]*planRecord),
		applied:     make(map[string]appliedResult),
	}, nil
}

func (s *Service) acquire(ctx context.Context, siteID string) (*sitedb.Handle, error) {
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, mapSiteDBError(err)
	}
	return handle, nil
}

func mapSiteDBError(err error) error {
	switch {
	case errors.Is(err, sitedb.ErrQuotaExceeded):
		return ErrQuotaExceeded
	case errors.Is(err, sitedb.ErrNotFound):
		return ErrNotFound
	default:
		return err
	}
}

func (s *Service) observe(started time.Time, failed bool) {
	if s.metrics != nil {
		s.metrics.ObserveSiteQuery(s.now().Sub(started), failed)
	}
}

// Schema returns the effective schema and revision of a site.
func (s *Service) Schema(ctx context.Context, siteID string) (sitedb.Revision, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return sitedb.Revision{}, err
	}
	defer handle.Release()
	started := s.now()
	revision, err := sitedb.LoadRevision(ctx, handle.DB)
	s.observe(started, err != nil)
	if err != nil {
		return sitedb.Revision{}, err
	}
	return revision, nil
}

// Collection returns one collection declaration.
func (s *Service) Collection(ctx context.Context, siteID, name string) (*schemacontract.Collection, int, error) {
	revision, err := s.Schema(ctx, siteID)
	if err != nil {
		return nil, 0, err
	}
	collection, ok := revision.Schema.Find(name)
	if !ok {
		return nil, revision.Revision, ErrNotFound
	}
	return collection, revision.Revision, nil
}

// PlanStatus is the lifecycle state of a schema plan.
type PlanStatus string

const (
	PlanPending PlanStatus = "pending"
	PlanApplied PlanStatus = "applied"
)

// Plan is the change plan returned to the caller.
type Plan struct {
	ID             string                 `json:"plan_id"`
	BaseRevision   int                    `json:"base_revision"`
	TargetRevision int                    `json:"target_revision"`
	Diff           schemacontract.Diff    `json:"diff"`
	Impact         Impact                 `json:"impact"`
	Confirmations  []string               `json:"confirmations"`
	Desired        *schemacontract.Schema `json:"-"`
	ExpiresAt      time.Time              `json:"expires_at"`
	Status         PlanStatus             `json:"status"`
}

// Impact summarizes the effect of a plan.
type Impact struct {
	ExistingRecords  int  `json:"existing_records"`
	Collections      int  `json:"collections"`
	RequiresBackfill bool `json:"requires_backfill"`
}

type planRecord struct {
	plan      Plan
	expiresAt time.Time
}

const planTTL = 10 * time.Minute

// PlanChange validates a desired declaration and builds a plan without writing.
func (s *Service) PlanChange(ctx context.Context, siteID string, expectedRevision int, desiredBody []byte) (Plan, error) {
	desired, problems := schemacontract.Parse(desiredBody)
	if len(problems) > 0 {
		return Plan{}, problems
	}
	if err := desired.Validate(); len(err) > 0 {
		return Plan{}, err
	}

	revision, err := s.Schema(ctx, siteID)
	if err != nil {
		return Plan{}, err
	}
	if expectedRevision != 0 && expectedRevision != revision.Revision {
		return Plan{}, fmt.Errorf("%w: expected %d, current %d", ErrStaleRevision, expectedRevision, revision.Revision)
	}

	diff := schemacontract.DiffSchemas(revision.Schema, desired)
	if diff.Empty() {
		return Plan{}, ErrNoChanges
	}

	impact := Impact{Collections: len(desired.Collections)}
	if handle, err := s.acquire(ctx, siteID); err == nil {
		for _, collection := range revision.Schema.Collections {
			if _, ok := desired.Find(collection.Name); !ok {
				continue
			}
			count, countErr := sitedb.Count(ctx, handle.DB, &collection)
			if countErr == nil {
				impact.ExistingRecords += count
			}
		}
		handle.Release()
	}
	for _, change := range diff.Changes {
		if change.Kind == schemacontract.ChangeAddField && !change.Destructive {
			impact.RequiresBackfill = true
		}
	}

	confirmations := make([]string, 0, len(diff.Changes))
	for _, change := range diff.Changes {
		confirmations = append(confirmations, change.Kind+":"+change.Collection+"."+change.Field)
	}

	plan := Plan{
		ID:             newPlanID(),
		BaseRevision:   revision.Revision,
		TargetRevision: revision.Revision + 1,
		Diff:           diff,
		Impact:         impact,
		Confirmations:  confirmations,
		Desired:        desired,
		ExpiresAt:      s.now().UTC().Add(planTTL),
		Status:         PlanPending,
	}
	if len(diff.AccessChanges) > 0 {
		return Plan{
			ID:             plan.ID,
			BaseRevision:   plan.BaseRevision,
			TargetRevision: plan.TargetRevision,
			Diff:           diff,
			Impact:         impact,
			Confirmations:  confirmations,
			Desired:        desired,
			ExpiresAt:      plan.ExpiresAt,
			Status:         PlanPending,
		}, fmt.Errorf("%w: %s", ErrAccessChange, describeAccess(diff))
	}
	if !diff.Additive() {
		return Plan{
			ID:             plan.ID,
			BaseRevision:   plan.BaseRevision,
			TargetRevision: plan.TargetRevision,
			Diff:           diff,
			Impact:         impact,
			Confirmations:  confirmations,
			Desired:        desired,
			ExpiresAt:      plan.ExpiresAt,
			Status:         PlanPending,
		}, &SchemaConflictError{Destructive: diff.Destructive, BaseRevision: revision.Revision}
	}

	s.plansMu.Lock()
	if len(s.plans) > 256 {
		for id, stored := range s.plans {
			if stored.expiresAt.Before(s.now().UTC()) {
				delete(s.plans, id)
			}
		}
	}
	s.plans[plan.ID] = &planRecord{plan: plan, expiresAt: plan.ExpiresAt}
	s.plansMu.Unlock()
	return plan, nil
}

// requireAccessValidAfterRollback checks a new access policy against the schema
// that remains if every open publish journal is abandoned. It is a no-op when no
// publish is in flight.
func (s *Service) requireAccessValidAfterRollback(ctx context.Context, db *sql.DB, effective *schemacontract.Schema, collectionName string, read *schemacontract.PublicRead) error {
	var steps string
	err := db.QueryRowContext(ctx,
		`SELECT steps FROM _journal WHERE state = 'schema_applied' ORDER BY updated_at DESC LIMIT 1`).Scan(&steps)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("content: read schema journal: %w", err)
	}
	var payload struct {
		BaseSchema json.RawMessage `json:"base_schema"`
	}
	if err := json.Unmarshal([]byte(steps), &payload); err != nil || len(payload.BaseSchema) == 0 {
		return nil
	}
	var base schemacontract.Schema
	if err := json.Unmarshal(payload.BaseSchema, &base); err != nil {
		return nil
	}
	// The restored schema carries the current access, so the predicate is the
	// only thing that can dangle: validate it against the restored structure.
	restored := base.Clone()
	schemacontract.CarryAccess(restored, effective)
	if _, problem := schemacontract.ApplyAccess(restored, collectionName, read); problem != nil {
		if problem.Code == "unknown_collection" {
			return fmt.Errorf("%w: collection %q exists only in the pending publish", ErrStaleRevision, collectionName)
		}
		return fmt.Errorf("%w: the policy is not valid against the schema that survives an aborted publish: %s",
			ErrStaleRevision, problem.Message)
	}
	return nil
}

// sameAccessSchema returns the plan's desired schema with the access policy that
// is in force now, so applying a plan never changes access. If the plan's
// declaration would change access relative to the current schema, the plan is
// stale: it was built against a policy that has since been changed.
func sameAccessSchema(desired, current *schemacontract.Schema) (*schemacontract.Schema, error) {
	if desired == nil || current == nil {
		return desired, nil
	}
	diff := schemacontract.DiffSchemas(current, desired)
	if len(diff.AccessChanges) > 0 {
		return nil, fmt.Errorf("%w: access changed since the plan was created", ErrStaleRevision)
	}
	updated := desired.Clone()
	schemacontract.CarryAccess(updated, current)
	return updated, nil
}

func describeAccess(diff schemacontract.Diff) string {
	parts := make([]string, 0, len(diff.AccessChanges))
	for _, change := range diff.AccessChanges {
		parts = append(parts, change.Collection)
	}
	return strings.Join(parts, ", ")
}

func describeDestructive(diff schemacontract.Diff) string {
	parts := make([]string, 0, len(diff.Destructive))
	for _, change := range diff.Destructive {
		target := change.Collection
		if change.Field != "" {
			target += "." + change.Field
		}
		parts = append(parts, change.Kind+" "+target)
	}
	return strings.Join(parts, ", ")
}

// LockSchemaChange prevents a publication check and activation from straddling
// a management schema or access change for the same site.
func (s *Service) LockSchemaChange(ctx context.Context, siteID string) (func(), error) {
	return s.manager.LockSchemaChange(ctx, siteID)
}

// ApplyPlan applies a previously built plan. Repeating the call with the same
// plan ID is idempotent (ADR-0018 §6).
func (s *Service) ApplyPlan(ctx context.Context, siteID, planID string, expectedRevision int) (sitedb.Revision, schemacontract.Diff, error) {
	unlock, err := s.LockSchemaChange(ctx, siteID)
	if err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, err
	}
	defer unlock()
	s.plansMu.Lock()
	if applied, ok := s.applied[planID]; ok {
		s.plansMu.Unlock()
		return sitedb.Revision{Revision: applied.revision, Schema: applied.schema, Source: "management", UpdatedAt: applied.appliedAt.UTC().Format("2006-01-02T15:04:05.000Z")}, schemacontract.Diff{}, nil
	}
	stored, ok := s.plans[planID]
	if !ok {
		s.plansMu.Unlock()
		return sitedb.Revision{}, schemacontract.Diff{}, ErrPlanInvalid
	}
	if stored.expiresAt.Before(s.now().UTC()) {
		delete(s.plans, planID)
		s.plansMu.Unlock()
		return sitedb.Revision{}, schemacontract.Diff{}, ErrPlanInvalid
	}
	plan := stored.plan
	if expectedRevision != 0 && expectedRevision != plan.BaseRevision {
		s.plansMu.Unlock()
		return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("%w: plan was built on revision %d", ErrStaleRevision, plan.BaseRevision)
	}
	s.plansMu.Unlock()

	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, err
	}
	if current.Revision != plan.BaseRevision {
		return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("%w: expected %d, current %d", ErrStaleRevision, plan.BaseRevision, current.Revision)
	}
	// A publish that is in flight owns the schema until it activates or is
	// abandoned: its rollback restores the pre-publish structure, which would
	// erase a change committed here in the meantime (review P1).
	if _, pending, err := sitedb.PendingJournal(ctx, handle.DB); err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, err
	} else if pending {
		return sitedb.Revision{}, schemacontract.Diff{}, ErrSchemaTransitionOpen
	}
	// The revision alone is not enough to make a plan current: a transition
	// that was rolled back restores a schema while moving forward, so the plan's
	// declaration may disagree with the access policy now in force (review P1).
	// Access is applied explicitly and is never part of a schema plan.
	desired, err := sameAccessSchema(plan.Desired, current.Schema)
	if err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, err
	}

	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("content: begin schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := sitedb.ApplySchemaTx(ctx, tx, current.Schema, desired); err != nil {
		if errors.Is(err, sitedb.ErrDuplicate) {
			return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("%w: unique index would be violated", ErrDestroyedChange)
		}
		return sitedb.Revision{}, schemacontract.Diff{}, err
	}
	encoded, err := desired.Encode()
	if err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, err
	}
	now := s.now().UTC()
	if _, err := tx.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ?, updated_at = ? WHERE id = 1`,
		plan.TargetRevision, string(encoded), formatTime(now)); err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("content: update schema revision: %w", err)
	}
	diffJSON, _ := json.Marshal(plan.Diff)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _revision_log (revision, applied_at, source, diff_json) VALUES (?, ?, ?, ?)`,
		plan.TargetRevision, formatTime(now), "management", string(diffJSON)); err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("content: record revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return sitedb.Revision{}, schemacontract.Diff{}, fmt.Errorf("content: commit schema revision: %w", err)
	}

	s.plansMu.Lock()
	delete(s.plans, planID)
	s.applied[planID] = appliedResult{revision: plan.TargetRevision, schema: plan.Desired, appliedAt: now}
	if len(s.applied) > 512 {
		s.applied = make(map[string]appliedResult)
	}
	s.plansMu.Unlock()

	s.audit(ctx, "content.schema.apply", siteID, model.AuditResultSuccess, "plan "+planID)
	s.logger.Info("schema_applied", "site_id", siteID, "plan_id", planID,
		"from_revision", plan.BaseRevision, "to_revision", plan.TargetRevision)
	return sitedb.Revision{Revision: plan.TargetRevision, Schema: plan.Desired, Source: "management", UpdatedAt: formatTime(now)}, plan.Diff, nil
}

// SetAccess changes the public read policy of a collection as an explicit,
// separately audited revision (ADR-0018 §4).
func (s *Service) SetAccess(ctx context.Context, siteID, collectionName string, read *schemacontract.PublicRead) (sitedb.Revision, error) {
	unlock, err := s.LockSchemaChange(ctx, siteID)
	if err != nil {
		return sitedb.Revision{}, err
	}
	defer unlock()
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return sitedb.Revision{}, err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return sitedb.Revision{}, err
	}
	// While a publish's journal is open, the schema that will actually survive a
	// failure of that publish is the pre-publish one. Validating against the
	// temporary schema accepted predicates on fields the abort then removed,
	// leaving the collection permanently unusable (review P1).
	if err := s.requireAccessValidAfterRollback(ctx, handle.DB, current.Schema, collectionName, read); err != nil {
		return sitedb.Revision{}, err
	}
	updated, problem := schemacontract.ApplyAccess(current.Schema, collectionName, read)
	if problem != nil {
		if problem.Code == "unknown_collection" {
			return sitedb.Revision{}, ErrNotFound
		}
		return sitedb.Revision{}, problem
	}

	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return sitedb.Revision{}, fmt.Errorf("content: begin access transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	encoded, err := updated.Encode()
	if err != nil {
		return sitedb.Revision{}, err
	}
	now := s.now().UTC()
	next := current.Revision + 1
	if _, err := tx.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ?, updated_at = ? WHERE id = 1`,
		next, string(encoded), formatTime(now)); err != nil {
		return sitedb.Revision{}, err
	}
	diffJSON, _ := json.Marshal(schemacontract.Diff{
		Changes: []schemacontract.Change{{Kind: schemacontract.ChangeAccess, Collection: collectionName}},
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _revision_log (revision, applied_at, source, diff_json) VALUES (?, ?, ?, ?)`,
		next, formatTime(now), "access", string(diffJSON)); err != nil {
		return sitedb.Revision{}, err
	}
	if err := tx.Commit(); err != nil {
		return sitedb.Revision{}, err
	}
	s.audit(ctx, "content.access.change", siteID, model.AuditResultSuccess, collectionName)
	return sitedb.Revision{Revision: next, Schema: updated, Source: "access", UpdatedAt: formatTime(now)}, nil
}

// UpsertRecord is one record write request.
type UpsertRecord struct {
	ID     string                     `json:"id,omitempty"`
	Fields map[string]json.RawMessage `json:"fields"`
}

// UpsertRecords writes a batch atomically (batch ≤ 100, FR-048).
func (s *Service) UpsertRecords(ctx context.Context, siteID, collectionName string, records []UpsertRecord, partial bool) ([]sitedb.Record, error) {
	return s.upsertRecords(ctx, siteID, collectionName, records, partial, "")
}

func (s *Service) upsertRecords(ctx context.Context, siteID, collectionName string, records []UpsertRecord, partial bool, matchField string) ([]sitedb.Record, error) {
	if len(records) == 0 {
		return nil, &sitedb.ErrValidation{Code: "invalid_batch", Message: "at least one record is required"}
	}
	if len(records) > 100 {
		return nil, &sitedb.ErrValidation{Code: "invalid_batch", Message: "at most 100 records per batch"}
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	revision, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return nil, err
	}
	collection, ok := revision.Schema.Find(collectionName)
	if !ok {
		return nil, ErrNotFound
	}
	if matchField != "" {
		if field, ok := collection.Fields[matchField]; !ok || !field.Unique {
			return nil, &sitedb.ErrValidation{Code: "invalid_match_field", Field: "match_field", Message: "must name a field declared unique in the collection schema"}
		}
	}
	if err := s.manager.CheckQuota(siteID, int64(len(records))*1024); err != nil {
		return nil, mapSiteDBError(err)
	}

	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("content: begin record transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := s.now().UTC()
	out := make([]sitedb.Record, 0, len(records))
	var matchedValues map[any]struct{}
	if matchField != "" {
		matchedValues = make(map[any]struct{}, len(records))
	}
	for index, input := range records {
		var record sitedb.Record
		var err error
		if matchField != "" {
			input.ID, err = sitedb.FindUpsertID(ctx, tx, collection, matchField, input.ID, input.Fields[matchField], matchedValues)
		}
		if err == nil {
			record, err = sitedb.Upsert(ctx, tx, collection, sitedb.UpsertInput{
				ID: input.ID, Fields: input.Fields,
				ReplaceMissing: matchField != "" && !partial,
			}, now)
		}
		if err != nil {
			var validation *sitedb.ErrValidation
			if errors.As(err, &validation) {
				validation.Message = fmt.Sprintf("record %d: %s", index, validation.Message)
				return nil, validation
			}
			if errors.Is(err, sitedb.ErrDuplicate) {
				return nil, &sitedb.ErrValidation{
					Code:    "unique_violation",
					Message: fmt.Sprintf("record %d violates a unique constraint", index),
				}
			}
			if errors.Is(err, sitedb.ErrForeignKey) {
				return nil, &sitedb.ErrValidation{Code: "invalid_reference", Message: fmt.Sprintf("record %d references a missing object", index)}
			}
			return nil, err
		}
		out = append(out, record)
	}
	if hasFileFields(collection) {
		if err := sitedb.RefreshMediaRefCounts(ctx, tx, revision.Schema); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("content: commit records: %w", err)
	}
	s.audit(ctx, "content.records.upsert", siteID, model.AuditResultSuccess,
		fmt.Sprintf("%s: %d record(s)", collectionName, len(out)))
	return out, nil
}

func hasFileFields(collection *schemacontract.Collection) bool {
	for _, field := range collection.Fields {
		if field.Type == schemacontract.TypeFile {
			return true
		}
	}
	return false
}

// DeleteRecords removes a batch atomically. References block deletion.
func (s *Service) DeleteRecords(ctx context.Context, siteID, collectionName string, ids []string, confirm bool) error {
	if len(ids) == 0 {
		return &sitedb.ErrValidation{Code: "invalid_batch", Message: "at least one record id is required"}
	}
	if len(ids) > 100 {
		return &sitedb.ErrValidation{Code: "invalid_batch", Message: "at most 100 records per batch"}
	}
	if !confirm {
		return &sitedb.ErrValidation{Code: "confirmation_required", Message: "deletion requires confirm=true"}
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	revision, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return err
	}
	collection, ok := revision.Schema.Find(collectionName)
	if !ok {
		return ErrNotFound
	}

	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("content: begin delete transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if err := sitedb.Delete(ctx, tx, collection, id); err != nil {
			if errors.Is(err, sitedb.ErrNotFound) {
				return ErrNotFound
			}
			if errors.Is(err, sitedb.ErrForeignKey) {
				return &sitedb.ErrValidation{Code: "record_referenced", Message: "record is referenced by a relation"}
			}
			return err
		}
	}
	if hasFileFields(collection) {
		if err := sitedb.RefreshMediaRefCounts(ctx, tx, revision.Schema); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.audit(ctx, "content.records.delete", siteID, model.AuditResultSuccess,
		fmt.Sprintf("%s: %d record(s)", collectionName, len(ids)))
	return nil
}

// ListRecords returns management-visible records.
func (s *Service) ListRecords(ctx context.Context, siteID, collectionName string, query RecordQuery) ([]sitedb.Record, int, error) {
	revision, err := s.Schema(ctx, siteID)
	if err != nil {
		return nil, 0, err
	}
	collection, ok := revision.Schema.Find(collectionName)
	if !ok {
		return nil, revision.Revision, ErrNotFound
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return nil, revision.Revision, err
	}
	defer handle.Release()

	started := s.now()
	filters := make([]sitedb.Filter, 0, len(query.Filters))
	for name, raw := range query.Filters {
		field, ok := collection.Fields[name]
		if !ok {
			return nil, revision.Revision, &sitedb.ErrValidation{Code: "unknown_filter", Field: name, Message: "field is not declared"}
		}
		value, problem := schemacontract.ParseFilterValue(field, raw)
		if problem != nil {
			return nil, revision.Revision, &sitedb.ErrValidation{Code: problem.Code, Field: name, Message: problem.Message}
		}
		filters = append(filters, sitedb.Filter{Field: name, Value: value})
	}
	listQuery := sitedb.ListQuery{Filters: filters, Sort: query.Sort, Desc: query.Desc, Limit: query.Limit, Offset: query.Offset}
	if listQuery.Limit <= 0 {
		listQuery.Limit = 50
	}
	records, err := sitedb.List(ctx, handle.DB, collection, listQuery)
	s.observe(started, err != nil)
	if err != nil {
		return nil, revision.Revision, err
	}
	total, err := sitedb.Count(ctx, handle.DB, collection)
	if err != nil {
		return nil, revision.Revision, err
	}
	return records, total, nil
}

// RecordQuery is a management record listing request.
type RecordQuery struct {
	Filters map[string]string
	Sort    string
	Desc    bool
	Limit   int
	Offset  int
}

// GetRecord returns one record.
func (s *Service) GetRecord(ctx context.Context, siteID, collectionName, recordID string) (sitedb.Record, error) {
	revision, err := s.Schema(ctx, siteID)
	if err != nil {
		return sitedb.Record{}, err
	}
	collection, ok := revision.Schema.Find(collectionName)
	if !ok {
		return sitedb.Record{}, ErrNotFound
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return sitedb.Record{}, err
	}
	defer handle.Release()
	started := s.now()
	record, err := sitedb.Get(ctx, handle.DB, collection, recordID)
	s.observe(started, err != nil)
	if errors.Is(err, sitedb.ErrNotFound) {
		return sitedb.Record{}, ErrNotFound
	}
	return record, err
}

func newPlanID() string {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "plan_" + fmt.Sprint(time.Now().UnixNano())
	}
	return "plan_" + hex.EncodeToString(buffer)
}

func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// ValidationError is returned for invalid records.
type ValidationError = sitedb.ErrValidation

var _ = model.KindOwner
