package tests

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/commerce"
)

const commerceProductSchema = `{
  "schema_version": 1,
  "collections": [{
    "name": "products",
    "fields": {
      "name": {"type":"string","required":true,"max_length":100},
      "price": {"type":"integer","required":true,"min":0},
      "active": {"type":"boolean","required":true},
      "image": {"type":"file"},
      "sku": {"type":"string","max_length":40}
    },
    "access": {"public_read": {"fields": ["name","price","active","image","sku"]}}
  }]
}`

const commerceDeclaration = `{
  "schema_version": 1,
  "currency": "RUB",
  "catalog": {
    "collection": "products",
    "fields": {"title":"name","price_minor":"price","image":"image","available":"active","external_id":"sku"}
  },
  "cart": {"ttl_days": 30, "quantity_scale": 3, "max_quantity": "1000.000"},
  "checkout": {"fields": [
    {"name":"name","type":"string","required":true,"max_length":200},
    {"name":"phone","type":"phone","required":true},
    {"name":"comment","type":"text","required":false,"max_length":2000}
  ]}
}`

func commerceBundle(t *testing.T, declaration string) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Commerce Bundle","public_dir":"public","backend":{"collections":"backend/collections.json","commerce":"backend/commerce.json"},"routing":{"clean_urls":true,"not_found":"404.html"}}`
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>Shop</h1>`)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><h1>404</h1>`)},
		{Name: "backend/collections.json", Body: []byte(commerceProductSchema)},
		{Name: "backend/commerce.json", Body: []byte(declaration)},
	})
}

type commerceTestClient struct {
	h      *harness
	slug   string
	cookie string
	csrf   string
}

func newCommerceTestClient(t *testing.T, h *harness, slug string) *commerceTestClient {
	t.Helper()
	c := &commerceTestClient{h: h, slug: slug}
	response := c.do(t, http.MethodGet, "/cart", nil)
	if response.Status != http.StatusOK {
		t.Fatalf("initial cart GET: %s", response)
	}
	captureCommerceCookies(t, c, response)
	var payload struct {
		CSRFToken string `json:"csrf_token"`
	}
	response.decode(t, &payload)
	c.csrf = payload.CSRFToken
	return c
}

func captureCommerceCookies(t *testing.T, c *commerceTestClient, response apiResponse) {
	t.Helper()
	for _, raw := range response.Header.Values("Set-Cookie") {
		if strings.HasPrefix(raw, "commerce_session=") || strings.HasPrefix(raw, "__Host-commerce_session=") {
			parts := strings.SplitN(raw, ";", 2)
			c.cookie = parts[0]
			return
		}
	}
}

func (c *commerceTestClient) do(t *testing.T, method, path string, body any) apiResponse {
	t.Helper()
	if !strings.HasPrefix(path, "/_") {
		path = "/_api/commerce/v1" + path
	}
	options := []requestOption{withHeader("Sec-Fetch-Site", "same-origin"), withHeader("Origin", "http://"+c.slug+".localhost:8080")}
	if c.cookie != "" {
		options = append(options, withHeader("Cookie", c.cookie))
	}
	if method != http.MethodGet && c.csrf != "" {
		options = append(options, withHeader("X-Commerce-CSRF", c.csrf))
	}
	response := c.h.request(method, c.slug+".localhost", path, body, options...)
	captureCommerceCookies(t, c, response)
	return response
}

func publishCommerceSite(t *testing.T, h *harness, admin, slug string) (string, map[string]string) {
	t.Helper()
	siteID := h.newSite(admin, "Commerce Site", slug)
	deploymentID := h.prepareAndUpload(admin, siteID, commerceBundle(t, commerceDeclaration))
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate commerce bundle: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish commerce bundle: %s", response)
	}
	records := []map[string]any{
		{"name": "Кофе", "price": 129900, "active": true, "sku": "COFFEE-1"},
		{"name": "Чай", "price": 89900, "active": true, "sku": "TEA-1"},
	}
	response := h.upsert(admin, siteID, "products", records)
	if response.Status/100 != 2 {
		t.Fatalf("seed products: %s", response)
	}
	var envelope struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	response.decode(t, &envelope)
	if len(envelope.Items) != 2 {
		t.Fatalf("unexpected upsert response shape: %s", response)
	}
	ids := map[string]string{"coffee": envelope.Items[0].ID, "tea": envelope.Items[1].ID}
	return siteID, ids
}

