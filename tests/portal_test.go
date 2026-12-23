package tests

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/security"
)

func TestPortalShowsActiveRelease(t *testing.T) {
	h := newHarness(t)
	user, account, password, _ := h.oauthSetup()
	token, _, err := h.app.Identity.IssueToken(context.Background(), user.ID, account.ID, "personal",
		[]string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	liveID := h.newSite(token, "Live site", "portal-live")
	h.newSite(token, "Draft site", "portal-draft")
	release, _ := h.deployBundle(token, liveID, zipFixture(t, "plain"))

	portal := h.newPortalClient()
	portal.login(user.Email, password)
	_, page := portal.do(http.MethodGet, "/portal", nil)
	rows := regexp.MustCompile(`(?s)<tr\b[^>]*>.*?</tr>`).FindAllString(page, -1)
	for _, want := range []struct {
		name, status, release string
	}{
		{"Live site", "Опубликован", release.ID},
		{"Draft site", "Не опубликован", ""},
	} {
		var row string
		for _, candidate := range rows {
			if strings.Contains(candidate, want.name) {
				row = candidate
				break
			}
		}
		if row == "" || !strings.Contains(row, want.status) || !strings.Contains(row, want.release) {
			t.Errorf("%s: expected %q and release %q, row = %s", want.name, want.status, want.release, row)
		}
	}
}

func TestPortalInviteRegistrationForm(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Now().Unix())
	h := newHarnessWithOptions(t, app.Options{Now: func() time.Time {
		return time.Unix(clock.Load(), 0)
	}})
	portal := h.newPortalClient()
	response, page := portal.do(http.MethodGet, "/portal/register", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, `name="invite_code"`) {
		t.Errorf("invite registration GET = %d, invitation field present: %t",
			response.StatusCode, strings.Contains(page, `name="invite_code"`))
	}
	ctx := context.Background()
	email := "guest@example.com"
	register := func(email, password, code string) int {
		t.Helper()
		response, _ := portal.do(http.MethodPost, "/portal/register", url.Values{
			"email": {email}, "display_name": {"Guest"}, "password": {password}, "invite_code": {code},
		})
		return response.StatusCode
	}
	issue := func() string {
		t.Helper()
		code, expiresAt, err := h.app.Identity.CreateRegistrationInvite(ctx, email)
		if err != nil || !expiresAt.Equal(time.Unix(clock.Load(), 0).Add(24*time.Hour)) {
			t.Fatalf("issue invitation: expires %v, err %v", expiresAt, err)
		}
		return code
	}
	expired := issue()
	clock.Add(int64((24 * time.Hour).Seconds()))
	if status := register(email, "correct horse battery", expired); status != http.StatusForbidden {
		t.Errorf("expired invite: registration = %d, want 403", status)
	}
	replaced := issue()
	code := issue()
	for _, attempt := range []struct {
		name, email, password, code string
		want                        int
	}{
		{"missing", email, "correct horse battery", "", http.StatusForbidden},
		{"replaced", email, "correct horse battery", replaced, http.StatusForbidden},
		{"wrong email", "other@example.com", "correct horse battery", code, http.StatusForbidden},
		{"short password", email, "short", code, http.StatusBadRequest},
		{"valid", strings.ToUpper(email), "correct horse battery", code, http.StatusFound},
		{"replay", email, "correct horse battery", code, http.StatusForbidden},
	} {
		if status := register(attempt.email, attempt.password, attempt.code); status != attempt.want {
			t.Errorf("%s: registration = %d, want %d", attempt.name, status, attempt.want)
		}
	}
	user, err := h.app.Identity.UserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := h.app.Identity.AccountsForUser(ctx, user.ID)
	if err != nil || len(accounts) != 1 || accounts[0].Role != string(security.RoleOwner) {
		t.Fatalf("personal accounts = %+v, err = %v", accounts, err)
	}
	response, page = portal.do(http.MethodGet, "/portal", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, accounts[0].Name) {
		t.Fatalf("registration did not sign the user in, portal status: %d", response.StatusCode)
	}
}

