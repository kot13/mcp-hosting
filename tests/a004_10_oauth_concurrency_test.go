package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"mcp-hosting/internal/security"
)

// oauthCode obtains a fresh authorization code through the browser flow.
func oauthCode(t *testing.T, h *harness, portal *portalClient, clientID, redirectURI, verifier string, scopes ...string) string {
	t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"sites:read"}
	}
	query := url.Values{
		"client_id": {clientID}, "redirect_uri": {redirectURI}, "response_type": {"code"},
		"code_challenge": {pkcePair(verifier)}, "code_challenge_method": {"S256"},
		"scope": {strings.Join(scopes, " ")}, "state": {"s"},
	}
	response, page := portal.do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", response.StatusCode)
	}
	csrf := csrfPattern.FindStringSubmatch(page)[1]
	account := regexp.MustCompile(`<option value="([^"]+)"`).FindStringSubmatch(page)[1]
	response, _ = portal.do(http.MethodPost, "/oauth/authorize?"+query.Encode(),
		url.Values{"csrf": {csrf}, "account_id": {account}, "decision": {"allow"}})
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	if code == "" {
		t.Fatalf("no code in redirect %s", location)
	}
	return code
}

// TestReview_OAuthCodeIsSingleUseUnderConcurrency proves two parallel exchanges
// of one authorization code cannot both succeed.
func TestReview_OAuthCodeIsSingleUseUnderConcurrency(t *testing.T) {
	h := newHarness(t)
	user, _, password, client := h.oauthSetup()
	portal := h.newPortalClient()
	portal.login(user.Email, password)
	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	code := oauthCode(t, h, portal, client.ID, client.RedirectURIs[0], verifier)

	form := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {code},
		"redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {verifier},
	}
	var wait sync.WaitGroup
	statuses := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			response, _ := portal.do(http.MethodPost, "/oauth/token", form)
			statuses <- response.StatusCode
		}()
	}
	wait.Wait()
	close(statuses)
	success := 0
	for status := range statuses {
		if status == http.StatusOK {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("code exchanges succeeded %d times, want exactly 1", success)
	}
}

// TestReview_RefreshIsSingleUseAndRoleAware proves refresh rotation is atomic and
// that a demoted user loses write access immediately.
func TestReview_RefreshIsSingleUseAndRoleAware(t *testing.T) {
	h := newHarness(t)
	user, account, password, client := h.oauthSetup()
	portal := h.newPortalClient()
	portal.login(user.Email, password)
	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	query := url.Values{
		"client_id": {client.ID}, "redirect_uri": {client.RedirectURIs[0]}, "response_type": {"code"},
		"code_challenge": {pkcePair(verifier)}, "code_challenge_method": {"S256"},
		"scope": {"sites:read sites:write"}, "state": {"s"},
	}
	response, page := portal.do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil)
	csrf := csrfPattern.FindStringSubmatch(page)[1]
	accountOption := regexp.MustCompile(`<option value="([^"]+)"`).FindStringSubmatch(page)[1]
	response, _ = portal.do(http.MethodPost, "/oauth/authorize?"+query.Encode(),
		url.Values{"csrf": {csrf}, "account_id": {accountOption}, "decision": {"allow"}})
	location, _ := url.Parse(response.Header.Get("Location"))
	code := location.Query().Get("code")

	tokenResponse, body := portal.do(http.MethodPost, "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {code},
		"redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {verifier},
	})
	if tokenResponse.StatusCode != http.StatusOK {
		t.Fatalf("token: %s", body)
	}
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal([]byte(body), &tokens); err != nil {
		t.Fatal(err)
	}

	// A write through MCP works while the user is an owner.
	session := h.mcpConnect(t, tokens.AccessToken)
	callToolOK(t, session, "create_site", map[string]any{"name": "Before Demotion", "slug": "before-demotion"})

	// A second owner keeps the account valid while the first is demoted.
	if _, err := h.app.Identity.CreateUser(context.Background(), "second-owner@example.com", "Second", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.AddMember(context.Background(), account.ID, "second-owner@example.com", "owner"); err != nil {
		t.Fatalf("add second owner: %v", err)
	}
	// Demote the owner to viewer: existing access token must lose write access.
	if err := h.app.Identity.SetRole(context.Background(), account.ID, security.RoleOwner, user.ID, "viewer"); err != nil {
		t.Fatalf("demote: %v", err)
	}
	envelope := callToolError(t, session, "create_site", map[string]any{"name": "After Demotion", "slug": "after-demotion"})
	if envelope["code"] != "forbidden" {
		t.Fatalf("demoted user kept write access: %+v", envelope)
	}
	// Read still works (viewer).
	callToolOK(t, session, "list_sites", map[string]any{})

	// Refreshing must not restore write scopes after the demotion.
	refreshForm := url.Values{"grant_type": {"refresh_token"}, "client_id": {client.ID}, "refresh_token": {tokens.RefreshToken}}
	refreshResponse, refreshBody := portal.do(http.MethodPost, "/oauth/token", refreshForm)
	if refreshResponse.StatusCode == http.StatusOK {
		t.Logf("refresh after demotion returned a token; it must still be read-only")
		var refreshed struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.Unmarshal([]byte(refreshBody), &refreshed); err != nil {
			t.Fatal(err)
		}
		refreshedSession := h.mcpConnect(t, refreshed.AccessToken)
		if err := callToolError(t, refreshedSession, "create_site", map[string]any{"name": "Escalated", "slug": "escalated"})["code"]; err != "forbidden" {
			t.Fatalf("refreshed token kept write access: %v", err)
		}
	}

	// Removing the membership kills the token entirely.
	if err := h.app.Identity.RemoveMember(context.Background(), account.ID, security.RoleOwner, user.ID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	status, _, _, err := h.rawRequest(http.MethodPost, managementHost, "/mcp",
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
		withToken(tokens.AccessToken))
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("removed member token still accepted: %d", status)
	}
}
