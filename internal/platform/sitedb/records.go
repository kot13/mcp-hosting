package sitedb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/schemacontract"
)

// Record is one stored row in its API representation.
type Record struct {
	ID        string         `json:"id"`
	Values    map[string]any `json:"values"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// API renders the record as a flat JSON object (system fields + values).
func (r Record) API() map[string]any {
	out := make(map[string]any, len(r.Values)+3)
	out["id"] = r.ID
	out["created_at"] = r.CreatedAt.UTC().Format(time.RFC3339Nano)
	out["updated_at"] = r.UpdatedAt.UTC().Format(time.RFC3339Nano)
	for key, value := range r.Values {
		out[key] = value
	}
	return out
}

// Filter is one equality constraint on a stored column.
type Filter struct {
	Field string
	Value any
}

// ListQuery describes a record listing.
type ListQuery struct {
	Filters []Filter
	Where   map[string]json.RawMessage
	Sort    string
	Desc    bool
	Limit   int
	Offset  int
	Fields  []string // projection; nil means all schema fields
	// AfterID enables stable keyset pagination: only rows with id greater than
	// AfterID (in byte order) are returned, ordered by id ascending. It takes
	// precedence over Sort/Desc/Offset so a sitemap iterator stays stable under
	// concurrent writes (FR-258).
	AfterID string
	Budget  *ReadBudget
}

// ReadBudget bounds raw projection data before returning it to the caller.
type ReadBudget struct {
	Remaining int
}

var ErrReadBudget = errors.New("sitedb: read byte budget exceeded")

// ErrInvalidPredicate means the stored access policy cannot be enforced.
var ErrInvalidPredicate = errors.New("sitedb: invalid access predicate")

// ErrValidation marks a record-level validation problem.
type ErrValidation struct {
	Code    string
	Field   string
	Message string
}

func (e *ErrValidation) Error() string {
	if e.Field != "" {
		return e.Code + " (" + e.Field + "): " + e.Message
	}
	return e.Code + ": " + e.Message
}

func validation(code, field, message string) *ErrValidation {
	return &ErrValidation{Code: code, Field: field, Message: message}
}

// UpsertInput is one record write.
type UpsertInput struct {
	ID     string
	Fields map[string]json.RawMessage
	// CreateOnly rejects an update of an existing record.
	CreateOnly bool
	// ReplaceMissing replaces omitted fields with their default or null.
	ReplaceMissing bool
}

// FindUpsertID resolves a schema-validated unique key within the write
// transaction. Unmatched values get a new ID from Upsert.
func FindUpsertID(ctx context.Context, tx *sql.Tx, collection *schemacontract.Collection, matchField, explicitID string, raw json.RawMessage, seen map[any]struct{}) (string, error) {
	if explicitID != "" {
		return "", validation("invalid_match_field", "id", "omit id when matching by a unique field")
	}
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", validation("field_required", matchField, "unique match value is required")
	}
	value, problem := schemacontract.CoerceValue(collection.Fields[matchField], raw)
	if problem != nil {
		return "", validation(problem.Code, matchField, problem.Message)
	}
	if _, duplicate := seen[value.Store]; duplicate {
		return "", validation("duplicate_match_value", matchField, "unique match value repeats in this batch")
	}
	seen[value.Store] = struct{}{}
	var id string
	err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE %s = ?`,
		quoteIdent(TableName(collection.Name)), quoteIdent(ColumnName(matchField))), value.Store).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Upsert validates and writes one record. It must run inside a transaction.
