package dataapi

import (
	"context"
	"database/sql"
	"fmt"

	"mcp-hosting/internal/platform/sitedb"
)

// Snapshot is one consistent public read of a site database (FR-254).
//
// Every query of a dynamic page — its own queries, the access policy and the
// public-media lookups that go with them — must observe the same schema
// revision. Reading them through separate connections let a page combine data
// read under one revision with a policy read under another: while a schema or
// ACL transition was unfinished, a record whose publication was just withdrawn
// could still be returned. A Snapshot pins one transaction, so the whole page
// sees one snapshot of the database.
type Snapshot struct {
	svc      *Service
	siteID   string
	tx       *sql.Tx
	ctx      context.Context
	cancel   context.CancelFunc
	released bool
	revision int
}

// OpenSnapshot starts a consistent public read session. The caller must always
// call Close. The session is read-only and bounded by the service timeout.
func (s *Service) OpenSnapshot(ctx context.Context, siteID string) (*Snapshot, error) {
	bounded, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	handle, err := s.cfg.Manager.Acquire(bounded, siteID)
	if err != nil {
		cancel()
		return nil, mapError(err)
	}
	tx, err := handle.DB.BeginTx(bounded, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		handle.Release()
		cancel()
		return nil, mapError(err)
	}
	snapshot := &Snapshot{svc: s, siteID: siteID, tx: tx, ctx: bounded, cancel: cancel}
	revision, err := sitedb.LoadRevision(bounded, tx)
	if err != nil {
		_ = snapshot.Close()
		return nil, mapError(err)
	}
	snapshot.revision = revision.Revision
	return snapshot, nil
}

// Close ends the session. It is safe to call more than once.
// BeginTx is never used on a session; it exists so a Snapshot satisfies reader
// for the shared read implementation, where the transaction is already open.
func (sn *Snapshot) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return nil, fmt.Errorf("dataapi: nested snapshot is not allowed")
}

// QueryRowContext/QueryContext route reads through the session transaction.
func (sn *Snapshot) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if sn.tx == nil {
		return nil
	}
	return sn.tx.QueryRowContext(ctx, query, args...)
}

func (sn *Snapshot) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if sn.tx == nil {
		return nil, ErrNoSnapshot
	}
	return sn.tx.QueryContext(ctx, query, args...)
}

func (sn *Snapshot) Close() error {
	if sn == nil || sn.released {
		return nil
	}
	sn.released = true
	err := sn.tx.Rollback() // read-only: rollback is the commit
	if sn.cancel != nil {
		sn.cancel()
	}
	return err
}

// List returns a public page of records inside the session's snapshot.
func (sn *Snapshot) List(ctx context.Context, collectionName string, params Params) (Page, error) {
	return sn.svc.listIn(ctx, sn, sn.siteID, collectionName, params)
}

// ListKeyset returns a keyset page inside the session's snapshot.
func (sn *Snapshot) ListKeyset(ctx context.Context, collectionName string, filter map[string]string, afterID string, limit int) ([]KeysetRecord, error) {
	return sn.svc.listKeysetIn(ctx, sn, sn.siteID, collectionName, filter, afterID, limit)
}

// Revision reports the schema revision the session reads under.
func (sn *Snapshot) Revision() int { return sn.revision }

// ErrNoSnapshot reports a read attempted on a closed session.
var ErrNoSnapshot = fmt.Errorf("dataapi: snapshot is closed")
