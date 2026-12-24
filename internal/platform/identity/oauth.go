package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"mcp-hosting/internal/security"
)

// OAuth error codes (RFC 6749 §5.2, RFC 7009).
const (
	OAuthInvalidRequest  = "invalid_request"
	OAuthInvalidClient   = "invalid_client"
	OAuthInvalidGrant    = "invalid_grant"
	OAuthUnauthorized    = "unauthorized_client"
	OAuthUnsupportedType = "unsupported_grant_type"
	OAuthInvalidScope    = "invalid_scope"
	OAuthPKCERequired    = "invalid_request"
)

// OAuthError is a protocol-level error safe to return to a client.
type OAuthError struct {
	Code        string
	Description string
	Status      int
}

func (e *OAuthError) Error() string { return e.Code + ": " + e.Description }

func oauthError(code, description string) *OAuthError {
	return &OAuthError{Code: code, Description: description, Status: 400}
}

// OAuthConfig configures the embedded OAuth authorization server.
type OAuthConfig struct {
	Issuer       string
	Resource     string
	AccessTTL    time.Duration
	RefreshTTL   time.Duration
	AuthorizeTTL time.Duration
	CodeTTL      time.Duration
	Now          func() time.Time
}

// OAuth implements the OAuth 2.1 subset required by MCP clients on top of the
// platform session model. Cryptographic primitives come from the Go standard
// library and x/crypto only (ADR-0024).
type OAuth struct {
	db  *sql.DB
	cfg OAuthConfig
}