func Upsert(ctx context.Context, tx *sql.Tx, collection *schemacontract.Collection, input UpsertInput, now time.Time) (Record, error) {
	if len(input.Fields) == 0 && input.ID == "" {
		return Record{}, validation("empty_record", "", "record must contain at least one field")
	}
	stored := make(map[string]any, len(input.Fields))
	sortKeys := make(map[string]any)
	for name, raw := range input.Fields {
		field, ok := collection.Fields[name]
		if !ok {
			return Record{}, validation("unknown_field", name, "field is not declared in the collection schema")
		}
		value, problem := schemacontract.CoerceValue(field, raw)
		if problem != nil {
			return Record{}, validation(problem.Code, name, problem.Message)
		}
		stored[name] = value.Store
		if field.Type == schemacontract.TypeDecimal {
			sortKeys[name] = value.Sort
		}
	}

	recordID := input.ID
	exists := false
	if recordID != "" {
		_, err := getRecordTx(ctx, tx, collection, recordID)
		switch {
		case err == nil:
			exists = true
			if input.CreateOnly {
				return Record{}, validation("record_exists", "id", "a record with this id already exists")
			}
		case errors.Is(err, ErrNotFound):
			exists = false
		default:
			return Record{}, err
		}
	}

	if !exists {
		if recordID == "" {
			generated, err := NewRecordID()
			if err != nil {
				return Record{}, err
			}
			recordID = generated
		}
		if err := applyCreateDefaults(collection, stored, sortKeys); err != nil {
			return Record{}, err
		}
		for name, field := range collection.Fields {
			if field.Required {
				if value, ok := stored[name]; !ok || value == nil {
					return Record{}, validation("field_required", name, "required field is missing")
				}
			}
		}
		timestamp := formatTime(now)
		columns := []string{"id", "created_at", "updated_at"}
		values := []any{recordID, timestamp, timestamp}
		names := make([]string, 0, len(stored))
		for name := range stored {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			columns = append(columns, ColumnName(name))
			values = append(values, stored[name])
			if collection.Fields[name].Type == schemacontract.TypeDecimal {
				columns = append(columns, SortColumnName(name))
				values = append(values, sortKeys[name])
			}
		}
		placeholders := make([]string, len(columns))
		for index := range placeholders {
			placeholders[index] = "?"
		}
		statement := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`,
			quoteIdent(TableName(collection.Name)), strings.Join(quotedColumns(columns), ", "), strings.Join(placeholders, ", "))
		if _, err := tx.ExecContext(ctx, statement, values...); err != nil {
			return Record{}, translateSQLError(err)
		}
		return getRecordTx(ctx, tx, collection, recordID)
	}

	if input.ReplaceMissing {
		if err := applyCreateDefaults(collection, stored, sortKeys); err != nil {
			return Record{}, err
		}
		for name := range collection.Fields {
			if _, provided := stored[name]; !provided {
				stored[name] = nil
			}
		}
	}
	// Required fields must not be nulled by an update.
	for name, field := range collection.Fields {
		if !field.Required {
			continue
		}
		if value, ok := stored[name]; ok && value == nil {
			return Record{}, validation("field_required", name, "required field cannot be set to null")
		}
	}
	names := make([]string, 0, len(stored))
	for name := range stored {
		names = append(names, name)
	}
	sort.Strings(names)
	assignments := make([]string, 0, len(names)+1)
	values := make([]any, 0, len(names)+2)
	for _, name := range names {
		assignments = append(assignments, quoteIdent(ColumnName(name))+" = ?")
		values = append(values, stored[name])
		if collection.Fields[name].Type == schemacontract.TypeDecimal {
			assignments = append(assignments, quoteIdent(SortColumnName(name))+" = ?")
			values = append(values, sortKeys[name])
		}
	}
	assignments = append(assignments, `"updated_at" = ?`)
	values = append(values, formatTime(now))
	values = append(values, recordID)
	statement := fmt.Sprintf(`UPDATE %s SET %s WHERE "id" = ?`,
		quoteIdent(TableName(collection.Name)), strings.Join(assignments, ", "))
	if _, err := tx.ExecContext(ctx, statement, values...); err != nil {
		return Record{}, translateSQLError(err)
	}
	return getRecordTx(ctx, tx, collection, recordID)
}

func applyCreateDefaults(collection *schemacontract.Collection, stored map[string]any, sortKeys map[string]any) error {
	names := make([]string, 0, len(collection.Fields))
	for name := range collection.Fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, provided := stored[name]; provided {
			continue
		}
		field := collection.Fields[name]
		value, ok, problem := schemacontract.DefaultValue(field)
		if problem != nil {
			return validation("invalid_default", name, problem.Message)
		}
		if !ok {
			continue
		}
		stored[name] = value.Store
		if field.Type == schemacontract.TypeDecimal {
			sortKeys[name] = value.Sort
		}
	}
	return nil
}

// Delete removes one record, refusing when referenced by a relation.
func Delete(ctx context.Context, tx *sql.Tx, collection *schemacontract.Collection, recordID string) error {
	if _, err := getRecordTx(ctx, tx, collection, recordID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE "id" = ?`, quoteIdent(TableName(collection.Name))), recordID); err != nil {
		return translateSQLError(err)
	}
	return nil
}

