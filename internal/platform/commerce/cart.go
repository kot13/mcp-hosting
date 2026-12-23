package commerce

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

func cartExpiry(now time.Time, ttlDays int, previous time.Time) time.Time {
	next := now.Add(time.Duration(ttlDays) * 24 * time.Hour)
	if previous.After(next) {
		return previous
	}
	return next
}

func (s *Service) dropExpiredCartTx(ctx context.Context, tx *sql.Tx, cart cartRow, now time.Time) (bool, error) {
	if cart.ExpiresAt.After(now) {
		return true, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM _commerce_carts WHERE id = ?`, cart.ID); err != nil {
		return false, err
	}
	return false, nil
}

func (s *Service) createCartTx(ctx context.Context, tx *sql.Tx, siteID string, def Definition, tokenHash []byte, now time.Time) (cartRow, error) {
	id, err := randomID("cart")
	if err != nil {
		return cartRow{}, err
	}
	expires := cartExpiry(now, def.Cart.TTLDays, time.Time{})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _commerce_carts (id, session_token_hash, currency, catalog_fingerprint, created_at, updated_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, tokenHash, def.Currency, def.Fingerprint(), formatTime(now), formatTime(now), formatTime(expires)); err != nil {
		return cartRow{}, err
	}
	return cartRow{ID: id, Currency: def.Currency, CatalogFingerprint: def.Fingerprint(), CreatedAt: now, UpdatedAt: now, ExpiresAt: expires}, nil
}

func (s *Service) touchCartTx(ctx context.Context, tx *sql.Tx, cart cartRow, def Definition, now time.Time) (cartRow, error) {
	cart.UpdatedAt = now
	cart.ExpiresAt = cartExpiry(now, def.Cart.TTLDays, cart.ExpiresAt)
	if _, err := tx.ExecContext(ctx,
		`UPDATE _commerce_carts SET updated_at = ?, expires_at = ? WHERE id = ?`,
		formatTime(cart.UpdatedAt), formatTime(cart.ExpiresAt), cart.ID); err != nil {
		return cartRow{}, err
	}
	return cart, nil
}

func (s *Service) cartForWrite(ctx context.Context, tx *sql.Tx, def Definition, token string, now time.Time) (cartRow, bool, error) {
	cart, found, err := s.loadCart(ctx, tx, sessionHash(token))
	if err != nil || !found {
		return cart, false, err
	}
	found, err = s.dropExpiredCartTx(ctx, tx, cart, now)
	if err != nil || !found {
		return cartRow{}, false, err
	}
	return cart, true, nil
}

// AddItem creates the cart lazily and increments (or creates) the product line.
func (s *Service) AddItem(ctx context.Context, siteID, activeDeploymentID, sessionToken, productID string, quantityRaw json.RawMessage) (CartView, error) {
	if sessionToken == "" {
		return CartView{}, ErrCartNotFound
	}
	def, err := s.Definition(ctx, siteID, activeDeploymentID)
	if err != nil {
		return CartView{}, err
	}
	quantity, err := ParseQuantity(quantityRaw, def.Cart.QuantityScale)
	if err != nil || quantity > def.MaxQuantityUnits() {
		return CartView{}, ErrInvalidQuantity
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return CartView{}, mapSiteError(err)
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return CartView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UTC()
	cart, found, err := s.cartForWrite(ctx, tx, def, sessionToken, now)
	if err != nil {
		return CartView{}, err
	}
	product, visible, err := s.inspectProduct(ctx, tx, siteID, def, productID)
	if err != nil {
		return CartView{}, err
	}
	if !visible {
		return CartView{}, ErrProductNotFound
	}
	if !product.Available || !product.PriceValid || product.Title == "" {
		return CartView{}, ErrProductUnavailable
	}
	if err := s.manager.CheckQuota(siteID, 4096+int64(len(productID))); err != nil {
		return CartView{}, ErrQuotaExceeded
	}
	if found && (cart.Currency != def.Currency || cart.CatalogFingerprint != def.Fingerprint()) {
		return CartView{}, ErrCartIncompatible
	}
	if !found {
		cart, err = s.createCartTx(ctx, tx, siteID, def, sessionHash(sessionToken), now)
		if err != nil {
			return CartView{}, err
		}
	}
	rows, err := s.loadCartItems(ctx, tx, cart.ID)
	if err != nil {
		return CartView{}, err
	}
	var existing *cartItemRow
	for index := range rows {
		if rows[index].ProductID == productID {
			existing = &rows[index]
			break
		}
	}
	if existing == nil {
		if len(rows) >= MaxCartItems {
			return CartView{}, ErrInvalidQuantity
		}
		id, idErr := randomID("ci")
		if idErr != nil {
			return CartView{}, idErr
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _commerce_cart_items (id, cart_id, product_id, quantity_units, quantity_scale) VALUES (?, ?, ?, ?, ?)`,
			id, cart.ID, productID, quantity, def.Cart.QuantityScale); err != nil {
			return CartView{}, err
		}
	} else {
		if existing.QuantityUnits > def.MaxQuantityUnits()-quantity {
			return CartView{}, ErrInvalidQuantity
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE _commerce_cart_items SET quantity_units = ? WHERE id = ?`,
			existing.QuantityUnits+quantity, existing.ID); err != nil {
			return CartView{}, err
		}
	}
	cart, err = s.touchCartTx(ctx, tx, cart, def, now)
	if err != nil {
		return CartView{}, err
	}
	rows, err = s.loadCartItems(ctx, tx, cart.ID)
	if err != nil {
		return CartView{}, err
	}
	view, err := s.buildCart(ctx, tx, siteID, def, cart, rows, true)
	if err != nil {
		return CartView{}, err
	}
	if err := tx.Commit(); err != nil {
		return CartView{}, err
	}
	return view, nil
}

// UpdateItem sets an absolute quantity for a cart-owned line.
func (s *Service) UpdateItem(ctx context.Context, siteID, activeDeploymentID, sessionToken, itemID string, quantityRaw json.RawMessage) (CartView, error) {
	if sessionToken == "" {
		return CartView{}, ErrCartNotFound
	}
	def, err := s.Definition(ctx, siteID, activeDeploymentID)
	if err != nil {
		return CartView{}, err
	}
	quantity, err := ParseQuantity(quantityRaw, def.Cart.QuantityScale)
	if err != nil || quantity > def.MaxQuantityUnits() {
		return CartView{}, ErrInvalidQuantity
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return CartView{}, mapSiteError(err)
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return CartView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UTC()
	cart, found, err := s.cartForWrite(ctx, tx, def, sessionToken, now)
	if err != nil {
		return CartView{}, err
	}
	if !found {
		return CartView{}, ErrCartNotFound
	}
	if cart.Currency != def.Currency || cart.CatalogFingerprint != def.Fingerprint() {
		return CartView{}, ErrCartIncompatible
	}
	if err := s.manager.CheckQuota(siteID, 4096); err != nil {
		return CartView{}, ErrQuotaExceeded
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE _commerce_cart_items SET quantity_units = ? WHERE id = ? AND cart_id = ?`,
		quantity, itemID, cart.ID)
	if err != nil {
		return CartView{}, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return CartView{}, ErrItemNotFound
	}
	if cart, err = s.touchCartTx(ctx, tx, cart, def, now); err != nil {
		return CartView{}, err
	}
	rows, err := s.loadCartItems(ctx, tx, cart.ID)
	if err != nil {
		return CartView{}, err
	}
	view, err := s.buildCart(ctx, tx, siteID, def, cart, rows, true)
	if err != nil {
		return CartView{}, err
	}
	if err := tx.Commit(); err != nil {
		return CartView{}, err
	}
	return view, nil
}

