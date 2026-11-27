package httpapi

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/security"
)

// --- discovery ------------------------------------------------------------

// handleProtectedResourceMetadata publishes RFC 9728 metadata for /mcp.
func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	info := hostInfoFrom(r.Context())
	if info.Origin != OriginManagement {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"resource":                 s.deps.Config.OAuthResource,
		"authorization_servers":    []string{s.deps.Config.OAuthIssuer},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"sites:read", "sites:write"},
		"resource_documentation":   s.deps.Config.OAuthIssuer + "/portal",
	})
}

// handleAuthorizationServerMetadata publishes RFC 8414 metadata.
func (s *Server) handleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	info := hostInfoFrom(r.Context())
	if info.Origin != OriginManagement {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	issuer := s.deps.Config.OAuthIssuer
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"issuer":                                         issuer,
		"authorization_endpoint":                         issuer + "/oauth/authorize",
		"token_endpoint":                                 issuer + "/oauth/token",
		"registration_endpoint":                          issuer + "/oauth/register",
		"revocation_endpoint":                            issuer + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"scopes_supported":                               []string{"sites:read", "sites:write"},
		"authorization_response_iss_parameter_supported": true,
		"resource_indicators_supported":                  true,
	})
}

// --- dynamic client registration -----------------------------------------

func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	if hostInfoFrom(r.Context()).Origin != OriginManagement {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	var request struct {
		ClientName    string   `json:"client_name"`
		RedirectURIs  []string `json:"redirect_uris"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
		TokenAuth     string   `json:"token_endpoint_auth_method"`
		Scope         string   `json:"scope"`
	}
	if apiErr := s.decodeDCRBody(w, r, &request); apiErr != nil {
		s.writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", apiErr.Message)
		return
	}
	client, err := s.deps.OAuth.RegisterClient(r.Context(), identity.RegisterClientParams{
		Name:          request.ClientName,
		RedirectURIs:  request.RedirectURIs,
		GrantTypes:    request.GrantTypes,
		ResponseTypes: request.ResponseTypes,
		Scopes:        strings.Fields(request.Scope),
		TokenAuth:     request.TokenAuth,
	})
	if err != nil {
		// RFC 7591 §3.2.2: registration failures use invalid_client_metadata
		// (or invalid_redirect_uri), never the generic invalid_request the
		// domain layer produces for other OAuth endpoints.
		var protocolErr *identity.OAuthError
		if errors.As(err, &protocolErr) {
			s.writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", protocolErr.Description)
			return
		}
		s.writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "client registration failed")
		return
	}
	s.deps.Logger.Info("oauth_client_registered", "client_id", client.ID, "redirect_uris", len(client.RedirectURIs))
	s.writeJSON(w, r, http.StatusCreated, map[string]any{
		"client_id":                  client.ID,
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                client.GrantTypes,
		"response_types":             client.ResponseTypes,
		"token_endpoint_auth_method": "none",
		"scope":                      strings.Join(client.Scopes, " "),
	})
}

// --- authorization endpoint ----------------------------------------------

func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if hostInfoFrom(r.Context()).Origin != OriginManagement {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	request, client, err := s.deps.OAuth.ParseAuthorize(r.Context(), r.URL.Query())
	if err != nil {
		var protocolErr *identity.OAuthError
		if errors.As(err, &protocolErr) {
			s.writeOAuthError(w, protocolErr.Status, protocolErr.Code, protocolErr.Description)
			return
		}
		s.writeOAuthError(w, http.StatusBadRequest, "invalid_request", "authorization request is invalid")
		return
	}
	session, ok := s.portalSession(r)
	if !ok {
		next := url.QueryEscape(r.URL.RequestURI())
		http.Redirect(w, r, "/portal/login?next="+next, http.StatusFound)
		return
	}
	user, err := s.deps.Identity.UserByID(r.Context(), session.UserID)
	if err != nil {
		s.writeOAuthError(w, http.StatusUnauthorized, "access_denied", "session is no longer valid")
		return
	}
	accounts, err := s.deps.Identity.AccountsForUser(r.Context(), user.ID)
	if err != nil {
		s.writeOAuthError(w, http.StatusInternalServerError, "server_error", "accounts unavailable")
		return
	}
	if len(accounts) == 0 {
		s.renderConsentError(w, "У вашего пользователя нет аккаунтов. Создайте аккаунт в портале.")
		return
	}
	if r.Method == http.MethodPost {
		if !s.checkCSRF(r, session) {
			s.renderConsentError(w, "Форма устарела. Обновите страницу и подтвердите снова.")
			return
		}
		accountID := r.PostFormValue("account_id")
		role := security.RoleNone
		for _, account := range accounts {
			if account.ID == accountID {
				role, _ = security.ParseRole(account.Role)
			}
		}
		if role == security.RoleNone {
			s.renderConsentError(w, "Выберите аккаунт, в котором состоите.")
			return
		}
		if r.PostFormValue("decision") != "allow" {
			redirectWithError(w, r, request.RedirectURI, request.State, "access_denied", "user denied the request")
			return
		}
		code, err := s.deps.OAuth.IssueCode(r.Context(), request, user.ID, accountID, role)
		if err != nil {
			s.renderConsentError(w, "Не удалось выдать код авторизации.")
			return
		}
		location := request.RedirectURI
		separator := "?"
		if strings.Contains(location, "?") {
			separator = "&"
		}
		location += separator + "code=" + url.QueryEscape(code) + "&iss=" + url.QueryEscape(s.deps.Config.OAuthIssuer)
		if request.State != "" {
			location += "&state=" + url.QueryEscape(request.State)
		}
		s.deps.Logger.Info("oauth_code_issued", "client_id", client.ID, "user_id", user.ID, "account_id", accountID)
		http.Redirect(w, r, location, http.StatusFound)
		return
	}
	s.renderConsent(w, consentData{
		User: user, Accounts: accounts, Client: client, Scopes: request.Scopes,
		CSRF: session.CSRF, Query: r.URL.RawQuery,
	})
}

// --- token / revocation endpoints ----------------------------------------

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	if hostInfoFrom(r.Context()).Origin != OriginManagement {
		s.writeOAuthError(w, http.StatusNotFound, "not_found", "resource not found")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.writeOAuthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	grantType := r.PostFormValue("grant_type")
	clientID := r.PostFormValue("client_id")
	switch grantType {
	case "authorization_code":
		response, err := s.deps.OAuth.ExchangeCode(r.Context(), clientID,
			r.PostFormValue("code"), r.PostFormValue("redirect_uri"), r.PostFormValue("code_verifier"))
		if err != nil {
			s.writeOAuthProtocolError(w, err)
			return
		}
		s.writeOAuthToken(w, response)
	case "refresh_token":
		response, err := s.deps.OAuth.Refresh(r.Context(), clientID, r.PostFormValue("refresh_token"))
		if err != nil {
			s.writeOAuthProtocolError(w, err)
			return
		}
		s.writeOAuthToken(w, response)
	default:
		s.writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
	}
}

func (s *Server) handleOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	if hostInfoFrom(r.Context()).Origin != OriginManagement {
		s.writeOAuthError(w, http.StatusNotFound, "not_found", "resource not found")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.writeOAuthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	if err := s.deps.OAuth.RevokeToken(r.Context(), r.PostFormValue("client_id"), r.PostFormValue("token")); err != nil {
		s.writeOAuthError(w, http.StatusInternalServerError, "server_error", "revocation failed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) writeOAuthToken(w http.ResponseWriter, response identity.TokenResponse) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_ = json.NewEncoder(w).Encode(response)
}

func (s *Server) writeOAuthProtocolError(w http.ResponseWriter, err error) {
	var protocolErr *identity.OAuthError
	if errors.As(err, &protocolErr) {
		s.writeOAuthError(w, protocolErr.Status, protocolErr.Code, protocolErr.Description)
		return
	}
	s.writeOAuthError(w, http.StatusInternalServerError, "server_error", "token request failed")
}

func (s *Server) writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": description})
}

func redirectWithError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, description string) {
	location := redirectURI
	separator := "?"
	if strings.Contains(location, "?") {
		separator = "&"
	}
	location += separator + "error=" + url.QueryEscape(code) + "&error_description=" + url.QueryEscape(description)
	if state != "" {
		location += "&state=" + url.QueryEscape(state)
	}
	http.Redirect(w, r, location, http.StatusFound)
}

// --- session helpers ------------------------------------------------------

const sessionCookieName = "mch_portal"

func (s *Server) portalSession(r *http.Request) (identity.Session, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return identity.Session{}, false
	}
	session, err := s.deps.Identity.LookupSession(r.Context(), cookie.Value)
	if err != nil {
		return identity.Session{}, false
	}
	return session, true
}

func (s *Server) checkCSRF(r *http.Request, session identity.Session) bool {
	provided := r.PostFormValue("csrf")
	return subtle.ConstantTimeCompare([]byte(provided), []byte(session.CSRF)) == 1
}

func (s *Server) setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: value, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
		Secure: s.deps.Config.PublicScheme == "https",
	})
}

// --- templates ------------------------------------------------------------

func (s *Server) renderPage(w http.ResponseWriter, status int, title string, user identity.User, body template.HTML) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="ru"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>%s — MCP Hosting</title>
<style>
body{font-family:system-ui,sans-serif;max-width:960px;margin:2rem auto;padding:0 1rem;color:#1d1d1f;line-height:1.5}
h1,h2{line-height:1.2}header{display:flex;justify-content:space-between;align-items:center;border-bottom:1px solid #ddd;padding-bottom:.5rem}
section{border:1px solid #e3e3e3;border-radius:8px;padding:1rem;margin:1rem 0}
table{width:100%%;border-collapse:collapse}td,th{text-align:left;padding:.35rem;border-bottom:1px solid #eee;font-size:.94rem}
input,select,button{font:inherit;padding:.4rem;margin:.15rem 0}button{cursor:pointer}
code{background:#f4f4f4;padding:.1rem .3rem;border-radius:4px}.muted{color:#666;font-size:.9rem}
.error{color:#a00}.ok{color:#070}.row{display:flex;gap:.5rem;flex-wrap:wrap;align-items:center}
</style></head><body>
<header><strong>MCP Hosting</strong><nav>%s</nav></header>
<h1>%s</h1>%s</body></html>`,
		template.HTMLEscapeString(title), s.portalNav(user), template.HTMLEscapeString(title), body)
}

