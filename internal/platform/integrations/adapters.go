package integrations

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Mailer is the narrow email transport used by the built-in email adapter. It
// is implemented by notify.SMTPMailer; tests may supply a recorder.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

type emailAdapter struct {
	mailer Mailer
}

func (a *emailAdapter) Type() string { return TypeEmail }

func (a *emailAdapter) Validate(config Config) error {
	var cfg emailConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return fmt.Errorf("email config is invalid")
	}
	if len(cfg.To) == 0 {
		return fmt.Errorf("at least one email recipient is required")
	}
	for _, recipient := range cfg.To {
		parsed, err := mail.ParseAddress(recipient)
		if err != nil || parsed.Address != recipient || strings.ContainsAny(recipient, "\r\n") {
			return fmt.Errorf("email recipient is invalid")
		}
	}
	return nil
}

func (a *emailAdapter) Deliver(ctx context.Context, event Event, config Config) error {
	if a == nil || a.mailer == nil {
		return permanent("email_unavailable", "SMTP transport is not configured")
	}
	var cfg emailConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return permanent("invalid_config", "email configuration is invalid")
	}
	body := eventText(event)
	subject := "MCP Hosting: " + event.EventType
	for _, recipient := range cfg.To {
		if err := a.mailer.Send(ctx, recipient, subject, body); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return transient("timeout", "email delivery timed out")
			}
			if errors.Is(err, context.Canceled) {
				return transient("interrupted", "email delivery was interrupted")
			}
			var smtpError *textproto.Error
			if errors.As(err, &smtpError) {
				if smtpError.Code >= 500 {
					return permanent("smtp_rejected", "SMTP server rejected the message")
				}
				return transient("smtp_temporary", "SMTP server returned a temporary error")
			}
			if strings.Contains(strings.ToLower(err.Error()), "header injection") {
				return permanent("invalid_config", "email headers are invalid")
			}
			return transient("email_error", "SMTP transport failed")
		}
	}
	return nil
}

type telegramAdapter struct {
	client  *http.Client
	baseURL string
}

func (a *telegramAdapter) Type() string { return TypeTelegram }

func (a *telegramAdapter) Validate(config Config) error {
	var cfg telegramConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return fmt.Errorf("telegram config is invalid")
	}
	if !chatIDPattern.MatchString(cfg.ChatID) {
		return fmt.Errorf("telegram chat_id is invalid")
	}
	if strings.TrimSpace(cfg.BotToken) == "" {
		return fmt.Errorf("telegram bot token is unavailable")
	}
	return nil
}

