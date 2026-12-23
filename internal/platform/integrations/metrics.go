package integrations

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"time"
)

// WriteMetrics reports the durable queue and current pool occupancy. A bounded
// scrape marks incomplete samples explicitly if a site's database is busy.
func (s *Service) WriteMetrics(ctx context.Context, w io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	s.slotsMu.Lock()
	running := s.running
	s.slotsMu.Unlock()
	fmt.Fprintf(w, "mcp_hosting_integration_slots_in_use %d\n", running)
	fmt.Fprintf(w, "mcp_hosting_integration_slots_capacity %d\n", s.cfg.Workers)

	var snapshot queueMetrics
	complete := 1
	after := ""
	for {
		siteIDs, err := s.cfg.Sites.ListSiteIDsAfter(ctx, after, sitesPerSweep)
		if err != nil {
			complete = 0
			break
		}
		for _, siteID := range siteIDs {
			if ctx.Err() != nil {
				complete = 0
				break
			}
			stats, err := s.readQueueMetrics(ctx, siteID)
			if err != nil {
				complete = 0
				continue
			}
			snapshot.merge(stats)
		}
		if len(siteIDs) < sitesPerSweep || ctx.Err() != nil {
			break
		}
		after = siteIDs[len(siteIDs)-1]
	}
	fmt.Fprintf(w, "mcp_hosting_integration_queue_scrape_complete %d\n", complete)
	for i, status := range []string{"pending", "running", "delivered", "failed"} {
		fmt.Fprintf(w, "mcp_hosting_integration_deliveries{status=%q} %d\n", status, snapshot.statuses[i])
	}
	for i, category := range []string{"configuration", "transport", "privacy", "other"} {
		fmt.Fprintf(w, "mcp_hosting_integration_delivery_errors{category=%q} %d\n", category, snapshot.errors[i])
	}
	now := s.cfg.Now()
	oldestAge, nextDelay := 0.0, 0.0
	if snapshot.oldest != "" {
		oldestAge = max(0, now.Sub(parseEventTime(snapshot.oldest)).Seconds())
	}
	if snapshot.next != "" {
		nextDelay = max(0, parseEventTime(snapshot.next).Sub(now).Seconds())
	}
	fmt.Fprintf(w, "mcp_hosting_integration_oldest_pending_seconds %g\n", oldestAge)
	fmt.Fprintf(w, "mcp_hosting_integration_next_attempt_seconds %g\n", nextDelay)
	fmt.Fprintf(w, "mcp_hosting_integration_retries_retained %d\n", snapshot.retries)
}

type queueMetrics struct {
	statuses [4]int64
	errors   [4]int64
	retries  int64
	oldest   string
	next     string
}

func (s *Service) readQueueMetrics(ctx context.Context, siteID string) (queueMetrics, error) {
	var stats queueMetrics
	var oldest, next sql.NullString
	err := s.inspectQueue(ctx, siteID, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `
		WITH deliveries AS (
			SELECT status, total_attempts, created_at, next_attempt_at,
			       CASE WHEN instr(last_error, ':') = 0 THEN last_error
			            ELSE substr(last_error, 1, instr(last_error, ':') - 1) END AS error_code
			FROM _integration_deliveries
		), categorized AS (
			SELECT *, CASE
				WHEN error_code = '' THEN ''
				WHEN error_code IN ('configuration_changed','configuration_unavailable','invalid_config','unknown_type',
				                    'secret_unavailable','email_unavailable','egress_forbidden','invalid_url') THEN 'configuration'
				WHEN error_code = 'pii_erased' THEN 'privacy'
				WHEN error_code GLOB 'smtp_*' OR error_code GLOB 'telegram_*' OR error_code GLOB 'webhook_*'
				     OR error_code IN ('timeout','network_error','dns_error','tls_error','email_error') THEN 'transport'
				ELSE 'other' END AS category
			FROM deliveries
		)
		SELECT COUNT(CASE WHEN status = 'pending' THEN 1 END),
		       COUNT(CASE WHEN status = 'running' THEN 1 END),
		       COUNT(CASE WHEN status = 'delivered' THEN 1 END),
		       COUNT(CASE WHEN status = 'failed' THEN 1 END),
		       COUNT(CASE WHEN category = 'configuration' THEN 1 END),
		       COUNT(CASE WHEN category = 'transport' THEN 1 END),
		       COUNT(CASE WHEN category = 'privacy' THEN 1 END),
		       COUNT(CASE WHEN category = 'other' THEN 1 END),
		       COALESCE(SUM(MAX(0, total_attempts - 1)), 0),
		       MIN(CASE WHEN status = 'pending' THEN created_at END),
		       MIN(CASE WHEN status = 'pending' THEN next_attempt_at END)
		FROM categorized`).Scan(&stats.statuses[0], &stats.statuses[1], &stats.statuses[2], &stats.statuses[3],
			&stats.errors[0], &stats.errors[1], &stats.errors[2], &stats.errors[3], &stats.retries, &oldest, &next)
	})
	stats.oldest, stats.next = oldest.String, next.String
	return stats, err
}

func (m *queueMetrics) merge(other queueMetrics) {
	for i := range m.statuses {
		m.statuses[i] += other.statuses[i]
		m.errors[i] += other.errors[i]
	}
	m.retries += other.retries
	if other.oldest != "" && (m.oldest == "" || other.oldest < m.oldest) {
		m.oldest = other.oldest
	}
	if other.next != "" && (m.next == "" || other.next < m.next) {
		m.next = other.next
	}
}