func (s *Server) portalNav(user identity.User) string {
	if user.ID == "" {
		return `<a href="/portal/login">Вход</a>`
	}
	return fmt.Sprintf(`<span class="muted">%s</span> <form method="post" action="/portal/logout" style="display:inline"><button>Выйти</button></form>`,
		template.HTMLEscapeString(user.Email))
}

func (s *Server) renderConsentError(w http.ResponseWriter, message string) {
	s.renderPage(w, http.StatusBadRequest, "Авторизация MCP-клиента", identity.User{},
		template.HTML(`<p class="error">`+template.HTMLEscapeString(message)+`</p>`))
}

type consentData struct {
	User     identity.User
	Accounts []identity.Account
	Client   identity.Client
	Scopes   []string
	CSRF     string
	Query    string
}

func (s *Server) renderConsent(w http.ResponseWriter, data consentData) {
	var builder strings.Builder
	builder.WriteString(`<p>Клиент <strong>` + template.HTMLEscapeString(data.Client.Name) + `</strong> запрашивает доступ к платформе.</p>`)
	builder.WriteString(`<p class="muted">Разрешения: <code>` + template.HTMLEscapeString(strings.Join(data.Scopes, ", ")) + `</code></p>`)
	builder.WriteString(`<form method="post" action="/oauth/authorize?` + template.HTMLEscapeString(data.Query) + `">`)
	builder.WriteString(`<input type="hidden" name="csrf" value="` + template.HTMLEscapeString(data.CSRF) + `">`)
	builder.WriteString(`<label>Аккаунт<br><select name="account_id">`)
	for _, account := range data.Accounts {
		builder.WriteString(`<option value="` + template.HTMLEscapeString(account.ID) + `">` +
			template.HTMLEscapeString(account.Name) + ` (` + template.HTMLEscapeString(account.Role) + `)</option>`)
	}
	builder.WriteString(`</select></label><div class="row" style="margin-top:1rem">`)
	builder.WriteString(`<button name="decision" value="allow">Разрешить</button>`)
	builder.WriteString(`<button name="decision" value="deny">Отклонить</button></div></form>`)
	s.renderPage(w, http.StatusOK, "Авторизация MCP-клиента", data.User, template.HTML(builder.String()))
}

