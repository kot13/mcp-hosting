package integrations

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

type mailFunc func(context.Context, string, string, string) error

func (f mailFunc) Send(ctx context.Context, to, subject, body string) error {
	return f(ctx, to, subject, body)
}

func storeIntegrationRelease(t *testing.T, m *sitedb.Manager, siteID, deploymentID, declaration string, now time.Time) {
	t.Helper()
	handle, err := m.Acquire(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := sitedb.SetReleaseIntegrations(t.Context(), tx, deploymentID, []byte(declaration), now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func waitForStatus(t *testing.T, service *Service, siteID, status string) DeliverySummary {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		page, err := service.ListDeliveries(ctx, siteID, DeliveryFilter{Status: status})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) > 0 {
			return page.Items[0]
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no %s delivery for %s", status, siteID)
		case <-tick.C:
		}
	}
}

func TestDispatcherRefillsFastSlotWhileAnotherSiteIsBusy(t *testing.T) {
	m, siteID, depID, now := setupIntegrationDB(t, singleFormIntegration)
	fastConfig := strings.ReplaceAll(singleFormIntegration, "orders@example.com", "fast@example.test")
	storeIntegrationRelease(t, m, "site_b", "dep_b", fastConfig, now)
	enqueueFormEvent(t, m, siteID, depID, now)
	for range 2 {
		enqueueFormEvent(t, m, "site_b", "dep_b", now)
	}
	slowStarted, fastSent := make(chan struct{}, 1), make(chan struct{}, 2)
	allowSlow := make(chan struct{})
	ctx, stop := context.WithCancel(t.Context())
	service, err := New(ServiceConfig{
		Manager: m, Sites: testSites{{ID: siteID, ActiveDeploymentID: depID}, {ID: "site_b", ActiveDeploymentID: "dep_b"}},
		Now: func() time.Time { return now }, Workers: 2, PerSite: 1, PerIntegration: 1,
		AttemptTimeout: 8 * time.Second, ShutdownGrace: 100 * time.Millisecond, PollInterval: time.Hour,
		Mailer: mailFunc(func(ctx context.Context, to, _, _ string) error {
			if to == "fast@example.test" {
				fastSent <- struct{}{}
				return nil
			}
			slowStarted <- struct{}{}
			select {
			case <-allowSlow:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}),
	})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); service.Run(ctx) }()
	defer func() { close(allowSlow); stop(); <-done }()
	select {
	case <-slowStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("slow delivery did not start")
	}
	probe, err := service.TestIntegration(t.Context(), siteID, depID, "manager_email", true)
	if err != nil || probe.Attempted || probe.Code != "rate_limited" {
		t.Fatalf("probe exceeded the site's occupied slot: %+v, %v", probe, err)
	}
	for i := range 2 {
		select {
		case <-fastSent:
		case <-time.After(4 * time.Second):
			t.Fatalf("fast delivery %d was blocked by the slow site", i+1)
		}
	}
}

const singleFormIntegration = `{"schema_version":1,"integrations":[{"id":"manager_email","type":"email","events":["form.submitted"],"config":{"to":["orders@example.com"]}}]}`

