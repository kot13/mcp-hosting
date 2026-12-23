package sitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrNoCommerce means the active release has no Commerce declaration.
var ErrNoCommerce = errors.New("sitedb: commerce is not active")

// ReleaseCommerce is a stored immutable release declaration.
type ReleaseCommerce struct {
	DeploymentID string
	Payload      []byte
	UpdatedAt    time.Time
}

// SetReleaseCommerce stores the Commerce declaration of one release.
func SetReleaseCommerce(ctx context.Context, tx *sql.Tx, deploymentID string, payload []byte, now time.Time) error {
	if deploymentID == "" {
		return errors.New("sitedb: commerce requires a release id")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO _release_commerce (deployment_id, commerce_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (deployment_id) DO UPDATE SET commerce_json = excluded.commerce_json,
		   updated_at = excluded.updated_at`,
		deploymentID, string(payload), formatTime(now))
	if err != nil {
		return fmt.Errorf("sitedb: write release commerce: %w", err)
	}
	return nil
}

// LoadReleaseCommerce reads one release's Commerce declaration.
func LoadReleaseCommerce(ctx context.Context, db *sql.DB, deploymentID string) (ReleaseCommerce, error) {
	if deploymentID == "" {
		return ReleaseCommerce{}, ErrNoCommerce
	}
	var state ReleaseCommerce
	var updatedAt string
	err := db.QueryRowContext(ctx,
		`SELECT deployment_id, commerce_json, updated_at FROM _release_commerce WHERE deployment_id = ?`,
		deploymentID).Scan(&state.DeploymentID, &state.Payload, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseCommerce{}, ErrNoCommerce
	}
	if err != nil {
		return ReleaseCommerce{}, fmt.Errorf("sitedb: load release commerce: %w", err)
	}
	state.UpdatedAt, _ = time.Parse(timestampLayout, updatedAt)
	return state, nil
}

// LoadCommerceForActive reads the declaration belonging to the site's current
// active deployment. The active pointer lives in the platform database; this
// call only trusts the supplied id, which the owner of that pointer obtained
// from the site record.
func LoadCommerceForActive(ctx context.Context, db *sql.DB, activeDeploymentID string) (ReleaseCommerce, error) {
	return LoadReleaseCommerce(ctx, db, activeDeploymentID)
}
