package httpapi

import (
	"bytes"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/security"
)

//go:embed commerce-sdk-v1.js
var commerceSDKFiles embed.FS

const (
	commerceSessionCookie     = "commerce_session"
	commerceHostSessionCookie = "__Host-commerce_session"
	commerceCSRFHeader        = "X-Commerce-CSRF"
	commerceMaxBody           = 64 << 10
)

type commerceCartResponse struct {
	commerce.CartView
	CSRFToken string `json:"csrf_token"`
}

type commerceLimiterSet struct {
	global, site, ip, session *rateLimiter
}

func newCommerceLimiterSetForDuration(global, site, ip, session int, window time.Duration, now func() time.Time) *commerceLimiterSet {
	return &commerceLimiterSet{
		global: newRateLimiter(global, window, now), site: newRateLimiter(site, window, now),
		ip: newRateLimiter(ip, window, now), session: newRateLimiter(session, window, now),
	}
}

func (s *Server) allowCommerce(class, siteID, ip, session string) bool {
	set := s.commerceLimits[class]
	if set == nil {
		return true
	}
	if !set.global.Allow("global") {
		return false
	}
	if !set.site.Allow(siteID) {
		return false
	}
	if !set.ip.Allow(ip) {
		return false
	}
	return set.session.Allow(siteID + ":" + session)
}

func (s *Server) commerceSite(w http.ResponseWriter, r *http.Request) (*deploy.Release, bool) {
	info := hostInfoFrom(r.Context())
	if info.Origin != OriginSite || s.deps.Commerce == nil {
		s.writeError(w, r, errNotFound("resource not found"))
		return nil, false
	}
	if strings.Contains(r.Referer(), deploy.PreviewPathPrefix) {
		// A preview document must not create a production session or order by
		// calling the public API on its own origin.
		s.writeError(w, r, errNotFound("resource not found"))
		return nil, false
	}
	release, err := s.deps.Deployments.ResolveActive(r.Context(), info.Slug)
	if err != nil {
		s.writeError(w, r, errNotFound("resource not found"))
		return nil, false
	}
	return release, true
}

func (s *Server) commerceCookieName() string {
	if strings.EqualFold(s.deps.Config.PublicScheme, "https") {
		return commerceHostSessionCookie
	}
	return commerceSessionCookie
}

func (s *Server) commerceSession(r *http.Request) string {
	cookie, err := r.Cookie(s.commerceCookieName())
	if err != nil {
		return ""
	}
	token, _, _ := strings.Cut(cookie.Value, ".")
	return token
}

func (s *Server) setCommerceSession(w http.ResponseWriter, r *http.Request, token string, ttlDays int, cartExpiresAt string) {
	if token == "" {
		return
	}
	if ttlDays <= 0 {
		ttlDays = commerce.DefaultTTLDays
	}
	now := s.now().UTC().Truncate(time.Second)
	expires := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	if cartExpiry, err := time.Parse(time.RFC3339Nano, cartExpiresAt); err == nil && cartExpiry.After(expires) {
		expires = cartExpiry
	}
	// Browsers do not send cookie attributes back. Keep the prior expiry as a
	// bounded lifetime hint in the cookie so even sessions without carts keep
	// the TTL they were issued. Only the random token identifies the session.
	if previous, err := r.Cookie(s.commerceCookieName()); err == nil {
		previousToken, expiry, _ := strings.Cut(previous.Value, ".")
		if previousToken == token {
			seconds, _ := strconv.ParseInt(expiry, 10, 64)
			limit := now.Add(time.Duration(commerce.MaxTTLDays) * 24 * time.Hour).Unix()
			if seconds > expires.Unix() && seconds <= limit {
				expires = time.Unix(seconds, 0).UTC()
			}
		}
	}
	maxAge := int((expires.Sub(now) + time.Second - 1) / time.Second)
	secure := strings.EqualFold(s.deps.Config.PublicScheme, "https")
	cookie := &http.Cookie{
		Name: s.commerceCookieName(), Value: token + "." + strconv.FormatInt(now.Unix()+int64(maxAge), 10), Path: "/", HttpOnly: true,
		Secure: secure, SameSite: http.SameSiteLaxMode,
		MaxAge: maxAge, Expires: now.Add(time.Duration(maxAge) * time.Second),
	}
	http.SetCookie(w, cookie)
}

