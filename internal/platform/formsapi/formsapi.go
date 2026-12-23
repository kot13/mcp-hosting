// Package formsapi implements the public submission path: it validates a
// submission against the active declarative form and writes the record, the
// idempotency row and the notification outbox event in one transaction
// (FR-083…FR-088).
package formsapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/forms"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/sitedb"
)

// Errors surfaced to the transport.
var (
	ErrFormNotFound  = errors.New("formsapi: form not found")
	ErrValidation    = errors.New("formsapi: validation failed")
	ErrHoneypot      = errors.New("formsapi: honeypot triggered")
	ErrIdempotency   = errors.New("formsapi: idempotency key reused with a different payload")
	ErrQuotaExceeded = errors.New("formsapi: site database quota exceeded")
	ErrUnavailable   = errors.New("formsapi: unavailable")
)

// Config configures the submission service.
type Config struct {
	Manager *sitedb.Manager
	Content *content.Service
	Now     func() time.Time
	MaxBody int64
	// Audit records form submissions without payload content.
	Audit func(ctx context.Context, siteID, form, submissionID, requestID string)
	// ActiveDeployment returns the site's active release id. The public form set
	// follows it, so this is how a submission knows which declarations apply.
	ActiveDeployment func(ctx context.Context, siteID string) (string, error)
}

// Service accepts public submissions.
type Service struct {
	cfg Config
}

// New creates the service.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 64 << 10
	}
	return &Service{cfg: cfg}
}

// Result is the transport-neutral submission outcome.
type Result struct {
	SubmissionID string
	Replayed     bool
	SuccessPath  string
}

// Submit validates and stores one submission. idemKey may be empty, in which
// case duplicate protection is not promised (FR-085).
func (s *Service) Submit(ctx context.Context, siteID, formName string, values map[string]string, idemKey, requestID string) (Result, error) {
	unlock, err := s.cfg.Manager.LockSchemaChange(ctx, siteID)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	defer unlock()
	active := ""
	if s.cfg.ActiveDeployment != nil {
		active, err = s.cfg.ActiveDeployment(ctx, siteID)
		if err != nil {
			return Result{}, ErrUnavailable
		}
	}
	definition, _, err := s.cfg.Content.Forms(ctx, siteID, active)
	if err != nil {
		if errors.Is(err, content.ErrFormsUnavailable) {
			return Result{}, ErrFormNotFound
		}
		return Result{}, err
	}
	form, ok := definition.Find(formName)
	if !ok {
		return Result{}, ErrFormNotFound
	}
	fields, err := form.Validate(values)
	if err != nil {
		switch {
		case errors.Is(err, forms.ErrHoneypot):
			return Result{}, ErrHoneypot
		case errors.Is(err, forms.ErrValidation):
			return Result{}, fmt.Errorf("%w: %s", ErrValidation, strings.TrimPrefix(err.Error(), forms.ErrValidation.Error()+": "))
		default:
			return Result{}, err
		}
	}
	collection, err := s.cfg.Content.CollectionForForm(ctx, siteID, form)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	defer handle.Release()

	notify := false
	for _, action := range form.Actions {
		if action.Type == forms.ActionOwnerNotify {
			notify = true
		}
	}
	scope := "form:" + formName
	hash := ""
	if idemKey != "" {
		hash = payloadHash(values)
	}
	var integrationHook sitedb.SubmissionHook
	if active != "" {
		integrationHook = func(hookCtx context.Context, tx *sql.Tx, submission sitedb.Submission, eventAt time.Time, checkQuota func(int64) error) error {
			data := map[string]any{
				"form_name": formName, "submission_id": submission.ID,
				"record_id": submission.RecordID, "values": fields,
			}
			_, err := integrations.EnqueueTx(hookCtx, tx, siteID, active,
				integrations.EventFormSubmitted, data, submission.ID, eventAt, checkQuota)
			return err
		}
	}
	submission, replayed, err := handle.InsertSubmission(ctx, collection, fields,
		scope, idemKey, hash, formName, notify, integrationHook, s.cfg.Now().UTC())
	if err != nil {
		if errors.Is(err, sitedb.ErrQuotaExceeded) {
			return Result{}, ErrQuotaExceeded
		}
		if errors.Is(err, sitedb.ErrDuplicate) {
			return Result{}, ErrIdempotency
		}
		if errors.Is(err, sitedb.ErrEventEnqueue) {
			return Result{}, ErrUnavailable
		}
		return Result{}, fmt.Errorf("%w: %s", ErrValidation, err.Error())
	}
	if s.cfg.Audit != nil && !replayed {
		s.cfg.Audit(ctx, siteID, formName, submission.ID, requestID)
	}
	return Result{SubmissionID: submission.ID, Replayed: replayed, SuccessPath: form.SuccessPath}, nil
}

// payloadHash is a canonical digest of the submitted values.
func payloadHash(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		builder.WriteString(key)
		builder.WriteByte('=')
		builder.WriteString(values[key])
		builder.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:])
}

// ParseJSONValues converts a flat JSON object into string values. Nested
// objects and arrays are rejected (no file uploads, no structural input).
func ParseJSONValues(body []byte) (map[string]string, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: body is not a JSON object", ErrValidation)
	}
	values := make(map[string]string, len(raw))
	for key, value := range raw {
		switch typed := value.(type) {
		case string:
			values[key] = typed
		case float64:
			values[key] = strings.TrimSuffix(fmt.Sprintf("%v", typed), ".0")
		case bool:
			if typed {
				values[key] = "true"
			} else {
				values[key] = "false"
			}
		case nil:
			values[key] = ""
		default:
			return nil, fmt.Errorf("%w: field %s must be a scalar value", ErrValidation, key)
		}
	}
	return values, nil
}