// RemoveItem deletes one line. Missing line and missing cart are successful
// idempotent no-ops.
func (s *Service) RemoveItem(ctx context.Context, siteID, activeDeploymentID, sessionToken, itemID string) (CartView, error) {
	if sessionToken == "" {
		def, err := s.Definition(ctx, siteID, activeDeploymentID)
		if err != nil {
			return CartView{}, err
		}
		return s.emptyCart(def), nil
	}
	def, err := s.Definition(ctx, siteID, activeDeploymentID)
	if err != nil {
		return CartView{}, err
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return CartView{}, mapSiteError(err)
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return CartView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UTC()
	cart, found, err := s.cartForWrite(ctx, tx, def, sessionToken, now)
	if err != nil {
		return CartView{}, err
	}
	if !found {
		return s.emptyCart(def), nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM _commerce_cart_items WHERE id = ? AND cart_id = ?`, itemID, cart.ID); err != nil {
		return CartView{}, err
	}
	if cart, err = s.touchCartTx(ctx, tx, cart, def, now); err != nil {
		return CartView{}, err
	}
	rows, err := s.loadCartItems(ctx, tx, cart.ID)
	if err != nil {
		return CartView{}, err
	}
	view, err := s.buildCart(ctx, tx, siteID, def, cart, rows, false)
	if err != nil {
		return CartView{}, err
	}
	if err := tx.Commit(); err != nil {
		return CartView{}, err
	}
	return view, nil
}

// ClearCart removes all lines but keeps the anonymous session, its successful
// idempotency ledger entries and an already-created cart row.
func (s *Service) ClearCart(ctx context.Context, siteID, activeDeploymentID, sessionToken string) (CartView, error) {
	if sessionToken == "" {
		def, err := s.Definition(ctx, siteID, activeDeploymentID)
		if err != nil {
			return CartView{}, err
		}
		return s.emptyCart(def), nil
	}
	def, err := s.Definition(ctx, siteID, activeDeploymentID)
	if err != nil {
		return CartView{}, err
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return CartView{}, mapSiteError(err)
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return CartView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().UTC()
	cart, found, err := s.cartForWrite(ctx, tx, def, sessionToken, now)
	if err != nil {
		return CartView{}, err
	}
	if !found {
		return s.emptyCart(def), nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM _commerce_cart_items WHERE cart_id = ?`, cart.ID); err != nil {
		return CartView{}, err
	}
	if cart.Currency != def.Currency || cart.CatalogFingerprint != def.Fingerprint() {
		// Clearing is the supported recovery from a changed catalog or currency.
		// An empty cart must become usable again under the active declaration.
		cart.Currency = def.Currency
		cart.CatalogFingerprint = def.Fingerprint()
		if _, err := tx.ExecContext(ctx,
			`UPDATE _commerce_carts SET currency = ?, catalog_fingerprint = ? WHERE id = ?`,
			cart.Currency, cart.CatalogFingerprint, cart.ID); err != nil {
			return CartView{}, err
		}
	}
	if cart, err = s.touchCartTx(ctx, tx, cart, def, now); err != nil {
		return CartView{}, err
	}
	view := CartView{ID: cart.ID, Currency: cart.Currency, Items: []CartLine{}, ItemsCount: FormatQuantity(0, def.Cart.QuantityScale), Quote: nil,
		CreatedAt: formatTime(cart.CreatedAt), UpdatedAt: formatTime(cart.UpdatedAt), ExpiresAt: formatTime(cart.ExpiresAt)}
	if err := tx.Commit(); err != nil {
		return CartView{}, err
	}
	return view, nil
}
