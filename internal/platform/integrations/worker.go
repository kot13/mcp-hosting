package integrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"sync"
	"time"
)

// ProcessStats describes one bounded sweep.
type ProcessStats struct {
	Claimed   int `json:"claimed"`
	Delivered int `json:"delivered"`
	Retried   int `json:"retried"`
	Failed    int `json:"failed"`
}

type deliveryTarget struct {
	siteID        string
	integrationID string
}

type claimedDelivery struct {
	deliveryTarget
	id         string
	leaseOwner string
	eventID    string
	attempts   int
}

// Run stops claiming on cancellation and drains active attempts until the
// shutdown grace expires. It joins them before returning to the server.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		drained := s.stopAccepting()
		timer := time.NewTimer(s.cfg.ShutdownGrace)
		defer timer.Stop()
		select {
		case <-drained:
		case <-timer.C:
			s.abortEgress()
			<-drained
		}
		close(done)
	}()

	for ctx.Err() == nil {
		err := s.dispatch(ctx, func(claim claimedDelivery) {
			go func() {
				defer s.release(claim.deliveryTarget)
				s.deliverClaimed(s.egressCtx, claim)
			}()
		})
		if err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("integration_sweep_failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-s.wake:
		}
	}

	<-done
}

// ProcessOnce runs one bounded sweep. The long-lived dispatcher can refill a
// freed slot immediately, whereas this entry point reports one sweep's results.
func (s *Service) ProcessOnce(ctx context.Context) (ProcessStats, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopAbort := context.AfterFunc(s.egressCtx, cancel)
	defer stopAbort()
	outcomes := make(chan deliveryOutcome, min(s.cfg.Workers, s.cfg.Batch))
	var running sync.WaitGroup
	err := s.dispatch(ctx, func(claim claimedDelivery) {
		running.Go(func() {
			defer s.release(claim.deliveryTarget)
			outcomes <- s.deliverClaimed(ctx, claim)
		})
	})
	running.Wait()
	close(outcomes)
	var stats ProcessStats
	for outcome := range outcomes {
		stats.Claimed++
		switch outcome {
		case outcomeDelivered:
			stats.Delivered++
		case outcomeRetried:
			stats.Retried++
		case outcomeFailed:
			stats.Failed++
		}
	}
	return stats, err
}

// Cap registry reconciliation separately from outgoing deliveries.
const sitesPerSweep = 32

