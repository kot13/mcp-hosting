package sitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrNoIntegrations means the active release has no integrations declaration.
var ErrNoIntegrations = errors.New("sitedb: integrations are not active")

// ReleaseIntegrations is the stored integrations declaration of one release.
type ReleaseIntegrations struct {
	DeploymentID string
	Payload      []byte
	UpdatedAt    time.Time
}

// SetReleaseIntegrations stores backend/integrations.json for one immutable
// release. Activation still happens only when the release itself is activated.
func SetReleaseIntegrations(ctx context.Context, tx *sql.Tx, deploymentID string, payload []byte, now time.Time) error {
	if deploymentID == "" {
		return errors.New("sitedb: integrations require a release id")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO _release_integrations (deployment_id, integrations_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (deployment_id) DO UPDATE SET integrations_json = excluded.integrations_json,
		   updated_at = excluded.updated_at`,
		deploymentID, string(payload), formatTime(now))
	if err != nil {
		return fmt.Errorf("sitedb: write release integrations: %w", err)
	}
	return nil
}

type integrationRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// LoadReleaseIntegrations reads a declaration from a database or the caller's
// transaction snapshot.
func LoadReleaseIntegrations(ctx context.Context, q integrationRowQuerier, deploymentID string) (ReleaseIntegrations, error) {
	if deploymentID == "" {
		return ReleaseIntegrations{}, ErrNoIntegrations
	}
	var state ReleaseIntegrations
	var updatedAt string
	err := q.QueryRowContext(ctx,
		`SELECT deployment_id, integrations_json, updated_at FROM _release_integrations WHERE deployment_id = ?`,
		deploymentID).Scan(&state.DeploymentID, &state.Payload, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseIntegrations{}, ErrNoIntegrations
	}
	if err != nil {
		return ReleaseIntegrations{}, fmt.Errorf("sitedb: load release integrations: %w", err)
	}
	state.UpdatedAt, _ = time.Parse(timestampLayout, updatedAt)
	return state, nil
}
