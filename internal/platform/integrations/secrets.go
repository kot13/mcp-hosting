package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"golang.org/x/sys/unix"
)

// ErrSecretUnavailable means no value is bound for this site and name.
var ErrSecretUnavailable = errors.New("integrations: secret is unavailable")

// SecretResolver resolves a site-scoped secret reference at delivery time.
// Implementations must never log or persist the returned value.
type SecretResolver interface {
	Resolve(ctx context.Context, siteID, name, kind string) (string, error)
}

// SecretFile is the operator-owned, site-scoped secret store format. It lives
// outside Website Bundles and outside site databases; the file path is chosen
// by the installation, not by a bundle.
type SecretFile struct {
	SchemaVersion int           `json:"schema_version"`
	Secrets       []SecretEntry `json:"secrets"`
}

// SecretEntry binds a value to exactly one site and reference name.
type SecretEntry struct {
	SiteID string `json:"site_id"`
	Name   string `json:"name"`
	Value  string `json:"value"`
}

// FileSecretStore reads the operator secret file for every resolution. This
// makes rotation apply to the next attempt without republishing a site.
type FileSecretStore struct {
	Path string
}

// NewFileSecretStore returns a store backed by an operator-managed JSON file.
func NewFileSecretStore(path string) *FileSecretStore { return &FileSecretStore{Path: path} }

var secretSitePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Resolve returns the value bound to (siteID, name). A missing or malformed
// file is reported as an unavailable secret without exposing file contents.
func (s *FileSecretStore) Resolve(ctx context.Context, siteID, name, _ string) (string, error) {
	if s == nil || s.Path == "" || siteID == "" || name == "" || !secretNameReg.MatchString(name) {
		return "", ErrSecretUnavailable
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	default:
	}
	// Nonblocking open lets us reject non-regular files using metadata from
	// the same descriptor that would be read. Atomic rotation remains valid.
	file, err := os.OpenFile(s.Path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", ErrSecretUnavailable
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", ErrSecretUnavailable
	}
	body, err := io.ReadAll(file)
	if err != nil {
		return "", ErrSecretUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var document SecretFile
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return "", fmt.Errorf("integrations: secret store is invalid")
	}
	if document.SchemaVersion != 1 || document.Secrets == nil {
		return "", fmt.Errorf("integrations: secret store is invalid")
	}
	seen := map[string]struct{}{}
	var found string
	for _, entry := range document.Secrets {
		if !secretSitePattern.MatchString(entry.SiteID) || !secretNameReg.MatchString(entry.Name) || entry.Value == "" {
			return "", fmt.Errorf("integrations: secret store is invalid")
		}
		key := entry.SiteID + "\x00" + entry.Name
		if _, duplicate := seen[key]; duplicate {
			return "", fmt.Errorf("integrations: secret store has duplicate bindings")
		}
		seen[key] = struct{}{}
		if entry.SiteID == siteID && entry.Name == name {
			found = entry.Value
		}
	}
	if found == "" {
		return "", ErrSecretUnavailable
	}
	return found, nil
}
