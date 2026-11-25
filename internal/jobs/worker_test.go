package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"mcp-hosting/internal/platform/model"
)

type retryCall struct {
	id      string
	nextRun time.Time
	lastErr string
}

type fakeStore struct {
	jobs         []model.Job
	completed    []string
	retried      []retryCall
	failed       []string
	completeErr  error
	retryErr     error
	failErr      error
	claimErr     error
	claimsCalled int
}

func (f *fakeStore) ClaimJob(_ context.Context, _ time.Time, _ time.Duration, _ string) (model.Job, bool, error) {
	f.claimsCalled++
	if f.claimErr != nil {
		return model.Job{}, false, f.claimErr
	}
	if len(f.jobs) == 0 {
		return model.Job{}, false, nil
	}
	job := f.jobs[0]
	f.jobs = f.jobs[1:]
	return job, true, nil
}

func (f *fakeStore) CompleteJob(_ context.Context, id, _ string, _ time.Time) error {
	f.completed = append(f.completed, id)
	return f.completeErr
}

func (f *fakeStore) RetryJob(_ context.Context, id, _ string, nextRun time.Time, lastErr string) error {
	f.retried = append(f.retried, retryCall{id: id, nextRun: nextRun, lastErr: lastErr})
	return f.retryErr
}

func (f *fakeStore) FailJob(_ context.Context, id, _ string, _ time.Time, lastErr string) error {
	f.failed = append(f.failed, id+":"+lastErr)
	return f.failErr
}

func testWorker(store Store, handlers ...Handler) *Worker {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	worker := New(store, Options{
		Workers:       1,
		Lease:         time.Minute,
		PollInterval:  time.Millisecond,
		RetryBase:     10 * time.Second,
		HandleTimeout: time.Second,
		Logger:        slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Now:           func() time.Time { return now },
	})
	if err := worker.Register(handlers...); err != nil {
		panic(err)
	}
	return worker
}

func TestStepCompletesSuccessfulJob(t *testing.T) {
	store := &fakeStore{jobs: []model.Job{{ID: "job_1", Type: "core.test.ok", Attempt: 1, MaxAttempts: 3}}}
	worker := testWorker(store, HandlerFunc{JobType: "core.test.ok", Fn: func(context.Context, []byte) error { return nil }})

	processed, err := worker.Step(context.Background())
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if !processed {
		t.Fatal("expected a job to be processed")
	}
	if len(store.completed) != 1 || store.completed[0] != "job_1" {
		t.Fatalf("completed = %v", store.completed)
	}
	if len(store.failed) != 0 || len(store.retried) != 0 {
		t.Fatalf("unexpected retry/fail: %v %v", store.retried, store.failed)
	}
}

func TestStepSchedulesRetryWithBackoff(t *testing.T) {
	store := &fakeStore{jobs: []model.Job{{ID: "job_2", Type: "core.test.fail", Attempt: 1, MaxAttempts: 3}}}
	worker := testWorker(store, HandlerFunc{JobType: "core.test.fail", Fn: func(context.Context, []byte) error {
		return errors.New("transient")
	}})

	if _, err := worker.Step(context.Background()); err != nil {
		t.Fatalf("Step: %v", err)
	}
	if len(store.retried) != 1 {
		t.Fatalf("retried = %v", store.retried)
	}
	if got := store.retried[0].lastErr; got != "transient" {
		t.Fatalf("last error = %q", got)
	}
	wantNext := time.Date(2026, 11, 24, 12, 0, 10, 0, time.UTC)
	if !store.retried[0].nextRun.Equal(wantNext) {
		t.Fatalf("next run = %v, want %v", store.retried[0].nextRun, wantNext)
	}
}

func TestStepFailsAfterMaxAttempts(t *testing.T) {
	store := &fakeStore{jobs: []model.Job{{ID: "job_3", Type: "core.test.fail", Attempt: 3, MaxAttempts: 3}}}
	worker := testWorker(store, HandlerFunc{JobType: "core.test.fail", Fn: func(context.Context, []byte) error {
		return errors.New("permanent")
	}})

	if _, err := worker.Step(context.Background()); err != nil {
		t.Fatalf("Step: %v", err)
	}
	if len(store.failed) != 1 {
		t.Fatalf("failed = %v", store.failed)
	}
	if len(store.retried) != 0 {
		t.Fatalf("must not retry after max attempts: %v", store.retried)
	}
}

func TestUnknownJobTypeFails(t *testing.T) {
	store := &fakeStore{jobs: []model.Job{{ID: "job_4", Type: "core.unknown", Attempt: 1, MaxAttempts: 3}}}
	worker := testWorker(store)

	if _, err := worker.Step(context.Background()); err != nil {
		t.Fatalf("Step: %v", err)
	}
	if len(store.failed) != 1 {
		t.Fatalf("failed = %v", store.failed)
	}
}

func TestLostLeaseIsReported(t *testing.T) {
	store := &fakeStore{
		jobs:        []model.Job{{ID: "job_5", Type: "core.test.ok", Attempt: 1, MaxAttempts: 3}},
		completeErr: errors.New("lease lost"),
	}
	worker := testWorker(store, HandlerFunc{JobType: "core.test.ok", Fn: func(context.Context, []byte) error { return nil }})
	if _, err := worker.Step(context.Background()); err == nil {
		t.Fatal("expected the lost lease to be reported")
	}
}

func TestStepWithoutJobs(t *testing.T) {
	store := &fakeStore{}
	worker := testWorker(store)
	processed, err := worker.Step(context.Background())
	if err != nil || processed {
		t.Fatalf("processed=%v err=%v", processed, err)
	}
}

func TestRegisterRejectsDuplicates(t *testing.T) {
	worker := testWorker(&fakeStore{})
	handler := HandlerFunc{JobType: "core.test.dup", Fn: func(context.Context, []byte) error { return nil }}
	if err := worker.Register(handler); err != nil {
		t.Fatal(err)
	}
	if err := worker.Register(handler); err == nil {
		t.Fatal("expected duplicate registration to fail")
	}
}

func TestBackoff(t *testing.T) {
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: 1, want: 10 * time.Second},
		{attempt: 2, want: 20 * time.Second},
		{attempt: 3, want: 40 * time.Second},
		{attempt: 20, want: RetryCap},
	}
	for _, testCase := range cases {
		if got := backoff(10*time.Second, testCase.attempt); got != testCase.want {
			t.Fatalf("backoff(%d) = %v, want %v", testCase.attempt, got, testCase.want)
		}
	}
}

func TestSystemTestHandlerValidatesPayload(t *testing.T) {
	handler := SystemTestHandler{}
	if err := handler.Handle(context.Background(), []byte(`{"message":"ok"}`)); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	if err := handler.Handle(context.Background(), []byte(``)); err == nil {
		t.Fatal("empty payload must be rejected")
	}
	if err := handler.Handle(context.Background(), []byte(`{"unknown":1}`)); err == nil {
		t.Fatal("unknown payload fields must be rejected")
	}
}