// NewOAuth creates the authorization server.
func NewOAuth(db *sql.DB, cfg OAuthConfig) (*OAuth, error) {
	if cfg.AccessTTL <= 0 {
		cfg.AccessTTL = time.Hour
	}
	if cfg.RefreshTTL <= 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	if cfg.CodeTTL <= 0 {
		cfg.CodeTTL = 10 * time.Minute
	}
	if cfg.AuthorizeTTL <= 0 {
		cfg.AuthorizeTTL = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &OAuth{db: db, cfg: cfg}, nil
}

// Config exposes the OAuth configuration.
func (o *OAuth) Config() OAuthConfig { return o.cfg }

// Client is a dynamically registered public client.
type Client struct {
	ID            string    `json:"client_id"`
	Name          string    `json:"client_name"`
	RedirectURIs  []string  `json:"redirect_uris"`
	GrantTypes    []string  `json:"grant_types"`
	ResponseTypes []string  `json:"response_types"`
	Scopes        []string  `json:"scopes"`
	TokenAuth     string    `json:"token_endpoint_auth_method"`
	CreatedAt     time.Time `json:"created_at"`
}

// RegisterClientParams carries the RFC 7591 client metadata accepted from a
// dynamic client registration request.
type RegisterClientParams struct {
	Name          string
	RedirectURIs  []string
	GrantTypes    []string
	ResponseTypes []string
	Scopes        []string
	TokenAuth     string
}

// allowedGrantTypes and allowedResponseTypes are the only values the public
// MCP flow can ever issue; anything else is rejected at registration time so
// the stored client can never request a grant or response type the token and
// authorization endpoints do not implement.
var allowedGrantTypes = map[string]struct{}{"authorization_code": {}, "refresh_token": {}}
var allowedResponseTypes = map[string]struct{}{"code": {}}

// RegisterClient implements RFC 7591 dynamic client registration for public
// PKCE clients (ADR-0024). token_endpoint_auth_method must be "none" (empty
// defaults to "none"); a client secret is never issued.
func (o *OAuth) RegisterClient(ctx context.Context, params RegisterClientParams) (Client, error) {
	name := strings.TrimSpace(params.Name)
	if name == "" || len(name) > 200 {
		return Client{}, oauthError(OAuthInvalidRequest, "client_name is required")
	}
	if len(params.RedirectURIs) == 0 || len(params.RedirectURIs) > 10 {
		return Client{}, oauthError(OAuthInvalidRequest, "at least one redirect_uri is required")
	}
	for _, uri := range params.RedirectURIs {
		if err := ValidateRedirectURI(uri); err != nil {
			return Client{}, oauthError(OAuthInvalidRequest, err.Error())
		}
	}
	tokenAuth := strings.TrimSpace(params.TokenAuth)
	if tokenAuth == "" {
		tokenAuth = "none"
	}
	if tokenAuth != "none" {
		return Client{}, oauthError(OAuthInvalidRequest, "only public clients are supported (token_endpoint_auth_method must be none)")
	}
	grantTypes := params.GrantTypes
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	for _, gt := range grantTypes {
		if _, ok := allowedGrantTypes[gt]; !ok {
			return Client{}, oauthError(OAuthInvalidRequest, "unsupported grant_type: "+gt)
		}
	}
	responseTypes := params.ResponseTypes
	if len(responseTypes) == 0 {
		responseTypes = []string{"code"}
	}
	for _, rt := range responseTypes {
		if _, ok := allowedResponseTypes[rt]; !ok {
			return Client{}, oauthError(OAuthInvalidRequest, "unsupported response_type: "+rt)
		}
	}
	scopes := params.Scopes
	if len(scopes) == 0 {
		scopes = []string{"sites:read", "sites:write"}
	}
	for _, scope := range scopes {
		parsed, err := security.ParseScope(scope)
		if err != nil || !grantableOAuthScope(parsed) {
			return Client{}, oauthError(OAuthInvalidRequest, "unsupported scope: "+scope)
		}
	}
	clientID, err := newID("mcpc_")
	if err != nil {
		return Client{}, err
	}
	client := Client{
		ID: clientID, Name: name, RedirectURIs: params.RedirectURIs,
		GrantTypes:    grantTypes,
		ResponseTypes: responseTypes,
		Scopes:        scopes,
		TokenAuth:     tokenAuth,
		CreatedAt:     o.cfg.Now().UTC(),
	}
	if _, err := o.db.ExecContext(ctx,
		`INSERT INTO oauth_clients (client_id, client_name, redirect_uris, grant_types, response_types, scopes,
		   token_endpoint_auth_method, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		client.ID, client.Name, encodeJSON(client.RedirectURIs), encodeJSON(client.GrantTypes),
		encodeJSON(client.ResponseTypes), encodeJSON(client.Scopes), client.TokenAuth, formatTime(client.CreatedAt)); err != nil {
		return Client{}, fmt.Errorf("identity: register oauth client: %w", err)
	}
	return client, nil
}

func encodeJSON(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// ValidateRedirectURI enforces exact https or loopback http redirect URIs.
func ValidateRedirectURI(uri string) error {
	if uri == "" || len(uri) > 2000 {
		return errors.New("redirect_uri is invalid")
	}
	if strings.ContainsAny(uri, "# \t\r\n") {
		return errors.New("redirect_uri must not contain a fragment or whitespace")
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Host == "" {
		return errors.New("redirect_uri is not an absolute URL")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if parsed.Scheme == "http" && (parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "localhost" || parsed.Hostname() == "::1") {
		return nil
	}
	return errors.New("redirect_uri must use https (http is allowed only for loopback)")
}

// ClientByID loads a registered client.
func (o *OAuth) ClientByID(ctx context.Context, id string) (Client, error) {
	return loadClient(ctx, o.db, id)
}

// Clients lists registered clients.
func (o *OAuth) Clients(ctx context.Context, limit int) ([]Client, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := o.db.QueryContext(ctx,
		`SELECT client_id, client_name, redirect_uris, grant_types, response_types, scopes, token_endpoint_auth_method, created_at
		 FROM oauth_clients ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Client
	for rows.Next() {
		client, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, client)
	}
	return out, rows.Err()
}

func loadClient(ctx context.Context, db *sql.DB, id string) (Client, error) {
	row := db.QueryRowContext(ctx,
		`SELECT client_id, client_name, redirect_uris, grant_types, response_types, scopes, token_endpoint_auth_method, created_at
		 FROM oauth_clients WHERE client_id = ?`, id)
	client, err := scanClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Client{}, ErrNotFound
	}
	return client, err
}

type rowScanner interface{ Scan(dest ...any) error }

