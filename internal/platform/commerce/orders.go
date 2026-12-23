package commerce

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"mcp-hosting/internal/platform/integrations"
)

const (
	StatusNew        = "new"
	StatusProcessing = "processing"
	StatusCompleted  = "completed"
	StatusCancelled  = "cancelled"
)

// OrderItem is an immutable purchased line. Price and quantity columns are the
// money authority; product_snapshot is only display/provenance metadata.
type OrderItem struct {
	ID              string         `json:"id"`
	ProductID       string         `json:"product_id"`
	ProductSnapshot map[string]any `json:"product_snapshot"`
	PriceMinor      int64          `json:"price_minor"`
	Quantity        string         `json:"quantity"`
	QuantityUnits   int64          `json:"-"`
	QuantityScale   int            `json:"-"`
	TotalMinor      int64          `json:"total_minor"`
}

// Order is the public checkout response or the management detail.
type Order struct {
	ID                     string            `json:"id"`
	Number                 string            `json:"number"`
	Status                 string            `json:"status"`
	TotalMinor             int64             `json:"total_minor"`
	Currency               string            `json:"currency"`
	CreatedAt              string            `json:"created_at"`
	UpdatedAt              string            `json:"updated_at"`
	Version                int64             `json:"version"`
	Items                  []OrderItem       `json:"items"`
	CustomerData           map[string]string `json:"customer_data,omitempty"`
	CustomerDataRestricted bool              `json:"customer_data_restricted,omitempty"`
	CustomerRedactedAt     string            `json:"customer_redacted_at,omitempty"`
}