func (s *Server) commerceOriginOK(w http.ResponseWriter, r *http.Request, release *deploy.Release) bool {
	expected := s.siteBaseURL(release, r)
	if origin := r.Header.Get("Origin"); origin != "" && origin != expected {
		s.writeError(w, r, newAPIError(http.StatusForbidden, CodeForbidden, "cross-origin commerce requests are not allowed"))
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		s.writeError(w, r, newAPIError(http.StatusForbidden, CodeForbidden, "cross-origin commerce requests are not allowed"))
		return false
	}
	return true
}

func (s *Server) commerceMutationSession(w http.ResponseWriter, r *http.Request, release *deploy.Release) (string, bool) {
	if !s.commerceOriginOK(w, r, release) {
		return "", false
	}
	session := s.commerceSession(r)
	if session == "" {
		s.writeError(w, r, newAPIError(http.StatusForbidden, CodeForbidden, "a commerce session cookie is required"))
		return "", false
	}
	provided := r.Header.Get(commerceCSRFHeader)
	expected := commerce.CSRFToken(session)
	if len(provided) != len(expected) || subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		s.writeError(w, r, newAPIError(http.StatusForbidden, CodeForbidden, "a valid commerce CSRF token is required"))
		return "", false
	}
	return session, true
}

func (s *Server) commerceDefinition(w http.ResponseWriter, r *http.Request, siteID, releaseID string) (commerce.Definition, bool) {
	definition, err := s.deps.Commerce.Definition(r.Context(), siteID, releaseID)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return commerce.Definition{}, false
	}
	return definition, true
}

func (s *Server) commerceGetCart(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	session := s.commerceSession(r)
	if !s.allowCommerce("read", release.SiteID, s.policy.ClientIP(r), session) {
		s.deps.Metrics.ObserveRateLimited()
		s.writeError(w, r, errRateLimited())
		return
	}
	if session == "" {
		generated, err := commerce.NewSessionToken()
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		session = generated
	}
	definition, ok := s.commerceDefinition(w, r, release.SiteID, release.DeploymentID)
	if !ok {
		return
	}
	cart, err := s.deps.Commerce.GetCart(r.Context(), release.SiteID, release.DeploymentID, session)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.setCommerceSession(w, r, session, definition.Cart.TTLDays, cart.ExpiresAt)
	s.writeJSON(w, r, http.StatusOK, commerceCartResponse{CartView: cart, CSRFToken: commerce.CSRFToken(session)})
}

type commerceAddRequest struct {
	ProductID string          `json:"product_id"`
	Quantity  json.RawMessage `json:"quantity"`
}

func (s *Server) commerceAddItem(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	session, ok := s.commerceMutationSession(w, r, release)
	if !ok {
		return
	}
	if !s.allowCommerce("cart", release.SiteID, s.policy.ClientIP(r), session) {
		s.deps.Metrics.ObserveRateLimited()
		s.writeError(w, r, errRateLimited())
		return
	}
	var input commerceAddRequest
	if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	definition, ok := s.commerceDefinition(w, r, release.SiteID, release.DeploymentID)
	if !ok {
		return
	}
	cart, err := s.deps.Commerce.AddItem(r.Context(), release.SiteID, release.DeploymentID, session, input.ProductID, input.Quantity)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.setCommerceSession(w, r, session, definition.Cart.TTLDays, cart.ExpiresAt)
	s.writeJSON(w, r, http.StatusOK, commerceCartResponse{CartView: cart, CSRFToken: commerce.CSRFToken(session)})
}

type commerceQuantityRequest struct {
	Quantity json.RawMessage `json:"quantity"`
}