func scanClient(row rowScanner) (Client, error) {
	var client Client
	var redirects, grants, responses, scopes, createdAt string
	if err := row.Scan(&client.ID, &client.Name, &redirects, &grants, &responses, &scopes, &client.TokenAuth, &createdAt); err != nil {
		return Client{}, err
	}
	_ = json.Unmarshal([]byte(redirects), &client.RedirectURIs)
	_ = json.Unmarshal([]byte(grants), &client.GrantTypes)
	_ = json.Unmarshal([]byte(responses), &client.ResponseTypes)
	_ = json.Unmarshal([]byte(scopes), &client.Scopes)
	client.CreatedAt, _ = parseTime(createdAt)
	return client, nil
}

// AuthorizeRequest is a validated /oauth/authorize request.
type AuthorizeRequest struct {
	ClientID        string
	RedirectURI     string
	Scopes          []string
	State           string
	Audience        string
	Challenge       string
	ChallengeMethod string
}

// ParseAuthorize validates the authorization request parameters.
func (o *OAuth) ParseAuthorize(ctx context.Context, query url.Values) (AuthorizeRequest, Client, error) {
	clientID := strings.TrimSpace(query.Get("client_id"))
	if clientID == "" {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthInvalidRequest, "client_id is required")
	}
	client, err := o.ClientByID(ctx, clientID)
	if err != nil {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthInvalidClient, "unknown client")
	}
	redirectURI := query.Get("redirect_uri")
	if !containsString(client.RedirectURIs, redirectURI) {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthInvalidRequest, "redirect_uri does not match a registered value")
	}
	if responseType := query.Get("response_type"); responseType != "code" {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthUnsupportedType, "response_type must be code")
	}
	method := query.Get("code_challenge_method")
	if method != "S256" {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthPKCERequired, "code_challenge_method must be S256")
	}
	challenge := strings.TrimSpace(query.Get("code_challenge"))
	if len(challenge) < 43 || len(challenge) > 128 {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthPKCERequired, "code_challenge is required")
	}
	scopes := parseScopeParam(query.Get("scope"))
	if len(scopes) == 0 {
		scopes = []string{"sites:read"}
	}
	for _, scope := range scopes {
		parsed, err := security.ParseScope(scope)
		if err != nil || !containsString(client.Scopes, scope) {
			return AuthorizeRequest{}, Client{}, oauthError(OAuthInvalidScope, "requested scope is not allowed for this client")
		}
		_ = parsed
	}
	audience := strings.TrimSpace(query.Get("resource"))
	if audience == "" {
		audience = strings.TrimSpace(query.Get("audience"))
	}
	if audience == "" {
		audience = o.cfg.Resource
	}
	if o.cfg.Resource != "" && audience != o.cfg.Resource {
		return AuthorizeRequest{}, Client{}, oauthError(OAuthInvalidRequest, "resource does not match this MCP server")
	}
	return AuthorizeRequest{
		ClientID: client.ID, RedirectURI: redirectURI, Scopes: scopes,
		State: query.Get("state"), Audience: audience,
		Challenge: challenge, ChallengeMethod: method,
	}, client, nil
}