// Get loads one record.
func Get(ctx context.Context, q queryer, collection *schemacontract.Collection, recordID string) (Record, error) {
	return getRecordTx(ctx, q, collection, recordID)
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func getRecordTx(ctx context.Context, q queryer, collection *schemacontract.Collection, recordID string) (Record, error) {
	columns := []string{`"id"`, `"created_at"`, `"updated_at"`}
	fieldNames := make([]string, 0, len(collection.Fields))
	for name := range collection.Fields {
		fieldNames = append(fieldNames, name)
	}
	sort.Strings(fieldNames)
	for _, name := range fieldNames {
		columns = append(columns, quoteIdent(ColumnName(name)))
	}
	statement := fmt.Sprintf(`SELECT %s FROM %s WHERE "id" = ?`,
		strings.Join(columns, ", "), quoteIdent(TableName(collection.Name)))
	row := q.QueryRowContext(ctx, statement, recordID)
	record, err := scanRecord(row.Scan, collection, fieldNames)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Record{}, ErrNotFound
		}
		return Record{}, err
	}
	return record, nil
}

func scanRecord(scan func(...any) error, collection *schemacontract.Collection, fieldNames []string) (Record, error) {
	rawValues := make([]any, len(fieldNames))
	destinations := make([]any, 0, 3+len(fieldNames))
	var id, createdAt, updatedAt string
	destinations = append(destinations, &id, &createdAt, &updatedAt)
	for index := range rawValues {
		destinations = append(destinations, &rawValues[index])
	}
	if err := scan(destinations...); err != nil {
		return Record{}, err
	}
	created, err := parseTime(createdAt)
	if err != nil {
		return Record{}, err
	}
	updated, err := parseTime(updatedAt)
	if err != nil {
		return Record{}, err
	}
	values := make(map[string]any, len(fieldNames))
	for index, name := range fieldNames {
		values[name] = decodeStored(collection.Fields[name], rawValues[index])
	}
	return Record{ID: id, Values: values, CreatedAt: created, UpdatedAt: updated}, nil
}

// decodeStored converts a stored SQLite value to its API representation.
func decodeStored(field schemacontract.Field, raw any) any {
	switch stored := raw.(type) {
	case nil:
		return nil
	case int64:
		if field.Type == schemacontract.TypeBoolean {
			return stored != 0
		}
		return stored
	case float64:
		return stored
	case string:
		switch field.Type {
		case schemacontract.TypeJSON:
			var decoded any
			if err := json.Unmarshal([]byte(stored), &decoded); err != nil {
				return nil
			}
			return decoded
		default:
			return stored
		}
	case []byte:
		return decodeStored(field, string(stored))
	default:
		return stored
	}
}

