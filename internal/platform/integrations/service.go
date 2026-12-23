package integrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

// SiteRegistry provides the sweep order and the committed release pointer.
type SiteRegistry interface {
	ListSiteIDsAfter(ctx context.Context, after string, limit int) ([]string, error)
	GetSite(ctx context.Context, siteID string) (model.Site, error)
}

// ServiceConfig wires the integrations service. Limits here belong to the
// installation; a Website Bundle can set none of them.
type ServiceConfig struct {
	Manager            *sitedb.Manager
	Sites              SiteRegistry
	Secrets            SecretResolver
	Mailer             Mailer
	Logger             *slog.Logger
	Now                func() time.Time
	ConfirmationKey    []byte
	ConfirmationTTL    time.Duration
	Workers            int
	PerSite            int
	PerIntegration     int
	Batch              int
	MaxAttempts        int
	RetryBase          time.Duration
	RetryMax           time.Duration
	AttemptTimeout     time.Duration
	ShutdownGrace      time.Duration
	PollInterval       time.Duration
	RetentionDelivered time.Duration
	RetentionFailed    time.Duration
	Egress             *EgressPolicy
	TelegramBaseURL    string
	Audit              func(ctx context.Context, action, siteID, principalID, requestID, note string, success bool)
}

// Service owns the outbox dispatcher and the management reads/commands.
type Service struct {
	cfg      ServiceConfig
	adapters map[string]Integration

	dispatchGate chan struct{}
	afterSite    string
	slotsMu      sync.Mutex
	running      int
	stopping     bool
	siteSlots    map[string]int
	targetSlots  map[deliveryTarget]int
	wake         chan struct{}
	drained      chan struct{}
	egressCtx    context.Context
	abortEgress  context.CancelFunc
}

// New constructs the service and its statically registered adapters. No
// third-party code or bundle content is loaded as an adapter.
func New(cfg ServiceConfig) (*Service, error) {
	if cfg.Manager == nil {
		return nil, errors.New("integrations: site database manager is required")
	}
	if cfg.Sites == nil {
		return nil, errors.New("integrations: site registry is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	defaults := config.DefaultIntegrationSettings()
	if cfg.Workers <= 0 {
		cfg.Workers = defaults.Workers
	}
	if cfg.PerSite <= 0 {
		cfg.PerSite = defaults.PerSite
	}
	if cfg.PerIntegration <= 0 {
		cfg.PerIntegration = defaults.PerIntegration
	}
	if cfg.Batch <= 0 {
		cfg.Batch = defaults.Batch
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaults.MaxAttempts
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = defaults.RetryBase
	}
	if cfg.RetryMax <= 0 {
		cfg.RetryMax = defaults.RetryMax
	}
	if cfg.AttemptTimeout <= 0 {
		cfg.AttemptTimeout = defaults.AttemptTimeout
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = 10 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaults.PollInterval
	}
	if cfg.RetentionDelivered <= 0 {
		cfg.RetentionDelivered = defaults.RetentionDelivered
	}
	if cfg.RetentionFailed <= 0 {
		cfg.RetentionFailed = defaults.RetentionFailed
	}
	if cfg.Egress == nil {
		cfg.Egress = &EgressPolicy{}
	}
	egressCtx, abortEgress := context.WithCancel(context.Background())
	service := &Service{
		cfg: cfg, adapters: map[string]Integration{},
		dispatchGate: make(chan struct{}, 1),
		siteSlots:    make(map[string]int), targetSlots: make(map[deliveryTarget]int),
		wake: make(chan struct{}, 1), drained: make(chan struct{}),
		egressCtx: egressCtx, abortEgress: abortEgress,
	}
	service.adapters[TypeEmail] = &emailAdapter{mailer: cfg.Mailer}
	service.adapters[TypeTelegram] = &telegramAdapter{client: cfg.Egress.HTTPClient(), baseURL: cfg.TelegramBaseURL}
	service.adapters[TypeWebhook] = &webhookAdapter{policy: cfg.Egress, client: cfg.Egress.HTTPClient(), now: cfg.Now}
	return service, nil
}

func (s *Service) AdapterAvailability() map[string]capabilities.AdapterAvailability {
	email := capabilities.AdapterAvailability{Available: s.cfg.Mailer != nil}
	if !email.Available {
		email.Reason = "email_unavailable"
	}
	secretAdapter := capabilities.AdapterAvailability{Available: s.cfg.Secrets != nil, RequiresSiteSecret: true}
	if !secretAdapter.Available {
		secretAdapter.Reason = "secret_unavailable"
	}
	return map[string]capabilities.AdapterAvailability{
		TypeEmail: email, TypeTelegram: secretAdapter, TypeWebhook: secretAdapter,
	}
}

func (s *Service) Limits() map[string]any {
	return map[string]any{
		"integration_workers": s.cfg.Workers, "integration_per_site": s.cfg.PerSite,
		"integration_per_integration": s.cfg.PerIntegration, "integration_batch": s.cfg.Batch,
		"integration_max_attempts": s.cfg.MaxAttempts, "integration_retry_base_ms": s.cfg.RetryBase.Milliseconds(),
		"integration_retry_max_ms": s.cfg.RetryMax.Milliseconds(), "integration_attempt_timeout_ms": s.cfg.AttemptTimeout.Milliseconds(),
		"integration_poll_interval_ms": s.cfg.PollInterval.Milliseconds(), "integration_shutdown_grace_ms": s.cfg.ShutdownGrace.Milliseconds(),
		"integration_retention_delivered_seconds": int64(s.cfg.RetentionDelivered.Seconds()),
		"integration_retention_failed_seconds":    int64(s.cfg.RetentionFailed.Seconds()),
		"integration_max_per_release":             MaxIntegrations, "integration_max_event_payload_bytes": MaxEventPayload,
		"integration_max_email_recipients": MaxEmailRecipients, "integration_max_response_bytes": MaxWebhookBody,
	}
}

// Definition reads the integrations declaration of the requested release.
func (s *Service) Definition(ctx context.Context, siteID, activeDeploymentID string) (Declaration, error) {
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return Declaration{}, err
	}
	defer handle.Release()
	state, err := sitedb.LoadReleaseIntegrations(ctx, handle.DB, activeDeploymentID)
	if errors.Is(err, sitedb.ErrNoIntegrations) {
		return Declaration{}, ErrNotActive
	}
	if err != nil {
		return Declaration{}, err
	}
	declaration, problems := Parse(state.Payload)
	if len(problems) > 0 {
		return Declaration{}, fmt.Errorf("%w: %s", ErrInvalidDeclaration, problems[0].Error())
	}
	return declaration, nil
}

// IntegrationInfo is a safe list view: config contains only secret references.
type IntegrationInfo struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Events    []string        `json:"events"`
	Config    json.RawMessage `json:"config"`
	Available bool            `json:"available"`
	Reason    string          `json:"reason,omitempty"`
}

