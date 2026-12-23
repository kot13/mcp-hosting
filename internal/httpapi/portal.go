package httpapi

import (
	"bytes"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/security"
)

//go:embed portal.html
var portalHTML string

//go:embed portal.css
var portalCSS string

var portalTemplates = template.Must(template.New("portal").Parse(portalHTML))

type portalPage struct {
	Title     string
	User      identity.User
	CSRF      string
	Styles    template.CSS
	Content   template.HTML
	Dashboard bool
}

func (s *Server) renderPage(w http.ResponseWriter, status int, title string, user identity.User, body template.HTML) {
	s.writePortalPage(w, status, portalPage{Title: title, User: user, Content: body})
}

func (s *Server) renderPortalTemplate(w http.ResponseWriter, status int, page portalPage, name string, data any) {
	var body bytes.Buffer
	if err := portalTemplates.ExecuteTemplate(&body, name, data); err != nil {
		s.deps.Logger.Error("portal_template", "template", name, "error", err)
		http.Error(w, "Ошибка отображения портала", http.StatusInternalServerError)
		return
	}
	page.Content = template.HTML(body.String())
	s.writePortalPage(w, status, page)
}

func (s *Server) writePortalPage(w http.ResponseWriter, status int, page portalPage) {
	page.Styles = template.CSS(portalCSS)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	// Keep invite codes out of Referer while preserving Origin on form POSTs.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.WriteHeader(status)
	if err := portalTemplates.ExecuteTemplate(w, "page", page); err != nil {
		s.deps.Logger.Error("portal_template", "template", "page", "error", err)
	}
}

type portalAuthView struct {
	Next    string
	Message string
	Invite  bool
}

type portalRegistrationView struct {
	Message     string
	InviteCode  string
	CodeNeeded  bool
	Unavailable bool
	Account     identity.AccountInvite
}

func (s *Server) handlePortalLogin(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if r.Method == http.MethodGet {
		s.renderLogin(w, http.StatusOK, next, "")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, http.StatusBadRequest, next, "Некорректная форма")
		return
	}
	user, err := s.deps.Identity.AuthenticatePassword(r.Context(), r.PostFormValue("email"), r.PostFormValue("password"))
	if err != nil {
		s.renderLogin(w, http.StatusUnauthorized, next, "Неверный e-mail или пароль")
		return
	}
	plaintext, _, err := s.deps.Identity.CreateSession(r.Context(), user.ID)
	if err != nil {
		s.renderLogin(w, http.StatusInternalServerError, next, "Не удалось создать сессию")
		return
	}
	s.setSessionCookie(w, plaintext, int((12 * time.Hour).Seconds()))
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/portal"
	}
	http.Redirect(w, r, next, http.StatusFound)
}

func (s *Server) renderLogin(w http.ResponseWriter, status int, next, message string) {
	policy := s.deps.Config.AccountRegistration
	s.renderPortalTemplate(w, status, portalPage{Title: "Вход"}, "login", struct {
		portalAuthView
		CanRegister bool
	}{
		portalAuthView: portalAuthView{Next: next, Message: message, Invite: policy == "invite"},
		CanRegister:    policy == "open" || policy == "invite",
	})
}

func (s *Server) handlePortalLogout(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requirePortal(w, r); !ok {
		return
	}
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		_ = s.deps.Identity.DeleteSession(r.Context(), cookie.Value)
	}
	s.setSessionCookie(w, "", -1)
	http.Redirect(w, r, "/portal/login", http.StatusFound)
}

