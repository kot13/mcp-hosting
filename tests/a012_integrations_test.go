package tests

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/integrations"
)

type integrationMailRecord struct {
	To      string
	Subject string
	Body    string
}

type integrationRecordingMailer struct {
	mu    sync.Mutex
	fail  bool
	sends []integrationMailRecord
}

func (m *integrationRecordingMailer) Send(_ context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return context.DeadlineExceeded
	}
	m.sends = append(m.sends, integrationMailRecord{To: to, Subject: subject, Body: body})
	return nil
}

func (m *integrationRecordingMailer) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sends)
}

func (m *integrationRecordingMailer) setFail(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = fail
}

func newIntegrationHarness(t *testing.T, mailer *integrationRecordingMailer, maxAttempts int) *harness {
	t.Helper()
	return newHarnessWithOptions(t, app.Options{TuneIntegrations: func(cfg *integrations.ServiceConfig) {
		cfg.Mailer = mailer
		cfg.Workers = 4
		cfg.PerIntegration = 1
		cfg.MaxAttempts = maxAttempts
		cfg.RetryBase = time.Second
		cfg.RetryMax = time.Minute
		cfg.AttemptTimeout = 2 * time.Second
		cfg.PollInterval = 10 * time.Millisecond
	}})
}

const formIntegrationConfig = `{
  "schema_version": 1,
  "integrations": [
    {"id":"manager_email","type":"email","events":["form.submitted"],"config":{"to":["manager@example.test"]}}
  ]
}`

func bundleWithFormIntegration(t *testing.T, integration string) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Forms Integration","public_dir":"public","backend":{"collections":"backend/collections.json","forms":"backend/forms.json","integrations":"backend/integrations.json"},"routing":{"clean_urls":true,"not_found":"404.html"}}`
	formsNoNotify := `{
  "schema_version": 1,
  "forms": [{
    "name": "contact",
    "collection": "leads",
    "fields": {
      "name": {"required": true, "max_length": 100},
      "email": {"required": true, "format": "email", "max_length": 200},
      "message": {"required": true, "max_length": 2000}
    },
    "protection": {"rate_limit_per_minute": 50, "honeypot": "website"},
    "actions": [{"type":"core.record.create"}]
  }]
}`
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>Forms</h1>`)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><h1>404</h1>`)},
		{Name: "backend/collections.json", Body: []byte(leadsSchema)},
		{Name: "backend/forms.json", Body: []byte(formsNoNotify)},
		{Name: "backend/integrations.json", Body: []byte(integration)},
	})
}