// IssueCode creates a one-time authorization code bound to the user, account
// and role, and returns the plaintext code.
func (o *OAuth) IssueCode(ctx context.Context, request AuthorizeRequest, userID, accountID string, role security.Role) (string, error) {
	plaintext, hash, _, err := security.GenerateToken()
	if err != nil {
		return "", err
	}
	plaintext = "mch_c_" + strings.TrimPrefix(plaintext, security.TokenPrefix)
	hash = security.HashToken(plaintext)
	now := o.cfg.Now().UTC()
	if _, err := o.db.ExecContext(ctx,
		`INSERT INTO oauth_sessions (signature, kind, request_id, client_id, user_id, account_id, scopes, audience,
		    expires_at, active, payload)
		 VALUES (?, 'authorize_code', ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		string(hash), plaintext[len(plaintext)-16:], request.ClientID, userID, accountID,
		encodeJSON(request.Scopes), request.Audience, formatTime(now.Add(o.cfg.CodeTTL)),
		encodeJSON(map[string]string{
			"redirect_uri": request.RedirectURI, "challenge": request.Challenge,
			"method": request.ChallengeMethod, "role": string(role), "state": request.State,
		})); err != nil {
		return "", fmt.Errorf("identity: store authorization code: %w", err)
	}
	return plaintext, nil
}

// TokenResponse is the RFC 6749 token endpoint response.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type codePayload struct {
	RedirectURI string `json:"redirect_uri"`
	Challenge   string `json:"challenge"`
	Method      string `json:"method"`
	Role        string `json:"role"`
	State       string `json:"state"`
}

// consume atomically marks a stored session as used. It returns false when the
// session was already consumed, expired or has the wrong kind, so two concurrent
// requests can never both succeed (single-use codes and refresh tokens).
func (o *OAuth) consume(ctx context.Context, signature, kind string) (bool, error) {
	result, err := o.db.ExecContext(ctx,
		`UPDATE oauth_sessions SET active = 0 WHERE signature = ? AND kind = ? AND active = 1 AND expires_at > ?`,
		signature, kind, formatTime(o.cfg.Now().UTC()))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// currentRole reads the live membership role. OAuth grants never outlive a
// membership change or removal.
func (o *OAuth) currentRole(ctx context.Context, userID, accountID string) (security.Role, error) {
	role, err := activeAccountRole(ctx, o.db, userID, accountID)
	if errors.Is(err, ErrNotFound) {
		return security.RoleNone, oauthError(OAuthInvalidGrant, "membership is no longer active")
	}
	return role, err
}

func roleAllowsScopes(role security.Role, scopes []string) bool {
	for _, scope := range scopes {
		parsed, err := security.ParseScope(scope)
		if err != nil || !role.Allows(parsed) {
			return false
		}
	}
	return true
}

// grantableOAuthScope is the scope allowlist for MCP clients. Installation
// administration and token-management scopes are deliberately absent.
func grantableOAuthScope(scope security.Scope) bool {
	switch scope {
	case security.ScopeSitesRead, security.ScopeSitesWrite,
		security.ScopeCommerceOrdersRead, security.ScopeCommerceOrdersWrite,
		security.ScopeCommercePIIRead,
		security.ScopeIntegrationsRead, security.ScopeIntegrationsWrite, security.ScopeIntegrationSecretsWrite:
		return true
	default:
		return false
	}
}

// narrowScopes drops scopes the current role no longer grants. A demoted user
// keeps a usable read token but immediately loses write access, and refresh
// cannot restore the removed scopes.
func narrowScopes(role security.Role, scopes []string) []string {
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		parsed, err := security.ParseScope(scope)
		if err == nil && role.Allows(parsed) {
			out = append(out, scope)
		}
	}
	if len(out) == 0 {
		out = []string{"sites:read"}
	}
	return out
}

// ExchangeCode implements the authorization_code grant with PKCE verification
// and single-use codes.
func (o *OAuth) ExchangeCode(ctx context.Context, clientID, code, redirectURI, verifier string) (TokenResponse, error) {
	if verifier == "" {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "code_verifier is required")
	}
	hash := security.HashToken(code)
	var kind, storedClient, userID, accountID, scopesJSON, audience, expiresAt, payload string
	var active int
	err := o.db.QueryRowContext(ctx,
		`SELECT kind, client_id, COALESCE(user_id,''), COALESCE(account_id,''), scopes, audience, expires_at, active, payload
		 FROM oauth_sessions WHERE signature = ?`, string(hash)).
		Scan(&kind, &storedClient, &userID, &accountID, &scopesJSON, &audience, &expiresAt, &active, &payload)
	if errors.Is(err, sql.ErrNoRows) || kind != "authorize_code" {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "authorization code is invalid")
	}
	if err != nil {
		return TokenResponse{}, err
	}
	_ = active
	_ = expiresAt
	_ = payload
	consumed, err := o.consume(ctx, string(hash), "authorize_code")
	if err != nil {
		return TokenResponse{}, err
	}
	if !consumed {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "authorization code is invalid, expired or already used")
	}
	var stored codePayload
	_ = json.Unmarshal([]byte(payload), &stored)
	if storedClient != clientID {
		return TokenResponse{}, oauthError(OAuthInvalidClient, "authorization code was issued to another client")
	}
	if stored.RedirectURI != redirectURI {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "redirect_uri does not match the authorization request")
	}
	expected := pkceChallenge(verifier)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(stored.Challenge)) != 1 {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "code_verifier does not match code_challenge")
	}
	// The consent snapshot is not trusted: the live membership decides.
	role, err := o.currentRole(ctx, userID, accountID)
	if err != nil {
		return TokenResponse{}, err
	}
	grantedScopes := narrowScopes(role, decodeScopes(scopesJSON))
	grantID, err := o.EnsureGrant(ctx, userID, accountID, clientID, grantedScopes)
	if err != nil {
		return TokenResponse{}, err
	}
	return o.issueTokens(ctx, grantID, clientID, userID, accountID, string(role), grantedScopes, audience, true)
}

// Refresh rotates a refresh token and issues a new access token.
func (o *OAuth) Refresh(ctx context.Context, clientID, refreshToken string) (TokenResponse, error) {
	hash := security.HashToken(refreshToken)
	var kind, storedClient, userID, accountID, scopesJSON, audience, expiresAt, grantID, payload string
	var active int
	err := o.db.QueryRowContext(ctx,
		`SELECT kind, client_id, COALESCE(user_id,''), COALESCE(account_id,''), scopes, audience, expires_at, active,
		        COALESCE(grant_id,''), payload
		 FROM oauth_sessions WHERE signature = ?`, string(hash)).
		Scan(&kind, &storedClient, &userID, &accountID, &scopesJSON, &audience, &expiresAt, &active, &grantID, &payload)
	if errors.Is(err, sql.ErrNoRows) || kind != "refresh_token" {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "refresh token is invalid")
	}
	if err != nil {
		return TokenResponse{}, err
	}
	expiry, _ := parseTime(expiresAt)
	if active == 0 || !expiry.After(o.cfg.Now().UTC()) {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "refresh token is expired or revoked")
	}
	if storedClient != clientID {
		return TokenResponse{}, oauthError(OAuthInvalidClient, "refresh token was issued to another client")
	}
	var data map[string]string
	_ = json.Unmarshal([]byte(payload), &data)
	// Check access before consuming the refresh token so a temporary account
	// block does not prevent the same grant from refreshing after unblocking.
	role, err := o.currentRole(ctx, userID, accountID)
	if err != nil {
		return TokenResponse{}, err
	}
	// Rotation is atomic: only one request may consume the token.
	consumed, err := o.consume(ctx, string(hash), "refresh_token")
	if err != nil {
		return TokenResponse{}, err
	}
	if !consumed {
		return TokenResponse{}, oauthError(OAuthInvalidGrant, "refresh token is expired, revoked or already used")
	}
	grantedScopes := narrowScopes(role, decodeScopes(scopesJSON))
	return o.issueTokens(ctx, grantID, clientID, userID, accountID, string(role), grantedScopes, audience, true)
}

func (o *OAuth) issueTokens(ctx context.Context, grantID, clientID, userID, accountID, role string, scopes []string, audience string, withRefresh bool) (TokenResponse, error) {
	now := o.cfg.Now().UTC()
	access, accessHash, _, err := security.GenerateToken()
	if err != nil {
		return TokenResponse{}, err
	}
	access = "mch_o_" + strings.TrimPrefix(access, security.TokenPrefix)
	accessHash = security.HashToken(access)
	payload := encodeJSON(map[string]string{"role": role, "grant_id": grantID, "user_id": userID, "account_id": accountID})
	if _, err := o.db.ExecContext(ctx,
		`INSERT INTO oauth_sessions (signature, kind, request_id, client_id, user_id, account_id, grant_id, scopes, audience,
		    expires_at, active, payload)
		 VALUES (?, 'access_token', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		string(accessHash), grantID, clientID, userID, accountID, grantID,
		encodeJSON(scopes), audience, formatTime(now.Add(o.cfg.AccessTTL)), payload); err != nil {
		return TokenResponse{}, fmt.Errorf("identity: store access token: %w", err)
	}
	response := TokenResponse{
		AccessToken: access, TokenType: "Bearer",
		ExpiresIn: int64(o.cfg.AccessTTL.Seconds()), Scope: strings.Join(scopes, " "),
	}
	if !withRefresh {
		return response, nil
	}
	refresh, refreshHash, _, err := security.GenerateToken()
	if err != nil {
		return TokenResponse{}, err
	}
	refresh = "mch_r_" + strings.TrimPrefix(refresh, security.TokenPrefix)
	refreshHash = security.HashToken(refresh)
	if _, err := o.db.ExecContext(ctx,
		`INSERT INTO oauth_sessions (signature, kind, request_id, client_id, user_id, account_id, grant_id, scopes, audience,
		    expires_at, active, payload)
		 VALUES (?, 'refresh_token', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		string(refreshHash), grantID, clientID, userID, accountID, grantID,
		encodeJSON(scopes), audience, formatTime(now.Add(o.cfg.RefreshTTL)), payload); err != nil {
		return TokenResponse{}, fmt.Errorf("identity: store refresh token: %w", err)
	}
	response.RefreshToken = refresh
	return response, nil
}

// RevokeToken implements RFC 7009. Unknown tokens still return success.
func (o *OAuth) RevokeToken(ctx context.Context, clientID, token string) error {
	hash := security.HashToken(token)
	var storedClient string
	err := o.db.QueryRowContext(ctx,
		`SELECT client_id FROM oauth_sessions WHERE signature = ?`, string(hash)).Scan(&storedClient)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if storedClient != clientID {
		return nil
	}
	_, err = o.db.ExecContext(ctx, `UPDATE oauth_sessions SET active = 0 WHERE signature = ?`, string(hash))
	return err
}

// Introspect resolves an OAuth access token into a principal for /mcp.
func (o *OAuth) Introspect(ctx context.Context, token string) (security.Principal, error) {
	hash := security.HashToken(token)
	var kind, clientID, userID, accountID, grantID, scopesJSON, audience, expiresAt, payload string
	var active int
	err := o.db.QueryRowContext(ctx,
		`SELECT kind, client_id, COALESCE(user_id,''), COALESCE(account_id,''), COALESCE(grant_id,''),
		        scopes, audience, expires_at, active, payload
		 FROM oauth_sessions WHERE signature = ?`, string(hash)).
		Scan(&kind, &clientID, &userID, &accountID, &grantID, &scopesJSON, &audience, &expiresAt, &active, &payload)
	if errors.Is(err, sql.ErrNoRows) || kind != "access_token" || active == 0 {
		return security.Principal{}, security.ErrUnauthenticated
	}
	if err != nil {
		return security.Principal{}, err
	}
	expiry, _ := parseTime(expiresAt)
	if !expiry.After(o.cfg.Now().UTC()) {
		return security.Principal{}, security.ErrUnauthenticated
	}
	if o.cfg.Resource != "" && audience != o.cfg.Resource {
		return security.Principal{}, security.ErrUnauthenticated
	}
	var data map[string]string
	_ = json.Unmarshal([]byte(payload), &data)
	if accountID == "" || userID == "" {
		return security.Principal{}, security.ErrUnauthenticated
	}
	// Always resolve the current role: a demoted or removed member loses access
	// immediately, regardless of what was recorded at consent time.
	role, roleErr := o.currentRole(ctx, userID, accountID)
	if roleErr != nil {
		return security.Principal{}, security.ErrUnauthenticated
	}
	// The consent must still exist and be active.
	var revoked sql.NullString
	if err := o.db.QueryRowContext(ctx,
		`SELECT COALESCE(revoked_at,'') FROM oauth_grants WHERE id = ?`, grantID).Scan(&revoked); err != nil {
		return security.Principal{}, security.ErrUnauthenticated
	}
	if revoked.String != "" {
		return security.Principal{}, security.ErrUnauthenticated
	}
	grantedScopes := narrowScopes(role, decodeScopes(scopesJSON))
	scopes, err := security.ParseScopeList(grantedScopes)
	if err != nil {
		return security.Principal{}, security.ErrUnauthenticated
	}
	return security.Principal{
		ID: "usr:" + userID, UserID: userID, Role: role, Kind: "user", Audience: "mcp",
		GrantID: grantID, AccountID: accountID, Scopes: scopes,
	}, nil
}

func (o *OAuth) revokeFamily(ctx context.Context, userID, accountID, clientID string) {
	_, _ = o.db.ExecContext(ctx,
		`UPDATE oauth_sessions SET active = 0 WHERE user_id = ? AND account_id = ? AND client_id = ?`,
		userID, accountID, clientID)
}

// --- grants ---------------------------------------------------------------

// Grant is a user consent for an MCP client in one account.
type Grant struct {
	ID         string     `json:"id"`
	UserID     string     `json:"user_id"`
	AccountID  string     `json:"account_id"`
	ClientID   string     `json:"client_id"`
	ClientName string     `json:"client_name,omitempty"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// EnsureGrant records or refreshes the user's consent.
func (o *OAuth) EnsureGrant(ctx context.Context, userID, accountID, clientID string, scopes []string) (string, error) {
	now := formatTime(o.cfg.Now().UTC())
	var id string
	err := o.db.QueryRowContext(ctx,
		`SELECT id FROM oauth_grants WHERE user_id = ? AND account_id = ? AND client_id = ? AND revoked_at IS NULL`,
		userID, accountID, clientID).Scan(&id)
	if err == nil {
		_, err := o.db.ExecContext(ctx, `UPDATE oauth_grants SET scopes = ?, last_used_at = ? WHERE id = ?`,
			encodeJSON(scopes), now, id)
		return id, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id, err = newID("grt_")
	if err != nil {
		return "", err
	}
	if _, err := o.db.ExecContext(ctx,
		`INSERT INTO oauth_grants (id, user_id, account_id, client_id, scopes, created_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`, id, userID, accountID, clientID, encodeJSON(scopes), now, now); err != nil {
		return "", err
	}
	return id, nil
}

// Grants lists active grants of a user.
func (o *OAuth) Grants(ctx context.Context, userID string) ([]Grant, error) {
	rows, err := o.db.QueryContext(ctx,
		`SELECT g.id, g.user_id, g.account_id, g.client_id, COALESCE(c.client_name,''), g.scopes, g.created_at,
		        COALESCE(g.last_used_at,''), COALESCE(g.revoked_at,'')
		 FROM oauth_grants g LEFT JOIN oauth_clients c ON c.client_id = g.client_id
		 WHERE g.user_id = ? AND g.revoked_at IS NULL ORDER BY g.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Grant
	for rows.Next() {
		var grant Grant
		var scopes, createdAt, lastUsed, revokedAt string
		if err := rows.Scan(&grant.ID, &grant.UserID, &grant.AccountID, &grant.ClientID, &grant.ClientName,
			&scopes, &createdAt, &lastUsed, &revokedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(scopes), &grant.Scopes)
		grant.CreatedAt, _ = parseTime(createdAt)
		if lastUsed != "" {
			parsed, _ := parseTime(lastUsed)
			grant.LastUsedAt = &parsed
		}
		if revokedAt != "" {
			parsed, _ := parseTime(revokedAt)
			grant.RevokedAt = &parsed
		}
		out = append(out, grant)
	}
	return out, rows.Err()
}

// RevokeGrant revokes a grant and all tokens issued under it.
func (o *OAuth) RevokeGrant(ctx context.Context, userID, accountID, grantID string) error {
	now := formatTime(o.cfg.Now().UTC())
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE oauth_grants SET revoked_at = ? WHERE id = ? AND user_id = ? AND account_id = ? AND revoked_at IS NULL`,
		now, grantID, userID, accountID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_sessions SET active = 0 WHERE grant_id = ?`, grantID); err != nil {
		return err
	}
	return tx.Commit()
}

// --- helpers --------------------------------------------------------------

// pkceChallenge computes BASE64URL(SHA256(verifier)) without padding.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func parseScopeParam(raw string) []string {
	fields := strings.Fields(raw)
	out := make([]string, 0, len(fields))
	seen := map[string]struct{}{}
	for _, field := range fields {
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		out = append(out, field)
	}
	sort.Strings(out)
	return out
}

func decodeScopes(raw string) []string {
	var scopes []string
	_ = json.Unmarshal([]byte(raw), &scopes)
	return scopes
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

var _ = rand.Reader
