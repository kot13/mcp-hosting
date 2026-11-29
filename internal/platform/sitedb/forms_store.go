package sitedb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"mcp-hosting/internal/platform/schemacontract"
)

// ErrNoForms means the active release has no forms declaration.
var ErrNoForms = errors.New("sitedb: no forms are active")

// FormState is the effective forms declaration of a site.
type FormState struct {
	DeploymentID string
	Payload      []byte
	UpdatedAt    time.Time
}

// SetReleaseForms records the forms declaration OF A RELEASE. The public form
// set is derived from the active release, so a declaration written by a publish
// that never activates is never served (review P1).
func SetReleaseForms(ctx context.Context, tx *sql.Tx, deploymentID string, payload []byte, now time.Time) error {
	if deploymentID == "" {
		return errors.New("sitedb: forms require a release id")
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _release_forms (deployment_id, forms_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (deployment_id) DO UPDATE SET forms_json = excluded.forms_json,
		   updated_at = excluded.updated_at`,
		deploymentID, string(payload), formatTime(now)); err != nil {
		return fmt.Errorf("sitedb: write release forms: %w", err)
	}
	return nil
}

// LoadReleaseForms reads the forms declaration of one release.
func LoadReleaseForms(ctx context.Context, db *sql.DB, deploymentID string) (FormState, error) {
	if deploymentID == "" {
		return FormState{}, ErrNoForms
	}
	var state FormState
	var updatedAt string
	err := db.QueryRowContext(ctx,
		`SELECT deployment_id, forms_json, updated_at FROM _release_forms WHERE deployment_id = ?`,
		deploymentID).Scan(&state.DeploymentID, &state.Payload, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return FormState{}, ErrNoForms
	}
	if err != nil {
		return FormState{}, fmt.Errorf("sitedb: load release forms: %w", err)
	}
	state.UpdatedAt, _ = time.Parse(timestampLayout, updatedAt)
	return state, nil
}

// DeleteReleaseForms forgets a release's declaration.
func DeleteReleaseForms(ctx context.Context, tx *sql.Tx, deploymentID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM _release_forms WHERE deployment_id = ?`, deploymentID); err != nil {
		return fmt.Errorf("sitedb: delete release forms: %w", err)
	}
	return nil
}

// SetForms replaces the effective forms declaration.
//
// Deprecated for new code: it is what an older release wrote. Loading prefers
// the active release's own declaration (LoadFormsForActive).
func SetForms(ctx context.Context, tx *sql.Tx, deploymentID string, payload []byte, now time.Time) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _forms (id, deployment_id, forms_json, updated_at) VALUES (1, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET deployment_id = excluded.deployment_id,
		   forms_json = excluded.forms_json, updated_at = excluded.updated_at`,
		deploymentID, string(payload), formatTime(now)); err != nil {
		return fmt.Errorf("sitedb: write forms: %w", err)
	}
	return nil
}

// LoadFormsForActive reads the forms declaration of the site's active release.
//
// The public form set follows the active release, which is the only definition
// a visitor can be served: forms applied by a publish that never activated (or
// by a rejected rollback) must not appear. A data directory written by an older
// version has no per-release rows, so the legacy row is the fallback.
// The active release id lives in the platform database, so the caller supplies
// it; the site database only stores the per-release declarations.
func LoadFormsForActive(ctx context.Context, db *sql.DB, activeDeploymentID string) (FormState, error) {
	if state, err := LoadReleaseForms(ctx, db, activeDeploymentID); err == nil {
		return state, nil
	} else if !errors.Is(err, ErrNoForms) {
		return FormState{}, err
	}
	return LoadForms(ctx, db)
}

// LoadForms reads the legacy effective forms declaration.
func LoadForms(ctx context.Context, db *sql.DB) (FormState, error) {
	var state FormState
	var updatedAt string
	err := db.QueryRowContext(ctx,
		`SELECT deployment_id, forms_json, updated_at FROM _forms WHERE id = 1`).
		Scan(&state.DeploymentID, &state.Payload, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return FormState{}, ErrNoForms
	}
	if err != nil {
		return FormState{}, fmt.Errorf("sitedb: load forms: %w", err)
	}
	state.UpdatedAt, _ = time.Parse(timestampLayout, updatedAt)
	return state, nil
}

// Submission is the durable result of a form submission.
type Submission struct {
	ID        string
	RecordID  string
	Form      string
	CreatedAt time.Time
}

// InsertSubmission writes the record, the idempotency row and the outbox event
// in one transaction (FR-085, FR-088). It returns the existing submission when
// the same key and payload hash were already stored.
func (h *Handle) InsertSubmission(ctx context.Context, collection *schemacontract.Collection,
	fields map[string]json.RawMessage, scope, key, requestHash, formName string, notify bool, now time.Time) (Submission, bool, error) {
	h.WriteMu.Lock()
	defer h.WriteMu.Unlock()

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		return Submission{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var idempotencyBytes int64
	if key != "" {
		var submissionID, createdAt string
		err := tx.QueryRowContext(ctx,
			`SELECT submission_id, created_at FROM _form_idempotency WHERE scope = ? AND key = ? AND request_hash = ?`,
			scope, key, requestHash).Scan(&submissionID, &createdAt)
		switch {
		case err == nil:
			created, _ := time.Parse(timestampLayout, createdAt)
			return Submission{ID: submissionID, Form: formName, CreatedAt: created}, true, nil
		case !errors.Is(err, sql.ErrNoRows):
			return Submission{}, false, err
		}
		var existing int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM _form_idempotency WHERE scope = ? AND key = ?`, scope, key).Scan(&existing); err != nil {
			return Submission{}, false, err
		}
		if existing > 0 {
			return Submission{}, false, ErrDuplicate
		}
		idempotencyBytes = int64(len(scope) + len(key) + len(requestHash))
	}

	var pageSize int64
	if err := tx.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return Submission{}, false, err
	}
	reserve := submissionWriteReserve(collection, fields, pageSize, idempotencyBytes, notify)
	if err := h.manager.CheckQuota(h.SiteID, reserve); err != nil {
		return Submission{}, false, err
	}

	record, err := Upsert(ctx, tx, collection, UpsertInput{Fields: fields, CreateOnly: true}, now)
	if err != nil {
		return Submission{}, false, err
	}
	submission := Submission{ID: "sub_" + record.ID, RecordID: record.ID, Form: formName, CreatedAt: now}
	if key != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _form_idempotency (scope, key, request_hash, submission_id, created_at) VALUES (?, ?, ?, ?, ?)`,
			scope, key, requestHash, submission.ID, formatTime(now)); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return Submission{}, false, ErrDuplicate
			}
			return Submission{}, false, err
		}
	}
	if notify {
		payload, _ := json.Marshal(map[string]string{
			"submission_id": submission.ID, "form": formName,
			"collection": collection.Name, "record_id": record.ID,
		})
		eventID, err := randomID("evt_")
		if err != nil {
			return Submission{}, false, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _outbox (id, event_type, payload_json, status, attempts, available_at, created_at, updated_at)
			 VALUES (?, 'form.submitted', ?, 'pending', 0, ?, ?, ?)`,
			eventID, string(payload), formatTime(now), formatTime(now), formatTime(now)); err != nil {
			return Submission{}, false, err
		}
	}
	var pages int64
	if err := tx.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return Submission{}, false, err
	}
	if pages*pageSize > h.manager.QuotaBytes() {
		return Submission{}, false, ErrQuotaExceeded
	}
	if err := h.manager.CheckQuota(h.SiteID, 0); err != nil {
		return Submission{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Submission{}, false, err
	}
	return submission, false, nil
}

