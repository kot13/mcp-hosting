// Package media stores immutable site media blobs with checksums, quotas and an
// explicit public flag (ADR-0020).
package media

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/sitedb"
)

// Errors.
var (
	ErrNotFound         = errors.New("media: not found")
	ErrUnsupportedType  = errors.New("media: unsupported media type")
	ErrTokenInvalid     = errors.New("media: upload token is invalid or expired")
	ErrChecksumMismatch = errors.New("media: checksum or size mismatch")
	ErrQuotaExceeded    = errors.New("media: quota exceeded")
	ErrReferenced       = errors.New("media: object is referenced by a record")
	ErrTooLarge         = errors.New("media: object is too large")
)

// Config configures the media service.
type Config struct {
	Manager    *sitedb.Manager
	SigningKey []byte
	MaxBytes   int64
	QuotaBytes int64
	UploadTTL  time.Duration
	Logger     *slog.Logger
	Now        func() time.Time
	// UploadAllowed checks whether the site still accepts management uploads.
	UploadAllowed func(context.Context, string) (bool, error)
}

// AllowedMIME lists the accepted media types. SVG and active content are absent
// on purpose.
var AllowedMIME = map[string]string{
	"image/png":       ".png",
	"image/jpeg":      ".jpg",
	"image/gif":       ".gif",
	"image/webp":      ".webp",
	"image/avif":      ".avif",
	"application/pdf": ".pdf",
	"video/mp4":       ".mp4",
	"video/webm":      ".webm",
	"audio/mpeg":      ".mp3",
	"audio/ogg":       ".ogg",
	"font/woff":       ".woff",
	"font/woff2":      ".woff2",
	"font/ttf":        ".ttf",
	"font/otf":        ".otf",
}

// BlockedMIME are actively rejected even though they are images or documents.
var BlockedMIME = map[string]struct{}{
	"image/svg+xml": {}, "text/html": {}, "application/xhtml+xml": {},
	"text/javascript": {}, "application/javascript": {}, "application/x-sh": {},
}

// Service implements media lifecycle operations.
type Service struct {
	cfg Config
}

// New creates the media service.
func New(cfg Config) (*Service, error) {
	if cfg.Manager == nil {
		return nil, errors.New("media: manager is required")
	}
	if len(cfg.SigningKey) < 32 {
		return nil, errors.New("media: signing key must be at least 32 bytes")
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 25 << 20
	}
	if cfg.QuotaBytes <= 0 {
		cfg.QuotaBytes = 1 << 30
	}
	if cfg.UploadTTL <= 0 {
		cfg.UploadTTL = time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg}, nil
}

