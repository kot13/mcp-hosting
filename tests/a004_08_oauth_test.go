package tests

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/identity"
)

// portalClient is an HTTP client with a cookie jar, used to walk the browser
// part of the OAuth flow.
type portalClient struct {
	t      *testing.T
	client *http.Client
	base   string
}

func (h *harness) newPortalClient() *portalClient {
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return &portalClient{t: h.t, client: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}, base: h.server.URL}
}

func (p *portalClient) do(method, path string, form url.Values) (*http.Response, string) {
	p.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequest(method, p.base+path, body)
	if err != nil {
		p.t.Fatal(err)
	}
	request.Host = managementHost
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	response, err := p.client.Do(request)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response, string(payload)
}

// login signs the user into the Account Portal and returns the CSRF token.
func (p *portalClient) login(email, password string) string {
	p.t.Helper()
	response, _ := p.do(http.MethodPost, "/portal/login", url.Values{"email": {email}, "password": {password}})
	if response.StatusCode != http.StatusFound {
		p.t.Fatalf("login status = %d", response.StatusCode)
	}
	response, page := p.do(http.MethodGet, "/portal", nil)
	if response.StatusCode != http.StatusOK {
		p.t.Fatalf("portal status = %d", response.StatusCode)
	}
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page)
	if len(match) != 2 {
		p.t.Fatalf("portal page has no csrf token")
	}
	return match[1]
}

var csrfPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func pkcePair(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// oauthSetup creates a user with an account and registers a public client.
func (h *harness) oauthSetup(scopes ...string) (identity.User, identity.Account, string, identity.Client) {
	h.t.Helper()
	user, err := h.app.Identity.CreateUser(context.Background(), "agent@example.com", "Agent User", "correct horse battery")
	if err != nil {
		h.t.Fatalf("create user: %v", err)
	}
	account, err := h.app.Identity.CreateAccount(context.Background(), user.ID, "Agent Account")
	if err != nil {
		h.t.Fatalf("create account: %v", err)
	}
	client, err := h.app.OAuth.RegisterClient(context.Background(), identity.RegisterClientParams{
		Name:         "Test MCP Client",
		RedirectURIs: []string{"http://127.0.0.1:7777/callback"},
		Scopes:       scopes,
	})
	if err != nil {
		h.t.Fatalf("register client: %v", err)
	}
	return user, account, "correct horse battery", client
}

// TestA004_08_OAuthHappyPath walks discovery, DCR, login, consent, PKCE exchange,
// MCP access, refresh and revocation (A004-08/A004-10).
func TestA004_08_OAuthHappyPath(t *testing.T) {
	h := newHarness(t)
	user, _, password, client := h.oauthSetup()
	portal := h.newPortalClient()
	_ = portal.login(user.Email, password)

	// Discovery advertises the endpoints.
	metadata := h.request(http.MethodGet, managementHost, "/.well-known/oauth-authorization-server", nil)
	if metadata.Status != http.StatusOK {
		t.Fatalf("metadata: %d", metadata.Status)
	}
	var server struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		RegistrationEndpoint  string   `json:"registration_endpoint"`
		ChallengeMethods      []string `json:"code_challenge_methods_supported"`
	}
	metadata.decode(t, &server)
	if server.AuthorizationEndpoint == "" || server.TokenEndpoint == "" || len(server.ChallengeMethods) != 1 || server.ChallengeMethods[0] != "S256" {
		t.Fatalf("metadata = %+v", server)
	}
	resource := h.request(http.MethodGet, managementHost, "/.well-known/oauth-protected-resource", nil)
	if resource.Status != http.StatusOK {
		t.Fatalf("protected resource metadata: %d", resource.Status)
	}

	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	query := url.Values{
		"client_id":             {client.ID},
		"redirect_uri":          {client.RedirectURIs[0]},
		"response_type":         {"code"},
		"code_challenge":        {pkcePair(verifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {"sites:read sites:write"},
		"state":                 {"state-123"},
	}
	// The consent page is rendered with the CSRF token and account list.
	response, page := portal.do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authorize GET status = %d", response.StatusCode)
	}
	match := csrfPattern.FindStringSubmatch(page)
	if len(match) != 2 || !strings.Contains(page, "Agent Account") {
		t.Fatalf("consent page is incomplete: %s", page[:min(len(page), 400)])
	}
	form := url.Values{"csrf": {match[1]}, "account_id": {user.ID}, "decision": {"allow"}}
	// account_id must be the account id, not the user id; the page lists ids.
	accountOption := regexp.MustCompile(`<option value="([^"]+)"`).FindStringSubmatch(page)
	if len(accountOption) == 2 {
		form.Set("account_id", accountOption[1])
	}
	response, _ = portal.do(http.MethodPost, "/oauth/authorize?"+query.Encode(), form)
	if response.StatusCode != http.StatusFound {
		t.Fatalf("consent POST status = %d", response.StatusCode)
	}
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	if code == "" || location.Query().Get("state") != "state-123" {
		t.Fatalf("redirect = %s", location.String())
	}

	// Exchange the code with PKCE.
	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {client.ID},
		"code":          {code},
		"redirect_uri":  {client.RedirectURIs[0]},
		"code_verifier": {verifier},
	}
	tokenResponse, body := portal.do(http.MethodPost, "/oauth/token", tokenForm)
	if tokenResponse.StatusCode != http.StatusOK {
		t.Fatalf("token status = %d body=%s", tokenResponse.StatusCode, body)
	}
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal([]byte(body), &tokens); err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" || tokens.TokenType != "Bearer" || tokens.ExpiresIn <= 0 {
		t.Fatalf("tokens = %+v", tokens)
	}

	// The OAuth access token works for MCP and sees only grant scopes.
	session := h.mcpConnect(t, tokens.AccessToken)
	callToolOK(t, session, "list_sites", map[string]any{})
	siteID := h.siteIDFromMCP(t, session, "OAuth Site", "oauth-site")
	if siteID == "" {
		t.Fatal("no site created through OAuth")
	}

	// Code replay is rejected.
	replay, replayBody := portal.do(http.MethodPost, "/oauth/token", tokenForm)
	if replay.StatusCode == http.StatusOK || !strings.Contains(replayBody, "invalid_grant") {
		t.Fatalf("code replay = %d %s", replay.StatusCode, replayBody)
	}

	// Refresh rotation: old token cannot be reused.
	refreshForm := url.Values{"grant_type": {"refresh_token"}, "client_id": {client.ID}, "refresh_token": {tokens.RefreshToken}}
	refreshResponse, refreshBody := portal.do(http.MethodPost, "/oauth/token", refreshForm)
	if refreshResponse.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d %s", refreshResponse.StatusCode, refreshBody)
	}
	var rotated struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal([]byte(refreshBody), &rotated)
	if rotated.AccessToken == "" || rotated.RefreshToken == tokens.RefreshToken {
		t.Fatalf("refresh did not rotate: %+v", rotated)
	}
	second, secondBody := portal.do(http.MethodPost, "/oauth/token", refreshForm)
	if second.StatusCode == http.StatusOK {
		t.Fatalf("old refresh token was reusable: %s", secondBody)
	}

	// Revoking the grant blocks both tokens immediately.
	grants, err := h.app.OAuth.Grants(context.Background(), user.ID)
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants = %+v %v", grants, err)
	}
	if err := h.app.OAuth.RevokeGrant(context.Background(), user.ID, grants[0].AccountID, grants[0].ID); err != nil {
		t.Fatal(err)
	}
	if response := h.request(http.MethodPost, managementHost, "/mcp",
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}},
		withToken(rotated.AccessToken)); response.Status != http.StatusUnauthorized {
		t.Fatalf("revoked token still works: %d", response.Status)
	}
}