// List returns records matching the query with a stable order.
func List(ctx context.Context, q queryer, collection *schemacontract.Collection, query ListQuery) ([]Record, error) {
	fields := query.Fields
	if fields == nil {
		for name := range collection.Fields {
			fields = append(fields, name)
		}
	}
	sort.Strings(fields)

	columns := []string{`"id"`, `"created_at"`, `"updated_at"`}
	for _, name := range fields {
		if _, ok := collection.Fields[name]; !ok && name != "id" {
			continue
		}
		if name == "id" {
			continue
		}
		columns = append(columns, quoteIdent(ColumnName(name)))
	}

	if query.Budget != nil {
		if query.Budget.Remaining <= 0 {
			return nil, ErrReadBudget
		}
		// SQLite reports byte length without copying the projected values to Go.
		// Replace all columns of an oversized row so the driver never scans them.
		sizes := make([]string, 0, len(columns))
		for _, column := range columns {
			sizes = append(sizes, "coalesce(length(cast("+column+" as blob)), 0)")
		}
		size := strings.Join(sizes, " + ")
		sizeLimit := strconv.Itoa(query.Budget.Remaining)
		for i, column := range columns {
			columns[i] = "CASE WHEN (" + size + ") <= " + sizeLimit + " THEN " + column + " END"
		}
		columns = append(columns, size)
	}

	var conditions []string
	var args []any
	for _, filter := range query.Filters {
		column := quoteIdent(ColumnName(filter.Field))
		if filter.Field == "id" {
			column = `"id"`
		} else if _, ok := collection.Fields[filter.Field]; !ok {
			continue
		}
		if filter.Value == nil {
			conditions = append(conditions, column+" IS NULL")
			continue
		}
		conditions = append(conditions, column+" = ?")
		args = append(args, filter.Value)
	}
	for name, value := range query.Where {
		field, ok := collection.Fields[name]
		column := quoteIdent(ColumnName(name))
		if name == "id" {
			field = schemacontract.Field{Type: schemacontract.TypeString}
			column = `"id"`
		} else if !ok {
			return nil, ErrInvalidPredicate
		}
		coerced, err := coerceWhereValue(field, value)
		if err != nil {
			return nil, err
		}
		if coerced == nil {
			conditions = append(conditions, column+" IS NULL")
			continue
		}
		conditions = append(conditions, column+" = ?")
		args = append(args, coerced)
	}

	orderBy := `"id" ASC`
	offset := query.Offset
	if query.AfterID != "" {
		// Keyset pagination: stable id ordering, no offset, cursor as a lower bound.
		conditions = append(conditions, `"id" > ?`)
		args = append(args, query.AfterID)
		orderBy = `"id" ASC`
		offset = 0
	} else if query.Sort != "" {
		field, ok := collection.Fields[query.Sort]
		if ok {
			column := quoteIdent(ColumnName(query.Sort))
			if field.Type == schemacontract.TypeDecimal {
				column = quoteIdent(SortColumnName(query.Sort))
			}
			direction := "ASC"
			if query.Desc {
				direction = "DESC"
			}
			orderBy = fmt.Sprintf("(%s IS NULL) DESC, %s %s, \"id\" ASC", column, column, direction)
		}
	}

	statement := fmt.Sprintf(`SELECT %s FROM %s`, strings.Join(columns, ", "), quoteIdent(TableName(collection.Name)))
	if len(conditions) > 0 {
		statement += " WHERE " + strings.Join(conditions, " AND ")
	}
	statement += " ORDER BY " + orderBy + " LIMIT ? OFFSET ?"
	args = append(args, query.Limit, offset)

	rows, err := q.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, translateSQLError(err)
	}
	defer func() { _ = rows.Close() }()

	records := make([]Record, 0, query.Limit)
	for rows.Next() {
		scan := rows.Scan
		if query.Budget != nil {
			scan = func(destinations ...any) error {
				var size int
				// IDs and timestamps can be NULL when the projection is over budget.
				var id, created, updated sql.NullString
				err := rows.Scan(append([]any{&id, &created, &updated}, append(destinations[3:], &size)...)...)
				if err != nil {
					return err
				}
				if size > query.Budget.Remaining {
					return ErrReadBudget
				}
				query.Budget.Remaining -= size
				*destinations[0].(*string) = id.String
				*destinations[1].(*string) = created.String
				*destinations[2].(*string) = updated.String
				return nil
			}
		}
		record, err := scanRecord(scan, collection, fields)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, translateSQLError(err)
	}
	return records, nil
}