// --- portal ---------------------------------------------------------------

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
	body := `<form method="post" action="/portal/login?next=` + template.HTMLEscapeString(url.QueryEscape(next)) + `">
<label>E-mail<br><input type="email" name="email" required autocomplete="username"></label><br>
<label>Пароль<br><input type="password" name="password" required autocomplete="current-password"></label><br>
<button type="submit">Войти</button></form>`
	if message != "" {
		body = `<p class="error">` + template.HTMLEscapeString(message) + `</p>` + body
	}
	body += `<p class="muted">Регистрация: ` + template.HTMLEscapeString(s.deps.Config.AccountRegistration) + `.</p>`
	s.renderPage(w, status, "Вход", identity.User{}, template.HTML(body))
}

func (s *Server) handlePortalLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		_ = s.deps.Identity.DeleteSession(r.Context(), cookie.Value)
	}
	s.setSessionCookie(w, "", -1)
	http.Redirect(w, r, "/portal/login", http.StatusFound)
}

// handlePortalRegister implements the configurable registration policy.
func (s *Server) handlePortalRegister(w http.ResponseWriter, r *http.Request) {
	policy := s.deps.Config.AccountRegistration
	if policy == "closed" {
		s.renderLogin(w, http.StatusForbidden, "/portal", "Регистрация закрыта оператором")
		return
	}
	if r.Method == http.MethodGet {
		s.renderPage(w, http.StatusOK, "Регистрация", identity.User{}, template.HTML(`<form method="post" action="/portal/register">
<label>E-mail<br><input type="email" name="email" required></label><br>
<label>Имя<br><input name="display_name" required></label><br>
<label>Пароль (не короче 12 символов)<br><input type="password" name="password" required></label><br>
<button type="submit">Создать аккаунт</button></form>`))
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, http.StatusBadRequest, "/portal", "Некорректная форма")
		return
	}
	if policy != "open" {
		s.renderLogin(w, http.StatusForbidden, "/portal", "Регистрация только по приглашению оператора")
		return
	}
	user, err := s.deps.Identity.CreateUser(r.Context(), r.PostFormValue("email"),
		r.PostFormValue("display_name"), r.PostFormValue("password"))
	if err != nil {
		s.renderLogin(w, http.StatusBadRequest, "/portal", "Не удалось создать пользователя: "+err.Error())
		return
	}
	accountName := user.DisplayName + " (personal)"
	if _, err := s.deps.Identity.CreateAccount(r.Context(), user.ID, accountName); err != nil {
		s.renderLogin(w, http.StatusInternalServerError, "/portal", "Не удалось создать личный аккаунт")
		return
	}
	plaintext, _, err := s.deps.Identity.CreateSession(r.Context(), user.ID)
	if err != nil {
		s.renderLogin(w, http.StatusInternalServerError, "/portal", "Не удалось создать сессию")
		return
	}
	s.setSessionCookie(w, plaintext, int((12 * time.Hour).Seconds()))
	http.Redirect(w, r, "/portal", http.StatusFound)
}

