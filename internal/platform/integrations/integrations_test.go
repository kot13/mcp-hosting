package integrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

const integrationTestConfig = `{
  "schema_version": 1,
  "integrations": [
    {"id":"manager_email","type":"email","events":["form.submitted"],"config":{"to":["orders@example.com"]}},
    {"id":"second_email","type":"email","events":["form.submitted"],"config":{"to":["second@example.com"]}}
  ]
}`

type fakeMailer struct {
	mu     sync.Mutex
	fail   bool
	sends  int
	to     []string
	bodies []string
}

func (m *fakeMailer) Send(_ context.Context, to, _ string, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return fmt.Errorf("smtp unavailable")
	}
	m.sends++
	m.to = append(m.to, to)
	m.bodies = append(m.bodies, body)
	return nil
}

type testSites []model.Site

func (s testSites) ListSiteIDsAfter(_ context.Context, after string, limit int) ([]string, error) {
	var ids []string
	for _, site := range s {
		if site.ID > after {
			ids = append(ids, site.ID)
		}
	}
	slices.Sort(ids)
	return ids[:min(len(ids), limit)], nil
}
func (s testSites) GetSite(_ context.Context, id string) (model.Site, error) {
	for _, site := range s {
		if site.ID == id {
			return site, nil
		}
	}
	return model.Site{}, sitedb.ErrNotFound
}

func setupIntegrationDB(t *testing.T, config string) (*sitedb.Manager, string, string, time.Time) {
	t.Helper()
	m, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), QuotaBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	h, err := m.Acquire(context.Background(), "site_a")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	h.WriteMu.Lock()
	tx, err := h.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := sitedb.SetReleaseIntegrations(context.Background(), tx, "dep_a", []byte(config), now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	h.WriteMu.Unlock()
	return m, "site_a", "dep_a", now
}

func enqueueFormEvent(t *testing.T, m *sitedb.Manager, siteID, deploymentID string, now time.Time) string {
	t.Helper()
	h, err := m.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	h.WriteMu.Lock()
	defer h.WriteMu.Unlock()
	tx, err := h.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"form_name": "contact", "submission_id": "sub_a", "record_id": "rec_a", "values": map[string]any{"name": "Ada"}}
	result, err := EnqueueTx(context.Background(), tx, siteID, deploymentID, EventFormSubmitted, data, "sub_a", now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if result.EventID == "" {
		t.Fatal("empty event id")
	}
	return result.EventID
}