func TestPortalRegistrationPolicies(t *testing.T) {
	for _, policy := range []string{"open", "closed"} {
		t.Run(policy, func(t *testing.T) {
			h := newHarness(t, func(cfg *config.Config) { cfg.AccountRegistration = policy })
			portal := h.newPortalClient()
			response, page := portal.do(http.MethodGet, "/portal/register", nil)
			wantGET, wantPOST := http.StatusOK, http.StatusFound
			if policy == "closed" {
				wantGET, wantPOST = http.StatusForbidden, http.StatusForbidden
			}
			if response.StatusCode != wantGET || strings.Contains(page, `name="invite_code"`) {
				t.Errorf("GET status = %d, want %d, invitation input must be absent", response.StatusCode, wantGET)
			}
			response, _ = portal.do(http.MethodPost, "/portal/register", url.Values{
				"email": {"guest@example.com"}, "display_name": {"Guest"}, "password": {"correct horse battery"},
			})
			if response.StatusCode != wantPOST {
				t.Errorf("POST status = %d, want %d", response.StatusCode, wantPOST)
			}
		})
	}
}

func TestPortalTabActions(t *testing.T) {
	h := newHarness(t)
	user, account, password, _ := h.oauthSetup()
	portal := h.newPortalClient()
	csrf := portal.login(user.Email, password)

	checkRedirect := func(response *http.Response, tab, accountID string) {
		t.Helper()
		location, err := response.Location()
		if err != nil || response.StatusCode != http.StatusFound || location.Path != "/portal" ||
			location.Query().Get("tab") != tab || location.Query().Get("account") != accountID {
			t.Fatalf("expected %s tab for %s, status=%d location=%v", tab, accountID, response.StatusCode, location)
		}
	}
	ctx := context.Background()
	guest, err := h.app.Identity.CreateUser(ctx, "reader@example.com", "Reader", password)
	if err != nil {
		t.Fatal(err)
	}
	response, page := portal.do(http.MethodGet, "/portal?tab=members", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, `action="/portal/members"`) ||
		strings.Contains(page, `action="/portal/tokens"`) {
		t.Fatal("members tab did not render its own actions")
	}
	response, _ = portal.do(http.MethodPost, "/portal/members", url.Values{
		"csrf": {csrf}, "account_id": {account.ID}, "email": {guest.Email}, "role": {"viewer"},
	})
	checkRedirect(response, "members", account.ID)
	reader := h.newPortalClient()
	reader.login(guest.Email, password)
	response, page = reader.do(http.MethodGet, "/portal?tab=members", nil)
	if response.StatusCode != http.StatusOK || strings.Contains(page, `action="/portal/members"`) {
		t.Fatal("viewer should see the members tab without management actions")
	}
	response, _ = portal.do(http.MethodPost, "/portal/logout", nil)
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("logout without csrf = %d, want 400", response.StatusCode)
	}
	response, _ = portal.do(http.MethodPost, "/portal/logout", url.Values{"csrf": {csrf}})
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "/portal/login" {
		t.Fatalf("logout status = %d", response.StatusCode)
	}
}

func TestPortalInvitesNewMember(t *testing.T) {
	h := newHarness(t)
	owner, account, password, _ := h.oauthSetup()
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, password)
	membersPath := "/portal?tab=members&account=" + account.ID
	email := "invitee@example.com"
	form := url.Values{"csrf": {csrf}, "account_id": {account.ID}, "email": {email}, "role": {"viewer"}}
	response, page := portal.do(http.MethodPost, "/portal/members", form)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, `name="confirm_invite"`) ||
		h.queryInt("SELECT COUNT(*) FROM account_invites") != 0 {
		t.Fatal("adding an unknown email should ask for confirmation before issuing the invite")
	}
	form.Set("confirm_invite", "yes")
	response, _ = portal.do(http.MethodPost, "/portal/members", form)
	invitationPage := response.Header.Get("Location")
	if response.StatusCode != http.StatusFound || !strings.HasPrefix(invitationPage, "/portal/invitations?") {
		t.Fatalf("confirmed invitation returned %d", response.StatusCode)
	}
	_, page = portal.do(http.MethodGet, membersPath, nil)
	if !strings.Contains(page, "Ожидают принятия") || !strings.Contains(page, email) {
		t.Fatal("the pending invitation is missing from the members tab")
	}
	link := portalInvitationLink(t, portal, invitationPage)
	h.restart()
	portal.base = h.server.URL
	if copied := portalInvitationLink(t, portal, invitationPage); copied.String() != link.String() {
		t.Fatal("reopening the pending invitation after restart returned a different link")
	}
	if h.queryInt("SELECT COUNT(*) FROM users WHERE email = ?", email) != 0 {
		t.Fatal("the user should only be created when they accept")
	}
	guest := h.newPortalClient()
	response, page = guest.do(http.MethodGet, link.RequestURI(), nil)
	if response.StatusCode != http.StatusOK || response.Header.Get("Referrer-Policy") != "strict-origin" ||
		!strings.Contains(page, email) || !strings.Contains(page, account.Name) {
		t.Fatalf("invitation form does not show the intended email and account, status = %d", response.StatusCode)
	}
	code := link.Query().Get("invite_code")
	accept := url.Values{"email": {"wrong@example.com"}, "display_name": {"Invitee"}, "password": {password}, "invite_code": {code}}
	response, _ = guest.do(http.MethodPost, "/portal/register", accept)
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong email accepted: status %d", response.StatusCode)
	}
	accept.Set("email", email)
	response, _ = guest.do(http.MethodPost, "/portal/register", accept)
	location, err := response.Location()
	if err != nil || response.StatusCode != http.StatusFound || location.Query().Get("account") != account.ID {
		t.Fatalf("valid invite failed to select the account, status = %d", response.StatusCode)
	}
	user, err := h.app.Identity.UserByEmail(context.Background(), email)
	if err != nil {
		t.Fatal(err)
	}
	role, err := h.app.Identity.RoleIn(context.Background(), user.ID, account.ID)
	if err != nil || role != security.RoleViewer {
		t.Fatalf("invitee role = %s, err = %v", role, err)
	}
	response, _ = guest.do(http.MethodPost, "/portal/register", accept)
	if response.StatusCode != http.StatusForbidden || h.queryInt("SELECT COUNT(*) FROM account_invites") != 0 {
		t.Fatal("invite can be replayed or remained pending")
	}
	if strings.Contains(h.logBuf.String(), code) {
		t.Fatal("a query parameter leaked the invitation code to logs")
	}
}