// ListIntegrations returns the active declaration's integrations with their
// current secret/transport availability. No secret value is returned.
func (s *Service) ListIntegrations(ctx context.Context, siteID, activeDeploymentID string) ([]IntegrationInfo, error) {
	declaration, err := s.Definition(ctx, siteID, activeDeploymentID)
	if errors.Is(err, ErrNotActive) {
		return []IntegrationInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]IntegrationInfo, 0, len(declaration.Integrations))
	for _, entry := range declaration.Integrations {
		available, reason := s.availability(ctx, siteID, entry)
		out = append(out, IntegrationInfo{
			ID: entry.ID, Type: entry.Type, Events: entry.Events, Config: entry.Config,
			Available: available, Reason: reason,
		})
	}
	return out, nil
}

func (s *Service) secretResolver() SecretResolver {
	if s.cfg.Secrets != nil {
		return s.cfg.Secrets
	}
	return nil
}

func (s *Service) resolveEntryConfig(ctx context.Context, siteID string, entry Entry) (Config, error) {
	cfg := Config(append([]byte(nil), entry.Config...))
	resolve := func(ref string) (string, error) {
		name, ok := SecretName(ref)
		if !ok {
			return "", ErrSecretUnavailable
		}
		if s.cfg.Secrets == nil {
			return "", ErrSecretUnavailable
		}
		value, err := s.cfg.Secrets.Resolve(ctx, siteID, name)
		if err != nil {
			return "", ErrSecretUnavailable
		}
		if strings.TrimSpace(value) == "" {
			return "", ErrSecretUnavailable
		}
		return value, nil
	}
	switch entry.Type {
	case TypeEmail:
		return cfg, nil
	case TypeTelegram:
		var value telegramConfig
		if err := json.Unmarshal(cfg, &value); err != nil {
			return nil, permanent("invalid_config", "telegram configuration is invalid")
		}
		secret, err := resolve(value.BotToken)
		if err != nil {
			return nil, err
		}
		value.BotToken = secret
		return Config(mustJSON(value)), nil
	case TypeWebhook:
		var value webhookConfig
		if err := json.Unmarshal(cfg, &value); err != nil {
			return nil, permanent("invalid_config", "webhook configuration is invalid")
		}
		secret, err := resolve(value.Secret)
		if err != nil {
			return nil, err
		}
		value.Secret = secret
		return Config(mustJSON(value)), nil
	default:
		return nil, permanent("invalid_config", "unknown integration type")
	}
}

