package tests

import (
	"context"
	"net/http"
	"testing"
	"testing/fstest"
	"time"

	"mcp-hosting/internal/jobs"
	"mcp-hosting/internal/storage/sqlite"
	"mcp-hosting/migrations"
)

const storageTimeLayout = "2006-01-02T15:04:05.000Z"

// A001-06 (часть 1): миграции повторяемы и не создают дублей.
func TestA001_06_MigrationsAreRepeatable(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if err := sqlite.Migrate(ctx, h.app.Store.DB(), migrations.FS); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
	}
	version, err := sqlite.SchemaVersion(ctx, h.app.Store.DB())
	if err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if version < 1 {
		t.Fatalf("schema version = %d", version)
	}
	loaded, err := sqlite.LoadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.queryInt("SELECT COUNT(*) FROM schema_migrations"); got != len(loaded) {
		t.Fatalf("schema_migrations rows = %d, want %d", got, len(loaded))
	}
	if version != loaded[len(loaded)-1].Version {
		t.Fatalf("schema version = %d, latest migration = %d", version, loaded[len(loaded)-1].Version)
	}
}

// A001-06 (часть 2): ошибка миграции не делает readiness положительной.
func TestA001_06_MigrationFailureKeepsReadinessNegative(t *testing.T) {
	broken := fstest.MapFS{
		"0001_broken.sql": &fstest.MapFile{Data: []byte("CREATE TABLE (")},
	}
	h := newHarnessWithMigrations(t, broken)
	if h.app.MigrationErr == nil {
		t.Fatal("expected the injected migration to fail")
	}

	health := h.request(http.MethodGet, managementHost, "/healthz", nil)
	if health.Status != http.StatusOK {
		t.Fatalf("liveness must stay positive, got %d", health.Status)
	}

	ready := h.request(http.MethodGet, managementHost, "/readyz", nil)
	if ready.Status != http.StatusServiceUnavailable {
		t.Fatalf("readiness must be negative, got %d body=%s", ready.Status, ready)
	}
	var readyBody errorBody
	ready.decode(t, &readyBody)
	if readyBody.Error.Code != "unavailable" {
		t.Fatalf("readiness code = %q", readyBody.Error.Code)
	}
	if readyBody.Error.Details["reason"] != "migrations_failed" {
		t.Fatalf("readiness reason = %v", readyBody.Error.Details)
	}

	// Management is closed while not ready, even with a credential.
	blocked := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken("mch_whatever"))
	if blocked.Status != http.StatusServiceUnavailable {
		t.Fatalf("management must be unavailable while not ready, got %d body=%s", blocked.Status, blocked)
	}
}

// A001-06 (часть 3): job с истёкшим lease подхватывается заново; retry, dedup и
// обработка неизвестного типа работают.
func TestA001_06_JobLeaseRetryAndDedup(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// A job is completed by the real worker over the real SQLite schema.
	first, created, err := h.app.EnqueueJob(ctx, jobs.SystemTestJobType, []byte(`{"message":"hello"}`), "", 3)
	if err != nil || !created {
		t.Fatalf("enqueue: created=%v err=%v", created, err)
	}
	if processed, err := h.app.Worker.Step(ctx); err != nil || !processed {
		t.Fatalf("step: processed=%v err=%v", processed, err)
	}
	stored, err := h.app.Store.GetJob(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != "completed" || stored.Attempt != 1 {
		t.Fatalf("completed job = state %q attempt %d", stored.State, stored.Attempt)
	}

	// A job whose worker died is reclaimed after its lease expires.
	stale, _, err := h.app.EnqueueJob(ctx, jobs.SystemTestJobType, []byte(`{"message":"stale"}`), "", 3)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Minute).Format(storageTimeLayout)
	h.execSQL(`UPDATE jobs SET state = 'running', lease_owner = 'dead-worker', lease_until = ?, attempt = 1 WHERE id = ?`, past, stale.ID)
	if processed, err := h.app.Worker.Step(ctx); err != nil || !processed {
		t.Fatalf("stale lease was not reclaimed: processed=%v err=%v", processed, err)
	}
	reclaimed, err := h.app.Store.GetJob(ctx, stale.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed.State != "completed" || reclaimed.Attempt != 2 {
		t.Fatalf("reclaimed job = state %q attempt %d, want completed/2", reclaimed.State, reclaimed.Attempt)
	}

	// A failing handler schedules a retry with a future run time.
	failing, _, err := h.app.EnqueueJob(ctx, jobs.SystemTestJobType, []byte(`{"unknown_field":true}`), "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := h.app.Worker.Step(ctx); err != nil || !processed {
		t.Fatalf("failing step: processed=%v err=%v", processed, err)
	}
	retried, err := h.app.Store.GetJob(ctx, failing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retried.State != "pending" || retried.Attempt != 1 {
		t.Fatalf("retried job = state %q attempt %d", retried.State, retried.Attempt)
	}
	if !retried.NextRunAt.After(time.Now().UTC()) {
		t.Fatalf("retry must be scheduled in the future, got %v", retried.NextRunAt)
	}
	if retried.LastError == "" {
		t.Fatal("retry must record the error")
	}

	// Make the retry due and exhaust attempts: the job becomes failed.
	h.execSQL(`UPDATE jobs SET next_run_at = ?, updated_at = ? WHERE id = ?`, past, past, failing.ID)
	if processed, err := h.app.Worker.Step(ctx); err != nil || !processed {
		t.Fatalf("second failing step: processed=%v err=%v", processed, err)
	}
	exhausted, err := h.app.Store.GetJob(ctx, failing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if exhausted.State != "failed" || exhausted.Attempt != 2 {
		t.Fatalf("exhausted job = state %q attempt %d, want failed/2", exhausted.State, exhausted.Attempt)
	}

	// Deduplication: the same key returns the same job and inserts nothing.
	dedupKey := "stage-001-dedup"
	dedupFirst, createdFirst, err := h.app.EnqueueJob(ctx, jobs.SystemTestJobType, []byte(`{"message":"dedup"}`), dedupKey, 3)
	if err != nil || !createdFirst {
		t.Fatalf("dedup enqueue: created=%v err=%v", createdFirst, err)
	}
	dedupSecond, createdSecond, err := h.app.EnqueueJob(ctx, jobs.SystemTestJobType, []byte(`{"message":"dedup"}`), dedupKey, 3)
	if err != nil {
		t.Fatal(err)
	}
	if createdSecond || dedupSecond.ID != dedupFirst.ID {
		t.Fatalf("dedup returned a different job: created=%v id=%s", createdSecond, dedupSecond.ID)
	}
	if got := h.queryInt("SELECT COUNT(*) FROM jobs WHERE dedup_key = ?", dedupKey); got != 1 {
		t.Fatalf("dedup rows = %d, want 1", got)
	}

	// Drain the queue so the next Step can only pick the unknown-type job.
	for {
		processed, err := h.app.Worker.Step(ctx)
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		if !processed {
			break
		}
	}

	// Unknown job types fail instead of blocking the queue.
	unknown, _, err := h.app.EnqueueJob(ctx, "core.unknown.job", []byte(`{}`), "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := h.app.Worker.Step(ctx); err != nil || !processed {
		t.Fatalf("unknown type step: processed=%v err=%v", processed, err)
	}
	unknownJob, err := h.app.Store.GetJob(ctx, unknown.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unknownJob.State != "failed" || unknownJob.LastError != "unknown job type" {
		t.Fatalf("unknown job = state %q error %q", unknownJob.State, unknownJob.LastError)
	}
}