func (s *Server) commerceUpdateItem(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	session, ok := s.commerceMutationSession(w, r, release)
	if !ok {
		return
	}
	if !s.allowCommerce("cart", release.SiteID, s.policy.ClientIP(r), session) {
		s.deps.Metrics.ObserveRateLimited()
		s.writeError(w, r, errRateLimited())
		return
	}
	var input commerceQuantityRequest
	if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	definition, ok := s.commerceDefinition(w, r, release.SiteID, release.DeploymentID)
	if !ok {
		return
	}
	cart, err := s.deps.Commerce.UpdateItem(r.Context(), release.SiteID, release.DeploymentID, session, r.PathValue("id"), input.Quantity)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.setCommerceSession(w, r, session, definition.Cart.TTLDays, cart.ExpiresAt)
	s.writeJSON(w, r, http.StatusOK, commerceCartResponse{CartView: cart, CSRFToken: commerce.CSRFToken(session)})
}

func (s *Server) commerceRemoveItem(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	session, ok := s.commerceMutationSession(w, r, release)
	if !ok {
		return
	}
	if !s.allowCommerce("cart", release.SiteID, s.policy.ClientIP(r), session) {
		s.deps.Metrics.ObserveRateLimited()
		s.writeError(w, r, errRateLimited())
		return
	}
	definition, ok := s.commerceDefinition(w, r, release.SiteID, release.DeploymentID)
	if !ok {
		return
	}
	cart, err := s.deps.Commerce.RemoveItem(r.Context(), release.SiteID, release.DeploymentID, session, r.PathValue("id"))
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.setCommerceSession(w, r, session, definition.Cart.TTLDays, cart.ExpiresAt)
	s.writeJSON(w, r, http.StatusOK, commerceCartResponse{CartView: cart, CSRFToken: commerce.CSRFToken(session)})
}

func (s *Server) commerceClearCart(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	session, ok := s.commerceMutationSession(w, r, release)
	if !ok {
		return
	}
	if !s.allowCommerce("cart", release.SiteID, s.policy.ClientIP(r), session) {
		s.deps.Metrics.ObserveRateLimited()
		s.writeError(w, r, errRateLimited())
		return
	}
	definition, ok := s.commerceDefinition(w, r, release.SiteID, release.DeploymentID)
	if !ok {
		return
	}
	cart, err := s.deps.Commerce.ClearCart(r.Context(), release.SiteID, release.DeploymentID, session)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.setCommerceSession(w, r, session, definition.Cart.TTLDays, cart.ExpiresAt)
	s.writeJSON(w, r, http.StatusOK, commerceCartResponse{CartView: cart, CSRFToken: commerce.CSRFToken(session)})
}

type commerceCheckoutRequest struct {
	Customer   json.RawMessage `json:"customer"`
	QuoteToken string          `json:"quote_token"`
}

func (s *Server) commerceCheckout(w http.ResponseWriter, r *http.Request, release *deploy.Release) {
	session, ok := s.commerceMutationSession(w, r, release)
	if !ok {
		return
	}
	if !s.allowCommerce("checkout", release.SiteID, s.policy.ClientIP(r), session) {
		s.deps.Metrics.ObserveRateLimited()
		s.writeError(w, r, errRateLimited())
		return
	}
	var input commerceCheckoutRequest
	if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	definition, ok := s.commerceDefinition(w, r, release.SiteID, release.DeploymentID)
	if !ok {
		return
	}
	order, replayed, err := s.deps.Commerce.Checkout(r.Context(), release.SiteID, release.DeploymentID, session, commerce.CheckoutInput{
		Customer: input.Customer, QuoteToken: input.QuoteToken, IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
		w.Header().Set("Idempotent-Replayed", "true")
	}
	response := map[string]any{"order": order, "replayed": replayed}
	cartView, cartErr := s.deps.Commerce.GetCart(r.Context(), release.SiteID, release.DeploymentID, session)
	if cartErr == nil {
		response["cart"] = cartView
	}
	s.setCommerceSession(w, r, session, definition.Cart.TTLDays, cartView.ExpiresAt)
	s.writeJSON(w, r, status, response)
}

func (s *Server) commerceHandler(handler func(http.ResponseWriter, *http.Request, *deploy.Release)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, ok := s.commerceSite(w, r)
		if !ok {
			return
		}
		// Every Commerce response can contain session-bound state or set a
		// cookie, including an empty cart and errors.
		w.Header().Set("Cache-Control", "no-store")
		handler(w, r, release)
	})
}

