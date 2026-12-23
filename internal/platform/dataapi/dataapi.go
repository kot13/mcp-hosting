// Package dataapi implements the public, read-only projection over site
// collections: allowlisted fields, a server predicate, allowlisted filters and
// sort orders, bounded pagination and non-leaking 404s (ADR-0019).
package dataapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// Errors returned to the transport.
var (
	ErrNotFound          = errors.New("dataapi: not found")
	ErrUnknownFilter     = errors.New("dataapi: unknown filter")
	ErrUnknownSort       = errors.New("dataapi: unknown sort field")
	ErrInvalidPagination = errors.New("dataapi: invalid pagination")
	ErrFilterValue       = errors.New("dataapi: invalid filter value")
	ErrUnavailable       = errors.New("dataapi: timeout or busy")
)

// Config configures the public API.
type Config struct {
	Manager          *sitedb.Manager
	MaxLimit         int
	MaxOffset        int
	Timeout          time.Duration
	Now              func() time.Time
	ReleaseCommitted func(context.Context, string, string) (bool, error)
}

// Service serves public reads.
type Service struct {
	cfg Config
}

// txReader adapts an open transaction to reader. A snapshot never opens a
// nested transaction, so BeginTx here is an error.
type txReader struct{ tx *sql.Tx }

func (r txReader) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return r.tx.QueryRowContext(ctx, query, args...)
}

func (r txReader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return r.tx.QueryContext(ctx, query, args...)
}

func (r txReader) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, fmt.Errorf("dataapi: nested transaction is not allowed")
}

// reader is the minimal query surface shared by *sql.DB and an in-flight
// transaction, so one implementation of every public read serves both the
// stateless API and a page-wide Snapshot (FR-254).
type reader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// New creates the service.
func New(cfg Config) (*Service, error) {
	if cfg.Manager == nil {
		return nil, errors.New("dataapi: manager is required")
	}
	if cfg.MaxLimit <= 0 {
		cfg.MaxLimit = 100
	}
	if cfg.MaxOffset <= 0 {
		cfg.MaxOffset = 10000
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg}, nil
}

// Params are the query parameters accepted from a visitor.
// ParameterError identifies the rejected public API parameter.
type ParameterError struct {
	Parameter string
	Reason    string
	Cause     error
}

func (e *ParameterError) Error() string { return e.Parameter + ": " + e.Reason }
func (e *ParameterError) Unwrap() error { return e.Cause }

type Params struct {
	Limit   int
	Offset  int
	Sort    string
	Desc    bool
	Filters map[string]string
	// Fields narrows the projection to the public fields the caller actually
	// needs (FR-254). It can only subset public_read.fields: an empty list means
	// the full public projection, and an unknown or non-public name is rejected
	// rather than silently ignored.
	Fields []string
}

// Page is the public envelope.
type Page struct {
	Items      []map[string]any `json:"items"`
	Pagination Pagination       `json:"pagination"`
}

// Pagination describes the page window.
type Pagination struct {
	Limit   int  `json:"limit"`
	Offset  int  `json:"offset"`
	HasMore bool `json:"has_more"`
}

// CORSOrigins returns the allowed origins of a public collection.
func (s *Service) CORSOrigins(ctx context.Context, siteID, collection string) []string {
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil
	}
	defer handle.Release()
	schema, _, err := s.publicSchema(ctx, handle.DB, siteID, collection)
	if err != nil {
		return nil
	}
	declared, ok := schema.Find(collection)
	if !ok || declared.Access.PublicRead == nil {
		return nil
	}
	return declared.Access.PublicRead.CORSOrigins
}