// Object is media metadata.
type Object struct {
	ID          string     `json:"id"`
	MIME        string     `json:"mime"`
	Size        int64      `json:"size"`
	SHA256      string     `json:"sha256"`
	Public      bool       `json:"public"`
	RefCount    int        `json:"ref_count"`
	CreatedAt   time.Time  `json:"created_at"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	URL         string     `json:"url,omitempty"`
}

// Prepare validates a planned upload and issues a signed credential.
type PrepareResult struct {
	MediaID   string    `json:"media_id"`
	Token     string    `json:"upload_token"`
	UploadURL string    `json:"upload_url"`
	MaxBytes  int64     `json:"max_bytes"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Prepare registers a planned upload.
func (s *Service) Prepare(ctx context.Context, siteID, mime string, size int64, digest string) (PrepareResult, error) {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	if _, blocked := BlockedMIME[mime]; blocked {
		return PrepareResult{}, fmt.Errorf("%w: %s is not accepted (active content)", ErrUnsupportedType, mime)
	}
	if _, ok := AllowedMIME[mime]; !ok {
		return PrepareResult{}, fmt.Errorf("%w: %s", ErrUnsupportedType, mime)
	}
	if size <= 0 || size > s.cfg.MaxBytes {
		return PrepareResult{}, fmt.Errorf("%w: size must be between 1 and %d bytes", ErrTooLarge, s.cfg.MaxBytes)
	}
	if len(digest) != 64 || strings.ToLower(digest) != digest || !isHex(digest) {
		return PrepareResult{}, fmt.Errorf("media: sha256 must be 64 lowercase hex characters")
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return PrepareResult{}, err
	}
	defer handle.Release()

	used, err := s.usedBytes(ctx, handle.DB)
	if err != nil {
		return PrepareResult{}, err
	}
	if used+size > s.cfg.QuotaBytes {
		return PrepareResult{}, ErrQuotaExceeded
	}

	mediaID, err := sitedb.NewMediaID()
	if err != nil {
		return PrepareResult{}, err
	}
	expires := s.cfg.Now().UTC().Add(s.cfg.UploadTTL)
	token := s.sign(siteID, mediaID, mime, size, digest, expires)
	return PrepareResult{
		MediaID:   mediaID,
		Token:     token,
		UploadURL: "/management/v1/media-uploads/" + token,
		MaxBytes:  s.cfg.MaxBytes,
		ExpiresAt: expires,
	}, nil
}

// Upload streams bytes for a prepared media object.
func (s *Service) Upload(ctx context.Context, token string, body io.Reader) (Object, error) {
	claim, err := s.verify(token)
	if err != nil {
		return Object{}, err
	}
	if s.cfg.UploadAllowed != nil {
		if allowed, err := s.cfg.UploadAllowed(ctx, claim.SiteID); err != nil || !allowed {
			return Object{}, ErrTokenInvalid
		}
	}
	handle, err := s.acquire(ctx, claim.SiteID)
	if err != nil {
		return Object{}, err
	}
	defer handle.Release()

	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	if existing, err := s.get(ctx, handle.DB, claim.MediaID); err == nil && existing.SHA256 == claim.SHA256 {
		return existing, nil // idempotent repeat
	}

	directory := s.cfg.Manager.SiteMediaDir(claim.SiteID)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return Object{}, fmt.Errorf("media: create media directory: %w", err)
	}
	finalPath := filepath.Join(directory, claim.MediaID)
	tempFile, err := os.CreateTemp(directory, ".upload-*")
	if err != nil {
		return Object{}, fmt.Errorf("media: create temporary file: %w", err)
	}
	tempPath := tempFile.Name()
	cleanup := func() {
		_ = tempFile.Close()
		_ = os.Remove(tempPath)
	}

	hasher := sha256.New()
	limited := io.LimitReader(body, claim.Size+1)
	written, copyErr := io.Copy(io.MultiWriter(tempFile, hasher), limited)
	if copyErr != nil {
		cleanup()
		return Object{}, fmt.Errorf("media: write object: %w", copyErr)
	}
	if written != claim.Size {
		cleanup()
		return Object{}, fmt.Errorf("%w: expected %d bytes, received %d", ErrChecksumMismatch, claim.Size, written)
	}
	if err := tempFile.Sync(); err != nil {
		cleanup()
		return Object{}, fmt.Errorf("media: sync object: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempPath)
		return Object{}, fmt.Errorf("media: close object: %w", err)
	}
	if hex.EncodeToString(hasher.Sum(nil)) != claim.SHA256 {
		_ = os.Remove(tempPath)
		return Object{}, ErrChecksumMismatch
	}
	if err := os.Rename(tempPath, finalPath); err != nil {
		_ = os.Remove(tempPath)
		return Object{}, fmt.Errorf("media: finalize object: %w", err)
	}
	_ = os.Chmod(finalPath, 0o600)

	now := s.cfg.Now().UTC()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		_ = os.Remove(finalPath)
		return Object{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _media (id, mime, size, sha256, public, ref_count, created_at)
		 VALUES (?, ?, ?, ?, 0, 0, ?)
		 ON CONFLICT (id) DO UPDATE SET mime = excluded.mime, size = excluded.size, sha256 = excluded.sha256`,
		claim.MediaID, claim.MIME, claim.Size, claim.SHA256, formatTime(now)); err != nil {
		_ = os.Remove(finalPath)
		return Object{}, fmt.Errorf("media: record object: %w", err)
	}
	if err := tx.Commit(); err != nil {
		_ = os.Remove(finalPath)
		return Object{}, err
	}
	return s.Get(ctx, claim.SiteID, claim.MediaID)
}

// Get returns media metadata.
func (s *Service) Get(ctx context.Context, siteID, mediaID string) (Object, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return Object{}, err
	}
	defer handle.Release()
	return s.get(ctx, handle.DB, mediaID)
}

func (s *Service) get(ctx context.Context, db *sql.DB, mediaID string) (Object, error) {
	var object Object
	var public int
	var createdAt string
	var publishedAt sql.NullString
	err := db.QueryRowContext(ctx,
		`SELECT id, mime, size, sha256, public, ref_count, created_at, published_at FROM _media WHERE id = ?`,
		mediaID).Scan(&object.ID, &object.MIME, &object.Size, &object.SHA256, &public,
		&object.RefCount, &createdAt, &publishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, fmt.Errorf("media: read object: %w", err)
	}
	object.Public = public != 0
	object.CreatedAt, _ = time.Parse("2006-01-02T15:04:05.000Z", createdAt)
	if publishedAt.Valid {
		parsed, _ := time.Parse("2006-01-02T15:04:05.000Z", publishedAt.String)
		object.PublishedAt = &parsed
	}
	return object, nil
}

// List returns media objects of a site, newest first.
func (s *Service) List(ctx context.Context, siteID string, limit int) ([]Object, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := handle.DB.QueryContext(ctx,
		`SELECT id, mime, size, sha256, public, ref_count, created_at, published_at
		 FROM _media ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("media: list objects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Object
	for rows.Next() {
		var object Object
		var public int
		var createdAt string
		var publishedAt sql.NullString
		if err := rows.Scan(&object.ID, &object.MIME, &object.Size, &object.SHA256, &public,
			&object.RefCount, &createdAt, &publishedAt); err != nil {
			return nil, err
		}
		object.Public = public != 0
		object.CreatedAt, _ = time.Parse("2006-01-02T15:04:05.000Z", createdAt)
		if publishedAt.Valid {
			parsed, _ := time.Parse("2006-01-02T15:04:05.000Z", publishedAt.String)
			object.PublishedAt = &parsed
		}
		out = append(out, object)
	}
	return out, rows.Err()
}

// SetPublic publishes or unpublishes an object.
func (s *Service) SetPublic(ctx context.Context, siteID, mediaID string, public bool) (Object, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return Object{}, err
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	if _, err := s.get(ctx, handle.DB, mediaID); err != nil {
		return Object{}, err
	}
	now := s.cfg.Now().UTC()
	flag := 0
	if public {
		flag = 1
	}
	var publishedAt any
	if public {
		publishedAt = formatTime(now)
	}
	if _, err := handle.DB.ExecContext(ctx,
		`UPDATE _media SET public = ?, published_at = ? WHERE id = ?`, flag, publishedAt, mediaID); err != nil {
		return Object{}, fmt.Errorf("media: update visibility: %w", err)
	}
	return s.Get(ctx, siteID, mediaID)
}

// Delete removes an unreferenced object.
func (s *Service) Delete(ctx context.Context, siteID, mediaID string) error {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()

	object, err := s.get(ctx, handle.DB, mediaID)
	if err != nil {
		return err
	}
	if object.RefCount > 0 {
		return fmt.Errorf("%w: %d record(s) reference this object", ErrReferenced, object.RefCount)
	}
	if _, err := handle.DB.ExecContext(ctx, `DELETE FROM _media WHERE id = ?`, mediaID); err != nil {
		return fmt.Errorf("media: delete object: %w", err)
	}
	path := filepath.Join(s.cfg.Manager.SiteMediaDir(siteID), mediaID)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("media: remove blob: %w", err)
	}
	return nil
}

// Open returns an opened blob for public or internal serving.
func (s *Service) Open(ctx context.Context, siteID, mediaID string, requirePublic bool) (Object, *os.File, error) {
	object, err := s.Get(ctx, siteID, mediaID)
	if err != nil {
		return Object{}, nil, err
	}
	if requirePublic && !object.Public {
		return Object{}, nil, ErrNotFound
	}
	file, err := os.Open(filepath.Join(s.cfg.Manager.SiteMediaDir(siteID), mediaID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Object{}, nil, ErrNotFound
		}
		return Object{}, nil, err
	}
	return object, file, nil
}

// Reconcile removes orphan blobs and reports the number of deleted files.
func (s *Service) Reconcile(ctx context.Context, siteID string) (int, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return 0, err
	}
	defer handle.Release()

	rows, err := handle.DB.QueryContext(ctx, `SELECT id FROM _media`)
	if err != nil {
		return 0, err
	}
	known := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		known[id] = struct{}{}
	}
	_ = rows.Close()

	entries, err := os.ReadDir(s.cfg.Manager.SiteMediaDir(siteID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if _, ok := known[name]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(s.cfg.Manager.SiteMediaDir(siteID), name)); err == nil {
			removed++
		}
	}
	return removed, nil
}