func (s *Service) availability(ctx context.Context, siteID string, entry Entry) (bool, string) {
	if _, ok := s.adapters[entry.Type]; !ok {
		return false, "unknown_type"
	}
	switch entry.Type {
	case TypeEmail:
		if s.cfg.Mailer == nil {
			return false, "email_unavailable"
		}
	}
	resolved, err := s.resolveEntryConfig(ctx, siteID, entry)
	if err != nil {
		if errors.Is(err, ErrSecretUnavailable) {
			return false, "secret_unavailable"
		}
		var delivery *DeliveryError
		if errors.As(err, &delivery) {
			return false, delivery.Code
		}
		return false, "invalid_config"
	}
	if err := s.adapters[entry.Type].Validate(resolved); err != nil {
		return false, validationErrorCode(err)
	}
	return true, ""
}

// TestResult is a bounded result of checking one integration. A sent probe is
// never a business event and never enters the delivery journal.
type TestResult struct {
	SiteID          string `json:"site_id"`
	IntegrationID   string `json:"integration_id"`
	Type            string `json:"type"`
	OK              bool   `json:"ok"`
	Sent            bool   `json:"sent"`
	Code            string `json:"code,omitempty"`
	Message         string `json:"message,omitempty"`
	SecretAvailable bool   `json:"secret_available,omitempty"`
	Attempted       bool   `json:"-"`
}

// TestIntegration validates one active integration. With send=false it performs
// no egress. With send=true it invokes the real adapter with a synthetic probe
// containing no site data, and does not create a delivery row.
func (s *Service) TestIntegration(ctx context.Context, siteID, activeDeploymentID, integrationID string, send bool) (TestResult, error) {
	if send {
		ctxWithTimeout, cancel := context.WithTimeout(ctx, s.cfg.AttemptTimeout)
		defer cancel()
		stopAbort := context.AfterFunc(s.egressCtx, cancel)
		defer stopAbort()
		ctx = ctxWithTimeout
		target := deliveryTarget{siteID: siteID, integrationID: integrationID}
		if !s.reserve(target) {
			return TestResult{SiteID: siteID, IntegrationID: integrationID,
				Code: "rate_limited", Message: "integration delivery capacity is busy"}, nil
		}
		defer s.release(target)
		unlock, err := s.cfg.Manager.LockDelivery(ctx, siteID)
		if err != nil {
			return TestResult{}, err
		}
		defer unlock()
		site, err := s.cfg.Sites.GetSite(ctx, siteID)
		if err != nil {
			return TestResult{}, err
		}
		if site.ActiveDeploymentID != activeDeploymentID {
			return TestResult{}, ErrConfigurationChanged
		}
	}
	declaration, err := s.Definition(ctx, siteID, activeDeploymentID)
	if errors.Is(err, ErrNotActive) {
		return TestResult{}, ErrIntegrationNotFound
	}
	if err != nil {
		return TestResult{}, err
	}
	entry, ok := declaration.Find(integrationID)
	if !ok {
		return TestResult{}, ErrIntegrationNotFound
	}
	result := TestResult{SiteID: siteID, IntegrationID: entry.ID, Type: entry.Type}
	resolved, resolveErr := s.resolveEntryConfig(ctx, siteID, entry)
	if resolveErr != nil {
		result.Code = "secret_unavailable"
		result.Message = "secret reference is not available"
		if !errors.Is(resolveErr, ErrSecretUnavailable) {
			var delivery *DeliveryError
			if errors.As(resolveErr, &delivery) {
				result.Code = delivery.Code
				result.Message = delivery.Message
			}
		}
		return result, nil
	}
	result.SecretAvailable = true
	adapter := s.adapters[entry.Type]
	if adapter == nil {
		result.Code = "unknown_type"
		result.Message = "adapter type is unavailable"
		return result, nil
	}
	if err := adapter.Validate(resolved); err != nil {
		result.Code = validationErrorCode(err)
		result.Message = "integration configuration is invalid"
		return result, nil
	}
	if entry.Type == TypeEmail && s.cfg.Mailer == nil {
		result.Code = "email_unavailable"
		result.Message = "SMTP transport is not configured"
		return result, nil
	}
	if !send {
		result.OK = true
		return result, nil
	}
	probeID, err := randomID("test_")
	if err != nil {
		return TestResult{}, err
	}
	now := s.cfg.Now().UTC().Format(time.RFC3339Nano)
	data := json.RawMessage(`{"test":true}`)
	event := Event{
		SchemaVersion: SchemaVersion, EventID: probeID, EventType: "integration.test",
		OccurredAt: now, Data: data,
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return TestResult{}, err
	}
	event.Raw = raw
	result.Attempted = true
	if err := adapter.Deliver(ctx, event, resolved); err != nil {
		result.Code = ErrorCode(err)
		classified := classifiable(err)
		result.Message = classified.safeMessage()
		if result.Message == "" {
			result.Message = result.Code
		}
		return result, nil
	}
	result.OK, result.Sent = true, true
	return result, nil
}

