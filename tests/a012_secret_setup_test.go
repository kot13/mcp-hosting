package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/security"
)

func secretSetupOAuth(t *testing.T, h *harness, portal *portalClient, client identity.Client, scopes ...string) identity.TokenResponse {
	t.Helper()
	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	code := oauthCode(t, h, portal, client.ID, client.RedirectURIs[0], verifier, scopes...)
	token, err := h.app.OAuth.ExchangeCode(t.Context(), client.ID, code, client.RedirectURIs[0], verifier)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func secretSetupPath(t *testing.T, result map[string]any) string {
	t.Helper()
	raw, _ := result["setup_url"].(string)
	link, err := url.Parse(raw)
	if err != nil || link.Hostname() != "localhost" ||
		link.Path != "/portal/integrations/secret-setup" || link.Query().Get("request_id") != result["request_id"] {
		t.Fatalf("unexpected setup URL: %v", link)
	}
	return link.RequestURI()
}

func TestA012SecretSetupPortalAndRotation(t *testing.T) {
	const first = "123456:synthetic_telegram_token_1"
	const second = "123456:synthetic_telegram_token_2"
	requestPaths := make(chan string, 4)
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPaths <- r.URL.Path
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(telegram.Close)
	h := newHarnessWithOptions(t, app.Options{TuneIntegrations: func(cfg *integrations.ServiceConfig) {
		cfg.TelegramBaseURL = telegram.URL
		cfg.Egress = &integrations.EgressPolicy{AllowPrivate: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
	}})
	scopes := []string{"sites:read", "sites:write", "integrations:read", "integrations:write", "integrations:secrets:write"}
	owner, account, password, client := h.oauthSetup(scopes...)
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, password)
	token := secretSetupOAuth(t, h, portal, client, scopes...)
	session := h.mcpConnect(t, token.AccessToken)
	siteID := h.siteIDFromMCP(t, session, "Secret Setup Site", "setup-site")
	pat, _, err := h.app.Identity.IssueToken(t.Context(), owner.ID, account.ID, "personal", []string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	const declaration = `{"schema_version":1,"integrations":[
		{"id":"tg","type":"telegram","events":["form.submitted"],"config":{"chat_id":"1","bot_token":"secret:tg_token"}},
		{"id":"hook","type":"webhook","events":["form.submitted"],"config":{"url":"https://example.test/events","secret":"secret:hook_key"}},
		{"id":"type_check","type":"telegram","events":["form.submitted"],"config":{"chat_id":"1","bot_token":"secret:hook_key"}}
	]}`
	deploymentID := h.prepareAndUpload(pat, siteID, bundleWithFormIntegration(t, declaration))
	if response := h.validateDeployment(pat, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(pat, siteID, deploymentID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}

	prepare := func(name, kind string) map[string]any {
		t.Helper()
		return callToolOK(t, session, "integrations_secret_prepare", map[string]any{"site_id": siteID, "name": name, "kind": kind})
	}
	status := func(request map[string]any, want string) {
		t.Helper()
		result := callToolOK(t, session, "integrations_secret_status", map[string]any{"site_id": siteID, "request_id": request["request_id"]})
		if len(result) != 2 || result["status"] != want || result["secret_ref"] != request["secret_ref"] {
			t.Fatalf("unexpected setup status: %v", result)
		}
	}
	save := func(path, value string, want int) {
		t.Helper()
		response, body := portal.do(http.MethodPost, path, url.Values{"csrf": {csrf}, "value": {value}})
		if response.StatusCode != want || strings.Contains(body, value) || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("secret save returned status %d, want %d, or exposed the secret", response.StatusCode, want)
		}
	}
	probeTelegram := func(session *mcp.ClientSession, expected string) {
		t.Helper()
		args := map[string]any{"site_id": siteID, "integration_id": "tg"}
		probe := callToolOK(t, session, "integrations_test", args)
		confirmation, _ := probe["confirmation_token"].(string)
		if confirmation == "" {
			t.Fatalf("expected a safe probe confirmation: %v", probe)
		}
		args["confirm_token"] = confirmation
		callToolOK(t, session, "integrations_test", args)
		select {
		case received := <-requestPaths:
			if received != "/bot"+expected+"/sendMessage" {
				t.Fatal("Telegram did not receive the current token")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Telegram probe did not reach the adapter destination")
		}
	}

	request := prepare("tg_token", "telegram")
	path := secretSetupPath(t, request)
	status(request, "pending")
	response, _ := h.newPortalClient().do(http.MethodGet, path, nil)
	location, _ := url.Parse(response.Header.Get("Location"))
	if response.StatusCode != http.StatusFound || location.Path != "/portal/login" || location.Query().Get("next") != path {
		t.Fatalf("login redirect: %d %v", response.StatusCode, location)
	}
	response, page := portal.do(http.MethodGet, path, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, "Токен бота Telegram") || !strings.Contains(page, "Secret Setup Site") {
		t.Fatalf("expected setup form, got %d", response.StatusCode)
	}
	response, _ = portal.do(http.MethodPost, path, url.Values{"value": {first}})
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("setup without CSRF returned %d", response.StatusCode)
	}
	status(request, "pending")
	save(path, first, http.StatusSeeOther)
	save(path, second, http.StatusConflict)
	status(request, "configured")
	probeTelegram(session, first)

	stale := prepare("tg_token", "telegram")
	rotation := prepare("tg_token", "telegram")
	save(secretSetupPath(t, stale), second, http.StatusNotFound)
	save(secretSetupPath(t, rotation), second, http.StatusSeeOther)
	status(rotation, "configured")
	probeTelegram(session, second)

	const hookKey = "synthetic-webhook-signing-key"
	hook := prepare("hook_key", "webhook")
	save(secretSetupPath(t, hook), hookKey, http.StatusSeeOther)
	list := callToolOK(t, session, "integrations_list", map[string]any{"site_id": siteID})
	for _, item := range list["items"].([]any) {
		integration := item.(map[string]any)
		if integration["available"] != (integration["id"] != "type_check") {
			t.Fatalf("unexpected availability: %v", integration)
		}
	}
	encoded, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	var ciphertext []byte
	if err := h.cfgStore().QueryRow(`SELECT ciphertext FROM integration_secrets WHERE site_id = ? AND name = 'tg_token'`, siteID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{first, second, hookKey} {
		if bytes.Contains(encoded, []byte(value)) || bytes.Contains(ciphertext, []byte(value)) || strings.Contains(h.logBuf.String(), value) {
			t.Fatal("secret leaked to storage, list output or logs")
		}
	}
	h.restart()
	session = h.mcpConnect(t, token.AccessToken)
	probeTelegram(session, second)
}

func TestA012SecretSetupAuthorizationAndExpiry(t *testing.T) {
	var seconds atomic.Int64
	start := time.Now()
	h := newHarnessWithOptions(t, app.Options{Now: func() time.Time {
		return start.Add(time.Duration(seconds.Load()) * time.Second)
	}})
	const setupScope = "integrations:secrets:write"
	owner, account, password, client := h.oauthSetup("sites:read", "sites:write", setupScope)
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, password)
	token := secretSetupOAuth(t, h, portal, client, "sites:read", "sites:write", setupScope)
	session := h.mcpConnect(t, token.AccessToken)
	siteID := h.siteIDFromMCP(t, session, "Scope Site", "scope-setup")
	args := map[string]any{"site_id": siteID, "name": "hook_key", "kind": "webhook"}
	installationAdmin := h.bootstrapAdmin()
	foreign := h.newSite(installationAdmin, "Foreign", "foreign-setup")
	if got := callToolError(t, session, "integrations_secret_prepare", map[string]any{
		"site_id": foreign, "name": "hook_key", "kind": "webhook",
	})["code"]; got != "not_found" {
		t.Fatalf("foreign site: %v", got)
	}
	if got := callToolError(t, h.mcpConnect(t, installationAdmin), "integrations_secret_prepare", args)["code"]; got != "forbidden" {
		t.Fatalf("management token: %v", got)
	}
	request := callToolOK(t, session, "integrations_secret_prepare", args)
	path := secretSetupPath(t, request)
	admin, err := h.app.Identity.CreateUser(t.Context(), "another@example.test", "Other Admin", password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.EnsureMembership(t.Context(), admin.ID, account.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	otherPortal := h.newPortalClient()
	otherCSRF := otherPortal.login(admin.Email, password)
	response, _ := otherPortal.do(http.MethodPost, path, url.Values{"csrf": {otherCSRF}, "value": {"synthetic"}})
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("other admin submitted the request: %d", response.StatusCode)
	}
	outsider, err := h.app.Identity.CreateUser(t.Context(), "outsider@example.test", "Outsider", password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.CreateAccount(t.Context(), outsider.ID, "Outsider Account"); err != nil {
		t.Fatal(err)
	}
	outsiderPortal := h.newPortalClient()
	outsiderCSRF := outsiderPortal.login(outsider.Email, password)
	response, _ = outsiderPortal.do(http.MethodPost, path, url.Values{"csrf": {outsiderCSRF}, "value": {"synthetic"}})
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign account submitted the request: %d", response.StatusCode)
	}
	outsiderClient, err := h.app.OAuth.RegisterClient(t.Context(), identity.RegisterClientParams{
		Name: "Outsider MCP client", RedirectURIs: []string{"http://127.0.0.1:7777/callback"}, Scopes: []string{"sites:read", setupScope},
	})
	if err != nil {
		t.Fatal(err)
	}
	statusArgs := map[string]any{"site_id": siteID, "request_id": request["request_id"]}
	outsiderToken := secretSetupOAuth(t, h, outsiderPortal, outsiderClient, "sites:read", setupScope)
	outsiderSession := h.mcpConnect(t, outsiderToken.AccessToken)
	if got := callToolError(t, outsiderSession, "integrations_secret_status", statusArgs)["code"]; got != "not_found" {
		t.Fatalf("foreign account read setup status: %v", got)
	}
	if got := callToolError(t, outsiderSession, "integrations_secret_prepare", args)["code"]; got != "not_found" {
		t.Fatalf("foreign account prepared a request: %v", got)
	}
	otherClient, err := h.app.OAuth.RegisterClient(t.Context(), identity.RegisterClientParams{
		Name: "Other MCP client", RedirectURIs: []string{"http://127.0.0.1:7777/callback"}, Scopes: []string{"sites:read", setupScope},
	})
	if err != nil {
		t.Fatal(err)
	}
	readOnly := secretSetupOAuth(t, h, portal, otherClient, "sites:read")
	if got := callToolError(t, h.mcpConnect(t, readOnly.AccessToken), "integrations_secret_status", statusArgs)["code"]; got != "forbidden" {
		t.Fatalf("missing scope: %v", got)
	}
	otherToken := secretSetupOAuth(t, h, portal, otherClient, "sites:read", setupScope)
	if got := callToolError(t, h.mcpConnect(t, otherToken.AccessToken), "integrations_secret_status", statusArgs)["code"]; got != "not_found" {
		t.Fatalf("different OAuth grant: %v", got)
	}
	seconds.Add(int64(integrations.SecretSetupTTL.Seconds()) + 1)
	form := url.Values{"csrf": {csrf}, "value": {"synthetic"}}
	response, _ = portal.do(http.MethodPost, path, form)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("expired request: %d", response.StatusCode)
	}

	request = callToolOK(t, session, "integrations_secret_prepare", args)
	actor, err := h.app.OAuth.Introspect(t.Context(), token.AccessToken)
	if err != nil || !actor.Scopes.Granted(security.ScopeIntegrationSecretsWrite) {
		t.Fatal("setup OAuth scope not granted", err)
	}
	if err := h.app.OAuth.RevokeGrant(t.Context(), owner.ID, account.ID, actor.GrantID); err != nil {
		t.Fatal(err)
	}
	response, _ = portal.do(http.MethodPost, secretSetupPath(t, request), form)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked grant submitted the request: %d", response.StatusCode)
	}
}