func integrationRows(t *testing.T, h *harness, siteID string) (eventIDs []string, statuses []string, payloads []string) {
	t.Helper()
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	rows, err := handle.DB.Query(`SELECT event_id, status, payload FROM _integration_deliveries ORDER BY integration_id, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var eventID, status, payload string
		if err := rows.Scan(&eventID, &status, &payload); err != nil {
			t.Fatal(err)
		}
		eventIDs = append(eventIDs, eventID)
		statuses = append(statuses, status)
		payloads = append(payloads, payload)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return eventIDs, statuses, payloads
}

func TestA012FormOutboxAndDelivery(t *testing.T) {
	mailer := &integrationRecordingMailer{}
	h := newIntegrationHarness(t, mailer, 3)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Forms Integration", "integration-forms")
	deploymentID := h.prepareAndUpload(admin, siteID, bundleWithFormIntegration(t, formIntegrationConfig))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	response := h.submitForm("integration-forms", map[string]any{
		"name": "Ada", "email": "ada@example.test", "message": "Need a quote",
	}, withHeader("Idempotency-Key", "form-integration-one"))
	if response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	if mailer.count() != 0 {
		t.Fatal("integration sent synchronously in the request")
	}
	eventIDs, statuses, payloads := integrationRows(t, h, siteID)
	if len(eventIDs) != 1 || statuses[0] != "pending" {
		t.Fatalf("outbox rows: ids=%v statuses=%v", eventIDs, statuses)
	}
	if !strings.Contains(payloads[0], `"form_name":"contact"`) || !strings.Contains(payloads[0], `"name":"Ada"`) {
		t.Fatalf("event payload: %s", payloads[0])
	}
	if strings.Contains(payloads[0], "form-integration-one") {
		t.Fatal("idempotency key leaked into event payload")
	}

	// The committed queue survives a process restart before any dispatch.
	h.restart()
	stats, err := h.app.Integrations.ProcessOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Delivered != 1 {
		t.Fatalf("stats: %+v", stats)
	}
	if mailer.count() != 1 {
		t.Fatalf("mail sends = %d", mailer.count())
	}
	record := mailer.sends[0]
	if record.To != "manager@example.test" || !strings.Contains(record.Body, eventIDs[0]) || !strings.Contains(record.Body, "Need a quote") {
		t.Fatalf("unexpected mail: %+v", record)
	}
	_, statuses, payloads = integrationRows(t, h, siteID)
	if statuses[0] != "delivered" || payloads[0] != "" {
		t.Fatalf("after delivery: status=%s payload=%q", statuses[0], payloads[0])
	}

	// A replay of the same submission does not enqueue a second event.
	replay := h.submitForm("integration-forms", map[string]any{
		"name": "Ada", "email": "ada@example.test", "message": "Need a quote",
	}, withHeader("Idempotency-Key", "form-integration-one"))
	if replay.Status != http.StatusCreated && replay.Status != http.StatusOK {
		t.Fatalf("replay: %s", replay)
	}
	eventIDs2, _, _ := integrationRows(t, h, siteID)
	if len(eventIDs2) != 1 || eventIDs2[0] != eventIDs[0] {
		t.Fatalf("replay created another event: %v", eventIDs2)
	}
}

func TestA012FullExportRequiresPIIScopeForFormDeliveries(t *testing.T) {
	h := newIntegrationHarness(t, &integrationRecordingMailer{}, 3)
	h.bootstrapAdmin()
	owner := h.newOwner("Export Owner")
	token := h.issueToken(owner, "sites:write", "sites:read").Token
	siteID := h.newSite(token, "Export Forms", "integration-export")
	deploymentID := h.prepareAndUpload(token, siteID, bundleWithFormIntegration(t, formIntegrationConfig))
	if response := h.validateDeployment(token, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(token, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	if response := h.submitForm("integration-export", map[string]any{
		"name": "Synthetic Contact", "email": "contact@example.test", "message": "Synthetic request",
	}); response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	args := map[string]any{"site_id": siteID}
	reader := h.mcpConnect(t, h.issueToken(owner, "sites:read").Token)
	if result := callToolError(t, reader, "prepare_export", args); result["code"] != "forbidden" {
		t.Fatalf("export must require PII scope: %+v", result)
	}
	piiReader := h.mcpConnect(t, h.issueToken(owner, "sites:read", "commerce:pii:read").Token)
	callToolOK(t, piiReader, "prepare_export", args)
}

func TestA012FormEventWaitsForWorkerAndRetries(t *testing.T) {
	mailer := &integrationRecordingMailer{fail: true}
	h := newIntegrationHarness(t, mailer, 3)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Forms Retry", "integration-retry")
	deploymentID := h.prepareAndUpload(admin, siteID, bundleWithFormIntegration(t, formIntegrationConfig))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	if response := h.submitForm("integration-retry", map[string]any{
		"name": "Ada", "email": "ada@example.test", "message": "Retry",
	}); response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	stats, err := h.app.Integrations.ProcessOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Retried != 1 {
		t.Fatalf("stats: %+v", stats)
	}
	if mailer.count() != 0 {
		t.Fatal("failed delivery unexpectedly counted")
	}
	// The retry budget is durable and the same event id is still present.
	_, statuses, payloads := integrationRows(t, h, siteID)
	if statuses[0] != "pending" || payloads[0] == "" {
		t.Fatalf("after failure: %s %q", statuses[0], payloads[0])
	}
}

func TestA012SecretsFileIsSiteScoped(t *testing.T) {
	mailer := &integrationRecordingMailer{}
	h := newIntegrationHarness(t, mailer, 3)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Secret Store", "integration-secret")
	config := `{"schema_version":1,"integrations":[{"id":"tg","type":"telegram","events":["order.created"],"config":{"chat_id":"1","bot_token":"secret:tg_token"}}]}`
	deploymentID := h.prepareAndUpload(admin, siteID, bundleWithFormIntegration(t, config))
	// The config above has no email but references a secret that is not yet
	// bound. Publication succeeds; availability reports the missing binding.
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	items, err := h.app.Integrations.ListIntegrations(context.Background(), siteID, h.activeDeployment(admin, siteID))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Available || items[0].Reason != "secret_unavailable" {
		t.Fatalf("availability: %+v", items)
	}
	// Binding the value for this site makes it available without republishing.
	body, _ := json.Marshal(integrations.SecretFile{SchemaVersion: 1, Secrets: []integrations.SecretEntry{{SiteID: siteID, Name: "tg_token", Value: "synthetic-test-token"}}})
	if err := os.WriteFile(filepath.Join(h.cfg.DataDir, "integration-secrets.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	items, err = h.app.Integrations.ListIntegrations(context.Background(), siteID, h.activeDeployment(admin, siteID))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || !items[0].Available {
		t.Fatalf("after secret binding: %+v", items)
	}
	if strings.Contains(string(items[0].Config), "synthetic-test-token") {
		t.Fatal("secret value leaked into list")
	}
}

const orderIntegrationConfig = `{
  "schema_version": 1,
  "integrations": [
    {"id":"manager_email","type":"email","events":["order.created"],"config":{"to":["orders@example.test"]}}
  ]
}`

func commerceBundleWithIntegration(t *testing.T, integration string) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Commerce Integration","public_dir":"public","backend":{"collections":"backend/collections.json","commerce":"backend/commerce.json","integrations":"backend/integrations.json"},"routing":{"clean_urls":true,"not_found":"404.html"}}`
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>Shop</h1>`)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><h1>404</h1>`)},
		{Name: "backend/collections.json", Body: []byte(commerceProductSchema)},
		{Name: "backend/commerce.json", Body: []byte(commerceDeclaration)},
		{Name: "backend/integrations.json", Body: []byte(integration)},
	})
}