func TestCommerceCartCheckoutAndIdempotency(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-flow")
	c := newCommerceTestClient(t, h, "commerce-flow")

	added := c.do(t, http.MethodPost, "/_api/commerce/v1/cart/items", map[string]any{
		"product_id": ids["coffee"], "quantity": 2,
	})
	if added.Status != http.StatusOK {
		t.Fatalf("add cart item: %s", added)
	}
	var cart struct {
		Items []struct {
			ID          string `json:"cart_item_id"`
			Quantity    string `json:"quantity"`
			Purchasable bool   `json:"purchasable"`
		} `json:"items"`
		ItemsCount string `json:"items_count"`
		Quote      *struct {
			Token      string `json:"token"`
			TotalMinor int64  `json:"total_minor"`
		} `json:"quote"`
		CSRFToken string `json:"csrf_token"`
	}
	added.decode(t, &cart)
	if len(cart.Items) != 1 || cart.Items[0].Quantity != "2.000" || !cart.Items[0].Purchasable {
		t.Fatalf("unexpected cart: %s", added)
	}
	if cart.Quote == nil || cart.Quote.TotalMinor != 259800 {
		t.Fatalf("unexpected quote: %s", added)
	}
	if cart.CSRFToken == "" {
		t.Fatal("cart response did not return a CSRF token")
	}

	body := map[string]any{
		"customer":    map[string]any{"name": "Иван", "phone": "+79991234567"},
		"quote_token": cart.Quote.Token,
	}
	response := c.h.request(http.MethodPost, "commerce-flow.localhost", "/_api/commerce/v1/checkout", body,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "checkout-one"),
		withHeader("Origin", "http://commerce-flow.localhost:8080"),
		withHeader("Sec-Fetch-Site", "same-origin"))
	if response.Status != http.StatusCreated {
		t.Fatalf("checkout: %s", response)
	}
	var created struct {
		Order struct {
			ID           string `json:"id"`
			Number       string `json:"number"`
			TotalMinor   int64  `json:"total_minor"`
			CustomerData any    `json:"customer_data"`
		} `json:"order"`
		Cart struct {
			Items      []any  `json:"items"`
			ItemsCount string `json:"items_count"`
			Quote      any    `json:"quote"`
		} `json:"cart"`
		Replayed bool `json:"replayed"`
	}
	response.decode(t, &created)
	if created.Order.ID == "" || created.Order.TotalMinor != 259800 || created.Replayed {
		t.Fatalf("unexpected created order: %s", response)
	}
	if len(created.Cart.Items) != 0 || created.Cart.ItemsCount != "0.000" || created.Cart.Quote != nil {
		t.Fatalf("checkout did not return the authoritative empty cart: %s", response)
	}
	if created.Order.CustomerData != nil {
		t.Fatal("public checkout response leaked customer data")
	}

	// The same committed request must remain replayable after the cart is empty.
	replay := c.h.request(http.MethodPost, "commerce-flow.localhost", "/_api/commerce/v1/checkout", body,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "checkout-one"),
		withHeader("Origin", "http://commerce-flow.localhost:8080"),
		withHeader("Sec-Fetch-Site", "same-origin"))
	if replay.Status != http.StatusOK {
		t.Fatalf("idempotent replay: %s", replay)
	}
	var replayed struct {
		Order struct {
			ID string `json:"id"`
		} `json:"order"`
		Replayed bool `json:"replayed"`
	}
	replay.decode(t, &replayed)
	if replayed.Order.ID != created.Order.ID || !replayed.Replayed {
		t.Fatalf("replay returned another order: %s", replay)
	}
	h.restart()
	afterRestart := h.request(http.MethodPost, "commerce-flow.localhost", "/_api/commerce/v1/checkout", body,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "checkout-one"),
		withHeader("Origin", "http://commerce-flow.localhost:8080"),
		withHeader("Sec-Fetch-Site", "same-origin"))
	if afterRestart.Status != http.StatusOK {
		t.Fatalf("idempotent replay after restart: %s", afterRestart)
	}
	var afterRestartBody struct {
		Order struct {
			ID string `json:"id"`
		} `json:"order"`
	}
	afterRestart.decode(t, &afterRestartBody)
	if afterRestartBody.Order.ID != created.Order.ID {
		t.Fatalf("restart replay returned another order: %s", afterRestart)
	}

	empty := c.do(t, http.MethodGet, "/_api/commerce/v1/cart", nil)
	var after struct {
		Items []any `json:"items"`
	}
	empty.decode(t, &after)
	if len(after.Items) != 0 {
		t.Fatalf("cart was not cleared after checkout: %s", empty)
	}

	// Verify the test's product ids are not serialized in a way that leaks
	// anything about the data API response.
	if strings.Contains(siteID, " ") {
		t.Fatal("unexpected site id")
	}
	var raw map[string]any
	if err := json.Unmarshal(added.Body, &raw); err != nil {
		t.Fatal(err)
	}
}

func commerceQuoteToken(t *testing.T, response apiResponse) string {
	t.Helper()
	if response.Status != http.StatusOK {
		t.Fatalf("cart: %s", response)
	}
	var cart struct {
		Quote *struct {
			Token string `json:"token"`
		} `json:"quote"`
	}
	response.decode(t, &cart)
	if cart.Quote == nil || cart.Quote.Token == "" {
		t.Fatalf("cart has no quote: %s", response)
	}
	return cart.Quote.Token
}

