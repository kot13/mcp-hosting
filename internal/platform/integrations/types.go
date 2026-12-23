package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Config is the adapter-facing JSON configuration. It never contains secret
// values except while a single delivery/test call is in memory (FR-335).
type Config json.RawMessage

// Event is the immutable event envelope delivered to adapters. Raw is the exact
// canonical JSON bytes stored at commit; webhook signatures cover those bytes.
type Event struct {
	SchemaVersion int             `json:"schema_version"`
	EventID       string          `json:"event_id"`
	EventType     string          `json:"event_type"`
	OccurredAt    string          `json:"occurred_at"`
	SiteID        string          `json:"site_id"`
	Data          json.RawMessage `json:"data"`
	Raw           []byte          `json:"-"`
}

// Integration is the single adapter contract of stage 012.
type Integration interface {
	Type() string
	Validate(config Config) error
	Deliver(ctx context.Context, event Event, config Config) error
}

// DeliveryError is a classified adapter failure. The dispatcher stores only
// Code and a short safe Message, never an external response body or a URL that
// might contain a token.
type DeliveryError struct {
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
}

func (e *DeliveryError) Error() string {
	if e == nil {
		return "integrations: delivery error"
	}
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

func transient(code, message string) *DeliveryError {
	return &DeliveryError{Code: code, Message: message, Retryable: true}
}

func permanent(code, message string) *DeliveryError {
	return &DeliveryError{Code: code, Message: message, Retryable: false}
}

// ErrorCode extracts the stable safe error code for the journal.
func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var delivery *DeliveryError
	if errors.As(err, &delivery) {
		return delivery.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	return "delivery_error"
}

func classifiable(err error) *DeliveryError {
	var delivery *DeliveryError
	if errors.As(err, &delivery) {
		return delivery
	}
	if errors.Is(err, context.Canceled) {
		return transient("interrupted", "delivery was interrupted")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return transient("timeout", "delivery timed out")
	}
	return transient("delivery_error", "external delivery failed")
}

func (e *DeliveryError) safeMessage() string {
	if e.Message == "" {
		return e.Code
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}
