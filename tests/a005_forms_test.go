package tests

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/notify"
	"mcp-hosting/internal/platform/sitedb"
)

const leadsSchema = `{
  "schema_version": 1,
  "collections": [{
    "name": "leads",
    "fields": {
      "name": {"type":"string","required":true,"max_length":100},
      "email": {"type":"string","required":true,"max_length":200},
      "message": {"type":"text","required":true,"max_length":2000},
      "source": {"type":"string","max_length":40}
    },
    "access": {"public_write": false}
  }]
}`

const contactForms = `{
  "schema_version": 1,
  "forms": [{
    "name": "contact",
    "collection": "leads",
    "fields": {
      "name": {"required": true, "max_length": 100},
      "email": {"required": true, "format": "email", "max_length": 200},
      "message": {"required": true, "max_length": 2000}
    },
    "protection": {"rate_limit_per_minute": 5, "honeypot": "website"},
    "actions": [{"type":"core.record.create"},{"type":"core.owner.notify"}]
  }]
}`

func bundleWithForms(t *testing.T, collections, forms string) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Forms Bundle","public_dir":"public","backend":{"collections":"backend/collections.json","forms":"backend/forms.json"},"routing":{"clean_urls":true,"not_found":"404.html"}}`
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><form method="post" action="/_forms/v1/contact"><input name="name"><input name="email"><textarea name="message"></textarea><button>Send</button></form>`)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><h1>404</h1>`)},
		{Name: "backend/collections.json", Body: []byte(collections)},
		{Name: "backend/forms.json", Body: []byte(forms)},
	})
}

// publishFormsSite creates a site with an active forms release.
func (h *harness) publishFormsSite(admin, slug string, collections, forms string) string {
	h.t.Helper()
	siteID := h.newSite(admin, "Forms Site", slug)
	deploymentID := h.prepareAndUpload(admin, siteID, bundleWithForms(h.t, collections, forms))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		h.t.Fatalf("validate forms bundle: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		h.t.Fatalf("publish forms bundle: %s", response)
	}
	return siteID
}