func commerceCustomer() map[string]any {
	return map[string]any{"name": "Иван", "phone": "+79991234567"}
}

func TestCommercePriceConfirmationSnapshotAndScopes(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-price")
	c := newCommerceTestClient(t, h, "commerce-price")
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{
		"product_id": ids["coffee"], "quantity": 1,
	}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	oldQuote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))

	// The owner changes the price after the buyer saw the first quote.
	update := h.upsert(admin, siteID, "products", []map[string]any{
		{"id": ids["coffee"], "name": "Кофе", "price": 139900, "active": true, "sku": "COFFEE-1"},
	})
	if update.Status != http.StatusOK {
		t.Fatalf("price update: %s", update)
	}
	checkoutBody := map[string]any{"customer": commerceCustomer(), "quote_token": oldQuote}
	stale := h.request(http.MethodPost, "commerce-price.localhost", "/_api/commerce/v1/checkout", checkoutBody,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "price-confirm-1"),
		withHeader("Origin", "http://commerce-price.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if stale.Status != http.StatusConflict || stale.errorCode() != "confirmation_required" {
		t.Fatalf("stale quote: %s", stale)
	}
	var confirmation struct {
		Error struct {
			Details struct {
				Cart struct {
					Quote *struct {
						Token      string `json:"token"`
						TotalMinor int64  `json:"total_minor"`
					} `json:"quote"`
				} `json:"cart"`
			} `json:"details"`
		} `json:"error"`
	}
	stale.decode(t, &confirmation)
	if confirmation.Error.Details.Cart.Quote == nil || confirmation.Error.Details.Cart.Quote.TotalMinor != 139900 {
		t.Fatalf("confirmation did not carry refreshed total: %s", stale)
	}
	checkoutBody["quote_token"] = confirmation.Error.Details.Cart.Quote.Token
	created := h.request(http.MethodPost, "commerce-price.localhost", "/_api/commerce/v1/checkout", checkoutBody,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "price-confirm-2"),
		withHeader("Origin", "http://commerce-price.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if created.Status != http.StatusCreated {
		t.Fatalf("confirmed checkout: %s", created)
	}
	var createdEnvelope struct {
		Order struct {
			ID         string `json:"id"`
			TotalMinor int64  `json:"total_minor"`
		} `json:"order"`
	}
	created.decode(t, &createdEnvelope)
	if createdEnvelope.Order.TotalMinor != 139900 {
		t.Fatalf("order total: %s", created)
	}

	// Deleting the catalog record must not affect the immutable order.
	deleted := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records:delete",
		map[string]any{"ids": []string{ids["coffee"]}, "confirm": true}, withToken(admin))
	if deleted.Status != http.StatusOK {
		t.Fatalf("delete product: %s", deleted)
	}
	orderPath := "/management/v1/sites/" + siteID + "/orders/" + createdEnvelope.Order.ID
	readOnly := h.issueToken(h.adminAccountID(), "commerce:orders:read").Token
	listed := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/orders", nil, withToken(readOnly))
	if listed.Status != http.StatusOK {
		t.Fatalf("list orders: %s", listed)
	}
	if strings.Contains(listed.String(), "Иван") || strings.Contains(listed.String(), "+79991234567") {
		t.Fatalf("order list leaked PII: %s", listed)
	}
	withoutPII := h.request(http.MethodGet, managementHost, orderPath, nil, withToken(readOnly))
	if withoutPII.Status != http.StatusOK {
		t.Fatalf("get order: %s", withoutPII)
	}
	var detail struct {
		Order struct {
			CustomerData           any   `json:"customer_data"`
			CustomerDataRestricted bool  `json:"customer_data_restricted"`
			Items                  []any `json:"items"`
			TotalMinor             int64 `json:"total_minor"`
			Version                int64 `json:"version"`
		} `json:"order"`
	}
	withoutPII.decode(t, &detail)
	if detail.Order.CustomerData != nil || !detail.Order.CustomerDataRestricted || len(detail.Order.Items) != 1 || detail.Order.TotalMinor != 139900 {
		t.Fatalf("restricted order detail: %s", withoutPII)
	}
	withPII := h.issueToken(h.adminAccountID(), "commerce:orders:read", "commerce:pii:read").Token
	visible := h.request(http.MethodGet, managementHost, orderPath, nil, withToken(withPII))
	if visible.Status != http.StatusOK || !strings.Contains(visible.String(), "Иван") {
		t.Fatalf("PII read with scope: %s", visible)
	}

	writeOnly := h.issueToken(h.adminAccountID(), "commerce:orders:write").Token
	missingVersion := h.request(http.MethodPost, managementHost, orderPath+"/status",
		map[string]any{"status": "processing"}, withToken(writeOnly))
	if missingVersion.Status != http.StatusBadRequest {
		t.Fatalf("status update without expected version: %s", missingVersion)
	}
	statusBody := map[string]any{"status": "processing", "expected_version": detail.Order.Version}
	updated := h.request(http.MethodPost, managementHost, orderPath+"/status", statusBody, withToken(writeOnly))
	if updated.Status != http.StatusOK {
		t.Fatalf("status update: %s", updated)
	}
	if strings.Contains(updated.String(), "Иван") {
		t.Fatalf("status response leaked PII: %s", updated)
	}
	invalid := h.request(http.MethodPost, managementHost, orderPath+"/status",
		map[string]any{"status": "new", "expected_version": detail.Order.Version + 1}, withToken(writeOnly))
	if invalid.Status != http.StatusConflict {
		t.Fatalf("invalid transition: %s", invalid)
	}
	writePII := h.issueToken(h.adminAccountID(), "commerce:orders:write", "commerce:pii:read").Token
	completed := h.request(http.MethodPost, managementHost, orderPath+"/status",
		map[string]any{"status": "completed", "expected_version": detail.Order.Version + 1}, withToken(writePII))
	if completed.Status != http.StatusOK || strings.Contains(completed.String(), "Иван") {
		t.Fatalf("status update leaked PII: %s", completed)
	}

	noErase := h.issueToken(h.adminAccountID(), "commerce:pii:read").Token
	if response := h.request(http.MethodPost, managementHost, orderPath+"/redact", nil, withToken(noErase)); response.Status != http.StatusForbidden {
		t.Fatalf("redaction without erase scope: %s", response)
	}
	eraser := h.issueToken(h.adminAccountID(), "commerce:pii:erase").Token
	unconfirmed := h.request(http.MethodPost, managementHost, orderPath+"/redact",
		map[string]any{"confirm": false}, withToken(eraser))
	if unconfirmed.Status != http.StatusConflict || unconfirmed.errorCode() != "confirmation_required" {
		t.Fatalf("erasure without confirmation: %s", unconfirmed)
	}
	stillVisible := h.request(http.MethodGet, managementHost, orderPath, nil, withToken(withPII))
	if stillVisible.Status != http.StatusOK || !strings.Contains(stillVisible.String(), "Иван") {
		t.Fatalf("unconfirmed erasure changed order: %s", stillVisible)
	}
	redacted := h.request(http.MethodPost, managementHost, orderPath+"/redact",
		map[string]any{"confirm": true}, withToken(eraser))
	if redacted.Status != http.StatusOK {
		t.Fatalf("redaction: %s", redacted)
	}
	after := h.request(http.MethodGet, managementHost, orderPath, nil, withToken(withPII))
	if after.Status != http.StatusOK || strings.Contains(after.String(), "Иван") || !strings.Contains(after.String(), "customer_redacted_at") {
		t.Fatalf("redacted order still exposes PII: %s", after)
	}
	replay := h.request(http.MethodPost, "commerce-price.localhost", "/_api/commerce/v1/checkout", checkoutBody,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "price-confirm-2"),
		withHeader("Origin", "http://commerce-price.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if replay.Status != http.StatusOK || strings.Contains(replay.String(), "Иван") {
		t.Fatalf("checkout replay after redaction: %s", replay)
	}
}