func (s *Server) readCommerceJSON(w http.ResponseWriter, r *http.Request, target any) *APIError {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return newAPIError(http.StatusUnsupportedMediaType, CodeValidation, "content type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, commerceMaxBody)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return newAPIError(http.StatusRequestEntityTooLarge, CodeTooLarge, "payload is too large")
		}
		return errValidation("body", "body could not be read")
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return errValidation("body", "JSON objects must not contain duplicate keys")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errValidation("body", "body is not a valid JSON object")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errValidation("body", "body must contain exactly one JSON object")
	}
	return nil
}

// rejectDuplicateJSONKeys closes a gap left by encoding/json: a duplicate key
// is otherwise silently resolved to its last value, which could make two
// different checkout intents look identical for idempotency.
func rejectDuplicateJSONKeys(body []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	var walk func() error
	walk = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]struct{}{}
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return err
				}
				key, ok := keyToken.(string)
				if !ok {
					return errors.New("invalid object key")
				}
				if _, duplicate := seen[key]; duplicate {
					return errors.New("duplicate object key")
				}
				seen[key] = struct{}{}
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		case '[':
			for decoder.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		default:
			return errors.New("unexpected delimiter")
		}
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("extra JSON content")
	}
	return nil
}

func (s *Server) writeCommerceError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeError(w, r, commerceAPIError(err))
}

func commerceAPIError(err error) *APIError {
	var confirmation *commerce.ConfirmationRequired
	if errors.As(err, &confirmation) {
		apiErr := newAPIError(http.StatusConflict, CodeConfirmationRequired,
			"cart prices or contents changed; show the refreshed cart and submit a new confirmation")
		apiErr.Details = map[string]any{"reason": "price_or_cart_changed", "cart": confirmation.Cart}
		return apiErr
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	switch {
	case errors.Is(err, commerce.ErrNotActive):
		return errNotFound("resource not found")
	case errors.Is(err, commerce.ErrProductNotFound), errors.Is(err, commerce.ErrItemNotFound),
		errors.Is(err, commerce.ErrOrderNotFound), errors.Is(err, commerce.ErrCartNotFound):
		return newAPIError(http.StatusNotFound, CodeNotFound, "resource not found")
	case errors.Is(err, commerce.ErrConfirmationFailed):
		return newAPIError(http.StatusConflict, CodeConfirmationRequired, "cart confirmation is required")
	case errors.Is(err, commerce.ErrCartEmpty):
		return newAPIError(http.StatusConflict, CodeCartEmpty, "cart is empty")
	case errors.Is(err, commerce.ErrCartIncompatible):
		return newAPIError(http.StatusConflict, CodeCartIncompatible, "cart was created for a different catalog configuration; clear it and add the products again")
	case errors.Is(err, commerce.ErrProductUnavailable):
		return newAPIError(http.StatusConflict, CodeProductUnavailable, "one or more cart items are not available")
	case errors.Is(err, commerce.ErrIdempotencyConflict):
		e := newAPIError(http.StatusConflict, CodeCommerceIdempotency, "idempotency key was already used with a different request")
		e.Details = map[string]any{"reason": "idempotency_key_reused"}
		return e
	case errors.Is(err, commerce.ErrInvalidTransition):
		return newAPIError(http.StatusConflict, CodeInvalidTransition, "the requested order status transition is not allowed")
	case errors.Is(err, commerce.ErrStaleVersion):
		return newAPIError(http.StatusConflict, CodeOrderStaleVersion, "the order was changed concurrently")
	case errors.Is(err, commerce.ErrInvalidStatus):
		return errValidation("status", "unknown order status")
	case errors.Is(err, commerce.ErrInvalidQuantity), errors.Is(err, commerce.ErrValidation):
		return errValidation("request", strings.TrimPrefix(err.Error(), commerce.ErrValidation.Error()+": "))
	case errors.Is(err, commerce.ErrQuotaExceeded):
		return errUnavailable("site_storage_quota_exceeded")
	default:
		return &APIError{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "internal error", cause: err}
	}
}

func (s *Server) commerceSDKHandler() http.Handler {
	body, _ := commerceSDKFiles.ReadFile("commerce-sdk-v1.js")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hostInfoFrom(r.Context()).Origin != OriginSite {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
	})
}

