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
	Manager   *sitedb.Manager
	MaxLimit  int
	MaxOffset int
	Timeout   time.Duration
	Now       func() time.Time
}

// Service serves public reads.
type Service struct {
	cfg Config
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
type Params struct {
	Limit   int
	Offset  int
	Sort    string
	Desc    bool
	Filters map[string]string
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
	schema, _, err := s.publicSchema(ctx, siteID, collection)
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
func (s *Service) publicSchema(ctx context.Context, siteID, collection string) (*schemacontract.Schema, *schemacontract.Collection, error) {
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, nil, mapError(err)
	}
	defer handle.Release()

	revision, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return nil, nil, err
	}
	schema := revision.Schema
	if base, pending, err := sitedb.PendingJournal(ctx, handle.DB); err == nil && pending {
		schema = base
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

// List returns a public page of records.
func (s *Service) List(ctx context.Context, siteID, collectionName string, params Params) (Page, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	schema, collection, err := s.publicSchema(ctx, siteID, collectionName)
	if err != nil {
		return Page{}, err
	}
	_ = schema
	read := collection.Access.PublicRead

	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > s.cfg.MaxLimit {
		return Page{}, fmt.Errorf("%w: limit must not exceed %d", ErrInvalidPagination, s.cfg.MaxLimit)
	}
	offset := params.Offset
	if offset < 0 || offset > s.cfg.MaxOffset {
		return Page{}, fmt.Errorf("%w: offset must be between 0 and %d", ErrInvalidPagination, s.cfg.MaxOffset)
	}

	allowedFilters := toSet(read.Filterable)
	filters := make([]sitedb.Filter, 0, len(params.Filters))
	names := make([]string, 0, len(params.Filters))
	for name := range params.Filters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := allowedFilters[name]; !ok {
			return Page{}, fmt.Errorf("%w: %s", ErrUnknownFilter, name)
		}
		field, ok := collection.Fields[name]
		if !ok {
			if name == "id" {
				filters = append(filters, sitedb.Filter{Field: name, Value: params.Filters[name]})
				continue
			}
			return Page{}, fmt.Errorf("%w: %s", ErrUnknownFilter, name)
		}
		value, problem := schemacontract.ParseFilterValue(field, params.Filters[name])
		if problem != nil {
			return Page{}, fmt.Errorf("%w: %s", ErrFilterValue, name)
		}
		filters = append(filters, sitedb.Filter{Field: name, Value: value})
	}

	sortField := params.Sort
	if sortField != "" {
		if _, ok := toSet(read.Sortable)[sortField]; !ok {
			return Page{}, fmt.Errorf("%w: %s", ErrUnknownSort, sortField)
		}
	}

	fields := make([]string, 0, len(read.Fields))
	for _, name := range read.Fields {
		if name == "id" || name == "created_at" || name == "updated_at" {
			continue
		}
		if _, ok := collection.Fields[name]; !ok {
			continue
		}
		fields = append(fields, name)
	}

	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return Page{}, mapError(err)
	}
	defer handle.Release()

	query := sitedb.ListQuery{
		Filters: filters,
		Where:   read.Where,
		Sort:    sortField,
		Desc:    params.Desc,
		Limit:   limit + 1,
		Offset:  offset,
		Fields:  fields,
	}
	records, err := sitedb.List(ctx, handle.DB, collection, query)
	if err != nil {
		return Page{}, mapError(err)
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	items := make([]map[string]any, 0, len(records))
	fileIDs := make([]string, 0)
	for _, record := range records {
		items = append(items, record.Values)
		for name, value := range record.Values {
			if collection.Fields[name].Type == schemacontract.TypeFile {
				if id, ok := value.(string); ok && id != "" {
					fileIDs = append(fileIDs, id)
				}
			}
		}
	}
	publicFiles, err := s.publicFiles(ctx, handle.DB, fileIDs)
	if err != nil {
		return Page{}, err
	}
	projected := make([]map[string]any, 0, len(items))
	for _, item := range items {
		projected = append(projected, project(item, collection, read.Fields, publicFiles))
	}
	return Page{Items: projected, Pagination: Pagination{Limit: limit, Offset: offset, HasMore: hasMore}}, nil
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

	schema, collection, err := s.publicSchema(ctx, siteID, collectionName)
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

	allowedFilters := toSet(read.Filterable)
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

	fields := make([]string, 0, len(read.Fields))
	for _, name := range read.Fields {
		if name == "id" || name == "created_at" || name == "updated_at" {
			continue
		}
		if _, ok := collection.Fields[name]; !ok {
			continue
		}
		fields = append(fields, name)
	}

	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, mapError(err)
	}
	defer handle.Release()

	query := sitedb.ListQuery{
		Filters: filters,
		Where:   read.Where,
		Limit:   limit,
		AfterID: afterID,
		Fields:  fields,
	}
	records, err := sitedb.List(ctx, handle.DB, collection, query)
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
	publicFiles, err := s.publicFiles(ctx, handle.DB, fileIDs)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		out = append(out, KeysetRecord{
			ID:     record.ID,
			Values: project(record.Values, collection, read.Fields, publicFiles),
		})
	}
	return out, nil
}

// Get returns one public record, 404 when it is hidden or absent.
func (s *Service) Get(ctx context.Context, siteID, collectionName, recordID string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	_, collection, err := s.publicSchema(ctx, siteID, collectionName)
	if err != nil {
		return nil, err
	}
	read := collection.Access.PublicRead

	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, mapError(err)
	}
	defer handle.Release()

	record, err := sitedb.Get(ctx, handle.DB, collection, recordID)
	if err != nil {
		if errors.Is(err, sitedb.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, mapError(err)
	}
	// The server predicate always applies: a hidden record is indistinguishable
	// from a missing one.
	if !matchesWhere(record.Values, read.Where) {
		return nil, ErrNotFound
	}
	fileIDs := make([]string, 0)
	for name, value := range record.Values {
		if collection.Fields[name].Type == schemacontract.TypeFile {
			if id, ok := value.(string); ok && id != "" {
				fileIDs = append(fileIDs, id)
			}
		}
	}
	publicFiles, err := s.publicFiles(ctx, handle.DB, fileIDs)
	if err != nil {
		return nil, err
	}
	return project(record.Values, collection, read.Fields, publicFiles), nil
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

func (s *Service) publicFiles(ctx context.Context, db *sql.DB, ids []string) (map[string]struct{}, error) {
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
	rows, err := db.QueryContext(ctx, `SELECT id FROM _media WHERE public = 1 AND id IN (`+placeholders+`)`, args...)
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

// matchesWhere evaluates the server predicate on decoded API values.
func matchesWhere(values map[string]any, where map[string]any) bool {
	for name, expected := range where {
		actual, ok := values[name]
		if !ok {
			return false
		}
		if !equalValue(actual, expected) {
			return false
		}
	}
	return true
}

func equalValue(actual, expected any) bool {
	switch typed := expected.(type) {
	case bool:
		value, ok := actual.(bool)
		return ok && value == typed
	case string:
		value, ok := actual.(string)
		return ok && value == typed
	case float64:
		switch value := actual.(type) {
		case int64:
			return float64(value) == typed
		case float64:
			return value == typed
		}
		return false
	default:
		return false
	}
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
