package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

// ErrIdempotencyConflict means the same key was reused with a different payload.
var ErrIdempotencyConflict = errors.New("content: idempotency key was reused with a different payload")

// IdempotencyStore persists request fingerprints and their results so that a
// retried mutation replays instead of duplicating data (ADR-0023 §5).
type IdempotencyStore interface {
	FindIdempotency(ctx context.Context, principalID, operation, key string) (model.IdempotencyRecord, error)
	InsertIdempotency(ctx context.Context, record model.IdempotencyRecord) error
}

// UpsertRecordsIdempotent performs UpsertRecords with a durable idempotency
// record. An empty key means no replay protection.
func (s *Service) UpsertRecordsIdempotent(ctx context.Context, siteID, collection, principalID, key, requestHash string,
	records []UpsertRecord, partial bool, matchField string) ([]sitedb.Record, bool, error) {
	if key == "" || s.idempotency == nil {
		out, err := s.upsertRecords(ctx, siteID, collection, records, partial, matchField)
		return out, false, err
	}
	operation := "content.records.upsert:" + collection
	if existing, err := s.idempotency.FindIdempotency(ctx, principalID, operation, key); err == nil {
		if existing.RequestHash != requestHash {
			return nil, false, ErrIdempotencyConflict
		}
		return decodeRecords(existing.ResourceID)
	} else if !errors.Is(err, model.ErrNotFound) {
		return nil, false, err
	}

	out, err := s.upsertRecords(ctx, siteID, collection, records, partial, matchField)
	if err != nil {
		return nil, false, err
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, false, fmt.Errorf("content: encode idempotent result: %w", err)
	}
	record := model.IdempotencyRecord{
		PrincipalID: principalID, Operation: operation, Key: key,
		RequestHash: requestHash, StatusCode: 200, ResourceID: string(encoded),
		CreatedAt: s.now().UTC(),
	}
	if err := s.idempotency.InsertIdempotency(ctx, record); err != nil {
		return nil, false, err
	}
	// A concurrent request may have won; replay the stored result if so.
	if stored, err := s.idempotency.FindIdempotency(ctx, principalID, operation, key); err == nil {
		if stored.RequestHash != requestHash {
			return nil, false, ErrIdempotencyConflict
		}
		return decodeRecords(stored.ResourceID)
	}
	return out, false, nil
}

func decodeRecords(raw string) ([]sitedb.Record, bool, error) {
	var records []sitedb.Record
	if err := json.Unmarshal([]byte(raw), &records); err != nil {
		return nil, false, fmt.Errorf("content: decode idempotent result: %w", err)
	}
	return records, true, nil
}