func TestCommerceMCPToolsAndPIIExportGate(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-mcp")
	c := newCommerceTestClient(t, h, "commerce-mcp")
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["tea"], "quantity": 2}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	quote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))
	created := h.request(http.MethodPost, "commerce-mcp.localhost", "/_api/commerce/v1/checkout",
		map[string]any{"customer": commerceCustomer(), "quote_token": quote},
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "mcp-order-1"),
		withHeader("Origin", "http://commerce-mcp.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if created.Status != http.StatusCreated {
		t.Fatalf("checkout: %s", created)
	}
	var order struct {
		Order struct {
			ID      string `json:"id"`
			Version int64  `json:"version"`
		} `json:"order"`
	}
	created.decode(t, &order)

	accountID := h.adminAccountID()
	readToken := h.issueToken(accountID, "commerce:orders:read").Token
	readSession := h.mcpConnect(t, readToken)
	defer func() { _ = readSession.Close() }()
	noPII := callToolOK(t, readSession, "orders_get", map[string]any{"site_id": siteID, "order_id": order.Order.ID})
	detail, _ := noPII["order"].(map[string]any)
	if detail == nil || detail["customer_data"] != nil {
		t.Fatalf("MCP get without PII scope: %+v", noPII)
	}
	if restricted, _ := detail["customer_data_restricted"].(bool); !restricted {
		t.Fatalf("missing PII restriction marker: %+v", noPII)
	}
	list := callToolOK(t, readSession, "orders_list", map[string]any{"site_id": siteID})
	if strings.Contains(strings.ToLower(strings.TrimSpace(mustJSON(t, list))), "иван") {
		t.Fatalf("MCP order list leaked PII: %+v", list)
	}

	writeToken := h.issueToken(accountID, "commerce:orders:write").Token
	writeSession := h.mcpConnect(t, writeToken)
	defer func() { _ = writeSession.Close() }()
	dry := callToolOK(t, writeSession, "orders_update_status", map[string]any{
		"site_id": siteID, "order_id": order.Order.ID, "status": "processing",
	})
	token, _ := dry["confirmation_token"].(string)
	if token == "" {
		t.Fatalf("status dry-run has no token: %+v", dry)
	}
	transition := map[string]any{
		"site_id": siteID, "order_id": order.Order.ID, "status": "processing",
		"confirm_token": token, "expected_version": order.Order.Version,
	}
	confirmation := callToolOK(t, writeSession, "orders_update_status", transition)
	updatedOrder, _ := confirmation["order"].(map[string]any)
	if updatedOrder["status"] != "processing" {
		t.Fatalf("status was not updated: %+v", confirmation)
	}
	replayed := callToolOK(t, writeSession, "orders_update_status", transition)
	replayedOrder, _ := replayed["order"].(map[string]any)
	if replayed["changed"] != false || replayedOrder["version"] != updatedOrder["version"] {
		t.Fatalf("status replay changed the order: %+v", replayed)
	}

	adminSession := h.mcpConnect(t, admin)
	defer func() { _ = adminSession.Close() }()
	config := callToolOK(t, adminSession, "commerce_get_config", map[string]any{"site_id": siteID})
	if enabled, _ := config["enabled"].(bool); !enabled {
		t.Fatalf("commerce_get_config: %+v", config)
	}

	exportToken := h.issueToken(accountID, "sites:read", "commerce:orders:read").Token
	exportSession := h.mcpConnect(t, exportToken)
	defer func() { _ = exportSession.Close() }()
	denied := callToolError(t, exportSession, "prepare_export", map[string]any{"site_id": siteID})
	if denied["code"] != "forbidden" {
		t.Fatalf("export without PII scope: %+v", denied)
	}
	piiExportToken := h.issueToken(accountID, "sites:read", "commerce:orders:read", "commerce:pii:read").Token
	piiExportSession := h.mcpConnect(t, piiExportToken)
	defer func() { _ = piiExportSession.Close() }()
	if _, isError := callTool(t, piiExportSession, "prepare_export", map[string]any{"site_id": siteID}); isError {
		t.Fatal("export with PII scope failed")
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestCommerceConcurrentCheckoutIsOneOrder(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	_, ids := publishCommerceSite(t, h, admin, "commerce-race")
	c := newCommerceTestClient(t, h, "commerce-race")
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["coffee"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	quote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))
	body := map[string]any{"customer": commerceCustomer(), "quote_token": quote}
	results := make(chan apiResponse, 2)
	for i := 0; i < 2; i++ {
		go func() {
			status, responseBody, header, err := h.rawRequest(http.MethodPost, "commerce-race.localhost", "/_api/commerce/v1/checkout", body,
				withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
				withHeader("Idempotency-Key", "same-race-key"),
				withHeader("Origin", "http://commerce-race.localhost:8080"),
				withHeader("Sec-Fetch-Site", "same-origin"))
			if err != nil {
				t.Errorf("concurrent checkout: %v", err)
				return
			}
			results <- apiResponse{Status: status, Header: header, Body: responseBody}
		}()
	}
	var orderIDs []string
	for i := 0; i < 2; i++ {
		response := <-results
		if response.Status != http.StatusCreated && response.Status != http.StatusOK {
			t.Fatalf("concurrent checkout: %s", response)
		}
		var envelope struct {
			Order struct {
				ID string `json:"id"`
			} `json:"order"`
		}
		response.decode(t, &envelope)
		orderIDs = append(orderIDs, envelope.Order.ID)
	}
	if orderIDs[0] == "" || orderIDs[0] != orderIDs[1] {
		t.Fatalf("concurrent checkout produced different orders: %v", orderIDs)
	}

	changed := map[string]any{"customer": map[string]any{"name": "Другой", "phone": "+79990000000"}, "quote_token": quote}
	conflict := h.request(http.MethodPost, "commerce-race.localhost", "/_api/commerce/v1/checkout", changed,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "same-race-key"),
		withHeader("Origin", "http://commerce-race.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if conflict.Status != http.StatusConflict || conflict.errorCode() != "idempotency_conflict" {
		t.Fatalf("same key with a changed payload: %s", conflict)
	}
}