// publicSchema loads the schema visible to the public API. While a schema/release
// transition is unfinished the previous snapshot is used.
func (s *Service) publicSchema(ctx context.Context, r reader, siteID, collection string) (*schemacontract.Schema, *schemacontract.Collection, error) {
	var schema *schemacontract.Schema
	var err error
	if snapshot, ok := r.(*Snapshot); ok {
		schema, err = snapshot.EffectiveSchema(ctx)
	} else {
		schema, err = s.effectiveSchema(ctx, r, siteID)
	}
	if err != nil {
		return nil, nil, err
	}
	declared, ok := schema.Find(collection)
	if !ok {
		return nil, nil, ErrNotFound
	}
	if declared.Access.PublicRead == nil || len(declared.Access.PublicRead.Fields) == 0 {
		return nil, nil, ErrNotFound
	}
	return schema, declared, nil
}

func (s *Service) effectiveSchema(ctx context.Context, r reader, siteID string) (*schemacontract.Schema, error) {
	revision, err := sitedb.LoadRevision(ctx, r)
	if err != nil {
		return nil, err
	}
	schema := revision.Schema
	releaseID, base, err := sitedb.PendingJournalRelease(ctx, r)
	if err != nil {
		return nil, err
	}
	if releaseID != "" {
		committed := false
		if s.cfg.ReleaseCommitted != nil {
			committed, err = s.cfg.ReleaseCommitted(ctx, siteID, releaseID)
			if err != nil {
				return nil, err
			}
		}
		if !committed {
			schema = base
		}
	}
	return schema, nil
}

