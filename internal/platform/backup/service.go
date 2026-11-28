// Package backup implements installation snapshots and portable exports
// (stage 006B): consistent SQLite snapshots, versioned manifests, checksums,
// retention and optional authenticated encryption.
package backup

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

// Errors of the backup service.
var (
	ErrNotFound     = errors.New("backup: not found")
	ErrTargetExists = errors.New("backup: target directory is not empty")
	ErrNoKey        = errors.New("backup: encryption key is required for external copies")
)

// Record is one stored snapshot.
type Record = model.BackupRecord

// Config configures the service.
type Config struct {
	DataDir    string
	PlatformDB *sql.DB
	SiteDB     *sitedb.Manager
	Store      sqliteStore
	// Locker serializes snapshot capture with deployment lifecycle operations.
	Locker      interface{ LockSnapshot() func() }
	Key         []byte
	ExternalDir string
	Now         func() time.Time
	Retention   int
	Version     string
	// CertDir is the CertMagic storage directory (certificates, private keys, ACME
	// account). It is captured by installation snapshots (FR-110, ADR-0030). When
	// empty, the default <DataDir>/certs is used.
	CertDir string
}

// sqliteStore is the minimal platform persistence the service needs.
type sqliteStore interface {
	InsertBackup(ctx context.Context, record Record) error
	ListBackups(ctx context.Context, limit int) ([]Record, error)
	GetBackup(ctx context.Context, id string) (Record, error)
	MarkBackupVerified(ctx context.Context, id string, now time.Time) error
	MarkBackupFailed(ctx context.Context, id, reason string) error
	DeleteBackup(ctx context.Context, id string) error
}

// Service creates and restores snapshots.
type Service struct {
	cfg Config
}

// New creates the service. The key is a base64-encoded 32-byte AES key and is
// optional for local snapshots; external copies require it.
func New(cfg Config) (*Service, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Retention <= 0 {
		cfg.Retention = 7
	}
	if cfg.DataDir == "" || cfg.PlatformDB == nil || cfg.SiteDB == nil || cfg.Store == nil {
		return nil, errors.New("backup: data dir, database and site manager are required")
	}
	return &Service{cfg: cfg}, nil
}

// DecodeKey parses a base64 32-byte key.
func DecodeKey(encoded string) ([]byte, error) {
	if strings.TrimSpace(encoded) == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(key) != 32 {
		return nil, errors.New("backup: BACKUP_KEY must be base64 of 32 bytes")
	}
	return key, nil
}

// RunScheduler creates a snapshot on every tick until the context ends. The
// default interval is 24h; failures are logged by the caller through LastError.
func (s *Service) RunScheduler(ctx context.Context, interval time.Duration, onCreate func(Record, error)) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			record, err := s.Create(ctx)
			if onCreate != nil {
				onCreate(record, err)
			}
		}
	}
}

// Create makes an installation snapshot. Site databases are captured with
// VACUUM INTO under the per-site write lock, so the copy is consistent even
// while records are being written (FR-105).
func (s *Service) Create(ctx context.Context) (Record, error) {
	var unlock func()
	if s.cfg.Locker != nil {
		unlock = s.cfg.Locker.LockSnapshot()
		defer unlock()
	}
	id, err := ids.New("bak")
	if err != nil {
		return Record{}, err
	}
	staging, err := os.MkdirTemp(s.cfg.DataDir, ".backup-"+id+"-")
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	files := make([]FileEntry, 0, 32)
	meta := ManifestMeta{CoreVersion: s.cfg.Version, HasPlatform: true}
	if err := s.snapshotPlatform(ctx, staging, &files); err != nil {
		return Record{}, err
	}
	sites, err := s.cfg.SiteDB.ListSiteIDs(ctx)
	if err != nil {
		return Record{}, err
	}
	meta.Sites = len(sites)
	for _, siteID := range sites {
		if err := s.snapshotSite(ctx, siteID, staging, &files); err != nil {
			return Record{}, err
		}
	}
	manifest := Manifest{
		Format: FormatVersion, Kind: "installation", CreatedAt: s.cfg.Now().UTC().Format(time.RFC3339),
		SchemaVersion: FormatVersion, Files: files, Metadata: meta,
	}
	backupDir := filepath.Join(s.cfg.DataDir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return Record{}, err
	}
	archivePath := filepath.Join(backupDir, id+".tar.gz")
	checksum, size, err := writeArchive(archivePath, manifest, staging)
	if err != nil {
		return Record{}, err
	}
	record := Record{
		ID: id, Kind: "installation", State: "ready", FileName: filepath.Base(archivePath),
		SizeBytes: size, SHA256: checksum, ExternalState: "disabled", CreatedAt: s.cfg.Now().UTC(),
	}
	if len(s.cfg.Key) > 0 {
		encryptedPath := archivePath + ".enc"
		if err := encryptFile(archivePath, encryptedPath, s.cfg.Key); err != nil {
			return Record{}, err
		}
		_ = os.Remove(archivePath)
		checksum, size, err = hashFile(encryptedPath)
		if err != nil {
			return Record{}, err
		}
		record.FileName = filepath.Base(encryptedPath)
		record.SizeBytes = size
		record.SHA256 = checksum
		record.Encrypted = true
		archivePath = encryptedPath
	}
	if s.cfg.ExternalDir != "" {
		if !record.Encrypted {
			record.ExternalState = "degraded"
			record.State = "ready"
		} else {
			state, err := s.copyExternal(archivePath, record)
			record.ExternalState = state
			if err != nil {
				record.LastError = err.Error()
			}
		}
	}
	if err := s.cfg.Store.InsertBackup(ctx, record); err != nil {
		return Record{}, err
	}
	s.trim(ctx, record.ID)
	return record, nil
}

