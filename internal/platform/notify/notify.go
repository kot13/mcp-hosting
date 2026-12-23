// Package notify dispatches the durable form.submitted outbox events to the
// account owner. SMTP is optional: without a transport events are marked
// disabled and the site keeps working (FR-088, FR-089).
package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"strings"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

// Mailer delivers one message.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

// SiteLister enumerates sites for the sweep.
type SiteLister interface {
	ListSites(ctx context.Context, accountID string, all bool) ([]model.Site, error)
}

// RecipientResolver returns the confirmed owner e-mail of an account.
type RecipientResolver func(ctx context.Context, accountID string) (string, error)

// Config configures the worker.
type Config struct {
	Manager   *sitedb.Manager
	Sites     SiteLister
	Recipient RecipientResolver
	Mailer    Mailer
	Logger    *slog.Logger
	Now       func() time.Time
	Interval  time.Duration
	Batch     int
	SiteURL   func(site model.Site) string
}

// Worker processes pending outbox events.
type Worker struct {
	cfg Config
}

// New creates a worker. A nil Mailer means notifications are disabled.
func New(cfg Config) *Worker {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Second
	}
	if cfg.Batch <= 0 {
		cfg.Batch = 20
	}
	return &Worker{cfg: cfg}
}

// Run processes events until the context is cancelled.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.ProcessOnce(ctx)
		}
	}
}

// ProcessOnce sweeps all sites once and returns sent/retried counters.
func (w *Worker) ProcessOnce(ctx context.Context) (int, int) {
	if w.cfg.Manager == nil || w.cfg.Sites == nil {
		return 0, 0
	}
	sites, err := w.cfg.Sites.ListSites(ctx, "", true)
	if err != nil {
		w.log().Warn("outbox_sites_unavailable", "error", err.Error())
		return 0, 0
	}
	sent, retried := 0, 0
	for _, site := range sites {
		handle, err := w.cfg.Manager.Acquire(ctx, site.ID)
		if err != nil {
			continue
		}
		if w.cfg.Mailer == nil {
			if _, err := sitedb.DisablePendingOutbox(ctx, handle.DB, w.cfg.Now().UTC()); err != nil {
				w.log().Warn("outbox_disable_failed", "site_id", site.ID, "error", err.Error())
			}
			handle.Release()
			continue
		}
		events, err := sitedb.PendingOutbox(ctx, handle.DB, w.cfg.Batch, w.cfg.Now().UTC())
		if err != nil {
			handle.Release()
			continue
		}
		for _, event := range events {
			attempts := event.Attempts + 1
			reason := w.deliver(ctx, site, event)
			if reason == "" {
				if err := sitedb.MarkOutboxSent(ctx, handle.DB, event.ID, w.cfg.Now().UTC()); err != nil {
					w.log().Warn("outbox_mark_sent_failed", "event_id", event.ID, "error", err.Error())
				}
				sent++
				continue
			}
			backoff := time.Duration(1<<min(attempts, 6)) * 30 * time.Second
			_ = sitedb.MarkOutboxRetry(ctx, handle.DB, event.ID, reason, attempts,
				w.cfg.Now().UTC().Add(backoff), w.cfg.Now().UTC())
			retried++
			w.log().Warn("outbox_delivery_failed", "site_id", site.ID, "event_id", event.ID,
				"attempt", attempts, "error", reason)
		}
		handle.Release()
	}
	return sent, retried
}

func (w *Worker) deliver(ctx context.Context, site model.Site, event sitedb.OutboxEvent) string {
	if w.cfg.Recipient == nil {
		return "no recipient resolver"
	}
	to, err := w.cfg.Recipient(ctx, site.AccountID)
	if err != nil || to == "" {
		return "owner recipient is not configured"
	}
	subject := "Новая заявка на сайте " + site.Slug
	body := "Получена новая заявка через форму. Откройте Account Portal, чтобы посмотреть её.\n\n"
	if w.cfg.SiteURL != nil {
		body += "Сайт: " + w.cfg.SiteURL(site) + "\n"
	}
	body += "Событие: " + event.ID + "\n"
	if err := w.cfg.Mailer.Send(ctx, to, subject, body); err != nil {
		return err.Error()
	}
	return ""
}

func (w *Worker) log() *slog.Logger {
	if w.cfg.Logger != nil {
		return w.cfg.Logger
	}
	return slog.Default()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// SMTPConfig configures the optional SMTP transport.
type SMTPConfig struct {
	Addr     string
	From     string
	Username string
	Password string
	// Insecure allows a plain connection (only for loopback development).
	Insecure bool
	Timeout  time.Duration
}

// SMTPMailer sends mail over SMTP with mandatory STARTTLS unless Insecure.
type SMTPMailer struct {
	cfg SMTPConfig
}

// NewSMTPMailer validates and builds the transport.
func NewSMTPMailer(cfg SMTPConfig) (*SMTPMailer, error) {
	if cfg.Addr == "" || cfg.From == "" {
		return nil, errors.New("notify: smtp address and sender are required")
	}
	if strings.ContainsAny(cfg.Addr+cfg.From, "\r\n") {
		return nil, errors.New("notify: smtp configuration contains a line break")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	return &SMTPMailer{cfg: cfg}, nil
}

// Send implements Mailer with header-injection protection.
func (m *SMTPMailer) Send(ctx context.Context, to, subject, body string) error {
	if strings.ContainsAny(to+subject, "\r\n") {
		return errors.New("notify: header injection rejected")
	}
	host, _, err := net.SplitHostPort(m.cfg.Addr)
	if err != nil {
		return fmt.Errorf("notify: invalid smtp address: %w", err)
	}
	dialer := &net.Dialer{Timeout: m.cfg.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", m.cfg.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(m.cfg.Timeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancellation()
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	if !m.cfg.Insecure {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("notify: server does not support STARTTLS")
		}
		if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if m.cfg.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, host)); err != nil {
			return err
		}
	}
	if err := client.Mail(m.cfg.From); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	message := "From: " + m.cfg.From + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body
	if _, err := writer.Write([]byte(message)); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}