// List returns a public page of records.
func (s *Service) List(ctx context.Context, siteID, collectionName string, params Params) (Page, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return Page{}, mapError(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Page{}, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	sn := &Snapshot{svc: s, siteID: siteID, tx: tx, ctx: ctx}
	return s.listIn(ctx, sn, siteID, collectionName, params)
}

// listIn implements List against an open read session.
func (s *Service) listIn(ctx context.Context, r reader, siteID, collectionName string, params Params) (Page, error) {
	return s.listInto(ctx, r, siteID, collectionName, params, nil)
}

// listInto is listIn with an optional collector for the ids of the public media
// referenced by the returned records.
func (s *Service) listInto(ctx context.Context, r reader, siteID, collectionName string, params Params, media *MediaVisibility) (Page, error) {
	_, collection, err := s.publicSchema(ctx, r, siteID, collectionName)
	if err != nil {
		return Page{}, err
	}
	read := collection.Access.PublicRead

	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > s.cfg.MaxLimit {
		return Page{}, &ParameterError{"limit", fmt.Sprintf("must not exceed %d", s.cfg.MaxLimit), ErrInvalidPagination}
	}
	offset := params.Offset
	if offset < 0 || offset > s.cfg.MaxOffset {
		return Page{}, &ParameterError{"offset", fmt.Sprintf("must be between 0 and %d", s.cfg.MaxOffset), ErrInvalidPagination}
	}

	publicFields := toSet(read.Fields)
	projection, err := projectionFor(params.Fields, publicFields)
	if err != nil {
		return Page{}, err
	}
	allowedFilters := usableListFields(read.Filterable, publicFields)
	filters := make([]sitedb.Filter, 0, len(params.Filters))
	names := make([]string, 0, len(params.Filters))
	for name := range params.Filters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := allowedFilters[name]; !ok {
			return Page{}, &ParameterError{name, "filter is not allowed for this collection", ErrUnknownFilter}
		}
		field, ok := collection.Fields[name]
		if !ok {
			if name == "id" {
				filters = append(filters, sitedb.Filter{Field: name, Value: params.Filters[name]})
				continue
			}
			return Page{}, &ParameterError{name, "filter is not allowed for this collection", ErrUnknownFilter}
		}
		value, problem := schemacontract.ParseFilterValue(field, params.Filters[name])
		if problem != nil {
			return Page{}, &ParameterError{name, "filter value has an invalid type", ErrFilterValue}
		}
		filters = append(filters, sitedb.Filter{Field: name, Value: value})
	}

	sortField := params.Sort
	if sortField != "" {
		if _, ok := usableListFields(read.Sortable, publicFields)[sortField]; !ok {
			return Page{}, &ParameterError{"sort", fmt.Sprintf("field %q is not sortable for this collection", sortField), ErrUnknownSort}
		}
	}

	items, err := s.readRecordsInto(ctx, r, siteID, collection, sitedb.ListQuery{
		Filters: filters,
		Sort:    sortField,
		Desc:    params.Desc,
		Limit:   limit + 1,
		Offset:  offset,
		Fields:  projection,
		Budget:  readBudget(r),
	}, media)
	if err != nil {
		return Page{}, err
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	return Page{Items: items, Pagination: Pagination{Limit: limit, Offset: offset, HasMore: hasMore}}, nil
}

// KeysetRecord is one projected public record plus its stable id, used by the
// dynamic sitemap iterator (FR-258).
type KeysetRecord struct {
	ID     string
	Values map[string]any
}

// ListKeyset returns a bounded, stable-ordered page of public records starting
// after a cursor id. It applies the same predicate, projection and public media
// policy as List, but uses keyset (stable id) pagination rather than offset so
// a sitemap enumeration stays stable under concurrent writes. The projection is
// the full public allowlist; callers further subset to a route's declared
// fields.
func (s *Service) ListKeyset(ctx context.Context, siteID, collectionName string, filter map[string]string, afterID string, limit int) ([]KeysetRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, mapError(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	sn := &Snapshot{svc: s, siteID: siteID, tx: tx, ctx: ctx}
	return s.listKeysetIn(ctx, sn, siteID, collectionName, filter, afterID, limit, nil)
}

// listKeysetIn implements ListKeyset against an open read session.
func (s *Service) listKeysetIn(ctx context.Context, r reader, siteID, collectionName string, filter map[string]string, afterID string, limit int, projection []string) ([]KeysetRecord, error) {
	schema, collection, err := s.publicSchema(ctx, r, siteID, collectionName)
	if err != nil {
		return nil, err
	}
	_ = schema
	read := collection.Access.PublicRead

	if limit <= 0 {
		limit = 20
	}
	if limit > s.cfg.MaxLimit {
		return nil, fmt.Errorf("%w: limit must not exceed %d", ErrInvalidPagination, s.cfg.MaxLimit)
	}

	publicFields := toSet(read.Fields)
	allowedFilters := usableListFields(read.Filterable, publicFields)
	filters := make([]sitedb.Filter, 0, len(filter))
	names := make([]string, 0, len(filter))
	for name := range filter {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := allowedFilters[name]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknownFilter, name)
		}
		field, ok := collection.Fields[name]
		if !ok {
			if name == "id" {
				filters = append(filters, sitedb.Filter{Field: name, Value: filter[name]})
				continue
			}
			return nil, fmt.Errorf("%w: %s", ErrUnknownFilter, name)
		}
		value, problem := schemacontract.ParseFilterValue(field, filter[name])
		if problem != nil {
			return nil, fmt.Errorf("%w: %s", ErrFilterValue, name)
		}
		filters = append(filters, sitedb.Filter{Field: name, Value: value})
	}

	if projection == nil {
		projection = read.Fields
	} else {
		var err error
		projection, err = projectionFor(projection, publicFields)
		if err != nil {
			return nil, err
		}
	}
	fields := make([]string, 0, len(projection))
	for _, name := range projection {
		if name == "id" || name == "created_at" || name == "updated_at" {
			continue
		}
		if _, ok := collection.Fields[name]; !ok {
			continue
		}
		fields = append(fields, name)
	}

	query := sitedb.ListQuery{
		Filters: filters,
		Where:   read.Where,
		Limit:   limit,
		AfterID: afterID,
		Fields:  fields,
	}
	records, err := sitedb.List(ctx, r, collection, query)
	if err != nil {
		return nil, mapError(err)
	}

	out := make([]KeysetRecord, 0, len(records))
	fileIDs := make([]string, 0)
	for _, record := range records {
		for name, value := range record.Values {
			if collection.Fields[name].Type == schemacontract.TypeFile {
				if id, ok := value.(string); ok && id != "" {
					fileIDs = append(fileIDs, id)
				}
			}
		}
	}
	publicFiles, err := s.publicFiles(ctx, r, fileIDs)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		out = append(out, KeysetRecord{
			ID:     record.ID,
			Values: project(record.API(), collection, projection, publicFiles),
		})
	}
	return out, nil
}