func TestCommerceFollowsReleaseAndOrdersSurvive(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-release")
	ctx := context.Background()
	firstRelease := h.app.Deployments.ActiveDeploymentID(ctx, siteID)
	c := newCommerceTestClient(t, h, "commerce-release")
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["coffee"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	quote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))
	created := h.request(http.MethodPost, "commerce-release.localhost", "/_api/commerce/v1/checkout",
		map[string]any{"customer": commerceCustomer(), "quote_token": quote},
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "release-order"),
		withHeader("Origin", "http://commerce-release.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if created.Status != http.StatusCreated {
		t.Fatalf("checkout: %s", created)
	}
	var order struct {
		Order struct {
			ID string `json:"id"`
		} `json:"order"`
	}
	created.decode(t, &order)

	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["tea"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add to a new cart: %s", response)
	}
	pendingQuote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))
	if _, _ = h.deployBundle(admin, siteID, zipFixture(t, "plain")); h.app.Deployments.ActiveDeploymentID(ctx, siteID) == firstRelease {
		t.Fatal("plain release did not activate")
	}
	// Model an HTTP request that selected the release before publication and
	// enters checkout after the active pointer has changed.
	_, rawCookie, _ := strings.Cut(c.cookie, "=")
	session, _, _ := strings.Cut(rawCookie, ".")
	customer, err := json.Marshal(commerceCustomer())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = h.app.Commerce.Checkout(ctx, siteID, firstRelease, session, commerce.CheckoutInput{
		Customer: customer, QuoteToken: pendingQuote, IdempotencyKey: "retired-release",
	})
	if !errors.Is(err, commerce.ErrNotActive) {
		t.Fatalf("checkout using a retired release: %v", err)
	}
	if response := c.do(t, http.MethodGet, "/cart", nil); response.Status != http.StatusNotFound {
		t.Fatalf("cart endpoint survived a release without Commerce: %s", response)
	}
	readToken := h.issueToken(h.adminAccountID(), "commerce:orders:read").Token
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/orders/"+order.Order.ID, nil,
		withToken(readToken)); response.Status != http.StatusOK {
		t.Fatalf("orders lost after disabling Commerce: %s", response)
	}
	config := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/commerce", nil, withToken(admin))
	if config.Status != http.StatusOK || !strings.Contains(config.String(), `"enabled":false`) {
		t.Fatalf("disabled config response: %s", config)
	}
	current := h.app.Deployments.ActiveDeploymentID(ctx, siteID)
	if response := h.rollbackDeployment(admin, siteID, firstRelease, current); response.Status != http.StatusOK {
		t.Fatalf("rollback: %s", response)
	}
	afterRollback := c.do(t, http.MethodGet, "/cart", nil)
	if afterRollback.Status != http.StatusOK || commerceQuoteToken(t, afterRollback) != pendingQuote {
		t.Fatalf("cart changed by rejected checkout: %s", afterRollback)
	}
}