func (s *Server) handleGetCommerceConfig(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeSiteParam(w, r)
	if !ok {
		return
	}
	active := s.deps.Deployments.ActiveDeploymentID(r.Context(), siteID)
	definition, err := s.deps.Commerce.Definition(r.Context(), siteID, active)
	if errors.Is(err, commerce.ErrNotActive) {
		s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "enabled": false, "deployment_id": "", "config": nil})
		return
	}
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "enabled": true, "deployment_id": active, "config": definition})
}

func (s *Server) handleListOrders(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	filter := commerce.OrderFilter{Limit: 20}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 100 {
			s.writeError(w, r, errValidation("limit", "must be between 1 and 100"))
			return
		}
		filter.Limit = value
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			s.writeError(w, r, errValidation("offset", "must be a non-negative integer"))
			return
		}
		filter.Offset = value
	}
	filter.Status = strings.TrimSpace(r.URL.Query().Get("status"))
	for name, target := range map[string]*time.Time{"from": &filter.From, "to": &filter.To} {
		if raw := r.URL.Query().Get(name); raw != "" {
			value, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				s.writeError(w, r, errValidation(name, "must be an RFC 3339 timestamp"))
				return
			}
			*target = value
		}
	}
	page, err := s.deps.Commerce.ListOrders(r.Context(), siteID, filter)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"site_id": siteID, "items": page.Items,
		"pagination": map[string]any{"limit": page.Limit, "offset": page.Offset, "has_more": page.HasMore},
	})
}

func (s *Server) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	includePII := principalFrom(r.Context()).Can(security.ScopeCommercePIIRead)
	order, err := s.deps.Commerce.GetOrder(r.Context(), siteID, r.PathValue("order_id"), includePII)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	if includePII && order.CustomerData != nil {
		principal := principalFrom(r.Context())
		s.deps.Commerce.RecordAudit(r.Context(), "commerce.pii.read", siteID, principal.ID, requestIDFrom(r.Context()), order.ID)
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "order": order})
}

type commerceStatusRequest struct {
	Status          string `json:"status"`
	ExpectedVersion int64  `json:"expected_version"`
}

func (s *Server) handleUpdateOrderStatus(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	var input commerceStatusRequest
	if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if input.ExpectedVersion <= 0 {
		s.writeError(w, r, errValidation("expected_version", "a positive order version is required"))
		return
	}
	order, _, err := s.deps.Commerce.UpdateOrderStatus(r.Context(), siteID, r.PathValue("order_id"),
		commerce.NormalizeStatus(input.Status), input.ExpectedVersion)
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	// Status updates are not a PII read path: their response never contains
	// customer data, even when the credential also holds commerce:pii:read.
	order.CustomerData = nil
	order.CustomerDataRestricted = true
	principal := principalFrom(r.Context())
	s.deps.Commerce.RecordAudit(r.Context(), "commerce.order.status", siteID, principal.ID, requestIDFrom(r.Context()), order.ID+" "+order.Status)
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "order": order})
}

func (s *Server) handleRedactOrder(w http.ResponseWriter, r *http.Request) {
	siteID, ok := s.authorizeRecordSiteParam(w, r)
	if !ok {
		return
	}
	var input struct {
		Confirm bool `json:"confirm"`
	}
	if apiErr := s.readCommerceJSON(w, r, &input); apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	if !input.Confirm {
		s.writeError(w, r, newAPIError(http.StatusConflict, CodeConfirmationRequired,
			"explicitly confirm permanent erasure of customer data"))
		return
	}
	order, _, err := s.deps.Commerce.RedactCustomerData(r.Context(), siteID, r.PathValue("order_id"))
	if err != nil {
		s.writeCommerceError(w, r, err)
		return
	}
	principal := principalFrom(r.Context())
	s.deps.Commerce.RecordAudit(r.Context(), "commerce.pii.erase", siteID, principal.ID, requestIDFrom(r.Context()), order.ID)
	s.writeJSON(w, r, http.StatusOK, map[string]any{"site_id": siteID, "order": order})
}