func coerceWhereValue(field schemacontract.Field, raw json.RawMessage) (any, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		parsed, problem := schemacontract.ParseFilterValue(field, text)
		if problem != nil {
			return nil, ErrInvalidPredicate
		}
		return parsed, nil
	}
	switch field.Type {
	case schemacontract.TypeInteger, schemacontract.TypeDecimal:
		// Older policies may contain JSON numbers encoded in scientific notation.
		// Normalize them exactly before applying the field's fixed-scale rules.
		scale := 0
		if field.Type == schemacontract.TypeDecimal {
			scale = schemacontract.DecimalScale(field)
		}
		raw = normalizePredicateNumber(raw, scale)
		fallthrough
	case schemacontract.TypeBoolean:
		coerced, problem := schemacontract.CoerceValue(field, raw)
		if problem == nil {
			return coerced.Store, nil
		}
	}
	return nil, ErrInvalidPredicate
}

func normalizePredicateNumber(raw json.RawMessage, scale int) json.RawMessage {
	var number json.Number
	const maxDigits = 128 // Well above the size of a stored integer or fixed-scale decimal.
	if len(raw) > maxDigits || json.Unmarshal(raw, &number) != nil {
		return raw
	}
	input := number.String()
	if index := strings.IndexAny(input, "eE"); index >= 0 {
		exponent, err := strconv.Atoi(input[index+1:])
		if err != nil || exponent < -maxDigits || exponent > maxDigits {
			return raw
		}
	}
	value, ok := new(big.Rat).SetString(input)
	if !ok {
		return raw
	}
	normalized := value.FloatString(scale)
	roundTrip, _ := new(big.Rat).SetString(normalized)
	if value.Cmp(roundTrip) != 0 {
		return raw
	}
	return json.RawMessage(normalized)
}

// Count returns the number of records in a collection.
func Count(ctx context.Context, q queryer, collection *schemacontract.Collection) (int, error) {
	var total int
	if err := q.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM %s`, quoteIdent(TableName(collection.Name)))).Scan(&total); err != nil {
		return 0, translateSQLError(err)
	}
	return total, nil
}

// RefreshMediaRefCounts recomputes _media.ref_count from file fields.
func RefreshMediaRefCounts(ctx context.Context, tx *sql.Tx, schema *schemacontract.Schema) error {
	if _, err := tx.ExecContext(ctx, `UPDATE _media SET ref_count = 0`); err != nil {
		return fmt.Errorf("sitedb: reset media ref counts: %w", err)
	}
	for _, collection := range schema.Collections {
		for name, field := range collection.Fields {
			if field.Type != schemacontract.TypeFile {
				continue
			}
			statement := fmt.Sprintf(
				`UPDATE _media SET ref_count = ref_count + (SELECT COUNT(*) FROM %s WHERE %s = _media.id)`,
				quoteIdent(TableName(collection.Name)), quoteIdent(ColumnName(name)))
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("sitedb: recount media for %s.%s: %w", collection.Name, name, err)
			}
		}
	}
	return nil
}

// translateSQLError maps SQLite constraint errors to typed errors.
func translateSQLError(err error) error {
	if err == nil {
		return nil
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() {
		case 19, 2067, 1555, 787, 1811:
			message := err.Error()
			switch {
			case strings.Contains(message, "UNIQUE"):
				return fmt.Errorf("%w: %s", ErrDuplicate, message)
			case strings.Contains(message, "FOREIGN KEY"):
				return fmt.Errorf("%w: %s", ErrForeignKey, message)
			default:
				return fmt.Errorf("%w: %s", ErrDuplicate, message)
			}
		}
	}
	return err
}

func quotedColumns(columns []string) []string {
	out := make([]string, len(columns))
	for index, column := range columns {
		if column == "id" || column == "created_at" || column == "updated_at" {
			out[index] = `"` + column + `"`
			continue
		}
		out[index] = quoteIdent(column)
	}
	return out
}