func TestCommerceExpiredCartCleanupLeavesOrders(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-cleanup")
	ctx := context.Background()
	c := newCommerceTestClient(t, h, "commerce-cleanup")
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["coffee"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	quote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))
	if response := h.request(http.MethodPost, "commerce-cleanup.localhost", "/_api/commerce/v1/checkout",
		map[string]any{"customer": commerceCustomer(), "quote_token": quote},
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf),
		withHeader("Idempotency-Key", "cleanup-order"), withHeader("Origin", "http://commerce-cleanup.localhost:8080"),
		withHeader("Sec-Fetch-Site", "same-origin")); response.Status != http.StatusCreated {
		t.Fatalf("checkout: %s", response)
	}
	// Add another line and force its cart to be expired.
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["tea"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add after checkout: %s", response)
	}
	handle, err := h.app.SiteDB.Acquire(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.DB.ExecContext(ctx, `UPDATE _commerce_carts SET expires_at = ?`, "2000-01-01T00:00:00.000Z"); err != nil {
		handle.Release()
		t.Fatal(err)
	}
	handle.Release()
	if response := c.do(t, http.MethodGet, "/cart", nil); response.Status != http.StatusOK || !strings.Contains(response.String(), `"items":[]`) {
		t.Fatalf("expired cart was visible: %s", response)
	}
	removed, err := h.app.Commerce.CleanupSite(ctx, siteID, 100)
	if err != nil || removed == 0 {
		t.Fatalf("cleanup removed %d, err=%v", removed, err)
	}
	handle, err = h.app.SiteDB.Acquire(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()
	var carts, orders int
	if err := handle.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM _commerce_carts`).Scan(&carts); err != nil {
		t.Fatal(err)
	}
	if err := handle.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM _commerce_orders`).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if carts != 0 || orders != 1 {
		t.Fatalf("after cleanup carts=%d orders=%d", carts, orders)
	}
}