func (a *telegramAdapter) Deliver(ctx context.Context, event Event, config Config) error {
	var cfg telegramConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return permanent("invalid_config", "telegram configuration is invalid")
	}
	if strings.TrimSpace(cfg.BotToken) == "" || !chatIDPattern.MatchString(cfg.ChatID) {
		return permanent("secret_unavailable", "Telegram token or chat id is unavailable")
	}
	base := strings.TrimRight(a.baseURL, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	endpoint := base + "/bot" + url.PathEscape(cfg.BotToken) + "/sendMessage"
	text := eventText(event)
	if utf8.RuneCountInString(text) > 3500 {
		runes := []rune(text)
		text = string(runes[:3500]) + "\n…"
	}
	body, err := json.Marshal(map[string]any{
		"chat_id": cfg.ChatID, "text": text, "disable_web_page_preview": true,
	})
	if err != nil {
		return permanent("invalid_config", "telegram request could not be built")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return permanent("invalid_config", "telegram request could not be built")
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := a.client.Do(request)
	if err != nil {
		return classifyNetworkError(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= 500 {
		return transient("telegram_server_error", "Telegram returned a temporary error")
	}
	var payload struct {
		Ok         bool `json:"ok"`
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	limited := io.LimitReader(response.Body, MaxWebhookBody)
	decodeErr := json.NewDecoder(limited).Decode(&payload)
	if err := ctx.Err(); err != nil {
		return classifyNetworkError(err)
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 && decodeErr == nil && payload.Ok {
		return nil
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return &DeliveryError{Code: "telegram_rate_limited", Message: "Telegram rate limited the request",
			Retryable: true, RetryAfter: time.Duration(payload.Parameters.RetryAfter) * time.Second}
	}
	return permanent("telegram_rejected", "Telegram rejected the message")
}

type webhookAdapter struct {
	policy *EgressPolicy
	client *http.Client
	now    func() time.Time
}

func (a *webhookAdapter) Type() string { return TypeWebhook }

func (a *webhookAdapter) Validate(config Config) error {
	var cfg webhookConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return fmt.Errorf("webhook config is invalid")
	}
	if err := a.policy.ValidateWebhookURL(cfg.URL); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Secret) == "" {
		return fmt.Errorf("webhook secret is unavailable")
	}
	return nil
}

func validationErrorCode(err error) string {
	var delivery *DeliveryError
	if errors.As(err, &delivery) {
		return delivery.Code
	}
	return "invalid_config"
}

func (a *webhookAdapter) Deliver(ctx context.Context, event Event, config Config) error {
	var cfg webhookConfig
	if err := json.Unmarshal(config, &cfg); err != nil {
		return permanent("invalid_config", "webhook configuration is invalid")
	}
	if err := a.policy.ValidateWebhookURL(cfg.URL); err != nil {
		return err
	}
	if cfg.Secret == "" {
		return permanent("secret_unavailable", "webhook secret is unavailable")
	}
	body := event.Raw
	if len(body) == 0 {
		encoded, err := json.Marshal(event)
		if err != nil {
			return permanent("invalid_event", "event could not be serialized")
		}
		body = encoded
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return permanent("invalid_url", "webhook URL is invalid")
	}
	timestamp := strconv.FormatInt(a.now().UTC().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(cfg.Secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-MCP-Hosting-Event-Id", event.EventID)
	request.Header.Set("X-MCP-Hosting-Event-Type", event.EventType)
	request.Header.Set("X-MCP-Hosting-Delivery-Timestamp", timestamp)
	request.Header.Set("X-MCP-Hosting-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	response, err := a.client.Do(request)
	if err != nil {
		return classifyNetworkError(err)
	}
	// The verified status is sufficient to classify a Webhook response.
	defer func() { _ = response.Body.Close() }()
	status := response.StatusCode
	if status >= 200 && status < 300 {
		return nil
	}
	if status == http.StatusTooManyRequests || status == http.StatusRequestTimeout ||
		status == http.StatusTooEarly || status >= 500 {
		retryAfter, _ := strconv.Atoi(strings.TrimSpace(response.Header.Get("Retry-After")))
		return &DeliveryError{Code: "webhook_retry", Message: fmt.Sprintf("webhook returned HTTP %d", status),
			Retryable: true, RetryAfter: time.Duration(retryAfter) * time.Second}
	}
	return permanent("webhook_rejected", fmt.Sprintf("webhook returned HTTP %d", status))
}

func classifyNetworkError(err error) error {
	if err == nil {
		return nil
	}
	var delivery *DeliveryError
	if errors.As(err, &delivery) {
		return delivery
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return transient("timeout", "delivery timed out")
	}
	if errors.Is(err, context.Canceled) {
		return transient("interrupted", "delivery was interrupted")
	}
	if isPermanentTransportError(err) {
		return permanent("tls_error", "TLS verification failed")
	}
	return transient("network_error", "external request failed")
}

func eventText(event Event) string {
	data := event.Data
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, data, "", "  "); err != nil {
		pretty.Reset()
		pretty.Write(data)
	}
	return fmt.Sprintf("Event: %s\nEvent ID: %s\nOccurred at: %s\nSite: %s\n\n%s",
		event.EventType, event.EventID, event.OccurredAt, event.SiteID, pretty.String())
}