func (s *Service) usedBytes(ctx context.Context, db *sql.DB) (int64, error) {
	var used sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT SUM(size) FROM _media`).Scan(&used); err != nil {
		return 0, fmt.Errorf("media: sum sizes: %w", err)
	}
	return used.Int64, nil
}

func (s *Service) acquire(ctx context.Context, siteID string) (*sitedb.Handle, error) {
	handle, err := s.cfg.Manager.Acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	return handle, nil
}

type claim struct {
	SiteID  string
	MediaID string
	MIME    string
	Size    int64
	SHA256  string
	Expires time.Time
}

func (s *Service) sign(siteID, mediaID, mime string, size int64, digest string, expires time.Time) string {
	payload := "v1|" + siteID + "|" + mediaID + "|" + mime + "|" + strconv.FormatInt(size, 10) + "|" + digest + "|" + strconv.FormatInt(expires.Unix(), 10)
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	return encoded + "." + base64.RawURLEncoding.EncodeToString(s.mac(encoded))
}

func (s *Service) mac(payload string) []byte {
	mac := hmac.New(sha256.New, s.cfg.SigningKey)
	mac.Write([]byte("media-upload|" + payload))
	return mac.Sum(nil)
}

func (s *Service) verify(token string) (claim, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return claim{}, ErrTokenInvalid
	}
	expected := s.mac(parts[0])
	actual, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(expected, actual) {
		return claim{}, ErrTokenInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return claim{}, ErrTokenInvalid
	}
	fields := strings.Split(string(decoded), "|")
	if len(fields) != 7 || fields[0] != "v1" {
		return claim{}, ErrTokenInvalid
	}
	size, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil {
		return claim{}, ErrTokenInvalid
	}
	expiresUnix, err := strconv.ParseInt(fields[6], 10, 64)
	if err != nil {
		return claim{}, ErrTokenInvalid
	}
	expires := time.Unix(expiresUnix, 0).UTC()
	if s.cfg.Now().UTC().After(expires) {
		return claim{}, ErrTokenInvalid
	}
	return claim{SiteID: fields[1], MediaID: fields[2], MIME: fields[3], Size: size, SHA256: fields[5], Expires: expires}, nil
}

func isHex(value string) bool {
	_, err := hex.DecodeString(value)
	return err == nil
}

func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