func portalInvitationLink(t *testing.T, portal *portalClient, path string) *url.URL {
	t.Helper()
	response, page := portal.do(http.MethodGet, path, nil)
	match := regexp.MustCompile(`id="invitation-link" type="url" value="([^"]+)"`).FindStringSubmatch(page)
	if response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" || len(match) != 2 {
		t.Fatalf("invitation link page incomplete, status = %d", response.StatusCode)
	}
	link, err := url.Parse(match[1])
	if err != nil || !link.IsAbs() || link.Path != "/portal/register" || link.Query().Get("invite_code") == "" {
		t.Fatal("the invitation is not an absolute registration link with a code")
	}
	return link
}

func TestPortalAccountCreationAddsExistingOwner(t *testing.T) {
	h := newHarness(t)
	owner, _, password, _ := h.oauthSetup()
	ctx := context.Background()
	invitee, err := h.app.Identity.CreateUser(ctx, "existing@example.com", "Existing", password)
	if err != nil {
		t.Fatal(err)
	}
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, password)
	_, page := portal.do(http.MethodGet, "/portal", nil)
	if strings.Contains(page, `aria-label="Список аккаунтов"`) || strings.Contains(page, "<aside") {
		t.Fatal("account list should only be rendered on its own tab")
	}
	_, page = portal.do(http.MethodGet, "/portal?tab=accounts", nil)
	if !strings.Contains(page, `aria-label="Список аккаунтов"`) || !strings.Contains(page, `type="email" name="email"`) ||
		strings.Contains(page, `name="invite_email"`) || strings.Contains(page, `name="name"`) {
		t.Fatal("account tab should ask only for the owner's email")
	}
	response, _ := portal.do(http.MethodPost, "/portal/accounts", url.Values{
		"csrf": {csrf}, "email": {strings.ToUpper(invitee.Email)},
	})
	location, err := response.Location()
	if err != nil || response.StatusCode != http.StatusFound || location.Query().Get("tab") != "accounts" {
		t.Fatalf("account creation should return to the accounts tab, status = %d", response.StatusCode)
	}
	accountID := location.Query().Get("account")
	account, err := h.app.Identity.AccountByID(ctx, accountID)
	if err != nil || account.Name != invitee.Email {
		t.Fatalf("new account should be named after the normalized email, err = %v", err)
	}
	for _, user := range []string{invitee.ID, owner.ID} {
		role, err := h.app.Identity.RoleIn(ctx, user, accountID)
		if err != nil || role != security.RoleOwner {
			t.Fatalf("owner role = %s, err = %v", role, err)
		}
	}
	if h.queryInt("SELECT COUNT(*) FROM account_invites WHERE account_id = ?", accountID) != 0 {
		t.Fatal("an already registered owner should be added immediately")
	}
}