func (s *Service) snapshotPlatform(ctx context.Context, staging string, files *[]FileEntry) error {
	target := filepath.Join(staging, "platform.sqlite")
	if err := vacuumInto(ctx, s.cfg.PlatformDB, target); err != nil {
		return fmt.Errorf("backup: platform snapshot: %w", err)
	}
	if err := appendFile(staging, target, files); err != nil {
		return err
	}
	// CertMagic storage (certificates, private keys, ACME account and metadata)
	// lives under CertDir (default <DataDir>/certs) and is part of the installation
	// backup so HTTPS can be restored without re-issuing (FR-110, ADR-0030).
	// copyTree is a no-op when the directory does not exist (local profile).
	certDir := s.cfg.CertDir
	if certDir == "" {
		certDir = filepath.Join(s.cfg.DataDir, "certs")
	}
	return copyTree(certDir, filepath.Join(staging, "certs"), staging, files)
}

func (s *Service) snapshotSite(ctx context.Context, siteID, staging string, files *[]FileEntry) error {
	handle, err := s.cfg.SiteDB.Acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	relDB := filepath.ToSlash(filepath.Join("sites", siteID, "data.sqlite"))
	target := filepath.Join(staging, filepath.FromSlash(relDB))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	if err := vacuumInto(ctx, handle.DB, target); err != nil {
		return fmt.Errorf("backup: site %s snapshot: %w", siteID, err)
	}
	if err := appendFile(staging, target, files); err != nil {
		return err
	}
	siteRoot := filepath.Join(s.cfg.DataDir, "sites", siteID)
	for _, subtree := range []string{"media", "deployments"} {
		source := filepath.Join(siteRoot, subtree)
		if err := copyTree(source, filepath.Join(staging, "sites", siteID, subtree), staging, files); err != nil {
			return err
		}
	}
	return nil
}

func copyTree(source, destination, staging string, files *[]FileEntry) error {
	info, err := os.Stat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := copyFile(path, target); err != nil {
			return err
		}
		return appendFile(staging, target, files)
	})
}

func copyFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func appendFile(staging, full string, files *[]FileEntry) error {
	rel, err := filepath.Rel(staging, full)
	if err != nil {
		return err
	}
	checksum, size, err := hashFile(full)
	if err != nil {
		return err
	}
	*files = append(*files, FileEntry{Path: filepath.ToSlash(rel), SHA256: checksum, Size: size})
	return nil
}

func vacuumInto(ctx context.Context, db *sql.DB, target string) error {
	quoted := "'" + strings.ReplaceAll(target, "'", "''") + "'"
	_, err := db.ExecContext(ctx, "VACUUM INTO "+quoted)
	return err
}

