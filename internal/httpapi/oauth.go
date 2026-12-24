package httpapi

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"

	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/security"
)

// oauthScopesSupported is the discovery list for MCP OAuth clients. It mirrors
// the identity service allowlist; management-only scopes are not advertised.
func oauthScopesSupported() []string {
	return []string{
		"sites:read", "sites:write",
		"commerce:orders:read", "commerce:orders:write", "commerce:pii:read",
		"integrations:read", "integrations:write", string(security.ScopeIntegrationSecretsWrite),
	}
}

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
		"scopes_supported":         oauthScopesSupported(),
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
		"scopes_supported":                               oauthScopesSupported(),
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
	active := accounts[:0]
	for _, account := range accounts {
		if account.Status == "active" {
			active = append(active, account)
		}
	}
	accounts = active
	if len(accounts) == 0 {
		s.renderConsentError(w, "У вашего пользователя нет активных аккаунтов.")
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
	s.writePortalPage(w, http.StatusOK, portalPage{
		Title: "Авторизация MCP-клиента", User: data.User, CSRF: data.CSRF,
		Content: template.HTML(builder.String()),
	})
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