func publishCommerceWithIntegration(t *testing.T, h *harness, admin, slug string) (string, string) {
	t.Helper()
	siteID := h.newSite(admin, "Commerce Integration", slug)
	deploymentID := h.prepareAndUpload(admin, siteID, commerceBundleWithIntegration(t, orderIntegrationConfig))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate commerce integration bundle: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish commerce integration bundle: %s", response)
	}
	response := h.upsert(admin, siteID, "products", []map[string]any{
		{"name": "Coffee", "price": 129900, "active": true, "sku": "COFFEE-1"},
	})
	if response.Status/100 != 2 {
		t.Fatalf("seed product: %s", response)
	}
	var envelope struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	response.decode(t, &envelope)
	if len(envelope.Items) != 1 {
		t.Fatalf("unexpected products: %s", response)
	}
	return siteID, envelope.Items[0].ID
}

func TestA012OrderOutboxAndDelivery(t *testing.T) {
	mailer := &integrationRecordingMailer{}
	h := newIntegrationHarness(t, mailer, 3)
	admin := h.bootstrapAdmin()
	siteID, productID := publishCommerceWithIntegration(t, h, admin, "integration-orders")
	client := newCommerceTestClient(t, h, "integration-orders")

	added := client.do(t, http.MethodPost, "/_api/commerce/v1/cart/items", map[string]any{
		"product_id": productID, "quantity": 2,
	})
	if added.Status != http.StatusOK {
		t.Fatalf("add to cart: %s", added)
	}
	var cart struct {
		Quote *struct {
			Token      string `json:"token"`
			TotalMinor int64  `json:"total_minor"`
		} `json:"quote"`
	}
	added.decode(t, &cart)
	if cart.Quote == nil {
		t.Fatalf("cart has no quote: %s", added)
	}
	body := map[string]any{
		"customer":    map[string]any{"name": "Ada", "phone": "+12025550123"},
		"quote_token": cart.Quote.Token,
	}
	options := []requestOption{
		withHeader("Cookie", client.cookie), withHeader("X-Commerce-CSRF", client.csrf),
		withHeader("Idempotency-Key", "order-integration-one"),
		withHeader("Origin", "http://integration-orders.localhost:8080"),
		withHeader("Sec-Fetch-Site", "same-origin"),
	}
	removeFault := rejectDeliveryWrites(t, h, siteID)
	broken := h.request(http.MethodPost, "integration-orders.localhost", "/_api/commerce/v1/checkout", body, options...)
	removeFault()
	if broken.Status != http.StatusInternalServerError {
		t.Fatalf("outbox failure was not returned by checkout: %s", broken)
	}
	response := h.request(http.MethodPost, "integration-orders.localhost", "/_api/commerce/v1/checkout", body, options...)
	if response.Status != http.StatusCreated {
		t.Fatalf("checkout: %s", response)
	}
	var created struct {
		Order struct {
			ID string `json:"id"`
		} `json:"order"`
	}
	response.decode(t, &created)
	if created.Order.ID == "" {
		t.Fatalf("checkout returned no order: %s", response)
	}
	if mailer.count() != 0 {
		t.Fatal("order integration sent synchronously in checkout")
	}
	eventIDs, statuses, payloads := integrationRows(t, h, siteID)
	if len(eventIDs) != 1 || statuses[0] != "pending" {
		t.Fatalf("order outbox: ids=%v statuses=%v", eventIDs, statuses)
	}
	if !strings.Contains(payloads[0], `"event_type":"order.created"`) ||
		!strings.Contains(payloads[0], `"order_id":"`+created.Order.ID+`"`) ||
		!strings.Contains(payloads[0], `"customer_data":{"name":"Ada"`) {
		t.Fatalf("order event payload: %s", payloads[0])
	}

	// Replaying the committed checkout returns the same order and does not add
	// another outbox row.
	replay := h.request(http.MethodPost, "integration-orders.localhost", "/_api/commerce/v1/checkout", body, options...)
	if replay.Status != http.StatusOK {
		t.Fatalf("checkout replay: %s", replay)
	}
	eventIDs2, _, _ := integrationRows(t, h, siteID)
	if len(eventIDs2) != 1 || eventIDs2[0] != eventIDs[0] {
		t.Fatalf("checkout replay created another event: %v", eventIDs2)
	}

	stats, err := h.app.Integrations.ProcessOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Delivered != 1 || mailer.count() != 1 {
		t.Fatalf("stats=%+v sends=%d", stats, mailer.count())
	}
	if !strings.Contains(mailer.sends[0].Body, "Coffee") {
		t.Fatalf("order email body: %s", mailer.sends[0].Body)
	}
}