// handlePortalRegister implements the configurable registration policy.
func (s *Server) handlePortalRegister(w http.ResponseWriter, r *http.Request) {
	policy := s.deps.Config.AccountRegistration
	if policy != "open" && policy != "invite" {
		s.renderLogin(w, http.StatusForbidden, "/portal", "Регистрация закрыта оператором")
		return
	}
	if r.Method == http.MethodGet {
		s.renderRegistration(w, r, http.StatusOK, "", r.URL.Query().Get("invite_code"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.deps.Config.HTTPMaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		s.renderRegistration(w, r, http.StatusBadRequest, "Некорректная форма.", "")
		return
	}
	email := r.PostFormValue("email")
	displayName := r.PostFormValue("display_name")
	submittedPassword := r.PostFormValue("password")
	code := r.PostFormValue("invite_code")
	var user identity.User
	var accountID string
	var err error
	if identity.IsAccountInvite(code) {
		user, accountID, err = s.deps.Identity.AcceptAccountInvite(r.Context(), code, email, displayName, submittedPassword)
	} else {
		user, err = s.deps.Identity.Register(r.Context(), policy, email, displayName, submittedPassword, code)
	}
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrRegistrationInvite):
			s.renderRegistration(w, r, http.StatusForbidden, "Приглашение недействительно для этого e-mail.", code)
		case errors.Is(err, identity.ErrInvalidLogin):
			s.renderRegistration(w, r, http.StatusUnauthorized, "Неверный пароль.", code)
		default:
			s.renderRegistration(w, r, http.StatusBadRequest, "Проверьте e-mail и длину пароля.", code)
		}
		return
	}
	plaintext, _, err := s.deps.Identity.CreateSession(r.Context(), user.ID)
	if err != nil {
		s.renderLogin(w, http.StatusInternalServerError, "/portal", "Аккаунт создан. Войдите с новым паролем.")
		return
	}
	s.setSessionCookie(w, plaintext, int((12 * time.Hour).Seconds()))
	if accountID != "" {
		redirectPortal(w, r, accountID, "sites", "Приглашение принято.")
		return
	}
	http.Redirect(w, r, "/portal", http.StatusFound)
}

func (s *Server) renderRegistration(w http.ResponseWriter, r *http.Request, status int, message, code string) {
	if len(code) > 128 {
		code = ""
	}
	view := portalRegistrationView{
		Message: message, InviteCode: code, CodeNeeded: s.deps.Config.AccountRegistration == "invite",
	}
	title := "Регистрация"
	if identity.IsAccountInvite(code) {
		invite, err := s.deps.Identity.LookupAccountInvite(r.Context(), code)
		if err != nil {
			view.Message, view.Unavailable = "Приглашение недействительно или больше недоступно.", true
			status = http.StatusForbidden
		} else {
			view.Account = invite
			title = "Принять приглашение"
		}
	}
	s.renderPortalTemplate(w, status, portalPage{Title: title}, "register", view)
}

type portalLink struct {
	Label   string
	URL     string
	Current bool
}

type portalAccount struct {
	identity.Account
	URL      string
	Current  bool
	CanBlock bool
}

type portalInvite struct {
	identity.AccountInvite
	URL string
}

type portalView struct {
	Tab             string
	Accounts        []portalAccount
	Tabs            []portalLink
	Sites           []siteDTO
	Tokens          []identity.Token
	Grants          []identity.Grant
	Members         []identity.Member
	Invites         []portalInvite
	SelectedAccount identity.Account
	Roles           []string
	CanManage       bool
	IsOwner         bool
	CanRevokeGrant  bool
	CanInvite       bool
	CSRF            string
	Message         string
	MCPURL          string
	Orders          []portalOrderRow
	OrderDetail     *portalOrderDetail
	CanReadOrders   bool
	CanUpdateOrders bool
}

var portalTabs = []struct{ ID, Label string }{
	{"sites", "Сайты"},
	{"members", "Участники"},
	{"orders", "Заказы"},
	{"tokens", "Токены"},
	{"mcp", "MCP-клиенты"},
	{"accounts", "Аккаунты"},
}

func portalURL(accountID, tab string) string {
	query := url.Values{"tab": {tab}}
	if accountID != "" {
		query.Set("account", accountID)
	}
	return "/portal?" + query.Encode()
}

