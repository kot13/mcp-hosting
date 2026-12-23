package commerce

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/sitedb"
)

// CheckoutInput is the untrusted checkout intent. The cart content is never
// accepted from the client.
type CheckoutInput struct {
	Customer       json.RawMessage `json:"customer"`
	QuoteToken     string          `json:"quote_token"`
	IdempotencyKey string          `json:"-"`
}

func canonicalCustomer(raw json.RawMessage) (string, error) {
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return "", errors.New("customer must be an object of string values")
	}
	for name, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			delete(values, name)
			continue
		}
		values[name] = value
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func customerJSON(values map[string]string) (string, error) {
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// Checkout confirms the current price state, validates the customer, and
// atomically creates the order, immutable item snapshots, idempotency record,
// and empty cart. Replays are resolved before touching the current cart.
func (s *Service) Checkout(ctx context.Context, siteID, activeDeploymentID, sessionToken string, in CheckoutInput) (Order, bool, error) {
	if !ValidateIdempotencyKey(in.IdempotencyKey) {
		return Order{}, false, fmt.Errorf("%w: Idempotency-Key is required and must contain 1-128 safe characters", ErrValidation)
	}
	if sessionToken == "" {
		return Order{}, false, ErrCartEmpty
	}
	// Use the publication lock before checking the release pointer and hold it
	// through commit. The request's release can become stale while it is parsed.
	unlock, err := s.manager.LockSchemaChange(ctx, siteID)
	if err != nil {
		return Order{}, false, mapSiteError(err)
	}
	defer unlock()
	current, err := s.activeDeployment(ctx, siteID)
	if err != nil {
		return Order{}, false, err
	}
	if current == "" || current != activeDeploymentID {
		return Order{}, false, ErrNotActive
	}
	def, err := s.Definition(ctx, siteID, activeDeploymentID)
	if err != nil {
		return Order{}, false, err
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return Order{}, false, mapSiteError(err)
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return Order{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UTC()
	tokenHash := sessionHash(sessionToken)
	keyHash := hashKey(in.IdempotencyKey)
	quoteToken := strings.TrimSpace(in.QuoteToken)

	// A committed checkout must remain replayable even though its cart has been
	// cleared, a product may now be gone, or its PII may have been erased.
	var existingOrderID, requestFingerprint string
	err = tx.QueryRowContext(ctx,
		`SELECT order_id, request_fingerprint FROM _commerce_checkout_requests
		 WHERE session_token_hash = ? AND key_hash = ?`, tokenHash, keyHash).
		Scan(&existingOrderID, &requestFingerprint)
	if err == nil {
		order, loadErr := s.loadOrder(ctx, tx, existingOrderID)
		if loadErr != nil {
			return Order{}, false, loadErr
		}
		if requestFingerprint != hashString(quoteToken) {
			return Order{}, false, ErrIdempotencyConflict
		}
		if order.CustomerRedactedAt == "" {
			stored, _ := customerJSON(order.CustomerData)
			submitted, parseErr := canonicalCustomer(in.Customer)
			if parseErr != nil || stored != submitted {
				return Order{}, false, ErrIdempotencyConflict
			}
		}
		order.CustomerData = nil
		return order, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Order{}, false, err
	}

	cart, found, err := s.cartForWrite(ctx, tx, def, sessionToken, now)
	if err != nil {
		return Order{}, false, err
	}
	if !found {
		return Order{}, false, ErrCartEmpty
	}
	if cart.Currency != def.Currency || cart.CatalogFingerprint != def.Fingerprint() {
		return Order{}, false, ErrCartIncompatible
	}
	rows, err := s.loadCartItems(ctx, tx, cart.ID)
	if err != nil {
		return Order{}, false, err
	}
	if len(rows) == 0 {
		return Order{}, false, ErrCartEmpty
	}
	view, err := s.buildCart(ctx, tx, siteID, def, cart, rows, false)
	if err != nil {
		return Order{}, false, err
	}
	if view.Quote == nil {
		// Availability may have changed after the buyer saw the quote. Return
		// the current cart (with placeholder lines for hidden products and no
		// quote when it cannot be purchased) so the client can show what to fix.
		return Order{}, false, &ConfirmationRequired{Cart: view}
	}
	if quoteToken == "" || view.Quote.Token != quoteToken {
		return Order{}, false, &ConfirmationRequired{Cart: view}
	}
	customer, err := ValidateCustomer(def, in.Customer)
	if err != nil {
		return Order{}, false, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	storedCustomer, err := customerJSON(customer)
	if err != nil {
		return Order{}, false, err
	}
	// Fail closed on the site database quota. A replay was handled above and
	// is allowed even when the site is already over its current limit.
	reserve := int64(16<<10) + int64(len(storedCustomer)) + int64(len(rows))*1024
	if err := s.manager.CheckQuota(siteID, reserve); err != nil {
		return Order{}, false, ErrQuotaExceeded
	}

	orderID, err := randomID("ord")
	if err != nil {
		return Order{}, false, err
	}
	number := "ORD-" + strings.ToUpper(strings.TrimPrefix(orderID, "ord_"))
	nowText := formatTime(now)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _commerce_orders
		 (id, number, status, customer_data, customer_redacted_at, total_minor, currency, created_at, updated_at, version)
		 VALUES (?, ?, 'new', ?, NULL, ?, ?, ?, ?, 1)`,
		orderID, number, storedCustomer, view.Quote.TotalMinor, view.Currency, nowText, nowText); err != nil {
		return Order{}, false, err
	}

	byID := make(map[string]CartLine, len(view.Items))
	for _, line := range view.Items {
		byID[line.CartItemID] = line
	}
	for _, row := range rows {
		line, ok := byID[row.ID]
		if !ok || !line.Purchasable || line.UnitPriceMinor == nil || line.LineTotalMinor == nil {
			return Order{}, false, ErrProductUnavailable
		}
		itemID, err := randomID("oi")
		if err != nil {
			return Order{}, false, err
		}
		snapshot := map[string]any{}
		if line.Title != "" {
			snapshot["title"] = line.Title
		}
		if line.ExternalID != nil {
			snapshot["external_id"] = line.ExternalID
		}
		if line.ImageURL != "" {
			snapshot["image_url"] = line.ImageURL
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return Order{}, false, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _commerce_order_items
			 (id, order_id, product_id, product_snapshot, price_minor, quantity_units, quantity_scale, total_minor)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			itemID, orderID, row.ProductID, string(encoded), *line.UnitPriceMinor,
			row.QuantityUnits, row.QuantityScale, *line.LineTotalMinor); err != nil {
			return Order{}, false, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _commerce_checkout_requests
		 (session_token_hash, key_hash, request_fingerprint, order_id, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		tokenHash, keyHash, hashString(quoteToken), orderID, nowText); err != nil {
		return Order{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM _commerce_cart_items WHERE cart_id = ?`, cart.ID); err != nil {
		return Order{}, false, err
	}
	if _, err := s.touchCartTx(ctx, tx, cart, def, now); err != nil {
		return Order{}, false, err
	}
	order, err := s.loadOrder(ctx, tx, orderID)
	if err != nil {
		return Order{}, false, err
	}
	if _, err := integrations.EnqueueTx(ctx, tx, siteID, activeDeploymentID,
		integrations.EventOrderCreated, orderEventData(order), orderID, now,
		func(extra int64) error { return s.manager.CheckQuota(siteID, extra) }); err != nil {
		if errors.Is(err, sitedb.ErrQuotaExceeded) {
			return Order{}, false, ErrQuotaExceeded
		}
		return Order{}, false, err
	}
	if err := hQuotaAfterWrite(ctx, tx, s.manager.QuotaBytes()); err != nil {
		return Order{}, false, ErrQuotaExceeded
	}
	if err := s.manager.CheckQuota(siteID, 0); err != nil {
		return Order{}, false, ErrQuotaExceeded
	}
	if err := tx.Commit(); err != nil {
		return Order{}, false, err
	}
	order.CustomerData = nil
	return order, false, nil
}

// orderEventData is the allowlisted, immutable order snapshot exposed to the
// configured integration targets. It deliberately mirrors the order contract
// and contains no session, idempotency or transport metadata.
func orderEventData(order Order) map[string]any {
	return map[string]any{
		"order_id": order.ID, "order_number": order.Number, "created_at": order.CreatedAt,
		"status": order.Status, "currency": order.Currency, "total_minor": order.TotalMinor,
		"items": order.Items, "customer_data": order.CustomerData,
	}
}

func hQuotaAfterWrite(ctx context.Context, tx *sql.Tx, quota int64) error {
	var pages, pageSize int64
	if err := tx.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return err
	}
	if quota > 0 && pages*pageSize > quota {
		return ErrQuotaExceeded
	}
	return nil
}