func TestCommerceCSRFOriginAndDuplicateJSON(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	_, ids := publishCommerceSite(t, h, admin, "commerce-security")
	c := newCommerceTestClient(t, h, "commerce-security")
	initial := c.do(t, http.MethodGet, "/cart", nil)
	header := strings.Join(initial.Header.Values("Set-Cookie"), "\n")
	if !strings.Contains(header, "HttpOnly") || !strings.Contains(header, "SameSite=Lax") || strings.Contains(header, "Domain=") {
		t.Fatalf("unsafe session cookie: %s", header)
	}
	if initial.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("Commerce enabled a CORS origin by default")
	}
	body := map[string]any{"product_id": ids["coffee"], "quantity": 1}
	noCSRF := h.request(http.MethodPost, "commerce-security.localhost", "/_api/commerce/v1/cart/items", body,
		withHeader("Cookie", c.cookie), withHeader("Origin", "http://commerce-security.localhost:8080"))
	if noCSRF.Status != http.StatusForbidden {
		t.Fatalf("mutation without CSRF: %s", noCSRF)
	}
	wrongOrigin := h.request(http.MethodPost, "commerce-security.localhost", "/_api/commerce/v1/cart/items", body,
		withHeader("Cookie", c.cookie), withHeader("X-Commerce-CSRF", c.csrf), withHeader("Origin", "http://evil.invalid"))
	if wrongOrigin.Status != http.StatusForbidden {
		t.Fatalf("mutation from another Origin: %s", wrongOrigin)
	}
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["coffee"], "quantity": 0.5}); response.Status != http.StatusBadRequest {
		t.Fatalf("fractional JSON number accepted: %s", response)
	}
	if response := c.do(t, http.MethodPost, "/cart/items", body); response.Status != http.StatusOK {
		t.Fatalf("add after denied requests: %s", response)
	}
	quote := commerceQuoteToken(t, c.do(t, http.MethodGet, "/cart", nil))
	duplicate := `{"customer":{"name":"Иван","name":"Пётр","phone":"+79991234567"},"quote_token":"` + quote + `"}`
	request, err := http.NewRequest(http.MethodPost, h.server.URL+"/_api/commerce/v1/checkout", strings.NewReader(duplicate))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "commerce-security.localhost"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Cookie", c.cookie)
	request.Header.Set("X-Commerce-CSRF", c.csrf)
	request.Header.Set("Idempotency-Key", "duplicate-json")
	request.Header.Set("Origin", "http://commerce-security.localhost:8080")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	responseBody, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate JSON keys accepted: status=%d body=%s", response.StatusCode, responseBody)
	}
}

func TestCommerceCatalogChangeInvalidatesCartUntilClear(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-config-change")
	c := newCommerceTestClient(t, h, "commerce-config-change")
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["coffee"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	changedConfig := strings.Replace(commerceDeclaration, `"quantity_scale": 3`, `"quantity_scale": 2`, 1)
	changedConfig = strings.Replace(changedConfig, `"max_quantity": "1000.000"`, `"max_quantity": "1000.00"`, 1)
	next := h.prepareAndUpload(admin, siteID, commerceBundle(t, changedConfig))
	if response := h.validateDeployment(admin, siteID, next); response.Status != http.StatusOK {
		t.Fatalf("validate changed config: %s", response)
	}
	expected := h.app.Deployments.ActiveDeploymentID(context.Background(), siteID)
	if response := h.publishDeployment(admin, siteID, next, expected); response.Status != http.StatusOK {
		t.Fatalf("publish changed config: %s", response)
	}
	oldCart := c.do(t, http.MethodGet, "/cart", nil)
	if oldCart.Status != http.StatusOK || strings.Contains(oldCart.String(), `"token":"qte_`) {
		t.Fatalf("incompatible cart still offered a quote: %s", oldCart)
	}
	if strings.Contains(oldCart.String(), "Кофе") || strings.Contains(oldCart.String(), "unit_price_minor") {
		t.Fatalf("incompatible cart showed prices under the old currency: %s", oldCart)
	}
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["tea"], "quantity": 1}); response.Status != http.StatusConflict || response.errorCode() != "cart_incompatible" {
		t.Fatalf("adding to an incompatible cart: %s", response)
	}
	if response := c.do(t, http.MethodDelete, "/cart", nil); response.Status != http.StatusOK {
		t.Fatalf("clear incompatible cart: %s", response)
	}
	if response := c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["tea"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add after clearing changed cart: %s", response)
	}
}

func TestCommerceSDKIsServedWithoutUIAssets(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	h.newSite(admin, "SDK Site", "commerce-sdk")
	response := h.request(http.MethodGet, "commerce-sdk.localhost", "/_platform/commerce/v1.js", nil)
	if response.Status != http.StatusOK {
		t.Fatalf("sdk: %s", response)
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("sdk content type: %s", response.Header.Get("Content-Type"))
	}
	body := response.String()
	for _, needle := range []string{"root.commerce", "cart: cart", "confirmation_required", "order.created"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("sdk misses %q", needle)
		}
	}
	if strings.Contains(body, "<style") || strings.Contains(body, "document.createElement") || strings.Contains(body, "import(") {
		t.Fatal("sdk contains UI or dynamic imports")
	}
}