// DeliverySummary is the safe journal view (never includes payload or secrets).
type DeliverySummary struct {
	ID              string `json:"id"`
	EventID         string `json:"event_id"`
	EventType       string `json:"event_type"`
	IntegrationID   string `json:"integration_id"`
	IntegrationType string `json:"integration_type"`
	Status          string `json:"status"`
	Attempts        int    `json:"attempts"`
	TotalAttempts   int    `json:"total_attempts"`
	RetryRound      int    `json:"retry_round"`
	NextAttemptAt   string `json:"next_attempt_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	FinishedAt      string `json:"finished_at,omitempty"`
}

// DeliveryFilter narrows the bounded journal list.
type DeliveryFilter struct {
	Status        string
	EventType     string
	IntegrationID string
	From          time.Time
	To            time.Time
	Limit         int
	Offset        int
}

// DeliveryPage is the list result with simple offset pagination.
type DeliveryPage struct {
	Items   []DeliverySummary `json:"items"`
	Limit   int               `json:"limit"`
	Offset  int               `json:"offset"`
	HasMore bool              `json:"has_more"`
}

func validDeliveryStatus(value string) bool {
	switch value {
	case "pending", "running", "delivered", "failed":
		return true
	default:
		return false
	}
}

// ListDeliveries returns journal metadata newest first. It never selects the
// payload column.
func (s *Service) ListDeliveries(ctx context.Context, siteID string, filter DeliveryFilter) (DeliveryPage, error) {
	if filter.Limit <= 0 {
		filter.Limit = 20
	}
	if filter.Limit > 100 {
		filter.Limit = 100
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Status != "" && !validDeliveryStatus(filter.Status) {
		return DeliveryPage{}, fmt.Errorf("integrations: invalid delivery status")
	}
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return DeliveryPage{}, err
	}
	defer handle.Release()
	query := `SELECT id, event_id, event_type, integration_id, integration_type, status,
		attempts, total_attempts, retry_round, next_attempt_at, last_error,
		created_at, updated_at, finished_at
		FROM _integration_deliveries WHERE 1=1`
	var args []any
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, filter.Status)
	}
	if filter.EventType != "" {
		query += ` AND event_type = ?`
		args = append(args, filter.EventType)
	}
	if filter.IntegrationID != "" {
		query += ` AND integration_id = ?`
		args = append(args, filter.IntegrationID)
	}
	if !filter.From.IsZero() {
		query += ` AND created_at >= ?`
		args = append(args, eventTime(filter.From))
	}
	if !filter.To.IsZero() {
		query += ` AND created_at <= ?`
		args = append(args, eventTime(filter.To))
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, filter.Limit+1, filter.Offset)
	rows, err := handle.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return DeliveryPage{}, err
	}
	defer func() { _ = rows.Close() }()
	page := DeliveryPage{Items: []DeliverySummary{}, Limit: filter.Limit, Offset: filter.Offset}
	for rows.Next() {
		item, err := scanDeliverySummary(rows)
		if err != nil {
			return DeliveryPage{}, err
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return DeliveryPage{}, err
	}
	if len(page.Items) > filter.Limit {
		page.Items = page.Items[:filter.Limit]
		page.HasMore = true
	}
	return page, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanDeliverySummary(row rowScanner) (DeliverySummary, error) {
	var item DeliverySummary
	var next, finished sql.NullString
	err := row.Scan(&item.ID, &item.EventID, &item.EventType, &item.IntegrationID,
		&item.IntegrationType, &item.Status, &item.Attempts, &item.TotalAttempts,
		&item.RetryRound, &next, &item.LastError, &item.CreatedAt, &item.UpdatedAt, &finished)
	if err != nil {
		return DeliverySummary{}, err
	}
	item.NextAttemptAt = next.String
	item.FinishedAt = finished.String
	return item, nil
}

// GetDelivery reads one journal entry without its payload.
func (s *Service) GetDelivery(ctx context.Context, siteID, deliveryID string) (DeliverySummary, error) {
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return DeliverySummary{}, err
	}
	defer handle.Release()
	return getDelivery(ctx, handle.DB, deliveryID)
}

// HasPersonalData checks the payloads preserved in a full site export.
func (s *Service) HasPersonalData(ctx context.Context, siteID string) (bool, error) {
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return false, err
	}
	defer handle.Release()
	var found bool
	err = handle.DB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM _integration_deliveries WHERE payload <> '' AND CASE
			WHEN NOT json_valid(payload) THEN 1
			WHEN event_type = ? THEN json_type(payload, '$.data.customer_data') = 'object'
			ELSE 1
		END)`, EventOrderCreated).Scan(&found)
	return found, err
}

