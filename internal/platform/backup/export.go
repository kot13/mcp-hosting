package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/sitedb"
)

// ExportFile is the name of the portable export.
type ExportFile struct {
	Path     string
	Checksum string
	Size     int64
}

// ExportSite writes a portable site archive: site SQLite snapshot, media,
// served releases, a records.json projection and a checksum manifest. Platform
// credentials, SMTP settings and other tenants are never included (FR-108).
func (s *Service) ExportSite(ctx context.Context, siteID, targetPath string) (Record, error) {
	return s.exportSite(ctx, siteID, targetPath, nil)
}

// ExportSiteGuarded is ExportSite with an authorization check executed while
// the site's write lock is held. A concurrent checkout therefore cannot create
// new PII between the check and the database snapshot.
func (s *Service) ExportSiteGuarded(ctx context.Context, siteID, targetPath string, guard func(context.Context) error) (Record, error) {
	return s.exportSite(ctx, siteID, targetPath, guard)
}

func (s *Service) exportSite(ctx context.Context, siteID, targetPath string, guard func(context.Context) error) (Record, error) {
	id, err := ids.New("exp")
	if err != nil {
		return Record{}, err
	}
	staging, err := os.MkdirTemp(s.cfg.DataDir, ".export-"+id+"-")
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	files := make([]FileEntry, 0, 16)
	handle, err := s.cfg.SiteDB.Acquire(ctx, siteID)
	if err != nil {
		return Record{}, err
	}
	dbPath := filepath.Join(staging, "sites", siteID, "data.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		handle.Release()
		return Record{}, err
	}
	handle.WriteMu.Lock()
	if guard != nil {
		if guardErr := guard(ctx); guardErr != nil {
			handle.WriteMu.Unlock()
			handle.Release()
			return Record{}, guardErr
		}
	}
	err = vacuumInto(ctx, handle.DB, dbPath)
	if err == nil {
		err = writeRecordsJSON(ctx, handle.DB, filepath.Join(staging, "records.json"))
	}
	handle.WriteMu.Unlock()
	handle.Release()
	if err != nil {
		return Record{}, err
	}
	for _, path := range []string{dbPath, filepath.Join(staging, "records.json")} {
		if err := appendFile(staging, path, &files); err != nil {
			return Record{}, err
		}
	}
	siteRoot := filepath.Join(s.cfg.DataDir, "sites", siteID)
	for _, subtree := range []string{"media", "deployments"} {
		if err := copyTree(filepath.Join(siteRoot, subtree), filepath.Join(staging, "sites", siteID, subtree), staging, &files); err != nil {
			return Record{}, err
		}
	}
	manifest := Manifest{
		Format: FormatVersion, Kind: "site", CreatedAt: s.cfg.Now().UTC().Format(time.RFC3339),
		SiteID: siteID, SchemaVersion: FormatVersion, Files: files,
		Metadata: ManifestMeta{CoreVersion: s.cfg.Version, Sites: 1, ExportedSite: siteID},
	}
	if targetPath == "" {
		dir := filepath.Join(s.cfg.DataDir, "exports")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Record{}, err
		}
		targetPath = filepath.Join(dir, id+".tar.gz")
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return Record{}, err
	}
	checksum, size, err := writeArchive(targetPath, manifest, staging)
	if err != nil {
		return Record{}, err
	}
	record := Record{
		ID: id, Kind: "site", State: "verified", SiteID: siteID,
		FileName: filepath.Base(targetPath), SizeBytes: size, SHA256: checksum,
		ExternalState: "disabled", CreatedAt: s.cfg.Now().UTC(),
	}
	verifiedAt := s.cfg.Now().UTC()
	record.VerifiedAt = &verifiedAt
	if err := s.cfg.Store.InsertBackup(ctx, record); err != nil {
		return Record{}, err
	}
	return record, nil
}

// writeRecordsJSON dumps every collection to a portable JSON document. Only
// business data is included; platform tables are not read.
func writeRecordsJSON(ctx context.Context, db *sql.DB, target string) error {
	var rawSchema string
	if err := db.QueryRowContext(ctx, `SELECT collections_json FROM _schema WHERE id = 1`).Scan(&rawSchema); err != nil {
		return err
	}
	var schema struct {
		Collections []struct {
			Name string `json:"name"`
		} `json:"collections"`
	}
	if err := json.Unmarshal([]byte(rawSchema), &schema); err != nil {
		return err
	}
	document := map[string]any{"schema_version": 1, "collections": map[string]any{}}
	names := make([]string, 0, len(schema.Collections))
	for _, collection := range schema.Collections {
		names = append(names, collection.Name)
	}
	sort.Strings(names)
	collections := document["collections"].(map[string]any)
	for _, name := range names {
		rows, err := db.QueryContext(ctx, `SELECT * FROM "`+escapeIdent(sitedb.TableName(name))+`"`)
		if err != nil {
			return err
		}
		columns, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			return err
		}
		items := make([]map[string]any, 0)
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for index := range values {
				pointers[index] = &values[index]
			}
			if err := rows.Scan(pointers...); err != nil {
				_ = rows.Close()
				return err
			}
			item := make(map[string]any, len(columns))
			for index, column := range columns {
				switch typed := values[index].(type) {
				case []byte:
					item[column] = string(typed)
				default:
					item[column] = typed
				}
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		collections[name] = items
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(target, encoded, 0o600)
}

func escapeIdent(name string) string {
	return strings.ReplaceAll(name, "\"", "\"\"")
}