func (s *Service) dispatch(ctx context.Context, launch func(claimedDelivery)) error {
	select {
	case s.dispatchGate <- struct{}{}:
		defer func() { <-s.dispatchGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	s.slotsMu.Lock()
	budget := min(s.cfg.Batch, s.cfg.Workers-s.running)
	stopping := s.stopping
	s.slotsMu.Unlock()
	if stopping || budget == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	scanLimit := min(s.cfg.Batch, sitesPerSweep)
	siteIDs, err := s.cfg.Sites.ListSiteIDsAfter(ctx, s.afterSite, scanLimit)
	if err == nil && len(siteIDs) == 0 && s.afterSite != "" {
		s.afterSite = ""
		siteIDs, err = s.cfg.Sites.ListSiteIDsAfter(ctx, "", scanLimit)
	}
	if err != nil {
		return err
	}

	for _, siteID := range siteIDs {
		if budget == 0 || ctx.Err() != nil {
			break
		}
		s.afterSite = siteID
		claims, err := s.claimSite(ctx, siteID, budget)
		if err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("integration_claim_failed", "site_id", siteID, "error", err.Error())
		}
		for _, claim := range claims {
			launch(claim)
		}
		budget -= len(claims)
	}
	return nil
}

func (s *Service) reserve(target deliveryTarget) bool {
	s.slotsMu.Lock()
	defer s.slotsMu.Unlock()
	if s.stopping || s.running >= s.cfg.Workers || s.siteSlots[target.siteID] >= s.cfg.PerSite ||
		s.targetSlots[target] >= s.cfg.PerIntegration {
		return false
	}
	s.running++
	s.siteSlots[target.siteID]++
	s.targetSlots[target]++
	return true
}

func (s *Service) stopAccepting() <-chan struct{} {
	s.slotsMu.Lock()
	defer s.slotsMu.Unlock()
	if !s.stopping {
		s.stopping = true
		if s.running == 0 {
			close(s.drained)
		}
	}
	return s.drained
}

func (s *Service) release(target deliveryTarget) {
	s.slotsMu.Lock()
	s.running--
	s.siteSlots[target.siteID]--
	if s.siteSlots[target.siteID] == 0 {
		delete(s.siteSlots, target.siteID)
	}
	s.targetSlots[target]--
	if s.targetSlots[target] == 0 {
		delete(s.targetSlots, target)
	}
	if s.stopping && s.running == 0 {
		close(s.drained)
	}
	s.slotsMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) claimSite(ctx context.Context, siteID string, budget int) ([]claimedDelivery, error) {
	s.slotsMu.Lock()
	remaining := min(budget, s.cfg.Workers-s.running, s.cfg.PerSite-s.siteSlots[siteID])
	active := map[string]int{}
	for target, count := range s.targetSlots {
		if target.siteID == siteID {
			active[target.integrationID] = count
		}
	}
	s.slotsMu.Unlock()
	if remaining == 0 {
		return nil, nil
	}

	now := s.cfg.Now().UTC()
	due, retentionDue, err := s.inspectSite(ctx, siteID, now)
	if err != nil || (!due && !retentionDue) {
		return nil, err
	}
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	if err := handle.WriteMu.LockContext(ctx); err != nil {
		return nil, err
	}
	if retentionDue {
		s.cleanupSiteLocked(ctx, handle.DB, now)
	}
	if due {
		err = s.failExhausted(ctx, handle.DB, now, remaining)
	}
	handle.WriteMu.Unlock()
	if err != nil || !due {
		return nil, err
	}
	inFlight, err := json.Marshal(active)
	if err != nil {
		return nil, err
	}
	nowText := eventTime(now)
	rows, err := handle.DB.QueryContext(ctx, `
		SELECT id, integration_id FROM (
			SELECT d.id, integration_id, next_attempt_at, created_at, COALESCE(a.value, 0) AS in_flight, ROW_NUMBER() OVER (
				PARTITION BY integration_id
				ORDER BY COALESCE(next_attempt_at, '') ASC, created_at ASC, d.id ASC
			) AS rn
			FROM _integration_deliveries AS d
			LEFT JOIN json_each(?) AS a ON a.key = integration_id
			WHERE attempts < ? AND ((status = 'pending' AND next_attempt_at <= ?)
			    OR (status = 'running' AND lease_until <= ?))
		)
		WHERE rn <= ? - in_flight
		ORDER BY rn ASC, COALESCE(next_attempt_at, '') ASC, created_at ASC, id ASC
		LIMIT ?`, string(inFlight), s.cfg.MaxAttempts, nowText, nowText, s.cfg.PerIntegration, remaining)
	if err != nil {
		return nil, err
	}
	var candidates []claimedDelivery
	for rows.Next() {
		c := claimedDelivery{deliveryTarget: deliveryTarget{siteID: siteID}}
		if err := rows.Scan(&c.id, &c.integrationID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var claimed []claimedDelivery
	if err := handle.WriteMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer handle.WriteMu.Unlock()
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		c.leaseOwner, err = randomID("lease_")
		if err != nil {
			return claimed, err
		}
		if !s.reserve(c.deliveryTarget) {
			continue
		}
		leaseUntil := eventTime(s.cfg.Now().Add(s.cfg.AttemptTimeout + 30*time.Second))
		err = handle.DB.QueryRowContext(ctx, `
			UPDATE _integration_deliveries
			SET status = 'running', lease_owner = ?, lease_until = ?, next_attempt_at = NULL,
			    attempts = attempts + 1, total_attempts = total_attempts + 1, updated_at = ?
			WHERE id = ? AND attempts < ? AND ((status = 'pending' AND next_attempt_at <= ?)
			    OR (status = 'running' AND lease_until <= ?))
			RETURNING event_id, attempts`,
			c.leaseOwner, leaseUntil, nowText, c.id, s.cfg.MaxAttempts, nowText, nowText).Scan(&c.eventID, &c.attempts)
		if err != nil {
			s.release(c.deliveryTarget)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return claimed, err
		}
		claimed = append(claimed, c)
	}
	return claimed, nil
}

type deliveryOutcome int

const (
	outcomeUnknown deliveryOutcome = iota
	outcomeDelivered
	outcomeRetried
	outcomeFailed
)

func (s *Service) deliverClaimed(parent context.Context, claim claimedDelivery) deliveryOutcome {
	ctx, cancel := context.WithTimeout(parent, s.cfg.AttemptTimeout)
	defer cancel()
	unlock, err := s.cfg.Manager.LockDelivery(ctx, claim.siteID)
	if err == nil {
		defer unlock()
		err = s.deliverLeased(ctx, claim)
	}
	if parent.Err() != nil || errors.Is(err, errLeaseLost) {
		// After cancellation the lease is the durable recovery path.
		return outcomeUnknown
	}
	if err == nil {
		if s.updateOutcome(parent, claim, "delivered", "", "", true, s.cfg.Now().UTC()) {
			return outcomeDelivered
		}
		return outcomeUnknown
	}
	if ctx.Err() == context.DeadlineExceeded {
		err = ctx.Err()
	}
	return s.failClaimed(parent, claim, classifiable(err))
}

var errLeaseLost = errors.New("integrations: delivery lease lost")

func (s *Service) deliverLeased(ctx context.Context, claim claimedDelivery) error {
	site, err := s.cfg.Sites.GetSite(ctx, claim.siteID)
	if err != nil {
		return transient("configuration_unavailable", "active release could not be read")
	}
	// Re-read the payload under the dispatch lock. Redaction may have revoked
	// this lease after claim, and publication may have changed the active release.
	handle, err := s.cfg.Manager.Acquire(ctx, claim.siteID)
	if err != nil {
		return transient("delivery_unavailable", "delivery could not be read")
	}
	var eventType, fingerprint, payload string
	err = handle.DB.QueryRowContext(ctx, `
		SELECT event_type, config_fingerprint, payload FROM _integration_deliveries
		WHERE id = ? AND status = 'running' AND lease_owner = ? AND lease_until > ?`,
		claim.id, claim.leaseOwner, eventTime(s.cfg.Now())).Scan(&eventType, &fingerprint, &payload)
	handle.Release()
	if errors.Is(err, sql.ErrNoRows) {
		return errLeaseLost
	}
	if err != nil {
		return transient("delivery_unavailable", "delivery could not be read")
	}
	declaration, err := s.Definition(ctx, claim.siteID, site.ActiveDeploymentID)
	if err != nil {
		if errors.Is(err, ErrNotActive) || errors.Is(err, ErrInvalidDeclaration) {
			return permanent("configuration_changed", "active integration configuration is unavailable")
		}
		return transient("configuration_unavailable", "active integration configuration could not be read")
	}
	entry, ok := declaration.Find(claim.integrationID)
	if !ok || !entry.HasEvent(eventType) {
		return permanent("configuration_changed", "integration is no longer subscribed to this event")
	}
	_, currentFingerprint := entry.Snapshot()
	if currentFingerprint == "" || currentFingerprint != fingerprint {
		return permanent("configuration_changed", "integration configuration changed; explicit retry is required")
	}
	resolved, err := s.resolveEntryConfig(ctx, claim.siteID, entry)
	if err != nil {
		if errors.Is(err, ErrSecretUnavailable) {
			return permanent("secret_unavailable", "secret reference is unavailable")
		}
		var delivery *DeliveryError
		if errors.As(err, &delivery) {
			return delivery
		}
		return permanent("invalid_config", "integration configuration is invalid")
	}
	adapter := s.adapters[entry.Type]
	if adapter == nil {
		return permanent("unknown_type", "adapter type is unavailable")
	}
	if err := adapter.Validate(resolved); err != nil {
		return permanent(validationErrorCode(err), "integration configuration is invalid")
	}
	var event Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return permanent("invalid_event", "stored event envelope is invalid")
	}
	event.Raw = []byte(payload)
	if err := ctx.Err(); err != nil {
		return err
	}
	return adapter.Deliver(ctx, event, resolved)
}

func (s *Service) failClaimed(ctx context.Context, claim claimedDelivery, delivery *DeliveryError) deliveryOutcome {
	now := s.cfg.Now().UTC()
	if delivery == nil {
		delivery = transient("delivery_error", "external delivery failed")
	}
	if delivery.Retryable && claim.attempts < s.cfg.MaxAttempts {
		delay := s.retryDelay(claim.attempts, claim.eventID)
		if delivery.RetryAfter > delay {
			delay = delivery.RetryAfter
		}
		if delay > s.cfg.RetryMax {
			delay = s.cfg.RetryMax
		}
		next := eventTime(now.Add(delay))
		if s.updateOutcome(ctx, claim, "pending", next, truncateText(delivery.safeMessage(), 500), false, now) {
			return outcomeRetried
		}
		return outcomeUnknown
	}
	if s.updateOutcome(ctx, claim, "failed", "", truncateText(delivery.safeMessage(), 500), false, now) {
		return outcomeFailed
	}
	return outcomeUnknown
}

// updateOutcome applies a status transition only while this worker still owns
// the lease. A stale worker therefore cannot overwrite a reclaimed attempt.
func (s *Service) updateOutcome(ctx context.Context, claim claimedDelivery, status, next, lastError string, clearPayload bool, now time.Time) bool {
	finalizeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	handle, err := s.cfg.Manager.Acquire(finalizeCtx, claim.siteID)
	if err != nil {
		return false
	}
	defer handle.Release()
	if err := handle.WriteMu.LockContext(finalizeCtx); err != nil {
		return false
	}
	defer handle.WriteMu.Unlock()
	var result sql.Result
	if clearPayload {
		result, err = handle.DB.ExecContext(finalizeCtx,
			`UPDATE _integration_deliveries
			 SET status = ?, next_attempt_at = NULL, last_error = '', lease_owner = NULL,
			     lease_until = NULL, payload = '', config_snapshot = '', finished_at = ?, updated_at = ?
			 WHERE id = ? AND lease_owner = ? AND status = 'running' AND lease_until > ?`,
			status, eventTime(now), eventTime(now), claim.id, claim.leaseOwner, eventTime(now))
	} else {
		result, err = handle.DB.ExecContext(finalizeCtx,
			`UPDATE _integration_deliveries
			 SET status = ?, next_attempt_at = ?, last_error = ?, lease_owner = NULL,
			     lease_until = NULL, finished_at = CASE WHEN ? = 'failed' THEN ? ELSE NULL END,
			     updated_at = ?
			 WHERE id = ? AND lease_owner = ? AND status = 'running' AND lease_until > ?`,
			status, nullableText(next), lastError, status, eventTime(now), eventTime(now),
			claim.id, claim.leaseOwner, eventTime(now))
	}
	if err != nil {
		return false
	}
	affected, _ := result.RowsAffected()
	return affected == 1
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Service) retryDelay(attempts int, eventID string) time.Duration {
	shift := attempts - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 20 {
		shift = 20
	}
	factor := time.Duration(1 << shift)
	delay := s.cfg.RetryMax
	if factor <= delay/s.cfg.RetryBase {
		delay = s.cfg.RetryBase * factor
	}
	// Deterministic bounded jitter makes the retry time less synchronized while
	// keeping each event id's schedule reproducible in tests.
	h := fnv.New32a()
	_, _ = h.Write([]byte(eventID))
	percent := int(h.Sum32()%21) - 10
	delay = delay * time.Duration(100+percent) / 100
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if delay > s.cfg.RetryMax {
		delay = s.cfg.RetryMax
	}
	return delay
}

func truncateText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func (s *Service) failExhausted(ctx context.Context, db *sql.DB, now time.Time, limit int) error {
	nowText := eventTime(now)
	_, err := db.ExecContext(ctx, `
		UPDATE _integration_deliveries
		SET status = 'failed', next_attempt_at = NULL, lease_owner = NULL, lease_until = NULL,
		    last_error = 'attempts_exhausted: delivery outcome is unknown or the retry limit was reached',
		    updated_at = ?, finished_at = ?
		WHERE id IN (
			SELECT id FROM _integration_deliveries
			WHERE attempts >= ? AND ((status = 'pending' AND next_attempt_at <= ?)
			    OR (status = 'running' AND lease_until <= ?))
			ORDER BY COALESCE(next_attempt_at, lease_until), id LIMIT ?
		)`, nowText, nowText, s.cfg.MaxAttempts, nowText, nowText, limit)
	return err
}

func (s *Service) cleanupSiteLocked(ctx context.Context, db *sql.DB, now time.Time) {
	// The delivered policy clears payload on success; retention only removes
	// terminal metadata. Pending and running rows are never age-pruned.
	for status, retention := range map[string]time.Duration{
		"delivered": s.cfg.RetentionDelivered, "failed": s.cfg.RetentionFailed,
	} {
		_, _ = db.ExecContext(ctx, `DELETE FROM _integration_deliveries WHERE id IN (
			SELECT id FROM _integration_deliveries WHERE status = ? AND finished_at < ?
			ORDER BY finished_at LIMIT ?)`, status, eventTime(now.Add(-retention)), s.cfg.Batch)
	}
}