func getDelivery(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, deliveryID string) (DeliverySummary, error) {
	row := q.QueryRowContext(ctx, `SELECT id, event_id, event_type, integration_id, integration_type, status,
		attempts, total_attempts, retry_round, next_attempt_at, last_error,
		created_at, updated_at, finished_at
		FROM _integration_deliveries WHERE id = ?`, deliveryID)
	item, err := scanDeliverySummary(row)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliverySummary{}, ErrDeliveryNotFound
	}
	return item, err
}

// RecordAudit records an integration management action without payload or
// secret content.
func (s *Service) RecordAudit(ctx context.Context, action, siteID, principalID, requestID, note string, success bool) {
	if s.cfg.Audit != nil {
		s.cfg.Audit(ctx, action, siteID, principalID, requestID, note, success)
	}
}

// RedactOrderDeliveriesTx scrubs still-undelivered order customer data after a
// Commerce PII erase. It does not touch delivered rows (their payload is already
// cleared) and prevents those rows from being automatically sent with PII.
func RedactOrderDeliveriesTx(ctx context.Context, tx *sql.Tx, orderID string, now time.Time) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, payload FROM _integration_deliveries
		 WHERE event_type = ? AND subject_id = ? AND status != 'delivered'`, EventOrderCreated, orderID)
	if err != nil {
		return err
	}
	type pendingRedaction struct {
		id      string
		payload string
	}
	var pending []pendingRedaction
	for rows.Next() {
		var item pendingRedaction
		if err := rows.Scan(&item.id, &item.payload); err != nil {
			_ = rows.Close()
			return err
		}
		pending = append(pending, item)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range pending {
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal([]byte(item.payload), &envelope); err != nil {
			return fmt.Errorf("%w: unreadable order event", ErrInvalidDeclaration)
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(envelope["data"], &data); err != nil {
			return fmt.Errorf("%w: unreadable order data", ErrInvalidDeclaration)
		}
		if data == nil {
			return fmt.Errorf("%w: missing order event data", ErrInvalidDeclaration)
		}
		data["customer_data"] = json.RawMessage("null")
		encodedData, err := json.Marshal(data)
		if err != nil {
			return err
		}
		envelope["data"] = encodedData
		encoded, err := json.Marshal(envelope)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE _integration_deliveries
			 SET payload = ?, payload_sha256 = ?, status = 'failed', next_attempt_at = NULL,
			     lease_owner = NULL, lease_until = NULL, last_error = 'pii_erased',
			     finished_at = ?, updated_at = ?
			 WHERE id = ? AND status != 'delivered'`,
			string(encoded), sha256Hex(encoded), eventTime(now), eventTime(now), item.id); err != nil {
			return err
		}
	}
	return nil
}
