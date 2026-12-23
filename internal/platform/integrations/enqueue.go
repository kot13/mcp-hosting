package integrations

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
	"time"

	"mcp-hosting/internal/platform/sitedb"
)

// MaxEventPayload bounds one stored event envelope. Form bodies and checkout
// customer data already have lower platform limits.
const MaxEventPayload = 512 << 10

// Enqueued is the result of materializing an event in a business transaction.
type Enqueued struct {
	EventID    string
	Deliveries int
}

// EnqueueTx materializes one logical event and one delivery per matching
// integration in the caller's existing site transaction. It never performs
// network I/O. If the active release has no integrations declaration, it is a
// no-op so forms and checkout remain unchanged without configuration.
func EnqueueTx(ctx context.Context, tx *sql.Tx, siteID, deploymentID, eventType string, data any, subjectID string, now time.Time, checkQuota func(int64) error) (Enqueued, error) {
	if deploymentID == "" {
		return Enqueued{}, nil
	}
	state, err := sitedb.LoadReleaseIntegrations(ctx, tx, deploymentID)
	if errors.Is(err, sitedb.ErrNoIntegrations) {
		return Enqueued{}, nil
	}
	if err != nil {
		return Enqueued{}, err
	}
	declaration, problems := Parse(state.Payload)
	if len(problems) > 0 {
		return Enqueued{}, fmt.Errorf("%w: %s", ErrInvalidDeclaration, problems[0].Error())
	}
	matching := declaration.Matching(eventType)
	if len(matching) == 0 {
		return Enqueued{}, nil
	}
	encodedData, err := json.Marshal(data)
	if err != nil {
		return Enqueued{}, fmt.Errorf("integrations: encode event data: %w", err)
	}
	eventID, err := randomID("evt_")
	if err != nil {
		return Enqueued{}, err
	}
	event := Event{
		SchemaVersion: SchemaVersion,
		EventID:       eventID,
		EventType:     eventType,
		OccurredAt:    now.UTC().Format(time.RFC3339Nano),
		SiteID:        siteID,
		Data:          json.RawMessage(encodedData),
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return Enqueued{}, fmt.Errorf("integrations: encode event envelope: %w", err)
	}
	if len(payload) > MaxEventPayload {
		return Enqueued{}, fmt.Errorf("integrations: event payload exceeds %d bytes", MaxEventPayload)
	}
	if checkQuota != nil {
		var pageSize int64
		if err := tx.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
			return Enqueued{}, err
		}
		var pages int64
		for _, entry := range matching {
			rowBytes := int64(len(payload) + len(entry.Config) + 1024)
			// Reserve B-tree pages and overflow for each delivery and its indexes
			// in both the database and WAL. No reservation is made without a target.
			pages += 3*9 + (rowBytes+pageSize-1)/pageSize
		}
		if err := checkQuota(pages*(2*pageSize+24) + 32); err != nil {
			return Enqueued{}, err
		}
	}
	payloadHash := sha256.Sum256(payload)
	hashText := hex.EncodeToString(payloadHash[:])
	nowText := eventTime(now)
	enqueued := Enqueued{EventID: eventID}
	for _, entry := range matching {
		snapshot, fingerprint := entry.Snapshot()
		if snapshot == "" {
			return Enqueued{}, fmt.Errorf("integrations: configuration snapshot cannot be encoded")
		}
		deliveryID, err := randomID("dlv_")
		if err != nil {
			return Enqueued{}, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _integration_deliveries
			 (id, event_id, event_type, subject_id, integration_id, integration_type,
			  config_snapshot, config_fingerprint, payload, payload_sha256, status,
			  attempts, total_attempts, retry_round, next_attempt_at, last_error,
			  created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', 0, 0, 0, ?, '', ?, ?)`,
			deliveryID, eventID, eventType, subjectID, entry.ID, entry.Type,
			snapshot, fingerprint, string(payload), hashText, nowText, nowText, nowText); err != nil {
			return Enqueued{}, fmt.Errorf("integrations: insert delivery: %w", err)
		}
		enqueued.Deliveries++
	}
	return enqueued, nil
}

func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func randomID(prefix string) (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("integrations: generate id: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buffer), nil
}

const eventTimestampLayout = "2006-01-02T15:04:05.000Z"

func eventTime(t time.Time) string { return t.UTC().Format(eventTimestampLayout) }

func parseEventTime(raw string) time.Time {
	parsed, _ := time.Parse(eventTimestampLayout, raw)
	return parsed.UTC()
}
