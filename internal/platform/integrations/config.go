// Package integrations implements the declarative event delivery subsystem:
// strict configuration, the transactional outbox, safe egress adapters and the
// bounded background dispatcher (stage 012, ADR-0037).
package integrations

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"mcp-hosting/internal/platform/jsonpath"
)

const (
	// SchemaVersion is the only accepted backend/integrations.json version.
	SchemaVersion = 1
	// File is the fixed bundle-relative declaration path.
	File = "backend/integrations.json"

	// Event types of v1 (FR-326).
	EventOrderCreated  = "order.created"
	EventFormSubmitted = "form.submitted"

	// Adapter types of v1.
	TypeEmail    = "email"
	TypeTelegram = "telegram"
	TypeWebhook  = "webhook"

	// SecretPrefix marks a reference into the installation secret store.
	SecretPrefix = "secret:"

	MaxIntegrations      = 32
	MaxEmailRecipients   = 20
	MaxIntegrationEvents = 2
	MaxWebhookURL        = 2048
	MaxWebhookBody       = 64 << 10
)

var (
	// ErrInvalidDeclaration marks a declaration rejected by the contract.
	ErrInvalidDeclaration = errors.New("integrations: invalid declaration")
	// ErrNotActive means the active release has no integrations declaration.
	ErrNotActive = errors.New("integrations: integrations are not active")
	// ErrIntegrationNotFound matches a site-scoped integration lookup.
	ErrIntegrationNotFound = errors.New("integrations: integration not found")
	// ErrDeliveryNotFound matches a site-scoped delivery lookup.
	ErrDeliveryNotFound = errors.New("integrations: delivery not found")
	// ErrDeliveryNotRetryable means only a failed delivery may be retried.
	ErrDeliveryNotRetryable = errors.New("integrations: delivery is not retryable")
	// ErrConfigurationChanged means a manual retry has no active target.
	ErrConfigurationChanged = errors.New("integrations: configuration changed")

	idPattern       = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	secretNameReg   = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,63}$`)
	chatIDPattern   = regexp.MustCompile(`^-?[0-9]{1,20}$`)
	eventTypeLookup = map[string]struct{}{
		EventOrderCreated: {}, EventFormSubmitted: {},
	}
)

// Problem is a declaration error with an exact key path.
type Problem struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (p Problem) Error() string { return p.Code + " (" + p.Path + "): " + p.Message }

func declarationPath(key string) string {
	if key == "" {
		return File
	}
	return File + ":" + key
}

// Declaration is the parsed backend/integrations.json document.
type Declaration struct {
	SchemaVersion int     `json:"schema_version"`
	Integrations  []Entry `json:"integrations"`
}

// Entry is one declared integration. Config is normalized to the strict,
// type-specific JSON and never contains secret values.
type Entry struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Events []string        `json:"events"`
	Config json.RawMessage `json:"config"`
}

// TargetSnapshot is the immutable non-secret snapshot stored with a delivery.
// It deliberately excludes the integration id, which is a separate column and
// part of the unique key. Fingerprinting this value makes configuration changes
// visible before any automatic egress (FR-337).
type TargetSnapshot struct {
	Type   string          `json:"type"`
	Events []string        `json:"events"`
	Config json.RawMessage `json:"config"`
}

type emailConfig struct {
	To []string `json:"to"`
}

type telegramConfig struct {
	ChatID   string `json:"chat_id"`
	BotToken string `json:"bot_token"`
}

type webhookConfig struct {
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

// Parse strictly decodes and validates the declaration. Config fields are
// validated against their adapter's strict schema; a single bad integration
// rejects the whole release.
func Parse(body []byte) (Declaration, []Problem) {
	var declaration Declaration
	if problem := jsonpath.Decode(body, File, "invalid_json", &declaration); problem.Code != "" {
		return Declaration{}, []Problem{{Code: problem.Code, Path: declarationPath(problem.Path), Message: problem.Message}}
	}
	if declaration.SchemaVersion != SchemaVersion {
		return Declaration{}, []Problem{{Code: "unsupported_version", Path: File + ":schema_version", Message: "only schema_version 1 is supported"}}
	}
	if declaration.Integrations == nil {
		return Declaration{}, []Problem{{Code: "integrations_required", Path: File + ":integrations", Message: "integrations must be an array"}}
	}
	var problems []Problem
	if len(declaration.Integrations) > MaxIntegrations {
		problems = append(problems, Problem{Code: "too_many_integrations", Path: File + ":integrations", Message: fmt.Sprintf("at most %d integrations are allowed", MaxIntegrations)})
	}
	seen := map[string]struct{}{}
	for index := range declaration.Integrations {
		entry := &declaration.Integrations[index]
		prefix := fmt.Sprintf("%s:integrations[%d]", File, index)
		if !idPattern.MatchString(entry.ID) {
			problems = append(problems, Problem{Code: "invalid_integration_id", Path: prefix + ".id", Message: "integration id must be a lowercase identifier"})
		}
		if _, duplicate := seen[entry.ID]; duplicate {
			problems = append(problems, Problem{Code: "duplicate_integration_id", Path: prefix + ".id", Message: "integration ids must be unique"})
		}
		seen[entry.ID] = struct{}{}
		if entry.Events == nil || len(entry.Events) == 0 {
			problems = append(problems, Problem{Code: "events_required", Path: prefix + ".events", Message: "at least one event type is required"})
		}
		if len(entry.Events) > MaxIntegrationEvents {
			problems = append(problems, Problem{Code: "too_many_events", Path: prefix + ".events", Message: "too many event types"})
		}
		eventSeen := map[string]struct{}{}
		for eventIndex, eventType := range entry.Events {
			if _, ok := eventTypeLookup[eventType]; !ok {
				problems = append(problems, Problem{Code: "unknown_event_type", Path: fmt.Sprintf("%s.events[%d]", prefix, eventIndex), Message: "unknown event type"})
			}
			if _, duplicate := eventSeen[eventType]; duplicate {
				problems = append(problems, Problem{Code: "duplicate_event_type", Path: fmt.Sprintf("%s.events[%d]", prefix, eventIndex), Message: "event types must be unique"})
			}
			eventSeen[eventType] = struct{}{}
		}

		config, configProblems := parseEntryConfig(entry, prefix)
		if len(configProblems) > 0 {
			problems = append(problems, configProblems...)
			continue
		}
		entry.Config = config
		// Canonical order keeps the fingerprint stable across equivalent
		// declarations (event order has no semantics).
		entry.Events = append([]string(nil), entry.Events...)
		sort.Strings(entry.Events)
	}
	return declaration, problems
}

func parseEntryConfig(entry *Entry, prefix string) (json.RawMessage, []Problem) {
	configPrefix := prefix + ".config"
	if len(bytes.TrimSpace(entry.Config)) == 0 {
		return nil, []Problem{{Code: "config_required", Path: configPrefix, Message: "config is required"}}
	}
	switch entry.Type {
	case TypeEmail:
		var cfg emailConfig
		problems := decodeConfig(entry.Config, configPrefix, &cfg)
		if len(problems) > 0 {
			return nil, problems
		}
		if len(cfg.To) == 0 {
			problems = append(problems, Problem{Code: "email_recipients_required", Path: configPrefix + ".to", Message: "at least one recipient is required"})
		}
		if len(cfg.To) > MaxEmailRecipients {
			problems = append(problems, Problem{Code: "too_many_recipients", Path: configPrefix + ".to", Message: "too many recipients"})
		}
		recipientSeen := map[string]struct{}{}
		for i, raw := range cfg.To {
			path := fmt.Sprintf("%s.to[%d]", configPrefix, i)
			if strings.ContainsAny(raw, "\r\n") || len(raw) > 254 {
				problems = append(problems, Problem{Code: "invalid_email", Path: path, Message: "email address is invalid"})
				continue
			}
			parsed, err := mail.ParseAddress(raw)
			if err != nil || parsed.Address != raw {
				problems = append(problems, Problem{Code: "invalid_email", Path: path, Message: "email address is invalid"})
				continue
			}
			key := strings.ToLower(parsed.Address)
			if _, duplicate := recipientSeen[key]; duplicate {
				problems = append(problems, Problem{Code: "duplicate_email", Path: path, Message: "recipients must be unique"})
			}
			recipientSeen[key] = struct{}{}
		}
		if len(problems) > 0 {
			return nil, problems
		}
		return mustJSON(cfg), nil
	case TypeTelegram:
		var cfg telegramConfig
		problems := decodeConfig(entry.Config, configPrefix, &cfg)
		if len(problems) > 0 {
			return nil, problems
		}
		if !chatIDPattern.MatchString(cfg.ChatID) {
			problems = append(problems, Problem{Code: "invalid_chat_id", Path: configPrefix + ".chat_id", Message: "chat_id must be a numeric chat or group id"})
		}
		if !isSecretRef(cfg.BotToken) {
			problems = append(problems, Problem{Code: "invalid_secret_ref", Path: configPrefix + ".bot_token", Message: "bot_token must be a secret:<name> reference"})
		}
		if len(problems) > 0 {
			return nil, problems
		}
		return mustJSON(cfg), nil
	case TypeWebhook:
		var cfg webhookConfig
		problems := decodeConfig(entry.Config, configPrefix, &cfg)
		if len(problems) > 0 {
			return nil, problems
		}
		if problem := validateWebhookURL(cfg.URL); problem != "" {
			problems = append(problems, Problem{Code: "invalid_webhook_url", Path: configPrefix + ".url", Message: problem})
		}
		if !isSecretRef(cfg.Secret) {
			problems = append(problems, Problem{Code: "invalid_secret_ref", Path: configPrefix + ".secret", Message: "secret must be a secret:<name> reference"})
		}
		if len(problems) > 0 {
			return nil, problems
		}
		return mustJSON(cfg), nil
	default:
		return nil, []Problem{{Code: "unknown_integration_type", Path: prefix + ".type", Message: "supported types are email, telegram and webhook"}}
	}
}

func decodeConfig(raw []byte, prefix string, target any) []Problem {
	problem := jsonpath.Decode(raw, File, "invalid_config", target)
	if problem.Code == "" {
		return nil
	}
	path := prefix
	if problem.Path != "" {
		path += "." + problem.Path
	}
	return []Problem{{Code: problem.Code, Path: path, Message: problem.Message}}
}

func validateWebhookURL(raw string) string {
	if len(raw) == 0 || len(raw) > MaxWebhookURL {
		return "url must be a bounded absolute HTTPS URL"
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "url must not contain whitespace or control characters"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil {
		return "url is not valid"
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "url must use https"
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "url must include a host"
	}
	if parsed.User != nil {
		return "url must not contain userinfo"
	}
	if parsed.Fragment != "" || parsed.RawQuery != "" || parsed.ForceQuery {
		return "url must not contain a query or fragment"
	}
	if parsed.Opaque != "" {
		return "url must be hierarchical"
	}
	return ""
}

func mustJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("integrations: marshal normalized config: %v", err))
	}
	return encoded
}

// IsSecretRef reports whether value is a syntactically valid secret reference.
func isSecretRef(value string) bool {
	if !strings.HasPrefix(value, SecretPrefix) {
		return false
	}
	return secretNameReg.MatchString(strings.TrimPrefix(value, SecretPrefix))
}

// SecretName returns the reference name of a secret:<name> value.
func SecretName(ref string) (string, bool) {
	if !isSecretRef(ref) {
		return "", false
	}
	return strings.TrimPrefix(ref, SecretPrefix), true
}

// HasEvent reports whether the entry is subscribed to the event type.
func (e Entry) HasEvent(eventType string) bool {
	for _, candidate := range e.Events {
		if candidate == eventType {
			return true
		}
	}
	return false
}

// Find returns an entry by id.
func (d Declaration) Find(id string) (Entry, bool) {
	for _, entry := range d.Integrations {
		if entry.ID == id {
			return entry, true
		}
	}
	return Entry{}, false
}

// Matching returns all entries subscribed to eventType in declaration order.
func (d Declaration) Matching(eventType string) []Entry {
	var out []Entry
	for _, entry := range d.Integrations {
		if entry.HasEvent(eventType) {
			out = append(out, entry)
		}
	}
	return out
}

// Target returns the non-secret snapshot of one field.
func (e Entry) Target() TargetSnapshot {
	events := append([]string(nil), e.Events...)
	sort.Strings(events)
	return TargetSnapshot{Type: e.Type, Events: events, Config: e.Config}
}

// Snapshot encodes the target snapshot used by delivery rows.
func (e Entry) Snapshot() (string, string) {
	encoded, err := json.Marshal(e.Target())
	if err != nil {
		return "", ""
	}
	return string(encoded), fingerprint(encoded)
}

func fingerprint(encoded []byte) string {
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// entryFromSnapshot decodes a stored target snapshot into an Entry. The id is
// supplied separately because it is not part of the fingerprint.
func entryFromSnapshot(id string, raw string) (Entry, error) {
	var target TargetSnapshot
	if err := json.Unmarshal([]byte(raw), &target); err != nil {
		return Entry{}, fmt.Errorf("integrations: invalid stored config snapshot: %w", err)
	}
	return Entry{ID: id, Type: target.Type, Events: target.Events, Config: target.Config}, nil
}

func validateDefinitionForDelivery(def Declaration, entryID string, eventType string) (Entry, string, error) {
	entry, ok := def.Find(entryID)
	if !ok || !entry.HasEvent(eventType) {
		return Entry{}, "", errors.New("integration is no longer configured for this event")
	}
	snapshot, fp := entry.Snapshot()
	if snapshot == "" {
		return Entry{}, "", errors.New("integration configuration cannot be serialized")
	}
	return entry, fp, nil
}