func redirectPortal(w http.ResponseWriter, r *http.Request, accountID, tab, message string) {
	http.Redirect(w, r, portalURL(accountID, tab)+"&message="+url.QueryEscape(message), http.StatusFound)
}

func (s *Server) handlePortal(w http.ResponseWriter, r *http.Request) {
	session, ok := s.portalSession(r)
	if !ok {
		http.Redirect(w, r, "/portal/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	user, err := s.deps.Identity.UserByID(r.Context(), session.UserID)
	if err != nil {
		s.setSessionCookie(w, "", -1)
		http.Redirect(w, r, "/portal/login", http.StatusFound)
		return
	}
	accounts, err := s.deps.Identity.AccountsForUser(r.Context(), user.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	view := portalView{
		Tab: "sites", CSRF: session.CSRF, MCPURL: s.deps.Config.OAuthResource,
		Message:   r.URL.Query().Get("message"),
		CanInvite: s.deps.Config.AccountRegistration != "closed",
	}
	for _, tab := range portalTabs {
		if tab.ID == r.URL.Query().Get("tab") {
			view.Tab = tab.ID
			break
		}
	}
	if len(accounts) == 0 {
		view.Tab = "accounts"
	} else {
		view.SelectedAccount = accounts[0]
		for _, account := range accounts {
			if account.Status == "active" {
				view.SelectedAccount = account
				break
			}
		}
		for _, account := range accounts {
			if account.ID == r.URL.Query().Get("account") {
				view.SelectedAccount = account
				break
			}
		}
	}

	selected := view.SelectedAccount
	if selected.Status != "active" {
		view.Tab = "accounts"
	}
	role, _ := security.ParseRole(selected.Role)
	view.CanManage = role.Rank() >= security.RoleAdmin.Rank()
	view.IsOwner = role == security.RoleOwner
	view.CanRevokeGrant = role.Rank() >= security.RoleMember.Rank()
	view.Roles = []string{"viewer", "member", "admin"}
	if view.IsOwner {
		view.Roles = append(view.Roles, "owner")
	}
	if view.Tab == "accounts" {
		for _, account := range accounts {
			tab := "sites"
			if account.Status != "active" {
				tab = "accounts"
			}
			view.Accounts = append(view.Accounts, portalAccount{
				Account: account, URL: portalURL(account.ID, tab),
				Current: account.ID == selected.ID, CanBlock: account.Role == "owner" && account.Kind == "owner",
			})
		}
	}
	for _, tab := range portalTabs {
		if selected.Status == "active" || tab.ID == "accounts" {
			view.Tabs = append(view.Tabs, portalLink{
				Label: tab.Label, URL: portalURL(selected.ID, tab.ID), Current: tab.ID == view.Tab,
			})
		}
	}
	if err := s.loadPortalTab(r, user, role, &view); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.renderPortalTemplate(w, http.StatusOK, portalPage{
		Title: "Портал", User: user, CSRF: session.CSRF, Dashboard: true,
	}, "dashboard", view)
}

func (s *Server) loadPortalTab(r *http.Request, user identity.User, role security.Role, view *portalView) error {
	ctx := r.Context()
	accountID := view.SelectedAccount.ID
	switch view.Tab {
	case "sites", "orders", "tokens":
		scopes := security.ScopeSet{security.ScopeSitesRead: {}}
		if view.Tab == "orders" && role.Allows(security.ScopeCommerceOrdersRead) {
			scopes[security.ScopeCommerceOrdersRead] = struct{}{}
		}
		principal := security.Principal{
			ID: "usr:" + user.ID, UserID: user.ID, AccountID: accountID,
			Role: role, Kind: "user", Audience: "portal", Scopes: scopes,
		}
		sites, err := s.deps.Sites.List(ctx, principal)
		if err != nil {
			return err
		}
		for _, site := range sites {
			view.Sites = append(view.Sites, s.toSiteDTO(site))
		}
		if view.Tab == "sites" {
			return nil
		}
		if view.Tab == "orders" {
			if err := s.loadPortalOrders(r, user, role, view, sites); err != nil {
				return err
			}
			return nil
		}
		tokens, err := s.deps.Identity.Tokens(ctx, user.ID)
		if err != nil {
			return err
		}
		for _, token := range tokens {
			if token.AccountID == accountID {
				view.Tokens = append(view.Tokens, token)
			}
		}
	case "mcp":
		grants, err := s.deps.OAuth.Grants(ctx, user.ID)
		if err != nil {
			return err
		}
		for _, grant := range grants {
			if grant.AccountID == accountID {
				view.Grants = append(view.Grants, grant)
			}
		}
	case "members":
		members, err := s.deps.Identity.Members(ctx, accountID)
		if err != nil {
			return err
		}
		view.Members = members
		if view.CanManage && view.CanInvite {
			invites, err := s.deps.Identity.AccountInvites(ctx, user.ID, accountID)
			if err != nil {
				return err
			}
			for _, invite := range invites {
				view.Invites = append(view.Invites, portalInvite{
					AccountInvite: invite, URL: portalInvitationPageURL(accountID, invite.ID),
				})
			}
		}
	}
	return nil
}

// requirePortal verifies the session and CSRF token for portal mutations.
func (s *Server) requirePortal(w http.ResponseWriter, r *http.Request) (identity.Session, identity.User, bool) {
	session, ok := s.portalSession(r)
	if !ok {
		http.Redirect(w, r, "/portal/login", http.StatusFound)
		return identity.Session{}, identity.User{}, false
	}
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil || !s.checkCSRF(r, session) {
			s.renderPage(w, http.StatusBadRequest, "Ошибка", identity.User{},
				template.HTML(`<p class="error">Форма устарела. Вернитесь в портал и повторите.</p>`))
			return identity.Session{}, identity.User{}, false
		}
	}
	user, err := s.deps.Identity.UserByID(r.Context(), session.UserID)
	if err != nil {
		s.setSessionCookie(w, "", -1)
		http.Redirect(w, r, "/portal/login", http.StatusFound)
		return identity.Session{}, identity.User{}, false
	}
	return session, user, true
}

func (s *Server) portalRequireRole(w http.ResponseWriter, r *http.Request, user identity.User, accountID string, minimum security.Role) (security.Role, bool) {
	role, err := s.deps.Identity.RoleIn(r.Context(), user.ID, accountID)
	if err != nil || role.Rank() < minimum.Rank() {
		s.renderPage(w, http.StatusForbidden, "Недостаточно прав", user,
			template.HTML(`<p class="error">Для этого действия нужна роль не ниже `+template.HTMLEscapeString(string(minimum))+`.</p>`))
		return security.RoleNone, false
	}
	return role, true
}

func (s *Server) handlePortalCreateToken(w http.ResponseWriter, r *http.Request) {
	session, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.PostFormValue("account_id")
	role, ok := s.portalRequireRole(w, r, user, accountID, security.RoleAdmin)
	if !ok {
		return
	}
	var scopes []string
	if r.PostFormValue("scope_sites_read") != "" {
		scopes = append(scopes, "sites:read")
	}
	if r.PostFormValue("scope_sites_write") != "" {
		scopes = append(scopes, "sites:write")
	}
	for _, scope := range []string{
		"commerce:orders:read", "commerce:orders:write", "commerce:pii:read", "commerce:pii:erase",
		"integrations:read", "integrations:write",
	} {
		key := "scope_" + strings.ReplaceAll(scope, ":", "_")
		if r.PostFormValue(key) != "" {
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 {
		scopes = []string{"sites:read"}
	}
	kind := r.PostFormValue("kind")
	var plaintext string
	var err error
	if kind == "collection_sync" {
		plaintext, _, err = s.deps.Identity.IssueCollectionToken(r.Context(), user.ID, accountID, r.PostFormValue("site_id"))
	} else {
		plaintext, _, err = s.deps.Identity.IssueToken(r.Context(), user.ID, accountID, kind, scopes, 0)
	}
	if err != nil {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">`+template.HTMLEscapeString(err.Error())+`</p><p><a href="`+
				template.HTMLEscapeString(portalURL(accountID, "tokens"))+`">К токенам</a></p>`))
		return
	}
	s.deps.Logger.Info("portal_token_created", "user_id", user.ID, "account_id", accountID, "role", string(role), "kind", kind)
	s.renderPortalTemplate(w, http.StatusOK, portalPage{Title: "Токен создан", User: user, CSRF: session.CSRF},
		"issued-token", struct{ Token, BackURL string }{plaintext, portalURL(accountID, "tokens")})
}

func (s *Server) handlePortalRevokeToken(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.PostFormValue("account_id")
	if _, ok := s.portalRequireRole(w, r, user, accountID, security.RoleAdmin); !ok {
		return
	}
	if err := s.deps.Identity.RevokeToken(r.Context(), user.ID, accountID, r.PostFormValue("token_id")); err != nil {
		s.renderPage(w, http.StatusNotFound, "Ошибка", user, template.HTML(`<p class="error">Токен не найден.</p>`))
		return
	}
	redirectPortal(w, r, accountID, "tokens", "Токен отозван.")
}

func (s *Server) handlePortalRevokeGrant(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.PostFormValue("account_id")
	if _, ok := s.portalRequireRole(w, r, user, accountID, security.RoleMember); !ok {
		return
	}
	if err := s.deps.OAuth.RevokeGrant(r.Context(), user.ID, accountID, r.PostFormValue("grant_id")); err != nil {
		s.renderPage(w, http.StatusNotFound, "Ошибка", user, template.HTML(`<p class="error">Разрешение не найдено.</p>`))
		return
	}
	s.deps.Logger.Info("oauth_grant_revoked", "user_id", user.ID, "account_id", accountID)
	redirectPortal(w, r, accountID, "mcp", "Разрешение отозвано.")
}

func (s *Server) handlePortalAddMember(w http.ResponseWriter, r *http.Request) {
	session, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.PostFormValue("account_id")
	actorRole, ok := s.portalRequireRole(w, r, user, accountID, security.RoleAdmin)
	if !ok {
		return
	}
	email, role := r.PostFormValue("email"), r.PostFormValue("role")
	_, err := s.deps.Identity.AddMemberWithRole(r.Context(), accountID, actorRole, email, role)
	if err == nil {
		redirectPortal(w, r, accountID, "members", "Участник добавлен.")
		return
	}
	if !errors.Is(err, identity.ErrNotFound) {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">Не удалось добавить участника: `+template.HTMLEscapeString(err.Error())+`</p>`))
		return
	}
	if s.deps.Config.AccountRegistration == "closed" {
		s.renderPage(w, http.StatusForbidden, "Регистрация закрыта", user,
			template.HTML(`<p class="error">Приглашения новым пользователям сейчас недоступны.</p>`))
		return
	}
	if r.PostFormValue("confirm_invite") != "yes" {
		s.renderPortalTemplate(w, http.StatusOK, portalPage{Title: "Пригласить участника", User: user, CSRF: session.CSRF},
			"invite-confirm", struct{ CSRF, AccountID, Email, Role, BackURL string }{
				session.CSRF, accountID, email, role, portalURL(accountID, "members"),
			})
		return
	}
	invite, err := s.deps.Identity.CreateAccountInvite(r.Context(), user.ID, accountID, email, role)
	if err != nil {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">Не удалось создать приглашение. Проверьте e-mail и роль.</p>`))
		return
	}
	http.Redirect(w, r, portalInvitationPageURL(accountID, invite.ID), http.StatusFound)
}

func (s *Server) handlePortalSetRole(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.PostFormValue("account_id")
	actorRole, ok := s.portalRequireRole(w, r, user, accountID, security.RoleAdmin)
	if !ok {
		return
	}
	if err := s.deps.Identity.SetRole(r.Context(), accountID, actorRole, r.PostFormValue("user_id"), r.PostFormValue("role")); err != nil {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">Не удалось изменить роль: `+template.HTMLEscapeString(err.Error())+`</p>`))
		return
	}
	redirectPortal(w, r, accountID, "members", "Роль обновлена.")
}

func (s *Server) handlePortalCreateAccount(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	account, invite, err := s.deps.Identity.CreateAccountForOwner(r.Context(), user.ID, r.PostFormValue("email"),
		s.deps.Config.AccountRegistration != "closed")
	if err != nil {
		if errors.Is(err, identity.ErrRegistrationClosed) {
			s.renderPage(w, http.StatusForbidden, "Регистрация закрыта", user,
				template.HTML(`<p class="error">Сейчас можно создать аккаунт для уже зарегистрированного пользователя.</p><p><a href="/portal?tab=accounts">К аккаунтам</a></p>`))
			return
		}
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">Не удалось создать аккаунт: `+template.HTMLEscapeString(err.Error())+
				`</p><p><a href="/portal?tab=accounts">К аккаунтам</a></p>`))
		return
	}
	if invite.ID != "" {
		http.Redirect(w, r, portalInvitationPageURL(account.ID, invite.ID), http.StatusFound)
		return
	}
	redirectPortal(w, r, account.ID, "accounts", "Аккаунт создан. Владелец добавлен.")
}

func portalInvitationPageURL(accountID, inviteID string) string {
	return "/portal/invitations?" + url.Values{"account": {accountID}, "id": {inviteID}}.Encode()
}

func (s *Server) handlePortalInvitation(w http.ResponseWriter, r *http.Request) {
	session, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.URL.Query().Get("account")
	if _, ok := s.portalRequireRole(w, r, user, accountID, security.RoleAdmin); !ok {
		return
	}
	if s.deps.Config.AccountRegistration == "closed" {
		s.renderPage(w, http.StatusForbidden, "Регистрация закрыта", user, template.HTML(`<p>Приглашения сейчас недоступны.</p>`))
		return
	}
	invite, code, err := s.deps.Identity.AccountInviteLink(r.Context(), user.ID, accountID, r.URL.Query().Get("id"))
	if err != nil {
		s.renderPage(w, http.StatusNotFound, "Приглашение недоступно", user,
			template.HTML(`<p>Откройте список действующих приглашений во вкладке «Участники».</p>`))
		return
	}
	s.renderPortalTemplate(w, http.StatusOK, portalPage{Title: "Приглашение", User: user, CSRF: session.CSRF},
		"invite-link", struct{ AccountName, Email, URL, MembersURL, AccountsURL string }{
			invite.AccountName, invite.Email, identity.RegistrationURL(s.deps.Config.OAuthIssuer, code),
			portalURL(accountID, "members"), portalURL(accountID, "accounts"),
		})
}

func (s *Server) handlePortalAccountStatus(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	status := r.PostFormValue("status")
	if status != "active" && status != "blocked" {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user, template.HTML(`<p class="error">Укажите статус аккаунта.</p>`))
		return
	}
	accountID := r.PostFormValue("account_id")
	if err := s.deps.Identity.SetAccountBlocked(r.Context(), user.ID, accountID, status == "blocked"); err != nil {
		if errors.Is(err, identity.ErrForbidden) {
			s.renderPage(w, http.StatusForbidden, "Недостаточно прав", user,
				template.HTML(`<p class="error">Управлять блокировкой может владелец аккаунта.</p>`))
		} else {
			s.writeError(w, r, err)
		}
		return
	}
	s.deps.Logger.Info("portal_account_status_changed", "account_id", accountID, "user_id", user.ID, "status", status)
	message := "Аккаунт разблокирован."
	if status == "blocked" {
		message = "Аккаунт заблокирован."
	}
	redirectPortal(w, r, accountID, "accounts", message)
}