func TestDispatcherRotatesSitesWithOneWorker(t *testing.T) {
	m, siteID, depID, now := setupIntegrationDB(t, singleFormIntegration)
	storeIntegrationRelease(t, m, "site_b", "dep_b", singleFormIntegration, now)
	for range 3 {
		enqueueFormEvent(t, m, siteID, depID, now)
	}
	otherEvent := enqueueFormEvent(t, m, "site_b", "dep_b", now)
	service, err := New(ServiceConfig{Manager: m, Workers: 1, Mailer: &fakeMailer{},
		Sites: testSites{{ID: siteID, ActiveDeploymentID: depID}, {ID: "site_b", ActiveDeploymentID: "dep_b"}},
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if stats, err := service.ProcessOnce(t.Context()); err != nil || stats.Delivered != 1 {
			t.Fatalf("sweep: %+v, %v", stats, err)
		}
	}
	page, err := service.ListDeliveries(t.Context(), "site_b", DeliveryFilter{Status: "delivered"})
	if err != nil || len(page.Items) != 1 || page.Items[0].EventID != otherEvent {
		t.Fatalf("second site's delivery: %+v, %v", page, err)
	}
}

func TestShutdownCancelsSMTPAttemptAndRecoversItsEvent(t *testing.T) {
	for _, maxAttempts := range []int{1, 3} {
		t.Run(fmt.Sprint(maxAttempts), func(t *testing.T) {
			testShutdownRecovery(t, maxAttempts)
		})
	}
}

func testShutdownRecovery(t *testing.T, maxAttempts int) {
	t.Helper()
	m, siteID, depID, now := setupIntegrationDB(t, singleFormIntegration)
	eventID := enqueueFormEvent(t, m, siteID, depID, now)
	started := make(chan struct{}, 1)
	service, err := New(ServiceConfig{
		Manager: m, Sites: testSites{{ID: siteID, ActiveDeploymentID: depID}},
		Now: func() time.Time { return now }, MaxAttempts: maxAttempts, AttemptTimeout: 5 * time.Second, ShutdownGrace: 30 * time.Millisecond,
		Mailer: mailFunc(func(ctx context.Context, _, _, _ string) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); service.Run(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("attempt did not start")
	}
	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher did not join the cancelled attempt")
	}
	recovering := waitForStatus(t, service, siteID, "running")
	if recovering.EventID != eventID || recovering.TotalAttempts != 1 {
		t.Fatalf("cancelled attempt: %+v", recovering)
	}
	now = now.Add(time.Minute)
	mailer := &fakeMailer{}
	next := makeService(t, m, mailer, &now, maxAttempts)
	stats, err := next.ProcessOnce(t.Context())
	if err != nil {
		t.Fatalf("recovery sweep: %+v, %v", stats, err)
	}
	if maxAttempts == 1 {
		failed := waitForStatus(t, next, siteID, "failed")
		if failed.EventID != eventID || failed.TotalAttempts != 1 || mailer.sends != 0 ||
			!strings.HasPrefix(failed.LastError, "attempts_exhausted:") {
			t.Fatalf("exhausted lease was not closed safely: %+v, sends=%d", failed, mailer.sends)
		}
		return
	}
	delivered := waitForStatus(t, next, siteID, "delivered")
	if delivered.EventID != eventID || delivered.TotalAttempts != 2 || mailer.sends != 1 {
		t.Fatalf("recovered attempt: %+v, sends=%d", delivered, mailer.sends)
	}
}

func TestDispatcherReadsCommittedRelease(t *testing.T) {
	m, siteID, depID, now := setupIntegrationDB(t, singleFormIntegration)
	enqueueFormEvent(t, m, siteID, depID, now)
	storeIntegrationRelease(t, m, siteID, "dep_b", `{"schema_version":1,"integrations":[]}`, now)
	mailer := &fakeMailer{}
	service, err := New(ServiceConfig{Manager: m, Mailer: mailer,
		Sites: testSites{{ID: siteID, ActiveDeploymentID: "dep_b"}},
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := service.ProcessOnce(t.Context())
	if err != nil || stats.Failed != 1 || mailer.sends != 0 {
		t.Fatalf("revoked target: %+v, %v, sends=%d", stats, err, mailer.sends)
	}
	failed := waitForStatus(t, service, siteID, "failed")
	if !strings.HasPrefix(failed.LastError, "configuration_changed:") {
		t.Fatalf("revocation reason: %s", failed.LastError)
	}
}

func TestFailedRetryRequiresCurrentAttemptSeries(t *testing.T) {
	m, siteID, depID, now := setupIntegrationDB(t, singleFormIntegration)
	enqueueFormEvent(t, m, siteID, depID, now)
	service := makeService(t, m, &fakeMailer{fail: true}, &now, 1)
	if stats, err := service.ProcessOnce(t.Context()); err != nil || stats.Failed != 1 {
		t.Fatalf("first sweep: %+v, %v", stats, err)
	}
	first := waitForStatus(t, service, siteID, "failed")
	preview, err := service.PrepareRetry(t.Context(), siteID, first.ID, "test-operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RetryDelivery(t.Context(), siteID, first.ID, "test-operator", preview.Token); err != nil {
		t.Fatal(err)
	}
	if stats, err := service.ProcessOnce(t.Context()); err != nil || stats.Failed != 1 {
		t.Fatalf("second sweep: %+v, %v", stats, err)
	}
	if _, err := service.RetryDelivery(t.Context(), siteID, first.ID, "test-operator", preview.Token); !errors.Is(err, ErrConfirmationInvalid) {
		t.Fatalf("previous series was accepted: %v", err)
	}
}

func TestDispatcherHonorsRedactionOfClaimedOrder(t *testing.T) {
	declaration := strings.ReplaceAll(singleFormIntegration, EventFormSubmitted, EventOrderCreated)
	m, siteID, depID, now := setupIntegrationDB(t, declaration)
	handle, err := m.Acquire(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"order_id": "ord_case", "customer_data": map[string]string{"name": "Synthetic Contact"}}
	event, err := EnqueueTx(t.Context(), tx, siteID, depID, EventOrderCreated, data, "ord_case", now, nil)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	unlock, err := m.LockDeliveryChange(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	mailer := &fakeMailer{}
	service := makeService(t, m, mailer, &now, 3)
	done := make(chan error, 1)
	go func() {
		_, err := service.ProcessOnce(t.Context())
		done <- err
	}()
	func() {
		defer unlock()
		waitForStatus(t, service, siteID, "running")
		tx, err := handle.DB.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := RedactOrderDeliveriesTx(t.Context(), tx, "ord_case", now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}()
	if err := <-done; err != nil || mailer.sends != 0 {
		t.Fatalf("redacted claim: %v, sends=%d", err, mailer.sends)
	}
	failed := waitForStatus(t, service, siteID, "failed")
	if failed.EventID != event.EventID || failed.LastError != "pii_erased" {
		t.Fatalf("redacted journal state: %+v", failed)
	}
	preview, err := service.PrepareRetry(t.Context(), siteID, failed.ID, "test-operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RetryDelivery(t.Context(), siteID, failed.ID, "test-operator", preview.Token); err != nil {
		t.Fatal(err)
	}
	if stats, err := service.ProcessOnce(t.Context()); err != nil || stats.Delivered != 1 {
		t.Fatalf("synthetic retry: %+v, %v", stats, err)
	}
	if len(mailer.bodies) != 1 || strings.Contains(mailer.bodies[0], "Synthetic Contact") ||
		!strings.Contains(mailer.bodies[0], `"customer_data": null`) {
		t.Fatal("manual retry did not deliver the redacted snapshot")
	}
}

func TestDispatcherBoundsIdleScansWithoutEvictingHotDatabases(t *testing.T) {
	m, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), MaxOpen: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	var sites testSites
	for i := range sitesPerSweep {
		id := fmt.Sprintf("site_%03d", i)
		handle, err := m.Acquire(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		handle.Release()
		sites = append(sites, model.Site{ID: id})
	}
	now := time.Now().UTC()
	const active, release = "site_z", "dep_z"
	storeIntegrationRelease(t, m, active, release, singleFormIntegration, now)
	eventID := enqueueFormEvent(t, m, active, release, now)
	sites = append(sites, model.Site{ID: active, ActiveDeploymentID: release})
	mailer := &fakeMailer{}
	service, err := New(ServiceConfig{Manager: m, Sites: sites, Mailer: mailer, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	before := m.Stats()
	if stats, err := service.ProcessOnce(t.Context()); err != nil || stats.Claimed != 0 {
		t.Fatalf("first sweep exceeded its site budget: %+v, %v", stats, err)
	}
	if after := m.Stats(); after.Opened != before.Opened || after.Evicted != before.Evicted {
		t.Fatalf("idle scan disturbed the hot cache: before=%+v after=%+v", before, after)
	}
	if stats, err := service.ProcessOnce(t.Context()); err != nil || stats.Delivered != 1 {
		t.Fatalf("second sweep did not resume at the next page: %+v, %v", stats, err)
	}
	if delivered := waitForStatus(t, service, active, "delivered"); delivered.EventID != eventID {
		t.Fatalf("unexpected event: %+v", delivered)
	}
}

func TestShutdownJoinsDispatcherWhileOutcomeWriteLockIsBusy(t *testing.T) {
	m, siteID, depID, now := setupIntegrationDB(t, singleFormIntegration)
	enqueueFormEvent(t, m, siteID, depID, now)
	handle, err := m.Acquire(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	entered := make(chan struct{})
	finishSend := make(chan struct{})
	returning := make(chan struct{})
	service, err := New(ServiceConfig{
		Manager: m, Sites: testSites{{ID: siteID, ActiveDeploymentID: depID}},
		Now: func() time.Time { return now }, ShutdownGrace: 30 * time.Millisecond,
		Mailer: mailFunc(func(ctx context.Context, _, _, _ string) error {
			close(entered)
			select {
			case <-finishSend:
				close(returning)
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.Run(ctx)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery did not start")
	}
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	close(finishSend)
	<-returning
	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown waited for the held database write lock")
	}
	if row := waitForStatus(t, service, siteID, "running"); row.TotalAttempts != 1 {
		t.Fatalf("interrupted outcome: %+v", row)
	}
}