func makeService(t *testing.T, m *sitedb.Manager, mailer Mailer, now *time.Time, maxAttempts int) *Service {
	t.Helper()
	s, err := New(ServiceConfig{
		Manager: m, Sites: testSites{{ID: "site_a", ActiveDeploymentID: "dep_a"}},
		Mailer: mailer, Now: func() time.Time { return *now },
		ConfirmationKey: []byte(strings.Repeat("x", 32)), ConfirmationTTL: time.Minute,
		Workers: 2, PerIntegration: 1, MaxAttempts: maxAttempts,
		RetryBase: time.Second, RetryMax: time.Minute, AttemptTimeout: 2 * time.Second,
		RetentionDelivered: 24 * time.Hour, RetentionFailed: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEnqueueOneEventPerIntegrationAndDelivery(t *testing.T) {
	m, siteID, depID, now := setupIntegrationDB(t, integrationTestConfig)
	eventID := enqueueFormEvent(t, m, siteID, depID, now)
	h, _ := m.Acquire(context.Background(), siteID)
	defer h.Release()
	rows, err := h.DB.Query(`SELECT event_id, integration_id, status, attempts FROM _integration_deliveries ORDER BY integration_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var eid, iid, status string
		var attempts int
		if err := rows.Scan(&eid, &iid, &status, &attempts); err != nil {
			t.Fatal(err)
		}
		if eid != eventID || status != "pending" || attempts != 0 {
			t.Fatalf("bad enqueue: %s %s %s %d", eid, iid, status, attempts)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("deliveries = %d, want 2", count)
	}
}

func TestWorkerDeliversAndClearsPayload(t *testing.T) {
	m, _, _, now := setupIntegrationDB(t, integrationTestConfig)
	mailer := &fakeMailer{}
	s := makeService(t, m, mailer, &now, 3)
	eventID := enqueueFormEvent(t, m, "site_a", "dep_a", now)
	stats, err := s.ProcessOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Claimed != 2 || stats.Delivered != 2 {
		t.Fatalf("stats=%+v", stats)
	}
	if mailer.sends != 2 {
		t.Fatalf("mail sends=%d", mailer.sends)
	}
	if !strings.Contains(mailer.bodies[0], eventID) {
		t.Fatal("delivered body misses event id")
	}
	h, _ := m.Acquire(context.Background(), "site_a")
	defer h.Release()
	var payload string
	var status string
	var count int
	if err := h.DB.QueryRow(`SELECT payload,status FROM _integration_deliveries WHERE event_id=? LIMIT 1`, eventID).Scan(&payload, &status); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || payload != "" {
		t.Fatalf("after delivery: status=%s payload=%q", status, payload)
	}
	_ = h.DB.QueryRow(`SELECT COUNT(*) FROM _integration_deliveries WHERE event_id=?`, eventID).Scan(&count)
	if count != 2 {
		t.Fatalf("count=%d", count)
	}
}

func TestWorkerRetriesThenFailsAndManualRetryKeepsEventID(t *testing.T) {
	m, _, _, now := setupIntegrationDB(t, `{"schema_version":1,"integrations":[{"id":"manager_email","type":"email","events":["form.submitted"],"config":{"to":["orders@example.com"]}}]}`)
	mailer := &fakeMailer{fail: true}
	s := makeService(t, m, mailer, &now, 1)
	eventID := enqueueFormEvent(t, m, "site_a", "dep_a", now)
	stats, _ := s.ProcessOnce(context.Background())
	if stats.Failed != 1 {
		t.Fatalf("stats=%+v", stats)
	}
	h, _ := m.Acquire(context.Background(), "site_a")
	defer h.Release()
	var did, status string
	var attempts, total int
	if err := h.DB.QueryRow(`SELECT id,status,attempts,total_attempts FROM _integration_deliveries`).Scan(&did, &status, &attempts, &total); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || attempts != 1 {
		t.Fatalf("status=%s attempts=%d", status, attempts)
	}
	mailer.mu.Lock()
	mailer.fail = false
	mailer.mu.Unlock()
	failed, err := s.GetDelivery(context.Background(), "site_a", did)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := s.PrepareRetry(t.Context(), "site_a", failed.ID, "test-operator")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.RetryDelivery(t.Context(), "site_a", failed.ID, "test-operator", preview.Token)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != "pending" || updated.EventID != eventID {
		t.Fatalf("retry state=%+v", updated)
	}
	stats, _ = s.ProcessOnce(context.Background())
	if stats.Delivered != 1 {
		t.Fatalf("stats=%+v", stats)
	}
	var eid string
	_ = h.DB.QueryRow(`SELECT event_id FROM _integration_deliveries WHERE id=?`, did).Scan(&eid)
	if eid != eventID {
		t.Fatal("event id changed")
	}
}

func TestConfigChangeStopsAutomaticEgressUntilManualRetry(t *testing.T) {
	m, _, _, now := setupIntegrationDB(t, `{"schema_version":1,"integrations":[{"id":"manager_email","type":"email","events":["form.submitted"],"config":{"to":["old@example.com"]}}]}`)
	mailer := &fakeMailer{}
	s := makeService(t, m, mailer, &now, 3)
	enqueueFormEvent(t, m, "site_a", "dep_a", now)
	// Publish a new release that changes the recipient.
	h, _ := m.Acquire(context.Background(), "site_a")
	tx, _ := h.DB.BeginTx(context.Background(), nil)
	if err := sitedb.SetReleaseIntegrations(context.Background(), tx, "dep_b", []byte(`{"schema_version":1,"integrations":[{"id":"manager_email","type":"email","events":["form.submitted"],"config":{"to":["new@example.com"]}}]}`), now); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	h.Release()
	s.cfg.Sites = testSites{{ID: "site_a", ActiveDeploymentID: "dep_b"}}
	stats, _ := s.ProcessOnce(context.Background())
	if mailer.sends != 0 || stats.Failed != 1 {
		t.Fatalf("mail=%d stats=%+v", mailer.sends, stats)
	}
	h, _ = m.Acquire(context.Background(), "site_a")
	defer h.Release()
	var did, status, lastErr string
	_ = h.DB.QueryRow(`SELECT id,status,last_error FROM _integration_deliveries`).Scan(&did, &status, &lastErr)
	if status != "failed" || !strings.Contains(lastErr, "configuration_changed") {
		t.Fatalf("status=%s err=%s", status, lastErr)
	}
	failed, err := s.GetDelivery(context.Background(), "site_a", did)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := s.PrepareRetry(t.Context(), "site_a", failed.ID, "test-operator")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.RetryDelivery(t.Context(), "site_a", failed.ID, "test-operator", preview.Token)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != "pending" {
		t.Fatal(updated.Status)
	}
	_, _ = s.ProcessOnce(context.Background())
	if mailer.sends != 1 || len(mailer.to) != 1 || mailer.to[0] != "new@example.com" {
		t.Fatalf("mailer=%+v", mailer)
	}
}

func TestParseRejectsLiteralSecretsAndUnknownFields(t *testing.T) {
	cases := []string{
		`{"schema_version":1,"integrations":[{"id":"t","type":"telegram","events":["order.created"],"config":{"chat_id":"1","bot_token":"real-token"}}]}`,
		`{"schema_version":1,"integrations":[{"id":"w","type":"webhook","events":["form.submitted"],"config":{"url":"http://example.com/h","secret":"secret:s"}}]}`,
		`{"schema_version":1,"integrations":[{"id":"w","type":"webhook","events":["form.submitted"],"config":{"url":"https://example.com/h","secret":"secret:s","headers":{}}}]}`,
		`{"schema_version":1,"integrations":[{"id":"a","type":"email","events":["x"],"config":{"to":["a@example.com"]}}]}`,
	}
	for _, raw := range cases {
		if _, problems := Parse([]byte(raw)); len(problems) == 0 {
			t.Fatalf("accepted invalid config: %s", raw)
		}
	}
	valid := `{"schema_version":1,"integrations":[{"id":"w","type":"webhook","events":["form.submitted"],"config":{"url":"https://example.com/h","secret":"secret:s"}}]}`
	if _, problems := Parse([]byte(valid)); len(problems) > 0 {
		t.Fatalf("rejected valid: %v", problems)
	}
}

func TestDeliveryRowPayloadSurvivesConfigSnapshot(t *testing.T) {
	m, _, _, now := setupIntegrationDB(t, integrationTestConfig)
	eventID := enqueueFormEvent(t, m, "site_a", "dep_a", now)
	h, _ := m.Acquire(context.Background(), "site_a")
	defer h.Release()
	var raw string
	if err := h.DB.QueryRow(`SELECT payload FROM _integration_deliveries WHERE event_id=? LIMIT 1`, eventID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var ev Event
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.EventID != eventID || ev.EventType != EventFormSubmitted || ev.SiteID != "site_a" || ev.SchemaVersion != 1 {
		t.Fatalf("envelope=%+v", ev)
	}
	var data map[string]any
	_ = json.Unmarshal(ev.Data, &data)
	if data["form_name"] != "contact" {
		t.Fatalf("data=%+v", data)
	}
}

var _ = sql.ErrNoRows

func TestRedactOrderPayloadScrubsUndeliveredEvent(t *testing.T) {
	config := `{"schema_version":1,"integrations":[{"id":"manager_email","type":"email","events":["order.created"],"config":{"to":["orders@example.com"]}}]}`
	m, siteID, depID, now := setupIntegrationDB(t, config)
	h, _ := m.Acquire(context.Background(), siteID)
	tx, err := h.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"order_id": "ord_a", "order_number": "ORD-A", "created_at": "2026-12-23T12:00:00Z",
		"status": "new", "currency": "RUB", "total_minor": 100, "items": []any{},
		"customer_data": map[string]any{"name": "Ada", "phone": "+79990000000"},
	}
	if _, err := EnqueueTx(context.Background(), tx, siteID, depID, EventOrderCreated, data, "ord_a", now, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	redactTx, err := h.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RedactOrderDeliveriesTx(context.Background(), redactTx, "ord_a", now); err != nil {
		t.Fatal(err)
	}
	if err := redactTx.Commit(); err != nil {
		t.Fatal(err)
	}
	h.Release()

	h, _ = m.Acquire(context.Background(), siteID)
	defer h.Release()
	var payload, status, lastError string
	if err := h.DB.QueryRow(`SELECT payload,status,last_error FROM _integration_deliveries WHERE subject_id='ord_a'`).Scan(&payload, &status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || lastError != "pii_erased" {
		t.Fatalf("status=%s error=%s", status, lastError)
	}
	if strings.Contains(payload, "Ada") || !strings.Contains(payload, `"customer_data":null`) {
		t.Fatalf("order PII remained in payload: %s", payload)
	}
}