// Get returns one public record, 404 when it is hidden or absent.
func (s *Service) Get(ctx context.Context, siteID, collectionName, recordID string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, mapError(err)
	}
	defer handle.Release()
	tx, err := handle.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	return s.getIn(ctx, txReader{tx: tx}, siteID, collectionName, recordID)
}

// GetInTx reads one public record through the shared read path inside a caller
// transaction. Commerce uses it to price a cart in the same write transaction
// that creates an order, without bypassing public_read or media policy.
func (s *Service) GetInTx(ctx context.Context, tx *sql.Tx, siteID, collectionName, recordID string) (map[string]any, error) {
	if tx == nil {
		return nil, fmt.Errorf("dataapi: a transaction is required")
	}
	return s.getIn(ctx, txReader{tx: tx}, siteID, collectionName, recordID)
}

// getIn implements Get against an open read session.
func (s *Service) getIn(ctx context.Context, r reader, siteID, collectionName, recordID string) (map[string]any, error) {
	_, collection, err := s.publicSchema(ctx, r, siteID, collectionName)
	if err != nil {
		return nil, err
	}
	items, err := s.readRecordsIn(ctx, r, siteID, collection, sitedb.ListQuery{
		Filters: []sitedb.Filter{{Field: "id", Value: recordID}},
		Limit:   1,
	})
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return items[0], nil
}

// readRecords applies the same policy and field projection to every public query.
func (s *Service) readRecordsIn(ctx context.Context, r reader, siteID string, collection *schemacontract.Collection, query sitedb.ListQuery) ([]map[string]any, error) {
	return s.readRecordsInto(ctx, r, siteID, collection, query, nil)
}

func readBudget(r reader) *sitedb.ReadBudget {
	if snapshot, ok := r.(*Snapshot); ok {
		return snapshot.budget
	}
	return nil
}

// readRecordsInto is readRecordsIn with a collector for public media ids.
func (s *Service) readRecordsInto(ctx context.Context, r reader, siteID string, collection *schemacontract.Collection, query sitedb.ListQuery, media *MediaVisibility) ([]map[string]any, error) {
	read := collection.Access.PublicRead
	query.Where = read.Where
	// The effective projection is the caller's declared subset of the public
	// allowlist; without a requested subset it is the whole public projection.
	// The allowlist always applies first, so a request can only narrow it.
	requested := query.Fields
	narrowed := false
	var response []string
	query.Fields = make([]string, 0, len(read.Fields))
	for _, name := range read.Fields {
		if _, ok := collection.Fields[name]; ok {
			query.Fields = append(query.Fields, name)
		}
	}
	if requested != nil {
		narrowed = true
		allowed := toSet(query.Fields)
		// The response set keeps every requested name, including the system
		// fields (id, created_at, updated_at) that project() serves from the
		// record itself: a query that declares them must receive them.
		response = make([]string, 0, len(requested))
		columns := make([]string, 0, len(requested))
		for _, name := range requested {
			if _, ok := allowed[name]; ok {
				response = append(response, name)
				columns = append(columns, name)
				continue
			}
			if isSystemField(name) {
				response = append(response, name)
			}
		}
		query.Fields = columns
	}
	records, err := sitedb.List(ctx, r, collection, query)
	if err != nil {
		if errors.Is(err, sitedb.ErrInvalidPredicate) {
			return nil, ErrNotFound
		}
		return nil, mapError(err)
	}
	fileIDs := make([]string, 0)
	for _, record := range records {
		for name, value := range record.Values {
			if collection.Fields[name].Type == schemacontract.TypeFile {
				if id, ok := value.(string); ok && id != "" {
					fileIDs = append(fileIDs, id)
				}
			}
		}
	}
	publicFiles, err := s.publicFiles(ctx, r, fileIDs)
	if err != nil {
		return nil, err
	}
	if media != nil {
		for id := range publicFiles {
			media.add(id)
		}
	}
	// Build the result with the same field set the SQL read used: narrowing the
	// columns but projecting read.Fields still exposed undeclared system fields
	// (id, created_at, updated_at) to the template (review P1). The public HTTP
	// API passes no subset and keeps its full projection, including the system
	// fields it always answered with.
	projection := read.Fields
	if narrowed {
		projection = response
	}
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		items = append(items, project(record.API(), collection, projection, publicFiles))
	}
	return items, nil
}

