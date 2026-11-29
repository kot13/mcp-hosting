package deploy

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
)

// recordingIntegrator records the contexts RestoreForms is called with.
type recordingIntegrator struct {
	mu          sync.Mutex
	ctxErr      error
	hasDeadline bool
	lastValue   []byte
	called      int
}

func (r *recordingIntegrator) CheckBundleSchema(context.Context, string, []byte) error { return nil }
func (r *recordingIntegrator) CheckBundleForms(context.Context, string, []byte, []byte) error {
	return nil
}
func (r *recordingIntegrator) ApplyBundleForms(context.Context, string, string, string, []byte) ([]byte, error) {
	return nil, nil
}
func (r *recordingIntegrator) StoreReleaseForms(context.Context, string, string, []byte) error {
	return nil
}
func (r *recordingIntegrator) RestoreForms(ctx context.Context, _, _ string, payload []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.called++
	// The caller cancels the context once the call returns, so the properties
	// under test are captured here.
	r.ctxErr = ctx.Err()
	_, r.hasDeadline = ctx.Deadline()
	r.lastValue = payload
	return nil
}
func (r *recordingIntegrator) ApplyBundleSchema(context.Context, string, string, []byte) error {
	return nil
}
func (r *recordingIntegrator) CompleteSchemaTransition(context.Context, string, string) error {
	return nil
}
func (r *recordingIntegrator) AbandonSchemaTransition(context.Context, string, string) error {
	return nil
}
func (r *recordingIntegrator) AbandonOrphanJournals(context.Context, string, []string) ([]string, error) {
	return nil, nil
}
func (r *recordingIntegrator) OpenSchemaJournals(context.Context, string) ([]string, error) {
	return nil, nil
}

// Review P1: forms compensation must survive cancellation of the request that
// triggered it. RestoreForms used to receive the request context, which is
// already cancelled exactly when compensation is needed, so the rollback was
// silently dropped and forms of a non-activated release stayed live.
func TestRestoreFormsSurvivesRequestCancellation(t *testing.T) {
	integrator := &recordingIntegrator{}
	// restoreForms only touches the integrator and the logger, so the service is
	// built directly instead of through New (which needs a full Store).
	s := &Service{integrator: integrator, logger: slog.New(slog.NewJSONHandler(io.Discard, nil))}

	// The service restores forms on its own bounded context; a cancelled request
	// context must not reach it.
	s.restoreForms("site_test", []byte(`{"keep":true}`))

	if integrator.called != 1 {
		t.Fatalf("RestoreForms called %d times, want 1", integrator.called)
	}
	if integrator.ctxErr != nil {
		t.Fatalf("compensation ran on an already-cancelled context: %v", integrator.ctxErr)
	}
	if !integrator.hasDeadline {
		t.Fatal("compensation context has no deadline")
	}
	if string(integrator.lastValue) != `{"keep":true}` {
		t.Fatalf("payload = %s", integrator.lastValue)
	}
}