// Verify re-reads the archive and every checksum.
func (s *Service) Verify(ctx context.Context, id string) error {
	record, err := s.cfg.Store.GetBackup(ctx, id)
	if err != nil {
		return err
	}
	path, err := s.archivePath(record)
	if err != nil {
		return err
	}
	if record.Encrypted {
		plain, err := s.decryptToTemp(path)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(plain) }()
		target, err := os.MkdirTemp("", "mch-verify-"+id+"-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(target) }()
		_, err = extractArchive(plain, target)
		return err
	}
	checksum, _, err := hashFile(path)
	if err != nil {
		return err
	}
	if checksum != record.SHA256 {
		_ = s.cfg.Store.MarkBackupFailed(ctx, id, "checksum mismatch")
		return ErrCorrupt
	}
	return s.cfg.Store.MarkBackupVerified(ctx, id, s.cfg.Now().UTC())
}

// List returns recent installation snapshots.
func (s *Service) List(ctx context.Context, limit int) ([]Record, error) {
	return s.cfg.Store.ListBackups(ctx, limit)
}

// Get returns one snapshot.
func (s *Service) Get(ctx context.Context, id string) (Record, error) {
	return s.cfg.Store.GetBackup(ctx, id)
}

// RestoreToDirectory verifies a snapshot and extracts it into an empty target
// data directory; the caller opens a new installation on that directory.
func (s *Service) RestoreToDirectory(ctx context.Context, id, target string) (Manifest, error) {
	record, err := s.cfg.Store.GetBackup(ctx, id)
	if err != nil {
		return Manifest{}, err
	}
	path, err := s.archivePath(record)
	if err != nil {
		return Manifest{}, err
	}
	if record.Encrypted {
		plain, err := s.decryptToTemp(path)
		if err != nil {
			return Manifest{}, err
		}
		defer func() { _ = os.Remove(plain) }()
		path = plain
	}
	if entries, err := os.ReadDir(target); err == nil && len(entries) > 0 {
		return Manifest{}, ErrTargetExists
	}
	manifest, err := extractArchive(path, target)
	if err != nil {
		return Manifest{}, err
	}
	// Restored installations must not re-send notifications for events that were
	// pending when the snapshot was taken (FR-105, FR-109).
	if err := suppressRestoredOutbox(ctx, target, s.cfg.Now().UTC()); err != nil {
		return Manifest{}, err
	}
	if err := s.cfg.Store.MarkBackupVerified(ctx, record.ID, s.cfg.Now().UTC()); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// suppressRestoredOutbox disables pending notification events in the restored
// site databases so recovery never re-sends historical form emails.
func suppressRestoredOutbox(ctx context.Context, dataDir string, now time.Time) error {
	if _, err := os.Stat(filepath.Join(dataDir, "sites")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	manager, err := sitedb.NewManager(sitedb.Options{DataDir: dataDir})
	if err != nil {
		return fmt.Errorf("backup: open restored sites: %w", err)
	}
	defer func() { _ = manager.Close() }()
	siteIDs, err := manager.ListSiteIDs(ctx)
	if err != nil {
		return err
	}
	for _, siteID := range siteIDs {
		handle, err := manager.Acquire(ctx, siteID)
		if err != nil {
			return err
		}
		if _, err := sitedb.DisablePendingOutbox(ctx, handle.DB, now); err != nil {
			handle.Release()
			return err
		}
		handle.Release()
	}
	return nil
}

// RestoreArchive verifies and extracts a snapshot directly from a file, without
// reading the source Platform DB. It is the disaster-recovery path: the operator
// needs only the external archive and BACKUP_KEY (FR-109, FR-143).
func RestoreArchive(ctx context.Context, archivePath, target string, key []byte, now time.Time) (Manifest, error) {
	if entries, err := os.ReadDir(target); err == nil && len(entries) > 0 {
		return Manifest{}, ErrTargetExists
	}
	path := archivePath
	if isEncrypted(archivePath) {
		if len(key) == 0 {
			return Manifest{}, ErrNoKey
		}
		plain, err := decryptToTemp(archivePath, key)
		if err != nil {
			return Manifest{}, err
		}
		defer func() { _ = os.Remove(plain) }()
		path = plain
	}
	manifest, err := extractArchive(path, target)
	if err != nil {
		return Manifest{}, err
	}
	if err := suppressRestoredOutbox(ctx, target, now); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func isEncrypted(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	magic := make([]byte, 6)
	if _, err := io.ReadFull(file, magic); err != nil {
		return false
	}
	return string(magic) == "MCHBK1"
}

// archivePath resolves a record only within the directory for its kind.
func (s *Service) archivePath(record Record) (string, error) {
	name := record.FileName
	if !filepath.IsLocal(name) || name != filepath.Base(name) {
		return "", ErrCorrupt
	}
	switch record.Kind {
	case "site":
		return filepath.Join(s.cfg.DataDir, "exports", name), nil
	case "installation":
		expected := record.ID + ".tar.gz"
		if record.Encrypted {
			expected += ".enc"
		}
		if name == expected {
			return filepath.Join(s.cfg.DataDir, "backups", name), nil
		}
	}
	return "", ErrCorrupt
}

func (s *Service) copyExternal(archivePath string, record Record) (string, error) {
	if err := os.MkdirAll(s.cfg.ExternalDir, 0o700); err != nil {
		return "failed", err
	}
	destination := filepath.Join(s.cfg.ExternalDir, record.FileName)
	if err := copyFile(archivePath, destination); err != nil {
		return "failed", err
	}
	checksum, _, err := hashFile(destination)
	if err != nil || checksum != record.SHA256 {
		return "failed", ErrCorrupt
	}
	return "verified", nil
}

func (s *Service) trim(ctx context.Context, keepID string) {
	records, err := s.cfg.Store.ListBackups(ctx, 1000)
	if err != nil {
		return
	}
	// Protect the newest externally verified copy regardless of retention: it is
	// the only artifact that survives losing this server.
	protected := keepID
	for _, record := range records {
		if record.ExternalState == "verified" {
			protected = record.ID
			break
		}
	}
	for index, record := range records {
		if index < s.cfg.Retention || record.ID == protected {
			continue
		}
		if record.Kind != "installation" || (record.State != "verified" && record.State != "ready") {
			continue
		}
		path, err := s.archivePath(record)
		if err != nil {
			continue
		}
		_ = os.Remove(path)
		if s.cfg.ExternalDir != "" {
			_ = os.Remove(filepath.Join(s.cfg.ExternalDir, record.FileName))
		}
		_ = s.cfg.Store.DeleteBackup(ctx, record.ID)
	}
}

func encryptFile(source, destination string, key []byte) error {
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	if _, err := out.Write([]byte("MCHBK1")); err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	if _, err := out.Write(nonce); err != nil {
		return err
	}
	writer := &gcmWriter{writer: out, gcm: gcm, nonce: nonce}
	buffer := make([]byte, 64<<10)
	for {
		read, readErr := in.Read(buffer)
		if read > 0 {
			if err := writer.Write(buffer[:read]); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	return writer.Close()
}

type gcmWriter struct {
	writer io.Writer
	gcm    cipher.AEAD
	nonce  []byte
}

func (w *gcmWriter) Write(plain []byte) error {
	sealed := w.gcm.Seal(nil, w.nonce, plain, nil)
	increment(w.nonce)
	_, err := w.writer.Write(sealed)
	return err
}

func (w *gcmWriter) Close() error { return nil }

func increment(nonce []byte) {
	for index := len(nonce) - 1; index >= 0; index-- {
		nonce[index]++
		if nonce[index] != 0 {
			return
		}
	}
}

func (s *Service) decryptToTemp(source string) (string, error) {
	return decryptToTemp(source, s.cfg.Key)
}

func decryptToTemp(source string, key []byte) (string, error) {
	if len(key) == 0 {
		return "", ErrNoKey
	}
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	magic := make([]byte, 6)
	if _, err := io.ReadFull(in, magic); err != nil || string(magic) != "MCHBK1" {
		return "", fmt.Errorf("%w: not an encrypted snapshot", ErrCorrupt)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(in, nonce); err != nil {
		return "", ErrCorrupt
	}
	out, err := os.CreateTemp("", "mch-restore-*.tar.gz")
	if err != nil {
		return "", err
	}
	writer := io.MultiWriter(out)
	for {
		chunk := make([]byte, 64<<10+gcm.Overhead())
		read, readErr := in.Read(chunk)
		if read > 0 {
			plain, openErr := gcm.Open(nil, nonce, chunk[:read], nil)
			if openErr != nil {
				_ = out.Close()
				_ = os.Remove(out.Name())
				return "", fmt.Errorf("%w: decryption failed (wrong key or corruption)", ErrCorrupt)
			}
			increment(nonce)
			if _, err := writer.Write(plain); err != nil {
				_ = out.Close()
				return "", err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = out.Close()
			return "", readErr
		}
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return out.Name(), nil
}

// Export writes a portable site archive (data, media, releases and records) with
// no credentials or platform secrets (FR-108).
var _ = json.Marshal