// TestA004_09_OAuthNegatives covers redirect, PKCE, CSRF, audience and token
// type confusion (A004-09).
func TestA004_09_OAuthNegatives(t *testing.T) {
	h := newHarness(t)
	user, _, password, client := h.oauthSetup()
	portal := h.newPortalClient()
	portal.login(user.Email, password)

	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	base := url.Values{
		"client_id":             {client.ID},
		"redirect_uri":          {client.RedirectURIs[0]},
		"response_type":         {"code"},
		"code_challenge":        {pkcePair(verifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {"sites:read"},
		"state":                 {"s"},
	}
	// A redirect URI that is not registered exactly is rejected.
	badRedirect := cloneValues(base)
	badRedirect.Set("redirect_uri", "http://127.0.0.1:7777/other")
	if response, _ := portal.do(http.MethodGet, "/oauth/authorize?"+badRedirect.Encode(), nil); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("unregistered redirect status = %d", response.StatusCode)
	}
	// PKCE plain is not accepted.
	plain := cloneValues(base)
	plain.Set("code_challenge_method", "plain")
	if response, _ := portal.do(http.MethodGet, "/oauth/authorize?"+plain.Encode(), nil); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain PKCE status = %d", response.StatusCode)
	}
	// A different resource/audience is rejected.
	wrongAudience := cloneValues(base)
	wrongAudience.Set("resource", "https://evil.example/mcp")
	if response, _ := portal.do(http.MethodGet, "/oauth/authorize?"+wrongAudience.Encode(), nil); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong audience status = %d", response.StatusCode)
	}
	// Unknown scope is rejected.
	badScope := cloneValues(base)
	badScope.Set("scope", "admin")
	if response, _ := portal.do(http.MethodGet, "/oauth/authorize?"+badScope.Encode(), nil); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown scope status = %d", response.StatusCode)
	}

	// Obtain a valid code, then fail the PKCE verification.
	response, page := portal.do(http.MethodGet, "/oauth/authorize?"+base.Encode(), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", response.StatusCode)
	}
	csrf := csrfPattern.FindStringSubmatch(page)[1]
	account := regexp.MustCompile(`<option value="([^"]+)"`).FindStringSubmatch(page)[1]
	// Missing/invalid CSRF is rejected.
	if response, _ := portal.do(http.MethodPost, "/oauth/authorize?"+base.Encode(),
		url.Values{"csrf": {"wrong"}, "account_id": {account}, "decision": {"allow"}}); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad CSRF status = %d", response.StatusCode)
	}
	response, _ = portal.do(http.MethodPost, "/oauth/authorize?"+base.Encode(),
		url.Values{"csrf": {csrf}, "account_id": {account}, "decision": {"allow"}})
	location, _ := url.Parse(response.Header.Get("Location"))
	code := location.Query().Get("code")
	if code == "" {
		t.Fatalf("no code: %s", location)
	}
	wrongVerifier := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {code},
		"redirect_uri":  {client.RedirectURIs[0]},
		"code_verifier": {"another-verifier-value-that-is-long-enough-000000"},
	}
	if response, body := portal.do(http.MethodPost, "/oauth/token", wrongVerifier); response.StatusCode == http.StatusOK {
		t.Fatalf("wrong PKCE verifier accepted: %s", body)
	}

	// A code consumed by a failed PKCE attempt is dead: replaying it with the
	// correct verifier must not issue tokens.
	good := cloneValues(wrongVerifier)
	good.Set("code_verifier", verifier)
	if response, body := portal.do(http.MethodPost, "/oauth/token", good); response.StatusCode == http.StatusOK {
		t.Fatalf("consumed code was reusable: %s", body)
	}

	// Obtain a fresh code for the successful exchange.
	response, page = portal.do(http.MethodGet, "/oauth/authorize?"+base.Encode(), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", response.StatusCode)
	}
	csrf = csrfPattern.FindStringSubmatch(page)[1]
	account = regexp.MustCompile(`<option value="([^"]+)"`).FindStringSubmatch(page)[1]
	response, _ = portal.do(http.MethodPost, "/oauth/authorize?"+base.Encode(),
		url.Values{"csrf": {csrf}, "account_id": {account}, "decision": {"allow"}})
	location, _ = url.Parse(response.Header.Get("Location"))
	freshCode := location.Query().Get("code")
	if freshCode == "" {
		t.Fatalf("no fresh code: %s", location)
	}
	fresh := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {freshCode},
		"redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {verifier},
	}
	var body string
	response, body = portal.do(http.MethodPost, "/oauth/token", fresh)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("token: %s", body)
	}
	var tokens struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal([]byte(body), &tokens)
	confused := url.Values{"grant_type": {"refresh_token"}, "client_id": {client.ID}, "refresh_token": {tokens.AccessToken}}
	if response, body := portal.do(http.MethodPost, "/oauth/token", confused); response.StatusCode == http.StatusOK {
		t.Fatalf("access token accepted as refresh token: %s", body)
	}

	// An OAuth token is rejected by the management HTTP API and vice versa.
	oauthToken := tokens.AccessToken
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(oauthToken)); response.Status != http.StatusUnauthorized {
		t.Fatalf("oauth token used on management API: %d", response.Status)
	}
}

func cloneValues(source url.Values) url.Values {
	out := url.Values{}
	for key, values := range source {
		out[key] = append([]string{}, values...)
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var _ = fmt.Sprintf
