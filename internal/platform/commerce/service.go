package commerce

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/sitedb"
)

var (
	ErrNotActive           = errors.New("commerce: commerce is not active")
	ErrProductNotFound     = errors.New("commerce: product not found")
	ErrProductUnavailable  = errors.New("commerce: product is unavailable")
	ErrInvalidQuantity     = errors.New("commerce: invalid quantity")
	ErrCartEmpty           = errors.New("commerce: cart is empty")
	ErrCartNotFound        = errors.New("commerce: cart not found")
	ErrCartIncompatible    = errors.New("commerce: cart is incompatible with the active catalog")
	ErrItemNotFound        = errors.New("commerce: cart item not found")
	ErrConfirmationFailed  = errors.New("commerce: confirmation is required")
	ErrIdempotencyConflict = errors.New("commerce: idempotency key was used with a different request")
	ErrValidation          = errors.New("commerce: validation failed")
	ErrOrderNotFound       = errors.New("commerce: order not found")
	ErrInvalidStatus       = errors.New("commerce: invalid order status")
	ErrInvalidTransition   = errors.New("commerce: invalid order status transition")
	ErrStaleVersion        = errors.New("commerce: order was changed concurrently")
	ErrQuotaExceeded       = errors.New("commerce: site database quota exceeded")
)

// ConfirmationRequired carries the freshly-priced cart that the buyer must
// show and confirm before a new checkout attempt is accepted.
type ConfirmationRequired struct {
	Cart CartView
}

func (e *ConfirmationRequired) Error() string { return ErrConfirmationFailed.Error() }
func (e *ConfirmationRequired) Unwrap() error { return ErrConfirmationFailed }

// Config wires Commerce into the existing platform services.
type Config struct {
	Manager *sitedb.Manager
	DataAPI *dataapi.Service
	// ActiveDeployment reads the site's release pointer under the publication
	// lock when checkout is about to write.
	ActiveDeployment func(ctx context.Context, siteID string) (string, error)
	// Audit records a bounded management event without PII or request bodies.
	Audit func(ctx context.Context, action, siteID, principalID, requestID, note string)
	// Definition resolves the active release's declaration. The composition
	// root wires it to the content service; keeping it as a callback avoids a
	// package cycle between declaration validation and runtime use.
	Definition func(ctx context.Context, siteID, activeDeploymentID string) (Definition, string, error)
	Now        func() time.Time
}

// Service owns the public cart/checkout use cases and the management reads.
type Service struct {
	manager          *sitedb.Manager
	activeDeployment func(ctx context.Context, siteID string) (string, error)
	definition       func(ctx context.Context, siteID, activeDeploymentID string) (Definition, string, error)
	data             *dataapi.Service
	audit            func(ctx context.Context, action, siteID, principalID, requestID, note string)
	now              func() time.Time
}

// New constructs the service.
func New(cfg Config) (*Service, error) {
	if cfg.Manager == nil || cfg.DataAPI == nil || cfg.Definition == nil || cfg.ActiveDeployment == nil {
		return nil, errors.New("commerce: manager, release resolvers and dataapi are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{
		manager: cfg.Manager, activeDeployment: cfg.ActiveDeployment,
		definition: cfg.Definition, data: cfg.DataAPI, audit: cfg.Audit, now: cfg.Now,
	}, nil
}

// RecordAudit records a management action without any order payload.
func (s *Service) RecordAudit(ctx context.Context, action, siteID, principalID, requestID, note string) {
	if s.audit != nil {
		s.audit(ctx, action, siteID, principalID, requestID, note)
	}
}

const timestampLayout = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timestampLayout) }

func parseTime(raw string) time.Time {
	parsed, _ := time.Parse(timestampLayout, raw)
	return parsed
}

type cartRow struct {
	ID                 string
	Currency           string
	CatalogFingerprint string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	ExpiresAt          time.Time
}

type cartItemRow struct {
	ID            string
	CartID        string
	ProductID     string
	QuantityUnits int64
	QuantityScale int
}

// CartLine is one publicly visible cart line. A line whose product became
// private keeps only its cart-owned identity and quantity.
type CartLine struct {
	CartItemID     string `json:"cart_item_id"`
	ProductID      string `json:"product_id,omitempty"`
	Title          string `json:"title,omitempty"`
	ExternalID     any    `json:"external_id,omitempty"`
	ImageURL       string `json:"image_url,omitempty"`
	Quantity       string `json:"quantity"`
	UnitPriceMinor *int64 `json:"unit_price_minor,omitempty"`
	LineTotalMinor *int64 `json:"line_total_minor,omitempty"`
	Purchasable    bool   `json:"purchasable"`
	State          string `json:"state"`
}

// Quote is the server-computed, state-bound confirmation of a purchasable cart.
type Quote struct {
	Currency   string `json:"currency"`
	TotalMinor int64  `json:"total_minor"`
	Token      string `json:"token"`
}

