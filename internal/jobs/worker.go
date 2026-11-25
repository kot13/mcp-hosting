// Package jobs is the minimal durable job foundation of stage 001 (ADR-0008).
// Work is claimed from SQLite with a lease; expired leases are retried by other
// workers, including after a restart. There is no broker, event bus or DSL.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync"
	"time"

	"mcp-hosting/internal/platform/model"
)

// Handler processes one job type. Handlers must be idempotent: a job may be
// executed again after a lease expiry.
type Handler interface {
	// Type is the namespaced job type, e.g. "core.system.noop".
	Type() string
	// Handle executes the payload. Payloads never contain secrets.
	Handle(ctx context.Context, payload []byte) error
}

// HandlerFunc adapts a function to a Handler.
type HandlerFunc struct {
	JobType string
	Fn      func(ctx context.Context, payload []byte) error
}

// Type implements Handler.
func (h HandlerFunc) Type() string { return h.JobType }

// Handle implements Handler.
func (h HandlerFunc) Handle(ctx context.Context, payload []byte) error { return h.Fn(ctx, payload) }

// Store is the persistence port of the worker.
type Store interface {
	ClaimJob(ctx context.Context, now time.Time, lease time.Duration, owner string) (model.Job, bool, error)
	CompleteJob(ctx context.Context, id, owner string, now time.Time) error
	RetryJob(ctx context.Context, id, owner string, nextRun time.Time, lastError string) error
	FailJob(ctx context.Context, id, owner string, now time.Time, lastError string) error
}

// Options configures the worker pool.
type Options struct {
	// Workers is the number of concurrent workers (>= 1).
	Workers int
	// Lease must exceed the longest expected handler runtime.
	Lease time.Duration
	// PollInterval is the idle pause between claims.
	PollInterval time.Duration
	// RetryBase is the first retry delay; it doubles per attempt.
	RetryBase time.Duration
	// HandleTimeout bounds a single handler execution.
	HandleTimeout time.Duration
	// Logger receives job lifecycle events.
	Logger *slog.Logger
	// Now overrides the clock in tests.
	Now func() time.Time
	// OnResult observes completed/failed counts for metrics.
	OnResult func(state string)
}

// RetryCap is the maximum retry delay.
const RetryCap = 10 * time.Minute

// Worker claims and executes jobs.
type Worker struct {
	store    Store
	handlers map[string]Handler
	opts     Options
	owner    string
}

// New creates a worker pool. Handlers must be registered before Run.
func New(store Store, opts Options) *Worker {
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	if opts.Lease <= 0 {
		opts.Lease = 60 * time.Second
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	if opts.RetryBase <= 0 {
		opts.RetryBase = 10 * time.Second
	}
	if opts.HandleTimeout <= 0 {
		opts.HandleTimeout = 30 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	host, _ := os.Hostname()
	return &Worker{
		store:    store,
		handlers: make(map[string]Handler),
		opts:     opts,
		owner:    fmt.Sprintf("%s:%d:%d", host, os.Getpid(), time.Now().UnixNano()),
	}
}

// Register adds handlers. Duplicate types are rejected so a job type has exactly
// one implementation per process.
func (w *Worker) Register(handlers ...Handler) error {
	for _, handler := range handlers {
		if handler == nil || handler.Type() == "" {
			return errors.New("jobs: handler without type")
		}
		if _, dup := w.handlers[handler.Type()]; dup {
			return fmt.Errorf("jobs: duplicate handler for %q", handler.Type())
		}
		w.handlers[handler.Type()] = handler
	}
	return nil
}

// Run starts the worker pool and blocks until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	var group sync.WaitGroup
	for i := 0; i < w.opts.Workers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				processed, err := w.Step(ctx)
				if err != nil && ctx.Err() == nil {
					w.opts.Logger.Error("job_step_failed", "error", err.Error())
				}
				if ctx.Err() != nil {
					return
				}
				if processed {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(w.opts.PollInterval):
				}
			}
		}()
	}
	group.Wait()
}

// Step claims and executes at most one job. processed reports whether a job was
// found. It is used by Run and directly by tests.
func (w *Worker) Step(ctx context.Context) (processed bool, err error) {
	now := w.opts.Now().UTC()
	job, ok, err := w.store.ClaimJob(ctx, now, w.opts.Lease, w.owner)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	handler, known := w.handlers[job.Type]
	if !known {
		message := "unknown job type"
		if ferr := w.store.FailJob(ctx, job.ID, w.owner, w.opts.Now().UTC(), message); ferr != nil {
			return true, fmt.Errorf("jobs: fail unknown job %s: %w", job.ID, ferr)
		}
		w.observe(model.JobStateFailed)
		w.opts.Logger.Warn("job_failed", "job_id", job.ID, "type", job.Type, "reason", message)
		return true, nil
	}

	handleCtx, cancel := context.WithTimeout(ctx, w.opts.HandleTimeout)
	handleErr := handler.Handle(handleCtx, job.Payload)
	cancel()

	switch {
	case handleErr == nil:
		if err := w.store.CompleteJob(ctx, job.ID, w.owner, w.opts.Now().UTC()); err != nil {
			return true, fmt.Errorf("jobs: complete %s: %w", job.ID, err)
		}
		w.observe(model.JobStateCompleted)
		w.opts.Logger.Info("job_completed", "job_id", job.ID, "type", job.Type, "attempt", job.Attempt)
	case job.Attempt >= job.MaxAttempts:
		if err := w.store.FailJob(ctx, job.ID, w.owner, w.opts.Now().UTC(), handleErr.Error()); err != nil {
			return true, fmt.Errorf("jobs: fail %s: %w", job.ID, err)
		}
		w.observe(model.JobStateFailed)
		w.opts.Logger.Warn("job_failed", "job_id", job.ID, "type", job.Type,
			"attempt", job.Attempt, "error", handleErr.Error())
	default:
		next := w.opts.Now().UTC().Add(backoff(w.opts.RetryBase, job.Attempt))
		if err := w.store.RetryJob(ctx, job.ID, w.owner, next, handleErr.Error()); err != nil {
			return true, fmt.Errorf("jobs: retry %s: %w", job.ID, err)
		}
		w.opts.Logger.Warn("job_retry_scheduled", "job_id", job.ID, "type", job.Type,
			"attempt", job.Attempt, "next_run_at", next.Format(time.RFC3339), "error", handleErr.Error())
	}
	return true, nil
}

// backoff returns retryBase * 2^(attempt-1), capped at RetryCap.
func backoff(base time.Duration, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	multiplier := math.Pow(2, float64(attempt-1))
	delay := time.Duration(float64(base) * multiplier)
	if delay <= 0 || delay > RetryCap {
		return RetryCap
	}
	return delay
}

func (w *Worker) observe(state string) {
	if w.opts.OnResult != nil {
		w.opts.OnResult(state)
	}
}
