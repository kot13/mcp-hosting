package dataapi

import (
	"context"
	"database/sql"
	"fmt"

	"mcp-hosting/internal/platform/schemacontract"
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
	svc    *Service
	siteID string
	tx     *sql.Tx
	ctx    context.Context
	// handle is the site database lease. The session owns it so Close returns
	// the reference and the manager can evict an idle site database; a session
	// that did not release it pinned the database for the process lifetime.
	handle   *sitedb.Handle
	cancel   context.CancelFunc
	closer   chan struct{}
	released bool
	revision int
	schema   *schemacontract.Schema
	budget   *sitedb.ReadBudget
	// media collects the ids this session confirmed as public, so the caller can
	// build its media allowlist from checked data instead of string shapes.
	media *MediaVisibility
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
	snapshot := &Snapshot{svc: s, siteID: siteID, tx: tx, ctx: bounded, handle: handle,
		cancel: cancel, closer: make(chan struct{}), media: newMediaVisibility()}
	revision, err := sitedb.LoadRevision(bounded, tx)
	if err != nil {
		_ = snapshot.Close()
		return nil, mapError(err)
	}
	snapshot.revision = revision.Revision
	return snapshot, nil
}

// Close ends the session: it aborts the transaction and returns the database
// lease, in that order, exactly once.
//
// Callers release the session as soon as the data is read, before rendering or
// building a response document, so a long render never holds a connection and
// never delays WAL checkpointing.
func (sn *Snapshot) Close() error {
	if sn == nil || sn.released {
		return nil
	}
	if sn.handle == nil {
		return fmt.Errorf("dataapi: snapshot has no database lease")
	}
	sn.released = true
	err := sn.tx.Rollback() // read-only: rollback is the commit
	sn.handle.Release()
	if sn.cancel != nil {
		sn.cancel()
	}
	close(sn.closer)
	return err
}

// Done reports when the session has been closed.
func (sn *Snapshot) Done() <-chan struct{} { return sn.closer }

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

// List returns a public page of records inside the session's snapshot.
func (sn *Snapshot) List(ctx context.Context, collectionName string, params Params) (Page, error) {
	return sn.svc.listInto(ctx, sn, sn.siteID, collectionName, params, sn.media)
}

// PublicMedia returns the ids of public media this session actually read. It
// stays valid after Close: it is the resolved result, not a live view.
func (sn *Snapshot) PublicMedia() map[string]struct{} { return sn.media.IDs() }

// ListKeyset returns a keyset page inside the session's snapshot.
func (sn *Snapshot) ListKeyset(ctx context.Context, collectionName string, filter map[string]string, afterID string, limit int) ([]KeysetRecord, error) {
	return sn.svc.listKeysetIn(ctx, sn, sn.siteID, collectionName, filter, afterID, limit, nil)
}

// EffectiveSchema reads the current public policy in this snapshot.
func (sn *Snapshot) EffectiveSchema(ctx context.Context) (*schemacontract.Schema, error) {
	if sn.schema != nil {
		return sn.schema, nil
	}
	schema, err := sn.svc.effectiveSchema(ctx, sn, sn.siteID)
	if err == nil {
		sn.schema = schema
	}
	return schema, err
}

// LimitReadBytes applies a shared budget to the rows materialized by List.
func (sn *Snapshot) LimitReadBytes(maximum int) {
	sn.budget = &sitedb.ReadBudget{Remaining: maximum}
}

func (sn *Snapshot) ListKeysetProjected(ctx context.Context, collectionName string, filter map[string]string, afterID string, limit int, fields []string) ([]KeysetRecord, error) {
	return sn.svc.listKeysetIn(ctx, sn, sn.siteID, collectionName, filter, afterID, limit, fields)
}

// Revision reports the schema revision the session reads under.
func (sn *Snapshot) Revision() int { return sn.revision }

// ErrNoSnapshot reports a read attempted on a closed session.
var ErrNoSnapshot = fmt.Errorf("dataapi: snapshot is closed")