func submissionWriteReserve(collection *schemacontract.Collection, fields map[string]json.RawMessage, pageSize, idempotencyBytes int64, notify bool) int64 {
	// Reserve space for the row and its primary-key index, optional secondary
	// indexes, and the service tables and indexes written by the transaction.
	trees := int64(2)
	payload := int64(256)
	for name, field := range collection.Fields {
		value, supplied := fields[name]
		if !supplied {
			value = field.Default
		}
		fieldBytes := int64(len(value) + 16)
		payload += fieldBytes
		if field.Index || field.Unique {
			trees++
			payload += fieldBytes + 64
		}
	}
	if idempotencyBytes > 0 {
		trees += 2
		payload += 2*idempotencyBytes + 256
	}
	if notify {
		trees += 2
		payload += 1024
	}
	// Budget pages for B-tree changes, overflow and WAL frames. WAL pages
	// can coexist with their copies in the main file during a checkpoint.
	const walFrameHeader = 24
	pages := 3*trees + (payload+pageSize-1)/pageSize
	return pages*(2*pageSize+walFrameHeader) + 32 // WAL file header
}

// OutboxEvent is one pending notification.
type OutboxEvent struct {
	ID          string
	Type        string
	Payload     string
	Attempts    int
	AvailableAt time.Time
	CreatedAt   time.Time
}

// PendingOutbox returns due events, oldest first.
func PendingOutbox(ctx context.Context, db *sql.DB, limit int, now time.Time) ([]OutboxEvent, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, event_type, payload_json, attempts, available_at, created_at
		 FROM _outbox WHERE status = 'pending' AND available_at <= ? ORDER BY created_at LIMIT ?`,
		formatTime(now), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OutboxEvent
	for rows.Next() {
		var event OutboxEvent
		var available, created string
		if err := rows.Scan(&event.ID, &event.Type, &event.Payload, &event.Attempts, &available, &created); err != nil {
			return nil, err
		}
		event.AvailableAt, _ = time.Parse(timestampLayout, available)
		event.CreatedAt, _ = time.Parse(timestampLayout, created)
		out = append(out, event)
	}
	return out, rows.Err()
}

// MarkOutboxSent finishes an event.
func MarkOutboxSent(ctx context.Context, db *sql.DB, id string, now time.Time) error {
	_, err := db.ExecContext(ctx,
		`UPDATE _outbox SET status = 'sent', updated_at = ? WHERE id = ?`, formatTime(now), id)
	return err
}

// MarkOutboxRetry schedules a retry with backoff.
func MarkOutboxRetry(ctx context.Context, db *sql.DB, id, reason string, attempts int, availableAt, now time.Time) error {
	status := "pending"
	if attempts >= 8 {
		status = "failed"
	}
	_, err := db.ExecContext(ctx,
		`UPDATE _outbox SET status = ?, attempts = ?, last_error = ?, available_at = ?, updated_at = ? WHERE id = ?`,
		status, attempts, truncate(reason, 500), formatTime(availableAt), formatTime(now), id)
	return err
}

// DisablePendingOutbox marks queued notifications as disabled when no SMTP
// transport is configured; the submission itself stays accepted (FR-089).
func DisablePendingOutbox(ctx context.Context, db *sql.DB, now time.Time) (int64, error) {
	result, err := db.ExecContext(ctx,
		`UPDATE _outbox SET status = 'disabled', updated_at = ? WHERE status = 'pending'`, formatTime(now))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func randomID(prefix string) (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return prefix + strings.ToLower(base64.RawURLEncoding.EncodeToString(buffer)), nil
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