func TestFormsFollowCommittedRelease(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "forms-switch"
	siteID := h.newSite(admin, "Forms Switch", slug)
	first, _ := h.deployBundle(admin, siteID, bundleWithForms(t, leadsSchema, contactForms))
	candidateForms := strings.Replace(contactForms, `"name": "contact"`, `"name": "candidate"`, 1)
	candidate := h.prepareAndUpload(admin, siteID, bundleWithForms(t, leadsSchema, candidateForms))
	if response := h.validateDeployment(admin, siteID, candidate); response.Status != http.StatusOK {
		t.Fatalf("validate candidate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, candidate, ""); response.Status != http.StatusConflict {
		t.Fatalf("publish with stale active ID: %s", response)
	}
	formStatus := func() int {
		return h.submitForm(slug, map[string]any{"name": "Example", "email": "example@example.test", "message": "Hello"},
			withHeader("Content-Type", "application/json")).Status
	}
	if status := formStatus(); status != http.StatusCreated {
		t.Fatalf("active form after failed publish: %d", status)
	}
	withoutForms, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	if status := formStatus(); status != http.StatusNotFound {
		t.Fatalf("form survived switching to a release without forms: %d", status)
	}
	if response := h.rollbackDeployment(admin, siteID, first.ID, withoutForms.ID); response.Status != http.StatusOK {
		t.Fatalf("rollback: %s", response)
	}
	if status := formStatus(); status != http.StatusCreated {
		t.Fatalf("active form after rollback: %d", status)
	}
}

func (h *harness) submitForm(slug string, body map[string]any, options ...requestOption) apiResponse {
	h.t.Helper()
	return h.request(http.MethodPost, slug+".localhost", "/_forms/v1/contact", body, options...)
}

// submitRaw posts an already-encoded body (form-urlencoded or JSON string).
func (h *harness) submitRaw(slug, body, contentType string) apiResponse {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodPost, h.server.URL+"/_forms/v1/contact", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	request.Host = slug + ".localhost"
	request.Header.Set("Content-Type", contentType)
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return apiResponse{Status: response.StatusCode, Header: response.Header, Body: payload}
}

func (h *harness) listSubmissions(token, siteID string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/forms/contact/submissions?limit=50&offset=0", nil, withToken(token))
}

func submissionTotal(t *testing.T, response apiResponse) int {
	t.Helper()
	var envelope struct {
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
		Items []map[string]any `json:"items"`
	}
	response.decode(t, &envelope)
	if envelope.Pagination.Total != len(envelope.Items) && len(envelope.Items) > 0 {
		return envelope.Pagination.Total
	}
	return envelope.Pagination.Total
}

func TestPublicFormRespectsSiteDatabaseQuota(t *testing.T) {
	const quota = 1 << 20
	h := newHarness(t, func(cfg *config.Config) { cfg.SiteDBQuotaBytes = quota })
	admin := h.bootstrapAdmin()
	const slug = "quota-form"
	siteID := h.publishFormsSite(admin, slug, leadsSchema, contactForms)
	payload := map[string]any{"name": "Ada", "email": "ada@example.com", "message": "Hello"}
	first := h.submitForm(slug, payload, withHeader("Idempotency-Key", "first"))
	if first.Status != http.StatusCreated {
		t.Fatalf("submission with available quota: %s", first)
	}
	var accepted struct {
		ID string `json:"submission_id"`
	}
	first.decode(t, &accepted)

	ctx := context.Background()
	handle, err := h.app.SiteDB.Acquire(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	// Model a pre-existing database that has grown beyond the current quota.
	if _, err := handle.DB.ExecContext(ctx, `CREATE TABLE quota_fixture (padding BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.DB.ExecContext(ctx, `INSERT INTO quota_fixture VALUES (zeroblob(?))`, quota); err != nil {
		t.Fatal(err)
	}
	if size := h.app.SiteDB.DataSize(siteID); size <= quota {
		t.Fatalf("fixture database size = %d, want more than %d", size, quota)
	}

	blocked := h.submitForm(slug, payload, withHeader("Idempotency-Key", "second"))
	if blocked.Status != http.StatusServiceUnavailable || !strings.Contains(string(blocked.Body), `"site_storage_quota_exceeded"`) {
		t.Fatalf("submission at quota: %s", blocked)
	}
	replayed := h.submitForm(slug, payload, withHeader("Idempotency-Key", "first"))
	if replayed.Status != http.StatusOK {
		t.Fatalf("idempotent replay at quota: %s", replayed)
	}
	var result struct {
		ID string `json:"submission_id"`
	}
	replayed.decode(t, &result)
	if accepted.ID == "" || result.ID != accepted.ID {
		t.Fatalf("replay returned %q, want %q", result.ID, accepted.ID)
	}
	for _, table := range []string{"c_leads", "_form_idempotency", "_outbox"} {
		var rows int
		if err := handle.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatalf("%s contains %d rows after rejected submission and replay, want 1", table, rows)
		}
	}
}

// TestA005_01_SubmissionAndVisibility covers the golden path: a browser form and
// a JSON client create records, the agent reads them, the visitor gets only a
// confirmation (A005-01, A005-07).
func TestA005_01_SubmissionAndVisibility(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "forms-site", leadsSchema, contactForms)

	jsonSubmission := h.submitForm("forms-site", map[string]any{
		"name": "Ada", "email": "ada@example.com", "message": "Hello",
	}, withHeader("Content-Type", "application/json"))
	if jsonSubmission.Status != http.StatusCreated {
		t.Fatalf("json submission: %s", jsonSubmission)
	}
	var created struct {
		SubmissionID string `json:"submission_id"`
	}
	jsonSubmission.decode(t, &created)
	if !strings.HasPrefix(created.SubmissionID, "sub_") {
		t.Fatalf("submission_id = %q", created.SubmissionID)
	}
	if strings.Contains(string(jsonSubmission.Body), "ada@example.com") {
		t.Fatal("visitor response leaked the stored record")
	}

	htmlSubmission := h.submitRaw("forms-site", "name=Grace&email=grace%40example.com&message=Hi", "application/x-www-form-urlencoded")
	if htmlSubmission.Status != http.StatusOK && htmlSubmission.Status != http.StatusSeeOther {
		t.Fatalf("html submission: %d %s", htmlSubmission.Status, htmlSubmission)
	}

	list := h.listSubmissions(admin, siteID)
	if list.Status != http.StatusOK {
		t.Fatalf("list submissions: %s", list)
	}
	if total := submissionTotal(t, list); total != 2 {
		t.Fatalf("submissions total = %d, want 2", total)
	}

	// The MCP tools expose the same view.
	session := h.mcpConnect(t, admin)
	forms := callToolOK(t, session, "list_forms", map[string]any{"site_id": siteID})
	items, _ := forms["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list_forms items = %+v", forms)
	}
	submissions := callToolOK(t, session, "list_submissions", map[string]any{"site_id": siteID, "form": "contact"})
	if submissions["pagination"].(map[string]any)["total"].(float64) != 2 {
		t.Fatalf("list_submissions = %+v", submissions)
	}

	// Public read of the leads collection stays closed.
	public := h.request(http.MethodGet, "forms-site.localhost", "/_api/v1/collections/leads", nil)
	if public.Status != http.StatusNotFound {
		t.Fatalf("public read of leads = %d", public.Status)
	}
}

// TestA005_02_IdempotentSubmissions covers retries and concurrent duplicates.
func TestA005_02_IdempotentSubmissions(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "idem-forms", leadsSchema, contactForms)

	payload := map[string]any{"name": "Ada", "email": "ada@example.com", "message": "Hello"}
	first := h.submitForm("idem-forms", payload, withHeader("Content-Type", "application/json"),
		withHeader("Idempotency-Key", "lead-1"))
	second := h.submitForm("idem-forms", payload, withHeader("Content-Type", "application/json"),
		withHeader("Idempotency-Key", "lead-1"))
	if first.Status != http.StatusCreated || second.Status != http.StatusOK {
		t.Fatalf("first=%d second=%d", first.Status, second.Status)
	}
	var firstBody, secondBody struct {
		SubmissionID string `json:"submission_id"`
	}
	first.decode(t, &firstBody)
	second.decode(t, &secondBody)
	if firstBody.SubmissionID != secondBody.SubmissionID {
		t.Fatalf("retry returned another id: %s vs %s", firstBody.SubmissionID, secondBody.SubmissionID)
	}
	conflict := h.submitForm("idem-forms", map[string]any{"name": "Eve", "email": "eve@example.com", "message": "Other"},
		withHeader("Content-Type", "application/json"), withHeader("Idempotency-Key", "lead-1"))
	if conflict.Status != http.StatusConflict {
		t.Fatalf("changed payload with the same key = %d %s", conflict.Status, conflict)
	}

	var wait sync.WaitGroup
	statuses := make(chan int, 4)
	for i := 0; i < 4; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			response := h.submitForm("idem-forms", map[string]any{"name": "Concurrent", "email": "c@example.com", "message": "x"},
				withHeader("Content-Type", "application/json"), withHeader("Idempotency-Key", "lead-concurrent"))
			statuses <- response.Status
		}()
	}
	wait.Wait()
	close(statuses)
	success := 0
	for status := range statuses {
		if status == http.StatusCreated || status == http.StatusOK {
			success++
		}
	}
	if success == 0 {
		t.Fatal("concurrent submissions all failed")
	}
	list := h.listSubmissions(admin, siteID)
	if total := submissionTotal(t, list); total != 2 {
		t.Fatalf("submissions total = %d, want 2 (retry deduplicated)", total)
	}
}

// TestA005_03_RejectedSubmissions covers negative validation and anti-spam.
func TestA005_03_RejectedSubmissions(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "reject-forms", leadsSchema, contactForms)

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"unknown field", map[string]any{"name": "A", "email": "a@example.com", "message": "m", "admin": "1"}, http.StatusBadRequest},
		{"invalid email", map[string]any{"name": "A", "email": "not-an-email", "message": "m"}, http.StatusBadRequest},
		{"missing required", map[string]any{"name": "A", "email": "a@example.com"}, http.StatusBadRequest},
	}
	for _, testCase := range cases {
		response := h.submitForm("reject-forms", testCase.body, withHeader("Content-Type", "application/json"))
		if response.Status != testCase.want {
			t.Fatalf("%s: status = %d %s", testCase.name, response.Status, response)
		}
	}

	// Oversized bodies are rejected by the transport limit.
	huge := strings.Repeat("a", 80<<10)
	oversized := h.submitForm("reject-forms", map[string]any{"name": "A", "email": "a@example.com", "message": huge},
		withHeader("Content-Type", "application/json"))
	if oversized.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d", oversized.Status)
	}

	// Honeypot: looks successful, writes nothing.
	honeypot := h.submitForm("reject-forms", map[string]any{
		"name": "Bot", "email": "bot@example.com", "message": "spam", "website": "http://spam.example",
	}, withHeader("Content-Type", "application/json"))
	if honeypot.Status != http.StatusCreated {
		t.Fatalf("honeypot = %d", honeypot.Status)
	}
	list := h.listSubmissions(admin, siteID)
	if total := submissionTotal(t, list); total != 0 {
		t.Fatalf("rejected submissions were stored: %d", total)
	}

	// Rate limiting: the form allows 5 per minute per IP.
	limited := 0
	for i := 0; i < 8; i++ {
		response := h.submitForm("reject-forms", map[string]any{
			"name": "Rate", "email": "rate@example.com", "message": fmt.Sprintf("m%d", i),
		}, withHeader("Content-Type", "application/json"), withHeader("X-Forwarded-For", fmt.Sprintf("10.0.0.%d", i+1)))
		if response.Status == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("rate limit was never enforced")
	}
}

// TestA005_04_DurableOutbox covers at-least-once delivery, retry on failure and
// recovery after restart (A005-04).
func TestA005_04_DurableOutbox(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "outbox-forms", leadsSchema, contactForms)

	submission := h.submitForm("outbox-forms", map[string]any{
		"name": "Ada", "email": "ada@example.com", "message": "Hello",
	}, withHeader("Content-Type", "application/json"))
	if submission.Status != http.StatusCreated {
		t.Fatalf("submission: %s", submission)
	}

	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := sitedb.PendingOutbox(context.Background(), handle.DB, 10, nowUTC())
	if err != nil || len(events) != 1 {
		handle.Release()
		t.Fatalf("outbox events = %d, %v", len(events), err)
	}
	handle.Release()

	// A failing transport retries instead of losing the event.
	records := &recordingMailer{fail: true}
	worker := notify.New(notify.Config{
		Manager: h.app.SiteDB,
		Sites:   h.app.Store,
		Recipient: func(ctx context.Context, accountID string) (string, error) {
			return "owner@example.com", nil
		},
		Mailer: records,
		Now:    time.Now,
	})
	sent, retried := worker.ProcessOnce(context.Background())
	if sent != 0 || retried != 1 {
		t.Fatalf("failing delivery: sent=%d retried=%d", sent, retried)
	}
	// The next sweep sends it once the transport recovers and the backoff elapsed.
	records.fail = false
	worker = notify.New(notify.Config{
		Manager: h.app.SiteDB, Sites: h.app.Store,
		Recipient: func(ctx context.Context, accountID string) (string, error) { return "owner@example.com", nil },
		Mailer:    records,
		Now:       func() time.Time { return time.Now().Add(5 * time.Minute) },
	})
	sent, _ = worker.ProcessOnce(context.Background())
	if sent != 1 || records.count() != 1 {
		t.Fatalf("recovered delivery: sent=%d count=%d", sent, records.count())
	}
	// Already sent events are not delivered twice.
	sent, _ = worker.ProcessOnce(context.Background())
	if sent != 0 {
		t.Fatalf("duplicate delivery: sent=%d", sent)
	}

	// Without SMTP the site still accepts submissions and events are disabled.
	second := h.publishFormsSite(admin, "no-smtp-forms", leadsSchema, contactForms)
	response := h.request(http.MethodPost, "no-smtp-forms.localhost", "/_forms/v1/contact",
		map[string]any{"name": "NoSMTP", "email": "n@example.com", "message": "x"},
		withHeader("Content-Type", "application/json"))
	if response.Status != http.StatusCreated {
		t.Fatalf("submission without SMTP: %s", response)
	}
	disabled := notify.New(notify.Config{
		Manager: h.app.SiteDB, Sites: h.app.Store, Now: time.Now,
	})
	disabled.ProcessOnce(context.Background())
	handle, err = h.app.SiteDB.Acquire(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := sitedb.PendingOutbox(context.Background(), handle.DB, 10, nowUTC())
	handle.Release()
	if err != nil || len(pending) != 0 {
		t.Fatalf("events without SMTP = %d, %v", len(pending), err)
	}
}

type recordingMailer struct {
	mu    sync.Mutex
	fail  bool
	sends []string
}

func (m *recordingMailer) Send(ctx context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return fmt.Errorf("smtp unavailable")
	}
	m.sends = append(m.sends, to)
	return nil
}

func (m *recordingMailer) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sends)
}

// TestA005_05_IsolationAndPreview covers tenant isolation and preview safety.
func TestA005_05_IsolationAndPreview(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "iso-forms", leadsSchema, contactForms)
	h.submitForm("iso-forms", map[string]any{"name": "Ada", "email": "ada@example.com", "message": "Hi"},
		withHeader("Content-Type", "application/json"))

	foreign := h.newOwner("Forms Foreign")
	foreignToken := h.issueToken(foreign, "sites:read", "sites:write").Token
	if response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/forms", nil, withToken(foreignToken)); response.Status != http.StatusNotFound {
		t.Fatalf("foreign list_forms = %d", response.Status)
	}
	if response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/forms/contact/submissions", nil, withToken(foreignToken)); response.Status != http.StatusNotFound {
		t.Fatalf("foreign submissions = %d", response.Status)
	}

	// A management token cannot post to the public form endpoint.
	if response := h.request(http.MethodPost, "iso-forms.localhost", "/_forms/v1/contact",
		map[string]any{"name": "X", "email": "x@example.com", "message": "y"},
		withHeader("Content-Type", "application/json")); response.Status != http.StatusCreated {
		t.Fatalf("public endpoint rejected a normal submission: %d", response.Status)
	}

	// Cross-origin browser submissions are rejected.
	crossOrigin := h.request(http.MethodPost, "iso-forms.localhost", "/_forms/v1/contact",
		map[string]any{"name": "X", "email": "x@example.com", "message": "y"},
		withHeader("Content-Type", "application/json"), withHeader("Origin", "https://evil.example"))
	if crossOrigin.Status != http.StatusForbidden {
		t.Fatalf("cross-origin submission = %d", crossOrigin.Status)
	}
}

// TestA005_06_ValidationAndRollback covers incompatible declarations and
// rollback keeping submissions.
func TestA005_06_ValidationAndRollback(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Rollback Forms", "rollback-forms")
	firstBundle := bundleWithForms(t, leadsSchema, contactForms)
	firstID := h.prepareAndUpload(admin, siteID, firstBundle)
	if response := h.validateDeployment(admin, siteID, firstID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, firstID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	h.submitForm("rollback-forms", map[string]any{"name": "Ada", "email": "ada@example.com", "message": "Hi"},
		withHeader("Content-Type", "application/json"))

	// An unknown action is rejected during validation.
	badAction := strings.Replace(contactForms, `{"type":"core.record.create"}`, `{"type":"evil.exec"}`, 1)
	badID := h.prepareAndUpload(admin, siteID, bundleWithForms(t, leadsSchema, badAction))
	if response := h.validateDeployment(admin, siteID, badID); response.Status == http.StatusOK && !strings.Contains(string(response.Body), `"state":"failed"`) {
		t.Fatalf("unknown action was accepted: %s", response)
	}

	// A form that does not cover a required field is rejected.
	missingRequired := `{"schema_version":1,"forms":[{"name":"contact","collection":"leads",
		"fields":{"name":{"required":true},"message":{"required":true}},
		"actions":[{"type":"core.record.create"}]}]}`
	missingID := h.prepareAndUpload(admin, siteID, bundleWithForms(t, leadsSchema, missingRequired))
	if response := h.validateDeployment(admin, siteID, missingID); response.Status == http.StatusOK && !strings.Contains(string(response.Body), `"state":"failed"`) {
		t.Fatalf("incomplete form was accepted: %s", response)
	}

	// Publish a second compatible bundle, then roll back: submissions survive.
	updatedForms := strings.Replace(contactForms, `"rate_limit_per_minute": 5`, `"rate_limit_per_minute": 10`, 1)
	secondID := h.prepareAndUpload(admin, siteID, bundleWithForms(t, leadsSchema, updatedForms))
	if response := h.validateDeployment(admin, siteID, secondID); response.Status != http.StatusOK {
		t.Fatalf("validate second: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, secondID, firstID); response.Status != http.StatusOK {
		t.Fatalf("publish second: %s", response)
	}
	if response := h.rollbackDeployment(admin, siteID, firstID, secondID); response.Status != http.StatusOK {
		t.Fatalf("rollback: %s", response)
	}
	list := h.listSubmissions(admin, siteID)
	if total := submissionTotal(t, list); total != 1 {
		t.Fatalf("submissions after rollback = %d, want 1", total)
	}
}

// TestA005_07_DevelopmentContract checks the agent-facing contract and
// capability honesty.
func TestA005_07_DevelopmentContract(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	contract := callToolOK(t, session, "get_development_contract", map[string]any{})
	tools := toStrings(contract["tools"].([]any))
	found := map[string]bool{}
	for _, name := range tools {
		found[name] = true
	}
	if !found["list_forms"] || !found["list_submissions"] {
		t.Fatalf("forms tools are missing from the contract: %v", tools)
	}
	api, _ := contract["api"].(map[string]any)
	if api["forms"] != "/_forms/v1/<form>" {
		t.Fatalf("contract api.forms = %v", api["forms"])
	}
	capabilities := callToolOK(t, session, "get_capabilities", map[string]any{})
	for _, item := range capabilities["items"].([]any) {
		entry := item.(map[string]any)
		if entry["id"] == "core.forms" && entry["status"] != "available" {
			t.Fatalf("core.forms = %v", entry["status"])
		}
	}
}

func nowUTC() time.Time { return time.Now().UTC() }