// CartView is the JSON shape returned by the public cart API.
type CartView struct {
	ID         string     `json:"id,omitempty"`
	Currency   string     `json:"currency"`
	Items      []CartLine `json:"items"`
	ItemsCount string     `json:"items_count"`
	Quote      *Quote     `json:"quote"`
	CreatedAt  string     `json:"created_at,omitempty"`
	UpdatedAt  string     `json:"updated_at,omitempty"`
	ExpiresAt  string     `json:"expires_at,omitempty"`
}

// CatalogProduct is the safe, server-derived product projection.
type CatalogProduct struct {
	ID         string
	Title      string
	PriceMinor int64
	Available  bool
	ImageURL   string
	ExternalID any
	PriceValid bool
}

// Definition resolves the active Commerce declaration for a public read.
func (s *Service) Definition(ctx context.Context, siteID, activeDeploymentID string) (Definition, error) {
	definition, _, err := s.definition(ctx, siteID, activeDeploymentID)
	return definition, err
}

// NewSessionToken creates an anonymous visitor token. Only its digest is ever
// stored; the plaintext is sent in an HttpOnly cookie.
func NewSessionToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("commerce: generate session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func sessionHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// CSRFToken binds a CSRF header to the anon session without storing another
// secret. Cross-origin code cannot read the session HttpOnly cookie.
func CSRFToken(sessionToken string) string {
	sum := sha256.Sum256([]byte("commerce-csrf-v1|" + sessionToken))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func hashKey(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

func hashString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// ValidateIdempotencyKey applies the shared header syntax.
func ValidateIdempotencyKey(key string) bool {
	return idempotencyKeyPattern.MatchString(key)
}

// GetCart returns the current anonymous cart without requiring it to exist.
func (s *Service) GetCart(ctx context.Context, siteID, activeDeploymentID, sessionToken string) (CartView, error) {
	definition, err := s.Definition(ctx, siteID, activeDeploymentID)
	if err != nil {
		return CartView{}, err
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return CartView{}, mapSiteError(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return CartView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if sessionToken == "" {
		return s.emptyCart(definition), nil
	}
	now := s.now().UTC()
	cart, found, err := s.loadCart(ctx, tx, sessionHash(sessionToken))
	if err != nil {
		return CartView{}, err
	}
	if !found || !cart.ExpiresAt.After(now) {
		return s.emptyCart(definition), nil
	}
	rows, err := s.loadCartItems(ctx, tx, cart.ID)
	if err != nil {
		return CartView{}, err
	}
	return s.buildCart(ctx, tx, siteID, definition, cart, rows, false)
}

func (s *Service) emptyCart(def Definition) CartView {
	return CartView{Currency: def.Currency, Items: []CartLine{}, ItemsCount: FormatQuantity(0, def.Cart.QuantityScale), Quote: nil}
}

func (s *Service) loadCart(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tokenHash []byte) (cartRow, bool, error) {
	var cart cartRow
	var created, updated, expires string
	err := q.QueryRowContext(ctx,
		`SELECT id, currency, catalog_fingerprint, created_at, updated_at, expires_at
		 FROM _commerce_carts WHERE session_token_hash = ?`, tokenHash).
		Scan(&cart.ID, &cart.Currency, &cart.CatalogFingerprint, &created, &updated, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return cartRow{}, false, nil
	}
	if err != nil {
		return cartRow{}, false, err
	}
	cart.CreatedAt, cart.UpdatedAt, cart.ExpiresAt = parseTime(created), parseTime(updated), parseTime(expires)
	return cart, true, nil
}

func (s *Service) loadCartItems(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, cartID string) ([]cartItemRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, cart_id, product_id, quantity_units, quantity_scale
		 FROM _commerce_cart_items WHERE cart_id = ? ORDER BY id`, cartID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []cartItemRow
	for rows.Next() {
		var item cartItemRow
		if err := rows.Scan(&item.ID, &item.CartID, &item.ProductID, &item.QuantityUnits, &item.QuantityScale); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Service) inspectProduct(ctx context.Context, tx *sql.Tx, siteID string, def Definition, productID string) (CatalogProduct, bool, error) {
	record, err := s.data.GetInTx(ctx, tx, siteID, def.Catalog.Collection, productID)
	if errors.Is(err, dataapi.ErrNotFound) || errors.Is(err, sitedb.ErrNotFound) {
		return CatalogProduct{}, false, nil
	}
	if err != nil {
		return CatalogProduct{}, false, err
	}
	product := CatalogProduct{ID: productID}
	if value, ok := record[def.Catalog.Fields.Title]; ok {
		if title, ok := value.(string); ok {
			product.Title = title
		}
	}
	if value, ok := record[def.Catalog.Fields.Available]; ok {
		if available, ok := value.(bool); ok {
			product.Available = available
		}
	}
	if value, ok := record[def.Catalog.Fields.PriceMinor]; ok {
		switch price := value.(type) {
		case int64:
			product.PriceMinor, product.PriceValid = price, price >= 0 && price <= MaxSafeJSONInteger
		case int:
			product.PriceMinor, product.PriceValid = int64(price), price >= 0 && int64(price) <= MaxSafeJSONInteger
		case float64:
			if price >= 0 && price <= float64(MaxSafeJSONInteger) && price == float64(int64(price)) {
				product.PriceMinor, product.PriceValid = int64(price), true
			}
		}
	}
	if def.Catalog.Fields.Image != "" {
		if value, ok := record[def.Catalog.Fields.Image]; ok {
			if image, ok := value.(string); ok {
				product.ImageURL = image
			}
		}
	}
	if def.Catalog.Fields.ExternalID != "" {
		product.ExternalID = record[def.Catalog.Fields.ExternalID]
	}
	return product, true, nil
}

func (s *Service) buildCart(ctx context.Context, tx *sql.Tx, siteID string, def Definition, cart cartRow, rows []cartItemRow, rejectOverflow bool) (CartView, error) {
	view := CartView{
		ID: cart.ID, Currency: cart.Currency, Items: make([]CartLine, 0, len(rows)),
		Quote: nil, CreatedAt: formatTime(cart.CreatedAt), UpdatedAt: formatTime(cart.UpdatedAt),
		ExpiresAt: formatTime(cart.ExpiresAt),
	}
	allPurchasable := len(rows) > 0
	var total int64
	quoteParts := make([]map[string]any, 0, len(rows))
	compatible := cart.Currency == def.Currency && cart.CatalogFingerprint == def.Fingerprint()
	for _, row := range rows {
		line := CartLine{
			CartItemID: row.ID, Quantity: FormatQuantity(row.QuantityUnits, row.QuantityScale),
			State: "unavailable", Purchasable: false,
		}
		if !compatible {
			// The stored product id is not meaningful under another catalog
			// interpretation and the stored currency is not the active one. Do
			// not show current prices under the old currency or resolve a new
			// product with the old id; clearing is the only recovery.
			allPurchasable = false
			view.Items = append(view.Items, line)
			continue
		}
		product, visible, err := s.inspectProduct(ctx, tx, siteID, def, row.ProductID)
		if err != nil {
			return CartView{}, err
		}
		if visible {
			line.ProductID = product.ID
			line.Title = product.Title
			line.ExternalID = product.ExternalID
			line.ImageURL = product.ImageURL
			if product.PriceValid {
				price := product.PriceMinor
				line.UnitPriceMinor = &price
				if lineTotal, calcErr := LineTotal(price, row.QuantityUnits, row.QuantityScale); calcErr == nil {
					line.LineTotalMinor = &lineTotal
				} else if rejectOverflow {
					return CartView{}, ErrInvalidQuantity
				}
			}
			if product.Available && product.PriceValid && product.Title != "" && line.LineTotalMinor != nil {
				line.Purchasable = true
				line.State = "available"
			}
		}
		if line.Purchasable && line.LineTotalMinor != nil && line.UnitPriceMinor != nil {
			if total > MaxSafeJSONInteger-*line.LineTotalMinor {
				if rejectOverflow {
					return CartView{}, ErrInvalidQuantity
				}
				line.Purchasable = false
				line.State = "unavailable"
				allPurchasable = false
			} else {
				total += *line.LineTotalMinor
				price := *line.UnitPriceMinor
				lineTotal := *line.LineTotalMinor
				quoteParts = append(quoteParts, map[string]any{
					"cart_item_id": row.ID, "product_id": row.ProductID,
					"quantity_units": row.QuantityUnits, "quantity_scale": row.QuantityScale,
					"unit_price_minor": price, "line_total_minor": lineTotal,
				})
			}
		} else {
			allPurchasable = false
		}
		view.Items = append(view.Items, line)
	}
	view.ItemsCount = sumQuantities(rows, def.Cart.QuantityScale)
	if allPurchasable && compatible && len(rows) > 0 {
		payload := map[string]any{
			"cart_id": cart.ID, "currency": def.Currency,
			"catalog_fingerprint": def.Fingerprint(), "items": quoteParts, "total_minor": total,
		}
		encoded, _ := json.Marshal(payload)
		sum := sha256.Sum256(encoded)
		view.Quote = &Quote{Currency: def.Currency, TotalMinor: total, Token: "qte_" + hex.EncodeToString(sum[:])}
	}
	return view, nil
}

func sumQuantities(rows []cartItemRow, minimumScale int) string {
	scale := minimumScale
	for _, row := range rows {
		if row.QuantityScale > scale {
			scale = row.QuantityScale
		}
	}
	var total int64
	for _, row := range rows {
		units := row.QuantityUnits
		for index := row.QuantityScale; index < scale; index++ {
			if units > (1<<62)/10 {
				return "0"
			}
			units *= 10
		}
		total += units
	}
	return FormatQuantity(total, scale)
}

func mapSiteError(err error) error {
	if errors.Is(err, sitedb.ErrQuotaExceeded) {
		return ErrQuotaExceeded
	}
	if errors.Is(err, sitedb.ErrNotFound) {
		return ErrProductNotFound
	}
	return err
}

func randomID(prefix string) (string, error) {
	return ids.New(prefix)
}