func TestA012MCPListTestAndRetry(t *testing.T) {
	mailer := &integrationRecordingMailer{}
	h := newIntegrationHarness(t, mailer, 1)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "MCP Integrations", "integration-mcp")
	deploymentID := h.prepareAndUpload(admin, siteID, bundleWithFormIntegration(t, formIntegrationConfig))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	session := h.mcpConnect(t, admin)

	listed := callToolOK(t, session, "integrations_list", map[string]any{"site_id": siteID})
	items, _ := listed["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("integrations_list: %+v", listed)
	}
	first, _ := items[0].(map[string]any)
	if first["id"] != "manager_email" || first["available"] != true {
		t.Fatalf("integration item: %+v", first)
	}

	validation := callToolOK(t, session, "integrations_test", map[string]any{
		"site_id": siteID, "integration_id": "manager_email",
	})
	if validation["confirmation_required"] != true || mailer.count() != 0 {
		t.Fatalf("validation/probe without token: %+v sends=%d", validation, mailer.count())
	}
	token, _ := validation["confirmation_token"].(string)
	if token == "" {
		t.Fatal("integrations_test returned no confirmation token")
	}
	probed := callToolOK(t, session, "integrations_test", map[string]any{
		"site_id": siteID, "integration_id": "manager_email", "confirm_token": token,
	})
	if probed["confirmation_required"] != false || mailer.count() != 1 {
		t.Fatalf("confirmed probe: %+v sends=%d", probed, mailer.count())
	}

	// Produce a real event and let the one-attempt policy fail it.
	response := h.submitForm("integration-mcp", map[string]any{
		"name": "Ada", "email": "ada@example.test", "message": "Retry through MCP",
	})
	if response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	mailer.setFail(true)
	stats, err := h.app.Integrations.ProcessOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Failed != 1 {
		t.Fatalf("failed delivery stats: %+v", stats)
	}
	journal := callToolOK(t, session, "integration_deliveries_list", map[string]any{
		"site_id": siteID, "status": "failed",
	})
	journalItems, _ := journal["items"].([]any)
	if len(journalItems) != 1 {
		t.Fatalf("deliveries_list: %+v", journal)
	}
	delivery, _ := journalItems[0].(map[string]any)
	if _, hasPayload := delivery["payload"]; hasPayload {
		t.Fatal("delivery list leaked payload")
	}
	deliveryID, _ := delivery["id"].(string)
	if deliveryID == "" {
		t.Fatal("delivery list returned no id")
	}

	preview := callToolOK(t, session, "integration_delivery_retry", map[string]any{
		"site_id": siteID, "delivery_id": deliveryID,
	})
	if preview["confirmation_required"] != true {
		t.Fatalf("retry preview: %+v", preview)
	}
	retryToken, _ := preview["confirmation_token"].(string)
	if retryToken == "" {
		t.Fatal("retry returned no confirmation token")
	}
	mailer.setFail(false)
	retried := callToolOK(t, session, "integration_delivery_retry", map[string]any{
		"site_id": siteID, "delivery_id": deliveryID, "confirm_token": retryToken,
	})
	updated, _ := retried["delivery"].(map[string]any)
	if updated["status"] != "pending" {
		t.Fatalf("retried delivery: %+v", retried)
	}
	stats, err = h.app.Integrations.ProcessOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Delivered != 1 {
		t.Fatalf("final stats: %+v", stats)
	}
}

