package integrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"mcp-hosting/internal/platform/sitedb"
)

type RetryPreview struct {
	Delivery  DeliverySummary
	Target    TargetSnapshot
	Token     string
	ExpiresAt time.Time
}

// PrepareRetry shows the target that would receive the saved event.
func (s *Service) PrepareRetry(ctx context.Context, siteID, deliveryID, principalID string) (RetryPreview, error) {
	site, err := s.cfg.Sites.GetSite(ctx, siteID)
	if err != nil {
		return RetryPreview{}, err
	}
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return RetryPreview{}, err
	}
	defer handle.Release()
	delivery, err := getDelivery(ctx, handle.DB, deliveryID)
	if err != nil {
		return RetryPreview{}, err
	}
	entry, err := retryTarget(ctx, handle.DB, site.ActiveDeploymentID, delivery)
	if err != nil {
		return RetryPreview{}, err
	}
	_, fingerprint := entry.Snapshot()
	token, expires, err := s.issueIntegrationConfirmation(principalID, siteID, "retry", delivery.ID, retryBinding(delivery, fingerprint))
	if err != nil {
		return RetryPreview{}, err
	}
	return RetryPreview{
		Delivery: delivery,
		Target:   TargetSnapshot{Type: entry.Type, Events: entry.Events, Config: entry.Config},
		Token:    token, ExpiresAt: expires,
	}, nil
}

func retryTarget(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, deploymentID string, delivery DeliverySummary) (Entry, error) {
	if delivery.Status != "failed" {
		return Entry{}, ErrDeliveryNotRetryable
	}
	state, err := sitedb.LoadReleaseIntegrations(ctx, db, deploymentID)
	if errors.Is(err, sitedb.ErrNoIntegrations) {
		return Entry{}, ErrConfigurationChanged
	}
	if err != nil {
		return Entry{}, err
	}
	declaration, problems := Parse(state.Payload)
	if len(problems) > 0 {
		return Entry{}, ErrConfigurationChanged
	}
	entry, ok := declaration.Find(delivery.IntegrationID)
	if !ok || !entry.HasEvent(delivery.EventType) {
		return Entry{}, ErrConfigurationChanged
	}
	return entry, nil
}

func retryBinding(delivery DeliverySummary, fingerprint string) string {
	binding, _ := json.Marshal(struct {
		EventID       string
		TotalAttempts int
		RetryRound    int
		UpdatedAt     string
		LastError     string
		Fingerprint   string
	}{delivery.EventID, delivery.TotalAttempts, delivery.RetryRound, delivery.UpdatedAt, delivery.LastError, fingerprint})
	return string(binding)
}

// RetryDelivery explicitly requeues one terminal failed delivery. It keeps the
// event id and payload, refreshes the target from the active configuration and
// starts a new attempt series (FR-347).
func (s *Service) RetryDelivery(ctx context.Context, siteID string, deliveryID, principalID, token string) (DeliverySummary, error) {
	unlock, err := s.cfg.Manager.LockSchemaChange(ctx, siteID)
	if err != nil {
		return DeliverySummary{}, err
	}
	defer unlock()
	site, err := s.cfg.Sites.GetSite(ctx, siteID)
	if err != nil {
		return DeliverySummary{}, err
	}
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return DeliverySummary{}, err
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return DeliverySummary{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := getDelivery(ctx, tx, deliveryID)
	if err != nil {
		return DeliverySummary{}, err
	}
	entry, err := retryTarget(ctx, tx, site.ActiveDeploymentID, current)
	if err != nil {
		return DeliverySummary{}, err
	}
	snapshot, fingerprint := entry.Snapshot()
	// Verify the approved target and failed attempt series while publication
	// and delivery writes are excluded. There is no gap before the rebind.
	if err := s.verifyIntegrationConfirmation(token, principalID, siteID, "retry", current.ID, retryBinding(current, fingerprint)); err != nil {
		return DeliverySummary{}, err
	}
	now := eventTime(s.cfg.Now().UTC())
	result, err := tx.ExecContext(ctx,
		`UPDATE _integration_deliveries
		 SET status = 'pending', attempts = 0, retry_round = retry_round + 1,
		     next_attempt_at = ?, last_error = '', lease_owner = NULL, lease_until = NULL,
		     finished_at = NULL, integration_type = ?, config_snapshot = ?,
		     config_fingerprint = ?, updated_at = ?
		WHERE id = ? AND status = 'failed' AND total_attempts = ? AND retry_round = ? AND updated_at = ? AND last_error = ?`,
		now, entry.Type, snapshot, fingerprint, now, current.ID, current.TotalAttempts, current.RetryRound, current.UpdatedAt, current.LastError)
	if err != nil {
		return DeliverySummary{}, err
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return DeliverySummary{}, ErrDeliveryNotRetryable
	}
	updated, err := getDelivery(ctx, tx, current.ID)
	if err != nil {
		return DeliverySummary{}, err
	}
	if err := tx.Commit(); err != nil {
		return DeliverySummary{}, err
	}
	return updated, nil
}