type portalView struct {
	Accounts        []identity.Account
	Sites           []siteRow
	Tokens          []identity.Token
	Grants          []identity.Grant
	Members         []identity.Member
	SelectedAccount identity.Account
	CSRF            string
	Message         string
	Error           string
	Registration    string
}

type siteRow struct {
	ID      string
	Slug    string
	Name    string
	Status  string
	Account string
}

func (s *Server) handlePortal(w http.ResponseWriter, r *http.Request) {
	session, ok := s.portalSession(r)
	if !ok {
		http.Redirect(w, r, "/portal/login?next=%2Fportal", http.StatusFound)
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
	view := portalView{Accounts: accounts, CSRF: session.CSRF, Registration: s.deps.Config.AccountRegistration}
	if message := r.URL.Query().Get("message"); message != "" {
		view.Message = message
	}
	if len(accounts) > 0 {
		accountID := r.URL.Query().Get("account")
		selected := accounts[0]
		for _, account := range accounts {
			if account.ID == accountID {
				selected = account
			}
		}
		view.SelectedAccount = selected
		// The portal only reads sites the user can already see through the
		// domain service; it never bypasses tenant isolation.
		principal := security.Principal{ID: "usr:" + user.ID, UserID: user.ID, AccountID: selected.ID,
			Role: mustRole(selected.Role), Kind: "user", Audience: "portal",
			Scopes: security.ScopeSet{security.ScopeSitesRead: struct{}{}}}
		if sites, listErr := s.deps.Sites.List(r.Context(), principal); listErr == nil {
			for _, item := range sites {
				view.Sites = append(view.Sites, siteRow{ID: item.ID, Slug: item.Slug, Name: item.Name,
					Status: string(item.Status), Account: selected.Name})
			}
		}
		if tokens, tokenErr := s.deps.Identity.Tokens(r.Context(), user.ID); tokenErr == nil {
			for _, token := range tokens {
				if token.AccountID == selected.ID {
					view.Tokens = append(view.Tokens, token)
				}
			}
		}
		if grants, grantErr := s.deps.OAuth.Grants(r.Context(), user.ID); grantErr == nil {
			for _, grant := range grants {
				if grant.AccountID == selected.ID {
					view.Grants = append(view.Grants, grant)
				}
			}
		}
		if members, memberErr := s.deps.Identity.Members(r.Context(), selected.ID); memberErr == nil {
			view.Members = members
		}
	}
	s.renderPortal(w, user, view)
}

func mustRole(value string) security.Role {
	role, _ := security.ParseRole(value)
	return role
}

func (s *Server) renderPortal(w http.ResponseWriter, user identity.User, view portalView) {
	var b strings.Builder
	if view.Message != "" {
		b.WriteString(`<p class="ok">` + template.HTMLEscapeString(view.Message) + `</p>`)
	}
	b.WriteString(`<section><h2>Аккаунты</h2><ul>`)
	for _, account := range view.Accounts {
		link := "/portal?account=" + url.QueryEscape(account.ID)
		b.WriteString(`<li><a href="` + link + `">` + template.HTMLEscapeString(account.Name) + `</a> — роль ` +
			template.HTMLEscapeString(account.Role) + `</li>`)
	}
	b.WriteString(`</ul>`)
	if view.SelectedAccount.ID != "" {
		b.WriteString(`<p class="muted">Активный аккаунт: ` + template.HTMLEscapeString(view.SelectedAccount.Name) + `</p>`)
	}
	b.WriteString(`</section>`)

	if view.SelectedAccount.ID != "" {
		accountID := template.HTMLEscapeString(view.SelectedAccount.ID)
		b.WriteString(`<section><h2>Сайты</h2>`)
		if len(view.Sites) == 0 {
			b.WriteString(`<p class="muted">Сайтов пока нет. Создайте сайт через MCP.</p>`)
		} else {
			b.WriteString(`<table><tr><th>Имя</th><th>Slug</th><th>Статус</th><th>ID</th></tr>`)
			for _, site := range view.Sites {
				b.WriteString(`<tr><td>` + template.HTMLEscapeString(site.Name) + `</td><td>` +
					template.HTMLEscapeString(site.Slug) + `</td><td>` + template.HTMLEscapeString(site.Status) +
					`</td><td><code>` + template.HTMLEscapeString(site.ID) + `</code></td></tr>`)
			}
			b.WriteString(`</table>`)
		}
		b.WriteString(`</section>`)

		b.WriteString(`<section><h2>Персональные и сервисные токены</h2>`)
		if len(view.Tokens) == 0 {
			b.WriteString(`<p class="muted">Токенов нет.</p>`)
		} else {
			b.WriteString(`<table><tr><th>Prefix</th><th>Тип</th><th>Scopes</th><th>Создан</th><th></th></tr>`)
			for _, token := range view.Tokens {
				state := template.HTMLEscapeString(token.CreatedAt.Format("2006-01-02"))
				if token.RevokedAt != nil {
					state = "отозван"
				}
				b.WriteString(`<tr><td><code>` + template.HTMLEscapeString(token.Prefix) + `…</code></td><td>` +
					template.HTMLEscapeString(token.Kind) + `</td><td>` + template.HTMLEscapeString(strings.Join(token.Scopes, ", ")) +
					`</td><td>` + state + `</td><td>`)
				if token.RevokedAt == nil {
					b.WriteString(`<form method="post" action="/portal/tokens/revoke"><input type="hidden" name="csrf" value="` +
						template.HTMLEscapeString(view.CSRF) + `"><input type="hidden" name="account_id" value="` + accountID +
						`"><input type="hidden" name="token_id" value="` + template.HTMLEscapeString(token.ID) +
						`"><button>Отозвать</button></form>`)
				}
				b.WriteString(`</td></tr>`)
			}
			b.WriteString(`</table>`)
		}
		b.WriteString(`<form method="post" action="/portal/tokens" class="row">`)
		b.WriteString(`<input type="hidden" name="csrf" value="` + template.HTMLEscapeString(view.CSRF) + `">`)
		b.WriteString(`<input type="hidden" name="account_id" value="` + accountID + `">`)
		b.WriteString(`<select name="kind"><option value="personal">personal</option><option value="service">service</option></select>`)
		b.WriteString(`<label><input type="checkbox" name="scope_sites_read" checked> sites:read</label>`)
		b.WriteString(`<label><input type="checkbox" name="scope_sites_write" checked> sites:write</label>`)
		b.WriteString(`<button>Создать токен</button></form>`)
		b.WriteString(`<p class="muted">Токен показывается один раз после создания.</p></section>`)

		b.WriteString(`<section><h2>Подключённые MCP-клиенты</h2>`)
		if len(view.Grants) == 0 {
			b.WriteString(`<p class="muted">Разрешений нет.</p>`)
		} else {
			b.WriteString(`<table><tr><th>Клиент</th><th>Scopes</th><th>Выдан</th><th></th></tr>`)
			for _, grant := range view.Grants {
				b.WriteString(`<tr><td>` + template.HTMLEscapeString(grant.ClientName) + `<br><span class="muted"><code>` +
					template.HTMLEscapeString(grant.ClientID) + `</code></span></td><td>` +
					template.HTMLEscapeString(strings.Join(grant.Scopes, ", ")) + `</td><td>` +
					template.HTMLEscapeString(grant.CreatedAt.Format("2006-01-02")) + `</td><td>` +
					`<form method="post" action="/portal/grants/revoke"><input type="hidden" name="csrf" value="` +
					template.HTMLEscapeString(view.CSRF) + `"><input type="hidden" name="account_id" value="` + accountID +
					`"><input type="hidden" name="grant_id" value="` + template.HTMLEscapeString(grant.ID) +
					`"><button>Отозвать</button></form></td></tr>`)
			}
			b.WriteString(`</table>`)
		}
		b.WriteString(`<p class="muted">URL MCP-сервера: <code>/mcp</code>. Авторизация выполняется в этом же окне.</p></section>`)

		b.WriteString(`<section><h2>Участники аккаунта</h2><table><tr><th>Пользователь</th><th>Роль</th><th></th></tr>`)
		for _, member := range view.Members {
			b.WriteString(`<tr><td>` + template.HTMLEscapeString(member.Email) + `</td><td>` +
				template.HTMLEscapeString(member.Role) + `</td><td>`)
			b.WriteString(`<form method="post" action="/portal/members/role" class="row"><input type="hidden" name="csrf" value="` +
				template.HTMLEscapeString(view.CSRF) + `"><input type="hidden" name="account_id" value="` + accountID +
				`"><input type="hidden" name="user_id" value="` + template.HTMLEscapeString(member.UserID) + `">`)
			b.WriteString(`<select name="role">`)
			for _, role := range []string{"viewer", "member", "admin", "owner"} {
				selected := ""
				if role == member.Role {
					selected = " selected"
				}
				b.WriteString(`<option value="` + role + `"` + selected + `>` + role + `</option>`)
			}
			b.WriteString(`</select><button>Изменить</button></form></td></tr>`)
		}
		b.WriteString(`</table>`)
		b.WriteString(`<form method="post" action="/portal/members" class="row"><input type="hidden" name="csrf" value="` +
			template.HTMLEscapeString(view.CSRF) + `"><input type="hidden" name="account_id" value="` + accountID + `">`)
		b.WriteString(`<input type="email" name="email" placeholder="email" required><select name="role">`)
		b.WriteString(`<option value="viewer">viewer</option><option value="member" selected>member</option>`)
		b.WriteString(`<option value="admin">admin</option><option value="owner">owner</option></select>`)
		b.WriteString(`<button>Добавить</button></form></section>`)
	}
	b.WriteString(`<section><h2>Аккаунт</h2><p class="muted">Политика регистрации: ` +
		template.HTMLEscapeString(view.Registration) + `.</p>`)
	b.WriteString(`<form method="post" action="/portal/accounts" class="row"><input type="hidden" name="csrf" value="` +
		template.HTMLEscapeString(view.CSRF) + `"><input name="name" placeholder="Название аккаунта" required><button>Создать аккаунт</button></form></section>`)
	s.renderPage(w, http.StatusOK, "Аккаунт", user, template.HTML(b.String()))
}

// portalAction performs a CSRF-checked mutation and redirects back.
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
	_ = session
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
	if len(scopes) == 0 {
		scopes = []string{"sites:read"}
	}
	kind := r.PostFormValue("kind")
	plaintext, _, err := s.deps.Identity.IssueToken(r.Context(), user.ID, accountID, kind, scopes, 0)
	if err != nil {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">`+template.HTMLEscapeString(err.Error())+`</p><p><a href="/portal">Назад</a></p>`))
		return
	}
	s.deps.Logger.Info("portal_token_created", "user_id", user.ID, "account_id", accountID, "role", string(role), "kind", kind)
	s.renderPage(w, http.StatusOK, "Токен создан", user, template.HTML(
		`<p>Скопируйте токен сейчас — он больше не будет показан.</p><p><code>`+template.HTMLEscapeString(plaintext)+
			`</code></p><p><a href="/portal?account=`+url.QueryEscape(accountID)+`">Вернуться в портал</a></p>`))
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
	if err := s.deps.Identity.RevokeToken(r.Context(), user.ID, r.PostFormValue("token_id")); err != nil {
		s.renderPage(w, http.StatusNotFound, "Ошибка", user, template.HTML(`<p class="error">Токен не найден.</p>`))
		return
	}
	http.Redirect(w, r, "/portal?account="+url.QueryEscape(accountID)+"&message=Токен+отозван", http.StatusFound)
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
	if err := s.deps.OAuth.RevokeGrant(r.Context(), user.ID, r.PostFormValue("grant_id")); err != nil {
		s.renderPage(w, http.StatusNotFound, "Ошибка", user, template.HTML(`<p class="error">Разрешение не найдено.</p>`))
		return
	}
	s.deps.Logger.Info("oauth_grant_revoked", "user_id", user.ID, "account_id", accountID)
	http.Redirect(w, r, "/portal?account="+url.QueryEscape(accountID)+"&message=Разрешение+отозвано", http.StatusFound)
}

