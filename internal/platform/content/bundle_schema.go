package content

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// ErrSchemaConflict reports a bundle whose desired schema cannot be applied
// additively (ADR-0021 §2).
var ErrSchemaConflict = errors.New("content: bundle schema conflicts with the effective schema")

// SchemaConflictError carries the rejected changes.
type SchemaConflictError struct {
	Destructive  []schemacontract.Change
	BaseRevision int
}

func (e *SchemaConflictError) Error() string {
	return fmt.Sprintf("%s: %s", ErrSchemaConflict, describeDestructive(schemacontract.Diff{Destructive: e.Destructive}))
}

func (e *SchemaConflictError) Unwrap() error { return ErrSchemaConflict }

// ApplyBundleSchema applies the collections declaration carried by a bundle.
// Additive changes are applied immediately inside a durable journal; public
// access to new collections stays hidden until CompleteSchemaTransition
// (ADR-0018 §8, ADR-0021 §4).
func (s *Service) ApplyBundleSchema(ctx context.Context, siteID, deploymentID string, desiredBody []byte) error {
	desired, problems := schemacontract.Parse(desiredBody)
	if len(problems) > 0 {
		return problems
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return err
	}
	// One transition per site. A second one would rest its base schema on a
	// migration that is not finished yet, and aborting the first would then
	// restore a schema that predates both — erasing changes of a release
	// activated in between (review P1).
	if _, pending, err := sitedb.PendingJournal(ctx, handle.DB); err != nil {
		return err
	} else if pending {
		return fmt.Errorf("%w: another release is still applying its schema", ErrSchemaTransitionOpen)
	}
	diff := schemacontract.DiffSchemas(current.Schema, desired)
	if len(diff.AccessChanges) > 0 {
		return fmt.Errorf("%w: %s", ErrAccessChange, describeAccess(diff))
	}
	if !diff.Additive() {
		return &SchemaConflictError{Destructive: diff.Destructive, BaseRevision: current.Revision}
	}
	if diff.Empty() {
		return nil
	}

	baseEncoded, err := current.Schema.Encode()
	if err != nil {
		return err
	}
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("content: begin bundle schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := sitedb.ApplySchemaTx(ctx, tx, current.Schema, desired); err != nil {
		if errors.Is(err, sitedb.ErrDuplicate) {
			return &SchemaConflictError{
				Destructive: []schemacontract.Change{{Kind: schemacontract.ChangeTighten,
					Detail: "a unique index would be violated by existing records"}},
				BaseRevision: current.Revision,
			}
		}
		return err
	}
	now := s.now().UTC()
	next := current.Revision + 1
	encoded, err := desired.Encode()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ?, updated_at = ? WHERE id = 1`,
		next, string(encoded), formatTime(now)); err != nil {
		return fmt.Errorf("content: update schema revision: %w", err)
	}
	diffJSON, _ := json.Marshal(diff)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _revision_log (revision, applied_at, source, diff_json) VALUES (?, ?, 'bundle', ?)`,
		next, formatTime(now), string(diffJSON)); err != nil {
		return fmt.Errorf("content: record bundle revision: %w", err)
	}
	steps, _ := json.Marshal(map[string]any{
		"base_schema":     json.RawMessage(baseEncoded),
		"target_schema":   json.RawMessage(encoded),
		"base_revision":   current.Revision,
		"target_revision": next,
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _journal (id, release_id, base_revision, target_revision, state, steps, updated_at)
		 VALUES (?, ?, ?, ?, 'schema_applied', ?, ?)`,
		"jnl_"+deploymentID, deploymentID, current.Revision, next, string(steps), formatTime(now)); err != nil {
		return fmt.Errorf("content: write schema journal: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("content: commit bundle schema: %w", err)
	}
	s.logger.Info("bundle_schema_applied", "site_id", siteID, "deployment_id", deploymentID,
		"from_revision", current.Revision, "to_revision", next)
	return nil
}

// CompleteSchemaTransition marks the journal entry as finished so that the new
// revision becomes publicly visible.
func (s *Service) CompleteSchemaTransition(ctx context.Context, siteID, deploymentID string) error {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	_, err = handle.DB.ExecContext(ctx,
		`UPDATE _journal SET state = 'release_activated', updated_at = ? WHERE release_id = ? AND state = 'schema_applied'`,
		formatTime(s.now().UTC()), deploymentID)
	if err != nil {
		return fmt.Errorf("content: complete schema transition: %w", err)
	}
	return nil
}

// OpenSchemaJournals lists the deployment ids that own an open journal.
func (s *Service) OpenSchemaJournals(ctx context.Context, siteID string) ([]string, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	rows, err := handle.DB.QueryContext(ctx,
		`SELECT DISTINCT release_id FROM _journal WHERE state = 'schema_applied'`)
	if err != nil {
		return nil, fmt.Errorf("content: list schema journals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("content: scan schema journal: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AbandonOrphanJournals abandons the open journals of the given deployments.
//
// It is called for deployments that are terminal (failed) and therefore can
// never complete their own journal: without this, the guard that keeps schema
// changes out of an open transition would refuse every plan application for the
// site forever.
//
// Records are never lost: abandon keeps the created tables and columns, so data
// written through the transition survives; only its visibility reverts (A003-05).
func (s *Service) AbandonOrphanJournals(ctx context.Context, siteID string, deploymentIDs []string) ([]string, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	rows, err := handle.DB.QueryContext(ctx, `SELECT DISTINCT release_id FROM _journal WHERE state = 'schema_applied'`)
	if err != nil {
		handle.Release()
		return nil, fmt.Errorf("content: list schema journals: %w", err)
	}
	var releaseIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			handle.Release()
			return nil, fmt.Errorf("content: scan schema journal: %w", err)
		}
		releaseIDs = append(releaseIDs, id)
	}
	_ = rows.Close()
	handle.Release()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	wanted := make(map[string]struct{}, len(deploymentIDs))
	for _, id := range deploymentIDs {
		wanted[id] = struct{}{}
	}
	abandoned := make([]string, 0, len(releaseIDs))
	for _, id := range releaseIDs {
		if _, ok := wanted[id]; !ok {
			continue
		}
		if err := s.AbandonSchemaTransition(ctx, siteID, id); err != nil {
			return abandoned, err
		}
		abandoned = append(abandoned, id)
	}
	return abandoned, nil
}

// AbandonSchemaTransition restores the previous effective schema when a release
// never became active. Created tables/columns stay (they are additive and
// invisible to the public API), so the operation is safe to repeat.
func (s *Service) AbandonSchemaTransition(ctx context.Context, siteID, deploymentID string) error {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	var steps, state string
	var baseRevision, targetRevision int
	err = handle.DB.QueryRowContext(ctx,
		`SELECT state, steps, base_revision, target_revision FROM _journal WHERE release_id = ?`,
		deploymentID).Scan(&state, &steps, &baseRevision, &targetRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("content: read schema journal: %w", err)
	}
	if state == "release_activated" {
		return nil
	}
	var payload struct {
		BaseSchema json.RawMessage `json:"base_schema"`
	}
	if err := json.Unmarshal([]byte(steps), &payload); err != nil || len(payload.BaseSchema) == 0 {
		return nil
	}

	// Restore the pre-transition schema while keeping access changes that were
	// committed explicitly after it started (SetAccess is a separate, audited
	// revision). Writing the base schema wholesale silently reverted a
	// revocation the operator had already made and the read path honoured.
	restored, err := json.Marshal(payload.BaseSchema)
	if err != nil {
		return fmt.Errorf("content: decode base schema: %w", err)
	}
	var baseSchema schemacontract.Schema
	if err := json.Unmarshal(restored, &baseSchema); err != nil {
		return fmt.Errorf("content: decode base schema: %w", err)
	}
	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return fmt.Errorf("content: read current schema: %w", err)
	}
	schemacontract.CarryAccess(&baseSchema, current.Schema)
	encoded, err := baseSchema.Encode()
	if err != nil {
		return fmt.Errorf("content: encode restored schema: %w", err)
	}

	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("content: begin schema rollback: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UTC()
	// A rollback is a NEW revision, not a rewind. Reusing the base number let a
	// plan built before the aborted publish pass its base-revision check again
	// and re-apply its old declaration — including an access policy withdrawn
	// since (review P1). Revisions therefore only ever move forward.
	next := current.Revision + 1
	if _, err := tx.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ?, updated_at = ? WHERE id = 1`,
		next, string(encoded), formatTime(now)); err != nil {
		return fmt.Errorf("content: restore schema revision: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _revision_log (revision, applied_at, source, diff_json) VALUES (?, ?, 'recovery', ?)`,
		next, formatTime(now), fmt.Sprintf(`{"rolled_back_from":%d,"restored_from":%d}`, targetRevision, baseRevision)); err != nil {
		return fmt.Errorf("content: record schema rollback: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM _journal WHERE release_id = ?`, deploymentID); err != nil {
		return fmt.Errorf("content: clear schema journal: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("content: commit schema rollback: %w", err)
	}
	s.logger.Warn("bundle_schema_rolled_back", "site_id", siteID, "deployment_id", deploymentID,
		"from_revision", targetRevision, "to_revision", baseRevision)
	return nil
}

// CheckBundleSchema validates a bundle declaration against the effective schema
// without writing anything. Validation must only produce a plan; the schema is
// applied by publish (ADR-0021 §4).
func (s *Service) CheckBundleSchema(ctx context.Context, siteID string, desiredBody []byte) error {
	desired, problems := schemacontract.Parse(desiredBody)
	if len(problems) > 0 {
		return problems
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()
	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return err
	}
	diff := schemacontract.DiffSchemas(current.Schema, desired)
	switch {
	case len(diff.AccessChanges) > 0:
		return fmt.Errorf("%w: %s", ErrAccessChange, describeAccess(diff))
	case !diff.Additive():
		return &SchemaConflictError{Destructive: diff.Destructive, BaseRevision: current.Revision}
	}
	return nil
}
