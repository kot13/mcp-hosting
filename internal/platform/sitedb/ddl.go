package sitedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"mcp-hosting/internal/platform/schemacontract"
)

// Revision is the effective schema plus its revision metadata.
type Revision struct {
	Revision  int
	Schema    *schemacontract.Schema
	UpdatedAt string
	Source    string // source of the latest applied revision ("bundle", "management", "access", "initial")
}

// TableName returns the generated SQL table name of a collection.
func TableName(collection string) string { return "c_" + collection }

// ColumnName returns the generated SQL column name of a field.
func ColumnName(field string) string { return "f_" + field }

// SortColumnName returns the auxiliary numeric sort column of a decimal field.
func SortColumnName(field string) string { return "f_" + field + "_sort" }

// LoadRevision reads the effective schema of a site database.
// rowQuerier is satisfied by both *sql.DB and *sql.Tx, so a revision can be
// read either directly or inside a consistent read transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func LoadRevision(ctx context.Context, db rowQuerier) (Revision, error) {
	var revision int
	var encoded, updatedAt string
	err := db.QueryRowContext(ctx,
		`SELECT revision, collections_json, updated_at FROM _schema WHERE id = 1`).Scan(&revision, &encoded, &updatedAt)
	if err != nil {
		return Revision{}, fmt.Errorf("sitedb: read schema revision: %w", err)
	}
	var schema schemacontract.Schema
	if err := json.Unmarshal([]byte(encoded), &schema); err != nil {
		return Revision{}, fmt.Errorf("sitedb: decode schema: %w", err)
	}
	source := "initial"
	var lastSource sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT source FROM _revision_log ORDER BY id DESC LIMIT 1`).Scan(&lastSource); err == nil {
		source = lastSource.String
	}
	return Revision{Revision: revision, Schema: &schema, UpdatedAt: updatedAt, Source: source}, nil
}

// ApplySchemaTx migrates the database from current to desired inside the given
// transaction. All changes must be additive (ADR-0018).
func ApplySchemaTx(ctx context.Context, tx *sql.Tx, current, desired *schemacontract.Schema) error {
	diff := schemacontract.DiffSchemas(current, desired)
	if !diff.Additive() {
		for _, change := range diff.Destructive {
			return fmt.Errorf("sitedb: destructive change rejected: %s %s.%s: %s",
				change.Kind, change.Collection, change.Field, change.Detail)
		}
	}

	desiredByName := make(map[string]*schemacontract.Collection, len(desired.Collections))
	for index := range desired.Collections {
		desiredByName[desired.Collections[index].Name] = &desired.Collections[index]
	}
	currentByName := make(map[string]*schemacontract.Collection, len(current.Collections))
	for index := range current.Collections {
		currentByName[current.Collections[index].Name] = &current.Collections[index]
	}

	// New collections first so relations can reference them.
	names := make([]string, 0, len(desiredByName))
	for name := range desiredByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		target := desiredByName[name]
		if _, exists := currentByName[name]; exists {
			continue
		}
		statement, err := createTableStatement(target)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("sitedb: create collection %s: %w", name, err)
		}
		if err := createIndexes(ctx, tx, target); err != nil {
			return err
		}
	}

	for _, name := range names {
		target := desiredByName[name]
		base, exists := currentByName[name]
		if !exists {
			continue
		}
		fieldNames := make([]string, 0, len(target.Fields))
		for fieldName := range target.Fields {
			fieldNames = append(fieldNames, fieldName)
		}
		sort.Strings(fieldNames)
		for _, fieldName := range fieldNames {
			field := target.Fields[fieldName]
			existing, present := base.Fields[fieldName]
			if !present {
				column := ColumnName(fieldName)
				nullable := ""
				if field.Required {
					if len(field.Default) == 0 {
						return fmt.Errorf("sitedb: required field %s.%s needs a default", name, fieldName)
					}
					columnType, ok := sqliteType(field.Type)
					if !ok {
						return fmt.Errorf("sitedb: unsupported type %q", field.Type)
					}
					defaultSQLLiteral, err := defaultLiteral(field)
					if err != nil {
						return err
					}
					nullable = fmt.Sprintf(" NOT NULL DEFAULT %s", defaultSQLLiteral)
					_ = columnType
				}
				if _, err := tx.ExecContext(ctx,
					fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s%s`,
						quoteIdent(TableName(name)), quoteIdent(column), columnSQLType(field), nullable)); err != nil {
					return fmt.Errorf("sitedb: add column %s.%s: %w", name, fieldName, err)
				}
				if field.Type == schemacontract.TypeDecimal {
					if _, err := tx.ExecContext(ctx,
						fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s INTEGER`,
							quoteIdent(TableName(name)), quoteIdent(SortColumnName(fieldName)))); err != nil {
						return fmt.Errorf("sitedb: add decimal sort column %s.%s: %w", name, fieldName, err)
					}
				}
				if !field.Required && len(field.Default) > 0 {
					defaultSQLLiteral, err := defaultLiteral(field)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx,
						fmt.Sprintf(`UPDATE %s SET %s = %s WHERE %s IS NULL`,
							quoteIdent(TableName(name)), quoteIdent(column), defaultSQLLiteral, quoteIdent(column))); err != nil {
						return fmt.Errorf("sitedb: backfill %s.%s: %w", name, fieldName, err)
					}
				}
				_ = existing
				continue
			}
			// Index additions on existing fields.
			if field.Unique && !existing.Unique {
				var duplicates int
				if err := tx.QueryRowContext(ctx,
					fmt.Sprintf(`SELECT COUNT(*) FROM (SELECT %s FROM %s WHERE %s IS NOT NULL GROUP BY %s HAVING COUNT(*) > 1)`,
						quoteIdent(ColumnName(fieldName)), quoteIdent(TableName(name)),
						quoteIdent(ColumnName(fieldName)), quoteIdent(ColumnName(fieldName)))).Scan(&duplicates); err != nil {
					return fmt.Errorf("sitedb: check unique %s.%s: %w", name, fieldName, err)
				}
				if duplicates > 0 {
					return fmt.Errorf("%w: field %s.%s has duplicate values", ErrDuplicate, name, fieldName)
				}
			}
			if (field.Unique && !existing.Unique) || (field.Index && !existing.Index) {
				indexName := "idx_" + name + "_" + fieldName
				unique := ""
				if field.Unique {
					unique = "UNIQUE "
				}
				if _, err := tx.ExecContext(ctx,
					fmt.Sprintf(`CREATE %sINDEX IF NOT EXISTS %s ON %s (%s)`,
						unique, quoteIdent(indexName), quoteIdent(TableName(name)), quoteIdent(ColumnName(fieldName)))); err != nil {
					return fmt.Errorf("sitedb: create index %s: %w", indexName, err)
				}
			}
		}
	}
	return nil
}

func createTableStatement(collection *schemacontract.Collection) (string, error) {
	columns := []string{
		`"id" TEXT PRIMARY KEY`,
		`"created_at" TEXT NOT NULL`,
		`"updated_at" TEXT NOT NULL`,
	}
	fieldNames := make([]string, 0, len(collection.Fields))
	for name := range collection.Fields {
		fieldNames = append(fieldNames, name)
	}
	sort.Strings(fieldNames)
	for _, name := range fieldNames {
		field := collection.Fields[name]
		definition := quoteIdent(ColumnName(name)) + " " + columnSQLType(field)
		if field.Required {
			definition += " NOT NULL"
		}
		if len(field.Default) > 0 {
			literal, err := defaultLiteral(field)
			if err != nil {
				return "", err
			}
			definition += " DEFAULT " + literal
		}
		if field.Unique {
			definition += " UNIQUE"
		}
		if field.Type == schemacontract.TypeRelation {
			definition += " REFERENCES " + quoteIdent(TableName(field.Relation)) + `("id") ON DELETE RESTRICT`
		}
		if field.Type == schemacontract.TypeFile {
			definition += ` REFERENCES _media("id") ON DELETE RESTRICT`
		}
		columns = append(columns, definition)
		if field.Type == schemacontract.TypeDecimal {
			columns = append(columns, quoteIdent(SortColumnName(name))+" INTEGER")
		}
	}
	return fmt.Sprintf(`CREATE TABLE %s (%s)`, quoteIdent(TableName(collection.Name)), strings.Join(columns, ", ")), nil
}

func createIndexes(ctx context.Context, tx *sql.Tx, collection *schemacontract.Collection) error {
	for name, field := range collection.Fields {
		if !field.Index && !field.Unique {
			continue
		}
		indexName := "idx_" + collection.Name + "_" + name
		unique := ""
		if field.Unique {
			unique = "UNIQUE "
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`CREATE %sINDEX IF NOT EXISTS %s ON %s (%s)`,
				unique, quoteIdent(indexName), quoteIdent(TableName(collection.Name)), quoteIdent(ColumnName(name)))); err != nil {
			return fmt.Errorf("sitedb: create index %s: %w", indexName, err)
		}
	}
	return nil
}

func columnSQLType(field schemacontract.Field) string {
	switch field.Type {
	case schemacontract.TypeInteger, schemacontract.TypeBoolean:
		return "INTEGER"
	default:
		return "TEXT"
	}
}

func sqliteType(fieldType string) (string, bool) {
	switch fieldType {
	case schemacontract.TypeString, schemacontract.TypeText, schemacontract.TypeDecimal,
		schemacontract.TypeDatetime, schemacontract.TypeJSON, schemacontract.TypeFile,
		schemacontract.TypeRelation:
		return "TEXT", true
	case schemacontract.TypeInteger, schemacontract.TypeBoolean:
		return "INTEGER", true
	default:
		return "", false
	}
}

func defaultLiteral(field schemacontract.Field) (string, error) {
	value, ok, problem := schemacontract.DefaultValue(field)
	if problem != nil {
		return "", fmt.Errorf("sitedb: invalid default: %v", problem)
	}
	if !ok {
		return "", fmt.Errorf("sitedb: field has no default")
	}
	switch stored := value.Store.(type) {
	case nil:
		return "NULL", nil
	case int64:
		return fmt.Sprintf("%d", stored), nil
	case string:
		return quoteString(stored), nil
	case bool:
		if stored {
			return "1", nil
		}
		return "0", nil
	default:
		return "", fmt.Errorf("sitedb: unsupported default type %T", value.Store)
	}
}

func quoteString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func quoteIdent(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

// PendingJournal reports whether a schema/release transition is unfinished and,
// if so, returns the schema that is effective meanwhile: the snapshot from
// before the transition started, with the current public access policy
// re-applied per collection (see mergePendingAccess).
//
// Only the not-yet-published parts of the transition are held back. Public
// access changes are explicit, separately committed and separately audited
// revisions (ADR-0018 §4): reverting them to the pre-transition snapshot would
// resurrect a policy whose revocation was already committed, so a page could
// serve data that the operator had just withdrawn.
func PendingJournal(ctx context.Context, db rowQuerier) (*schemacontract.Schema, bool, error) {
	base, pending, err := pendingBaseSchema(ctx, db)
	if err != nil || !pending {
		return base, pending, err
	}
	current, err := LoadRevision(ctx, db)
	if err != nil {
		return nil, false, err
	}
	return mergePendingAccess(base, current.Schema), true, nil
}

// mergePendingAccess copies the current public access of every collection that
// exists in both schemas onto the base snapshot.
func mergePendingAccess(base, current *schemacontract.Schema) *schemacontract.Schema {
	if base == nil || current == nil {
		return base
	}
	merged := base.Clone()
	for index := range merged.Collections {
		if live, ok := current.Find(merged.Collections[index].Name); ok {
			merged.Collections[index].Access.PublicRead = live.Access.PublicRead
			merged.Collections[index].Access.PublicWrite = live.Access.PublicWrite
		}
	}
	return merged
}

// pendingBaseSchema returns the raw pre-transition snapshot held in the journal.
func pendingBaseSchema(ctx context.Context, db rowQuerier) (*schemacontract.Schema, bool, error) {
	var steps string
	err := db.QueryRowContext(ctx,
		`SELECT steps FROM _journal WHERE state = 'schema_applied' ORDER BY updated_at DESC LIMIT 1`).Scan(&steps)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("sitedb: read journal: %w", err)
	}
	var payload struct {
		BaseSchema json.RawMessage `json:"base_schema"`
	}
	if err := json.Unmarshal([]byte(steps), &payload); err != nil || len(payload.BaseSchema) == 0 {
		return nil, false, nil
	}
	var schema schemacontract.Schema
	if err := json.Unmarshal(payload.BaseSchema, &schema); err != nil {
		return nil, false, nil
	}
	return &schema, true, nil
}