func (s *Server) handlePortalAddMember(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := r.PostFormValue("account_id")
	actorRole, ok := s.portalRequireRole(w, r, user, accountID, security.RoleAdmin)
	if !ok {
		return
	}
	if _, err := s.deps.Identity.AddMemberWithRole(r.Context(), accountID, actorRole, r.PostFormValue("email"), r.PostFormValue("role")); err != nil {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">Не удалось добавить участника: `+template.HTMLEscapeString(err.Error())+`</p>`))
		return
	}
	http.Redirect(w, r, "/portal?account="+url.QueryEscape(accountID)+"&message=Участник+добавлен", http.StatusFound)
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
	http.Redirect(w, r, "/portal?account="+url.QueryEscape(accountID)+"&message=Роль+обновлена", http.StatusFound)
}

func (s *Server) handlePortalCreateAccount(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	if _, err := s.deps.Identity.CreateAccount(r.Context(), user.ID, r.PostFormValue("name")); err != nil {
		s.renderPage(w, http.StatusBadRequest, "Ошибка", user,
			template.HTML(`<p class="error">Не удалось создать аккаунт: `+template.HTMLEscapeString(err.Error())+`</p>`))
		return
	}
	http.Redirect(w, r, "/portal?message=Аккаунт+создан", http.StatusFound)
}