func project(values map[string]any, collection *schemacontract.Collection, fields []string, publicFiles map[string]struct{}) map[string]any {
	out := make(map[string]any, len(fields))
	for _, name := range fields {
		switch name {
		case "id", "created_at", "updated_at":
			if value, ok := values[name]; ok {
				out[name] = value
			}
			continue
		}
		field, ok := collection.Fields[name]
		if !ok {
			continue
		}
		value, present := values[name]
		if !present {
			out[name] = nil
			continue
		}
		if field.Type == schemacontract.TypeFile {
			id, ok := value.(string)
			if !ok || id == "" {
				out[name] = nil
				continue
			}
			if _, public := publicFiles[id]; !public {
				out[name] = nil
				continue
			}
			out[name] = "/_media/" + id
			continue
		}
		out[name] = value
	}
	return out
}

func (s *Service) publicFiles(ctx context.Context, r reader, ids []string) (map[string]struct{}, error) {
	out := make(map[string]struct{}, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	unique := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		unique[id] = struct{}{}
	}
	names := make([]string, 0, len(unique))
	for id := range unique {
		names = append(names, id)
	}
	sort.Strings(names)
	placeholders := ""
	args := make([]any, 0, len(names))
	for index, id := range names {
		if index > 0 {
			placeholders += ", "
		}
		placeholders += "?"
		args = append(args, id)
	}
	rows, err := r.QueryContext(ctx, `SELECT id FROM _media WHERE public = 1 AND id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// projectionFor narrows the public projection to the caller's declared fields.
// An empty request keeps the full public projection; anything outside it is an
// error, because a caller asking for a non-public field must be told so rather
// than silently receiving a different shape.
func projectionFor(requested []string, allowed map[string]struct{}) ([]string, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(requested)+1)
	seen := make(map[string]struct{}, len(requested))
	for _, name := range requested {
		if _, ok := allowed[name]; !ok {
			return nil, &ParameterError{"fields", fmt.Sprintf("field %q is not publicly readable", name), ErrUnknownFilter}
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// isSystemField reports whether a name is a record system field rather than a
// declared column of the collection.
func isSystemField(name string) bool {
	switch name {
	case "id", "created_at", "updated_at":
		return true
	default:
		return false
	}
}

// usableListFields returns the fields of a set that are also in the current
// public projection. A stored policy may name a field that is no longer in
// public_read.fields: those must not be filterable, sortable or projected,
// because that would re-expose a field whose publication was withdrawn
// (FR-254). The current policy wins over the stored list.
func usableListFields(values []string, public map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := public[value]; ok {
			out[value] = struct{}{}
		}
	}
	return out
}

func toSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

func mapError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sitedb.ErrBusy):
		return fmt.Errorf("%w: site database is busy", ErrUnavailable)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: query timed out", ErrUnavailable)
	default:
		return err
	}
}