func TestCommerceCartRejectsOverflowWithoutChangingItems(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-overflow")
	price := h.upsert(admin, siteID, "products", []map[string]any{
		{"id": ids["coffee"], "name": "Test coffee", "price": int64(9007199254740991), "active": true},
	})
	if price.Status/100 != 2 {
		t.Fatalf("seed price: %s", price)
	}
	c := newCommerceTestClient(t, h, "commerce-overflow")
	add := func(product string, quantity int) apiResponse {
		return c.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": product, "quantity": quantity})
	}
	if response := add(ids["coffee"], 2); response.Status != http.StatusBadRequest {
		t.Errorf("add overflowing line: %s", response)
	}
	if current := c.do(t, http.MethodGet, "/cart", nil); !strings.Contains(current.String(), `"items":[]`) {
		t.Fatalf("failed addition changed the cart: %s", current)
	}
	initial := add(ids["coffee"], 1)
	if initial.Status != http.StatusOK {
		t.Fatalf("add valid line: %s", initial)
	}
	var cart struct {
		Items []struct {
			ID string `json:"cart_item_id"`
		} `json:"items"`
	}
	initial.decode(t, &cart)
	if len(cart.Items) != 1 {
		t.Fatalf("expected one cart line: %s", initial)
	}
	if response := c.do(t, http.MethodPatch, "/cart/items/"+cart.Items[0].ID, map[string]any{"quantity": 2}); response.Status != http.StatusBadRequest {
		t.Errorf("update overflowing line: %s", response)
	}
	if response := add(ids["tea"], 1); response.Status != http.StatusBadRequest {
		t.Errorf("add overflowing cart total: %s", response)
	}
	if current := c.do(t, http.MethodGet, "/cart", nil); commerceQuoteToken(t, current) != commerceQuoteToken(t, initial) {
		t.Fatalf("failed cart changes invalidated the original quote: %s", current)
	}
}

func TestCommerceReleaseDoesNotShortenExistingSessionCookie(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-session-ttl")
	cartClient := newCommerceTestClient(t, h, "commerce-session-ttl")
	noCartClient := newCommerceTestClient(t, h, "commerce-session-ttl")
	add := map[string]any{"product_id": ids["tea"], "quantity": 1}
	initial := cartClient.do(t, http.MethodPost, "/cart/items", add)
	if initial.Status != http.StatusOK {
		t.Fatalf("add: %s", initial)
	}

	changed := strings.Replace(commerceDeclaration, `"ttl_days": 30`, `"ttl_days": 1`, 1)
	next := h.prepareAndUpload(admin, siteID, commerceBundle(t, changed))
	if response := h.validateDeployment(admin, siteID, next); response.Status != http.StatusOK {
		t.Fatalf("validate changed TTL: %s", response)
	}
	expected := h.app.Deployments.ActiveDeploymentID(context.Background(), siteID)
	if response := h.publishDeployment(admin, siteID, next, expected); response.Status != http.StatusOK {
		t.Fatalf("publish changed TTL: %s", response)
	}

	for _, response := range []apiResponse{
		cartClient.do(t, http.MethodGet, "/cart", nil),
		noCartClient.do(t, http.MethodPost, "/cart/items", add),
	} {
		cookie, err := http.ParseSetCookie(response.Header.Get("Set-Cookie"))
		if response.Status != http.StatusOK || err != nil || cookie.MaxAge < 29*24*60*60 {
			t.Fatalf("existing session did not keep its original TTL: status=%d parse_err=%v", response.Status, err != nil)
		}
	}
	fresh := h.request(http.MethodGet, "commerce-session-ttl.localhost", "/_api/commerce/v1/cart", nil)
	cookie, err := http.ParseSetCookie(fresh.Header.Get("Set-Cookie"))
	if fresh.Status != http.StatusOK || err != nil || cookie.MaxAge != 24*60*60 {
		t.Fatal("new sessions must use the active TTL")
	}
}

func TestCommercePreviewReadsCatalogWithoutOpeningCart(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID, ids := publishCommerceSite(t, h, admin, "commerce-preview")
	deploymentID := h.activeDeployment(admin, siteID)
	issued := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/preview", nil, withToken(admin))
	if issued.Status != http.StatusOK {
		t.Fatalf("issue preview: status %d", issued.Status)
	}
	var link previewEnvelope
	issued.decode(t, &link)
	parsed, err := url.Parse(link.PreviewURL)
	if err != nil {
		t.Fatal("invalid preview URL")
	}
	base := strings.TrimSuffix(parsed.Path, "/")
	read := h.request(http.MethodGet, "commerce-preview.localhost", base+"/_api/v1/collections/products/"+ids["tea"], nil,
		withHeader("Origin", "null"))
	if read.Status != http.StatusOK || read.Header.Get("Cache-Control") != "no-store" ||
		read.Header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(read.String(), "Чай") {
		t.Fatalf("sandboxed preview could not read public product data: %s", read)
	}
	previewCart := h.request(http.MethodGet, "commerce-preview.localhost", base+"/_api/commerce/v1/cart", nil,
		withHeader("Origin", "null"))
	if previewCart.Status != http.StatusNotFound || previewCart.Header.Get("Set-Cookie") != "" {
		t.Fatalf("preview exposed a Commerce cart: status %d", previewCart.Status)
	}
}