// decodeJSON is the strict JSON body helper for endpoints that reuse the
// management error envelope (domains, analytics). Unknown fields are rejected.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) *APIError {
	_, apiErr := s.readJSONBody(w, r, dst)
	return apiErr
}

// decodeDCRBody decodes an RFC 7591 dynamic client registration body. Unlike
// readJSONBody (which enforces DisallowUnknownFields for the management API),
// DCR is extensible: per RFC 7591 §2 unknown optional metadata fields must be
// ignored rather than rejected. The size limit and single-object requirement
// are preserved; semantic validation of the known fields happens in
// identity.RegisterClient.
func (s *Server) decodeDCRBody(w http.ResponseWriter, r *http.Request, dst any) *APIError {
	if r.Body == nil {
		return errValidation("body", "request body is required")
	}
	contentType := r.Header.Get("Content-Type")
	if contentType != "" && !strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		return errValidation("Content-Type", "must be application/json")
	}
	limited := http.MaxBytesReader(w, r.Body, s.deps.Config.HTTPMaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errTooLarge()
		}
		return errValidation("body", "could not be read")
	}
	if len(body) == 0 {
		return errValidation("body", "request body is required")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(dst); err != nil {
		return errValidation("body", "is not a valid JSON object for this endpoint")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errValidation("body", "must contain exactly one JSON object")
	}
	return nil
}