// OrderSummary deliberately never includes customer data.
type OrderSummary struct {
	ID         string `json:"id"`
	Number     string `json:"number"`
	Status     string `json:"status"`
	TotalMinor int64  `json:"total_minor"`
	Currency   string `json:"currency"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	ItemCount  int    `json:"item_count"`
}

// OrderFilter narrows a management list.
type OrderFilter struct {
	Status string
	From   time.Time
	To     time.Time
	Limit  int
	Offset int
}

// OrderPage is the management list result.
type OrderPage struct {
	Items   []OrderSummary `json:"items"`
	Limit   int            `json:"limit"`
	Offset  int            `json:"offset"`
	HasMore bool           `json:"has_more"`
}

func ValidStatus(status string) bool {
	switch status {
	case StatusNew, StatusProcessing, StatusCompleted, StatusCancelled:
		return true
	default:
		return false
	}
}

func ValidTransition(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case StatusNew:
		return to == StatusProcessing || to == StatusCancelled
	case StatusProcessing:
		return to == StatusCompleted || to == StatusCancelled
	default:
		return false
	}
}

func (s *Service) loadOrder(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, orderID string) (Order, error) {
	var order Order
	var customer sql.NullString
	var redacted sql.NullString
	var created, updated string
	err := q.QueryRowContext(ctx,
		`SELECT id, number, status, customer_data, customer_redacted_at, total_minor, currency, created_at, updated_at, version
		 FROM _commerce_orders WHERE id = ?`, orderID).
		Scan(&order.ID, &order.Number, &order.Status, &customer, &redacted,
			&order.TotalMinor, &order.Currency, &created, &updated, &order.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, ErrOrderNotFound
	}
	if err != nil {
		return Order{}, err
	}
	order.CreatedAt, order.UpdatedAt = created, updated
	if customer.Valid {
		if err := json.Unmarshal([]byte(customer.String), &order.CustomerData); err != nil {
			return Order{}, fmt.Errorf("commerce: stored customer data is invalid: %w", err)
		}
	}
	if redacted.Valid {
		order.CustomerRedactedAt = redacted.String
	}
	rows, err := q.QueryContext(ctx,
		`SELECT id, product_id, product_snapshot, price_minor, quantity_units, quantity_scale, total_minor
		 FROM _commerce_order_items WHERE order_id = ? ORDER BY id`, orderID)
	if err != nil {
		return Order{}, err
	}
	defer func() { _ = rows.Close() }()
	order.Items = []OrderItem{}
	for rows.Next() {
		var item OrderItem
		var snapshot string
		if err := rows.Scan(&item.ID, &item.ProductID, &snapshot, &item.PriceMinor,
			&item.QuantityUnits, &item.QuantityScale, &item.TotalMinor); err != nil {
			return Order{}, err
		}
		if err := json.Unmarshal([]byte(snapshot), &item.ProductSnapshot); err != nil {
			return Order{}, fmt.Errorf("commerce: stored product snapshot is invalid: %w", err)
		}
		item.Quantity = FormatQuantity(item.QuantityUnits, item.QuantityScale)
		order.Items = append(order.Items, item)
	}
	return order, rows.Err()
}

// GetOrder returns one order. PII is omitted unless includePII is true.
func (s *Service) GetOrder(ctx context.Context, siteID, orderID string, includePII bool) (Order, error) {
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return Order{}, mapSiteError(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Order{}, err
	}
	defer func() { _ = tx.Rollback() }()
	order, err := s.loadOrder(ctx, tx, orderID)
	if err != nil {
		return Order{}, err
	}
	if !includePII && order.CustomerData != nil {
		order.CustomerData = nil
		order.CustomerDataRestricted = true
	}
	return order, nil
}

// ListOrders returns newest-first summaries with bounded offset pagination.
func (s *Service) ListOrders(ctx context.Context, siteID string, filter OrderFilter) (OrderPage, error) {
	if filter.Limit <= 0 {
		filter.Limit = 20
	}
	if filter.Limit > 100 {
		filter.Limit = 100
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Status != "" && !ValidStatus(filter.Status) {
		return OrderPage{}, ErrInvalidStatus
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return OrderPage{}, mapSiteError(err)
	}
	defer handle.Release()
	query := `SELECT id, number, status, total_minor, currency, created_at, updated_at,
		(SELECT COUNT(*) FROM _commerce_order_items i WHERE i.order_id = o.id)
		FROM _commerce_orders o WHERE 1=1`
	var args []any
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, filter.Status)
	}
	if !filter.From.IsZero() {
		query += ` AND created_at >= ?`
		args = append(args, formatTime(filter.From))
	}
	if !filter.To.IsZero() {
		query += ` AND created_at <= ?`
		args = append(args, formatTime(filter.To))
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, filter.Limit+1, filter.Offset)
	rows, err := handle.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return OrderPage{}, err
	}
	defer func() { _ = rows.Close() }()
	page := OrderPage{Items: []OrderSummary{}, Limit: filter.Limit, Offset: filter.Offset}
	for rows.Next() {
		var item OrderSummary
		if err := rows.Scan(&item.ID, &item.Number, &item.Status, &item.TotalMinor,
			&item.Currency, &item.CreatedAt, &item.UpdatedAt, &item.ItemCount); err != nil {
			return OrderPage{}, err
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return OrderPage{}, err
	}
	if len(page.Items) > filter.Limit {
		page.Items = page.Items[:filter.Limit]
		page.HasMore = true
	}
	return page, nil
}

// UpdateOrderStatus applies the fixed, release-independent state machine.
func (s *Service) UpdateOrderStatus(ctx context.Context, siteID, orderID, status string, expectedVersion int64) (Order, bool, error) {
	if !ValidStatus(status) {
		return Order{}, false, ErrInvalidStatus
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
	order, err := s.loadOrder(ctx, tx, orderID)
	if err != nil {
		return Order{}, false, err
	}
	if order.Status == status {
		return order, true, nil
	}
	if !ValidTransition(order.Status, status) {
		return Order{}, false, ErrInvalidTransition
	}
	if expectedVersion != order.Version {
		return Order{}, false, ErrStaleVersion
	}
	now := formatTime(s.now().UTC())
	if _, err := tx.ExecContext(ctx,
		`UPDATE _commerce_orders SET status = ?, updated_at = ?, version = version + 1 WHERE id = ?`,
		status, now, orderID); err != nil {
		return Order{}, false, err
	}
	updated, err := s.loadOrder(ctx, tx, orderID)
	if err != nil {
		return Order{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Order{}, false, err
	}
	return updated, false, nil
}

// RedactCustomerData irreversibly clears one order's PII while keeping the
// financial record and idempotency ledger.
func (s *Service) RedactCustomerData(ctx context.Context, siteID, orderID string) (Order, bool, error) {
	unlock, err := s.manager.LockDeliveryChange(ctx, siteID)
	if err != nil {
		return Order{}, false, err
	}
	defer unlock()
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
	order, err := s.loadOrder(ctx, tx, orderID)
	if err != nil {
		return Order{}, false, err
	}
	if order.CustomerData == nil && order.CustomerRedactedAt != "" {
		return order, true, nil
	}
	now := formatTime(s.now().UTC())
	if _, err := tx.ExecContext(ctx,
		`UPDATE _commerce_orders SET customer_data = NULL, customer_redacted_at = COALESCE(customer_redacted_at, ?),
		 updated_at = ?, version = version + 1 WHERE id = ?`, now, now, orderID); err != nil {
		return Order{}, false, err
	}
	if err := integrations.RedactOrderDeliveriesTx(ctx, tx, orderID, s.now().UTC()); err != nil {
		return Order{}, false, err
	}
	updated, err := s.loadOrder(ctx, tx, orderID)
	if err != nil {
		return Order{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Order{}, false, err
	}
	return updated, false, nil
}

// CleanupSite removes expired cart rows, leaving orders and replay records
// untouched. It is safe to run repeatedly and is bounded by limit.
func (s *Service) CleanupSite(ctx context.Context, siteID string, limit int) (int64, error) {
	if limit <= 0 {
		limit = 100
	}
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return 0, mapSiteError(err)
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	result, err := handle.DB.ExecContext(ctx,
		`DELETE FROM _commerce_carts WHERE id IN (
			SELECT id FROM _commerce_carts WHERE expires_at <= ? ORDER BY expires_at LIMIT ?
		)`, formatTime(s.now().UTC()), limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// HasCustomerData reports whether a site still holds unredacted order PII. A
// full site export is only safe with commerce:pii:read when this is true.
func (s *Service) HasCustomerData(ctx context.Context, siteID string) (bool, error) {
	handle, err := s.manager.Acquire(ctx, siteID)
	if err != nil {
		return false, mapSiteError(err)
	}
	defer handle.Release()
	var found int
	if err := handle.DB.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM _commerce_orders WHERE customer_data IS NOT NULL)`).Scan(&found); err != nil {
		return false, err
	}
	return found != 0, nil
}

func NormalizeStatus(raw string) string { return strings.TrimSpace(strings.ToLower(raw)) }