func TestPortalAccountCreationInvitesNewOwner(t *testing.T) {
	h := newHarness(t)
	owner, _, loginPassword, _ := h.oauthSetup()
	ctx := context.Background()
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, loginPassword)
	email := "new-owner@example.com"
	response, _ := portal.do(http.MethodPost, "/portal/accounts", url.Values{
		"csrf": {csrf}, "email": {email},
	})
	location, err := response.Location()
	if err != nil || response.StatusCode != http.StatusFound || location.Path != "/portal/invitations" {
		t.Fatalf("account creation should open the invite, status = %d", response.StatusCode)
	}
	accountID := location.Query().Get("account")
	link := portalInvitationLink(t, portal, location.RequestURI())
	recipient := h.newPortalClient()
	response, page := recipient.do(http.MethodGet, link.RequestURI(), nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, "Зарегистрироваться и принять") ||
		!strings.Contains(page, "<strong>owner</strong>") {
		t.Fatal("registration form should show the owner role")
	}
	response, _ = recipient.do(http.MethodPost, "/portal/register", url.Values{
		"email": {email}, "display_name": {"New owner"}, "password": {loginPassword}, "invite_code": {link.Query().Get("invite_code")},
	})
	if response.StatusCode != http.StatusFound {
		t.Fatalf("accept invite as new owner: status = %d", response.StatusCode)
	}
	invitee, err := h.app.Identity.UserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	role, err := h.app.Identity.RoleIn(ctx, invitee.ID, accountID)
	if err != nil || role != security.RoleOwner {
		t.Fatalf("new invitee role = %s, err = %v", role, err)
	}
}

func TestPortalAccountCreationWithClosedRegistration(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) { cfg.AccountRegistration = "closed" })
	owner, _, loginPassword, _ := h.oauthSetup()
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, loginPassword)
	missing := "unregistered@example.com"
	response, _ := portal.do(http.MethodPost, "/portal/accounts", url.Values{"csrf": {csrf}, "email": {missing}})
	if response.StatusCode != http.StatusForbidden || h.queryInt("SELECT COUNT(*) FROM accounts WHERE name = ?", missing) != 0 {
		t.Fatal("the closed policy should reject unregistered owners without creating an account")
	}
	response, _ = portal.do(http.MethodPost, "/portal/accounts", url.Values{"csrf": {csrf}, "email": {owner.Email}})
	if response.StatusCode != http.StatusFound {
		t.Fatalf("creating an account for a registered owner under closed registration: status = %d", response.StatusCode)
	}
}

func TestPortalAccountBlockStopsManagement(t *testing.T) {
	h := newHarness(t)
	owner, account, password, client := h.oauthSetup()
	ctx := context.Background()
	portal := h.newPortalClient()
	csrf := portal.login(owner.Email, password)
	pat, _, err := h.app.Identity.IssueToken(ctx, owner.ID, account.ID, "personal", []string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	site := h.createSite(pat, "Live site", "blocked-account-site")
	h.deployBundle(pat, site.ID, zipFixture(t, "plain"))
	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	code := oauthCode(t, h, portal, client.ID, client.RedirectURIs[0], verifier)
	oauth, err := h.app.OAuth.ExchangeCode(ctx, client.ID, code, client.RedirectURIs[0], verifier)
	if err != nil {
		t.Fatal(err)
	}
	member, err := h.app.Identity.CreateUser(ctx, "admin-member@example.com", "Admin", password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.AddMember(ctx, account.ID, member.Email, "admin"); err != nil {
		t.Fatal(err)
	}
	admin := h.newPortalClient()
	adminCSRF := admin.login(member.Email, password)
	form := url.Values{"account_id": {account.ID}, "status": {"blocked"}, "csrf": {adminCSRF}}
	response, _ := admin.do(http.MethodPost, "/portal/accounts/status", form)
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner block status = %d", response.StatusCode)
	}
	form.Set("csrf", csrf)
	response, _ = portal.do(http.MethodPost, "/portal/accounts/status", form)
	if response.StatusCode != http.StatusFound {
		t.Fatalf("block status = %d", response.StatusCode)
	}
	response, page := portal.do(http.MethodGet, "/portal?tab=sites&account="+account.ID, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, "Разблокировать") || strings.Contains(page, "Live site") {
		t.Fatal("blocked account should open its account options instead of its sites")
	}
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(pat)); response.Status != http.StatusUnauthorized {
		t.Fatalf("blocked PAT returned %d", response.Status)
	}
	if _, err := h.app.OAuth.Introspect(ctx, oauth.AccessToken); err == nil {
		t.Fatal("access token remained valid on blocked account")
	}
	if _, err := h.app.OAuth.Refresh(ctx, client.ID, oauth.RefreshToken); err == nil {
		t.Fatal("OAuth refresh remained available on blocked account")
	}
	if response := h.siteGet(site.Slug, "/"); response.Status != http.StatusOK {
		t.Fatalf("published site returned %d while management was blocked", response.Status)
	}
	form.Set("status", "active")
	response, _ = portal.do(http.MethodPost, "/portal/accounts/status", form)
	if response.StatusCode != http.StatusFound {
		t.Fatalf("unblock status = %d", response.StatusCode)
	}
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(pat)); response.Status != http.StatusOK {
		t.Fatalf("PAT did not resume after unblock, status = %d", response.Status)
	}
	if _, err := h.app.OAuth.Refresh(ctx, client.ID, oauth.RefreshToken); err != nil {
		t.Fatalf("OAuth did not resume after unblock: %v", err)
	}
}