func TestA012IntegrationsAreScopeProtected(t *testing.T) {
	mailer := &integrationRecordingMailer{}
	h := newIntegrationHarness(t, mailer, 3)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Scoped Integrations", "integration-scope")
	deploymentID := h.prepareAndUpload(admin, siteID, bundleWithFormIntegration(t, formIntegrationConfig))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	// The management API uses the new scopes and does not expose secret values.
	response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/integrations", nil, withToken(admin))
	if response.Status != http.StatusOK || strings.Contains(response.String(), "password") {
		t.Fatalf("management list: %s", response)
	}
	account, err := h.app.Accounts.Admin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	limited := h.issueToken(account.ID, "sites:read").Token
	session := h.mcpConnect(t, limited)
	callToolError(t, session, "integrations_list", map[string]any{"site_id": siteID})

	reader := h.issueToken(account.ID, "integrations:read").Token
	readSession := h.mcpConnect(t, reader)
	read := callToolOK(t, readSession, "integrations_list", map[string]any{"site_id": siteID})
	if _, ok := read["items"].([]any); !ok {
		t.Fatalf("integrations:read token could not list: %+v", read)
	}
}

func TestA012IntegrationOperationsAreIsolatedAcrossAccounts(t *testing.T) {
	h := newIntegrationHarness(t, &integrationRecordingMailer{fail: true}, 1)
	h.bootstrapAdmin()
	owner := h.newOwner("Integration owner")
	visitor := h.newOwner("Another account")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write", "integrations:read", "integrations:write").Token
	visitorToken := h.issueToken(visitor, "sites:read", "sites:write", "integrations:read", "integrations:write").Token
	siteID := publishIntegrationForm(t, h, ownerToken, "isolated-integrations", formIntegrationConfig, "")
	foreignSiteID := h.newSite(visitorToken, "Other site", "other-integrations")
	payload := map[string]any{"name": "Synthetic Contact", "email": "contact@example.test", "message": "Test"}
	if response := h.submitForm("isolated-integrations", payload); response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	ctx := t.Context()
	if stats, err := h.app.Integrations.ProcessOnce(ctx); err != nil || stats.Failed != 1 {
		t.Fatalf("failed delivery: %+v, %v", stats, err)
	}
	page, err := h.app.Integrations.ListDeliveries(ctx, siteID, integrations.DeliveryFilter{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("delivery journal: %+v, %v", page, err)
	}
	deliveryID := page.Items[0].ID
	session := h.mcpConnect(t, visitorToken)
	for _, test := range []struct {
		tool string
		args map[string]any
	}{
		{"integrations_list", map[string]any{"site_id": siteID}},
		{"integrations_test", map[string]any{"site_id": siteID, "integration_id": "manager_email"}},
		{"integration_deliveries_list", map[string]any{"site_id": siteID}},
		{"integration_delivery_retry", map[string]any{"site_id": siteID, "delivery_id": deliveryID}},
		{"integration_delivery_retry", map[string]any{"site_id": foreignSiteID, "delivery_id": deliveryID}},
	} {
		if result := callToolError(t, session, test.tool, test.args); result["code"] != "not_found" {
			t.Fatalf("%s returned %+v", test.tool, result)
		}
	}
	for _, test := range []struct{ method, path string }{
		{http.MethodGet, siteID + "/integrations"},
		{http.MethodPost, siteID + "/integrations/manager_email/test"},
		{http.MethodGet, siteID + "/integration-deliveries"},
		{http.MethodPost, siteID + "/integration-deliveries/" + deliveryID + "/retry"},
		{http.MethodPost, foreignSiteID + "/integration-deliveries/" + deliveryID + "/retry"},
	} {
		var body any
		if test.method == http.MethodPost {
			body = map[string]bool{"confirm": false}
		}
		if response := h.request(test.method, managementHost, "/management/v1/sites/"+test.path, body, withToken(visitorToken)); response.Status != http.StatusNotFound {
			t.Fatalf("%s %s: %s", test.method, test.path, response)
		}
	}
}

func publishIntegrationForm(t *testing.T, h *harness, token, slug, declaration, expectedActive string) string {
	t.Helper()
	siteID := h.newSite(token, "Integration Form", slug)
	publishIntegrationRelease(t, h, token, siteID, declaration, expectedActive)
	return siteID
}

func publishIntegrationRelease(t *testing.T, h *harness, token, siteID, declaration, expectedActive string) string {
	t.Helper()
	deploymentID := h.prepareAndUpload(token, siteID, bundleWithFormIntegration(t, declaration))
	if response := h.validateDeployment(token, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(token, siteID, deploymentID, expectedActive); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	return deploymentID
}

func TestA012FormWithoutIntegrationsKeepsQuotaHeadroom(t *testing.T) {
	const quota = 1 << 20
	h := newHarness(t, func(cfg *config.Config) { cfg.SiteDBQuotaBytes = quota })
	admin := h.bootstrapAdmin()
	const slug = "quota-no-integrations"
	siteID := h.publishFormsSite(admin, slug, leadsSchema, contactForms)

	handle, err := h.app.SiteDB.Acquire(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	// Leave room for a small submission and owner notification, but less
	// than the former fixed reserve charged to forms without subscribers.
	if _, err := handle.DB.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.DB.ExecContext(t.Context(), `CREATE TABLE quota_fixture (padding BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.DB.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	extra := quota - h.app.SiteDB.DataSize(siteID) - (340 << 10)
	if extra < 0 {
		t.Fatal("quota fixture leaves no room for padding")
	}
	if _, err := handle.DB.ExecContext(t.Context(), `INSERT INTO quota_fixture VALUES (zeroblob(?))`, extra); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.DB.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	response := h.submitForm(slug, map[string]any{
		"name": "Synthetic Contact", "email": "contact@example.test", "message": "Test",
	})
	if response.Status != http.StatusCreated {
		t.Fatalf("form with no integration did not use remaining quota: %s", response)
	}
	_, statuses, _ := integrationRows(t, h, siteID)
	if len(statuses) != 0 {
		t.Fatalf("unexpected integration deliveries: %v", statuses)
	}
}

func TestA012FormAndOutboxRollBackTogetherOnStorageFailure(t *testing.T) {
	h := newIntegrationHarness(t, &integrationRecordingMailer{}, 3)
	admin := h.bootstrapAdmin()
	const slug = "atomic-integration"
	siteID := publishIntegrationForm(t, h, admin, slug, formIntegrationConfig, "")
	handle, err := h.app.SiteDB.Acquire(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	removeFault := rejectDeliveryWrites(t, h, siteID)
	payload := map[string]any{"name": "Synthetic Contact", "email": "contact@example.test", "message": "Test"}
	key := withHeader("Idempotency-Key", "fixture-atomic")
	if response := h.submitForm(slug, payload, key); response.Status != http.StatusServiceUnavailable {
		t.Fatalf("write failure was not returned: %s", response)
	}
	for _, table := range []string{"c_leads", "_form_idempotency", "_integration_deliveries"} {
		var count int
		if err := handle.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("rollback left %d rows in %s: %v", count, table, err)
		}
	}
	removeFault()
	if response := h.submitForm(slug, payload, key); response.Status != http.StatusCreated {
		t.Fatalf("resubmission: %s", response)
	}
}

func rejectDeliveryWrites(t *testing.T, h *harness, siteID string) func() {
	t.Helper()
	handle, err := h.app.SiteDB.Acquire(t.Context(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(handle.Release)
	if _, err := handle.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_delivery_fixture
		BEFORE INSERT ON _integration_deliveries BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := handle.DB.ExecContext(t.Context(), "DROP TRIGGER reject_delivery_fixture"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestA012RollbackAndBackupPreserveQueue(t *testing.T) {
	mailer := &integrationRecordingMailer{}
	h := newIntegrationHarness(t, mailer, 3)
	admin := h.bootstrapAdmin()
	const slug = "restore-integrations"
	siteID := h.newSite(admin, "Integration Restore", slug)
	original := publishIntegrationRelease(t, h, admin, siteID, formIntegrationConfig, "")
	payload := map[string]any{"name": "Synthetic Contact", "email": "contact@example.test", "message": "Test"}
	if response := h.submitForm(slug, payload, withHeader("Idempotency-Key", "queued-before-publish")); response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	empty := publishIntegrationRelease(t, h, admin, siteID, `{"schema_version":1,"integrations":[]}`, original)
	if response := h.submitForm(slug, payload, withHeader("Idempotency-Key", "while-disabled")); response.Status != http.StatusCreated {
		t.Fatalf("submit without a target: %s", response)
	}
	if response := h.rollbackDeployment(admin, siteID, original, empty); response.Status != http.StatusOK {
		t.Fatalf("rollback: %s", response)
	}
	if response := h.submitForm(slug, payload, withHeader("Idempotency-Key", "after-rollback")); response.Status != http.StatusCreated {
		t.Fatalf("submit after rollback: %s", response)
	}
	ids, statuses, _ := integrationRows(t, h, siteID)
	if len(ids) != 2 || ids[0] == ids[1] || statuses[0] != "pending" || statuses[1] != "pending" {
		t.Fatalf("queue after rollback: %v %v", ids, statuses)
	}
	metricsResponse, err := h.operator.Client().Get(h.operator.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := io.ReadAll(metricsResponse.Body)
	_ = metricsResponse.Body.Close()
	if err != nil || !strings.Contains(string(metrics), `mcp_hosting_integration_deliveries{status="pending"} 2`) ||
		strings.Contains(string(metrics), "Synthetic Contact") {
		t.Fatalf("queue metrics are incomplete or expose payload data: %v", err)
	}
	ctx := t.Context()
	snapshot, err := h.app.Backup.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := h.cfg
	cfg.DataDir = filepath.Join(t.TempDir(), "restored")
	if _, err := h.app.Backup.RestoreToDirectory(ctx, snapshot.ID, cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	options := h.appOptions
	options.AllowInProcessRenderForTests = true
	restored, err := app.Open(ctx, cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	page, err := restored.Integrations.ListDeliveries(ctx, siteID, integrations.DeliveryFilter{Status: "pending"})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("restored journal: %+v, %v", page, err)
	}
	for _, row := range page.Items {
		if row.EventID != ids[0] && row.EventID != ids[1] {
			t.Fatalf("event ID changed after restore: %s", row.EventID)
		}
	}
	if stats, err := restored.Integrations.ProcessOnce(ctx); err != nil || stats.Delivered != 1 || mailer.count() != 1 {
		t.Fatalf("restored delivery: %+v, %v, sends=%d", stats, err, mailer.count())
	}
}

func TestA012ContractReportsResolvedSettingsAndAdapterAvailability(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.IntegrationSettings.Workers = 7
		cfg.IntegrationSettings.AttemptTimeout = 3 * time.Second
	})
	session := h.mcpConnect(t, h.bootstrapAdmin())
	contract := callToolOK(t, session, "get_development_contract", nil)
	bundle, _ := contract["bundle"].(map[string]any)
	limits, _ := bundle["limits"].(map[string]any)
	if limits["integration_workers"] != float64(7) || limits["integration_attempt_timeout_ms"] != float64(3000) {
		t.Fatalf("contract does not report configured limits: %+v", limits)
	}
	for _, item := range contract["capabilities"].([]any) {
		capability, _ := item.(map[string]any)
		if capability["id"] != "core.integrations" {
			continue
		}
		adapters, _ := capability["adapters"].(map[string]any)
		email, _ := adapters["email"].(map[string]any)
		webhook, _ := adapters["webhook"].(map[string]any)
		if email["available"] != false || email["reason"] != "email_unavailable" ||
			webhook["available"] != true || webhook["requires_site_secret"] != true {
			t.Fatalf("unexpected adapter availability: %+v", adapters)
		}
		return
	}
	t.Fatal("contract omits the integrations capability")
}

func TestA012RetryRejectsPreviouslyConfirmedTargetAfterPublish(t *testing.T) {
	mailer := &integrationRecordingMailer{fail: true}
	h := newIntegrationHarness(t, mailer, 1)
	admin := h.bootstrapAdmin()
	const slug = "confirmed-target"
	siteID := h.newSite(admin, "Confirmed target", slug)
	first := publishIntegrationRelease(t, h, admin, siteID, formIntegrationConfig, "")
	if response := h.submitForm(slug, map[string]any{
		"name": "Synthetic Contact", "email": "sender@example.test", "message": "Test",
	}); response.Status != http.StatusCreated {
		t.Fatalf("submit: %s", response)
	}
	stats, err := h.app.Integrations.ProcessOnce(t.Context())
	if err != nil || stats.Failed != 1 {
		t.Fatalf("sweep: %+v, %v", stats, err)
	}
	page, err := h.app.Integrations.ListDeliveries(t.Context(), siteID, integrations.DeliveryFilter{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("delivery journal: %+v, %v", page, err)
	}
	delivery := page.Items[0]
	path := "/management/v1/sites/" + siteID + "/integration-deliveries/" + delivery.ID + "/retry"
	post := func(body map[string]any) apiResponse {
		return h.request(http.MethodPost, managementHost, path, body, withToken(admin))
	}
	readPreview := func(response apiResponse, expectedRecipient string) string {
		t.Helper()
		var preview struct {
			Token  string `json:"confirmation_token"`
			Impact struct {
				Target struct {
					Config struct {
						To []string `json:"to"`
					} `json:"config"`
				} `json:"target"`
			} `json:"impact"`
		}
		if response.Status != http.StatusConflict {
			t.Fatalf("preview status: %s", response)
		}
		response.decode(t, &preview)
		if preview.Token == "" || len(preview.Impact.Target.Config.To) != 1 || preview.Impact.Target.Config.To[0] != expectedRecipient {
			t.Fatal("preview did not show the expected target and confirmation token")
		}
		return preview.Token
	}
	oldHTTP := readPreview(post(map[string]any{}), "manager@example.test")
	session := h.mcpConnect(t, admin)
	args := map[string]any{"site_id": siteID, "delivery_id": delivery.ID}
	oldMCP := callToolOK(t, session, "integration_delivery_retry", args)["confirmation_token"]
	if oldMCP == nil || oldMCP == "" {
		t.Fatal("MCP retry returned no token")
	}

	next := strings.ReplaceAll(formIntegrationConfig, "manager@example.test", "next@example.test")
	publishIntegrationRelease(t, h, admin, siteID, next, first)
	args["confirm_token"] = oldMCP
	if result := callToolError(t, session, "integration_delivery_retry", args); result["code"] != "confirmation_invalid" {
		t.Fatalf("MCP did not require a fresh confirmation: %+v", result)
	}
	if response := post(map[string]any{"confirm_token": oldHTTP}); response.Status != http.StatusConflict ||
		!strings.Contains(string(response.Body), "confirmation_invalid") {
		t.Fatalf("HTTP did not require a fresh confirmation: %s", response)
	}

	fresh := readPreview(post(map[string]any{"confirm": true}), "next@example.test")
	current, err := h.app.Integrations.GetDelivery(t.Context(), siteID, delivery.ID)
	if err != nil || current.Status != "failed" || current.RetryRound != delivery.RetryRound {
		t.Fatalf("delivery changed without fresh approval: %+v, %v", current, err)
	}
	mailer.setFail(false)
	if response := post(map[string]any{"confirm_token": fresh}); response.Status != http.StatusOK {
		t.Fatalf("approved retry: %s", response)
	}
	stats, err = h.app.Integrations.ProcessOnce(t.Context())
	if err != nil || stats.Delivered != 1 || mailer.count() != 1 || mailer.sends[0].To != "next@example.test" {
		t.Fatalf("approved delivery: %+v, %v", stats, err)
	}
}