func TestPortalOrdersConsoleReadsAndUpdatesWithoutPII(t *testing.T) {
	h := newHarness(t)
	user, account, password, _ := h.oauthSetup()
	issued, _, err := h.app.Identity.IssueToken(context.Background(), user.ID, account.ID, "personal",
		[]string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	token := issued
	siteID, ids := publishCommerceSite(t, h, token, "portal-orders")
	client := newCommerceTestClient(t, h, "portal-orders")
	if response := client.do(t, http.MethodPost, "/cart/items", map[string]any{"product_id": ids["coffee"], "quantity": 1}); response.Status != http.StatusOK {
		t.Fatalf("add: %s", response)
	}
	quote := commerceQuoteToken(t, client.do(t, http.MethodGet, "/cart", nil))
	checkout := h.request(http.MethodPost, "portal-orders.localhost", "/_api/commerce/v1/checkout",
		map[string]any{"customer": commerceCustomer(), "quote_token": quote},
		withHeader("Cookie", client.cookie), withHeader("X-Commerce-CSRF", client.csrf),
		withHeader("Idempotency-Key", "portal-console-order"),
		withHeader("Origin", "http://portal-orders.localhost:8080"), withHeader("Sec-Fetch-Site", "same-origin"))
	if checkout.Status != http.StatusCreated {
		t.Fatalf("checkout: %s", checkout)
	}
	var created struct {
		Order struct {
			ID      string `json:"id"`
			Number  string `json:"number"`
			Version int64  `json:"version"`
		} `json:"order"`
	}
	checkout.decode(t, &created)

	portal := h.newPortalClient()
	csrf := portal.login(user.Email, password)
	listPath := "/portal?tab=orders&account=" + url.QueryEscape(account.ID)
	response, page := portal.do(http.MethodGet, listPath, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, "Заказы") || !strings.Contains(page, created.Order.Number) {
		t.Fatalf("orders tab did not list the order: status=%d page=%s", response.StatusCode, page)
	}
	if strings.Contains(page, "Иван") || strings.Contains(page, "+79991234567") {
		t.Fatal("orders tab exposes customer data without the PII API scope")
	}
	if !strings.Contains(page, "1299.00 RUB") {
		t.Fatal("orders tab must display RUB in rubles, including its fractional digits")
	}
	detailPath := listPath + "&site_id=" + url.QueryEscape(siteID) + "&order_id=" + url.QueryEscape(created.Order.ID)
	response, page = portal.do(http.MethodGet, detailPath, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, "Кофе") || !strings.Contains(page, "commerce:pii:read") {
		t.Fatalf("order detail did not render: status=%d page=%s", response.StatusCode, page)
	}
	if strings.Contains(page, "Иван") || strings.Contains(page, "+79991234567") {
		t.Fatal("order detail in the portal exposed PII")
	}
	if strings.Count(page, "1299.00 RUB") != 3 {
		t.Fatal("order detail must format the order total, unit price, and line total consistently")
	}
	update := url.Values{
		"csrf": {csrf}, "account_id": {account.ID}, "site_id": {siteID}, "order_id": {created.Order.ID},
		"status": {"processing"}, "expected_version": {strconv.FormatInt(created.Order.Version, 10)},
	}
	response, _ = portal.do(http.MethodPost, "/portal/orders/status", update)
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("portal status update: status=%d location=%s", response.StatusCode, response.Header.Get("Location"))
	}
	response, page = portal.do(http.MethodGet, detailPath, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(page, "processing") {
		t.Fatalf("status change not visible: status=%d page=%s", response.StatusCode, page)
	}
}
