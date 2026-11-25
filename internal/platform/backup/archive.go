package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// FormatVersion is the versioned snapshot format (FR-107).
const FormatVersion = 1

// Manifest describes one snapshot and every file in it.
type Manifest struct {
	Format        int          `json:"format"`
	Kind          string       `json:"kind"`
	CreatedAt     string       `json:"created_at"`
	SiteID        string       `json:"site_id,omitempty"`
	SchemaVersion int          `json:"schema_version"`
	Files         []FileEntry  `json:"files"`
	Metadata      ManifestMeta `json:"metadata"`
}

// ManifestMeta carries non-secret installation facts.
type ManifestMeta struct {
	CoreVersion  string `json:"core_version"`
	Sites        int    `json:"sites"`
	HasPlatform  bool   `json:"has_platform"`
	ExportedSite string `json:"exported_site,omitempty"`
}

// FileEntry is one checksummed file inside the archive.
type FileEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ErrCorrupt is returned when the archive or a file does not match the manifest.
var ErrCorrupt = errors.New("backup: archive is corrupt or incomplete")

// ErrUnsafePath is returned for path traversal or absolute paths.
var ErrUnsafePath = errors.New("backup: archive contains an unsafe path")

func hashFile(filePath string) (string, int64, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

// writeArchive builds a deterministic tar.gz from root-relative files. The
// manifest is written first and is not part of files itself.
func writeArchive(outPath string, manifest Manifest, root string) (string, int64, error) {
	manifest.Files = sortedFiles(manifest.Files)
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", 0, err
	}
	file, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{
		Name: "manifest.json", Mode: 0o600, Size: int64(len(encoded)), Typeflag: tar.TypeReg,
	}); err != nil {
		_ = file.Close()
		return "", 0, err
	}
	if _, err := tarWriter.Write(encoded); err != nil {
		_ = file.Close()
		return "", 0, err
	}
	for _, entry := range manifest.Files {
		if err := addFile(tarWriter, root, entry.Path); err != nil {
			_ = file.Close()
			return "", 0, err
		}
	}
	if err := tarWriter.Close(); err != nil {
		_ = file.Close()
		return "", 0, err
	}
	if err := gzipWriter.Close(); err != nil {
		_ = file.Close()
		return "", 0, err
	}
	if err := file.Close(); err != nil {
		return "", 0, err
	}
	checksum, size, err := hashFile(outPath)
	return checksum, size, err
}

func addFile(tarWriter *tar.Writer, root, rel string) error {
	clean := filepath.Clean(rel)
	if !safeRelative(clean) {
		return ErrUnsafePath
	}
	full := filepath.Join(root, clean)
	info, err := os.Stat(full)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("backup: %s is not a regular file", rel)
	}
	header := &tar.Header{
		Name: filepath.ToSlash(clean), Mode: int64(info.Mode().Perm()),
		Size: info.Size(), ModTime: info.ModTime(), Typeflag: tar.TypeReg,
	}
	if err := tarWriter.WriteHeader(header); err != nil {
		return err
	}
	file, err := os.Open(full)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	_, err = io.Copy(tarWriter, file)
	return err
}

// extractArchive verifies every checksum and extracts into an empty target dir.
func extractArchive(archivePath, target string) (Manifest, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = file.Close() }()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: not a gzip archive", ErrCorrupt)
	}
	defer func() { _ = gzipReader.Close() }()
	reader := tar.NewReader(gzipReader)

	header, err := reader.Next()
	if err != nil || header.Name != "manifest.json" {
		return Manifest{}, fmt.Errorf("%w: manifest is missing", ErrCorrupt)
	}
	encoded, err := io.ReadAll(io.LimitReader(reader, 4<<20))
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	if err := json.Unmarshal(encoded, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("%w: manifest is invalid", ErrCorrupt)
	}
	if manifest.Format != FormatVersion {
		return Manifest{}, fmt.Errorf("backup: unsupported format %d", manifest.Format)
	}
	expected := make(map[string]FileEntry, len(manifest.Files))
	for _, entry := range manifest.Files {
		expected[path.Clean(entry.Path)] = entry
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return Manifest{}, err
	}
	seen := make(map[string]bool, len(expected))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("%w: unexpected end of archive", ErrCorrupt)
		}
		name := path.Clean(header.Name)
		if !safeRelative(name) {
			return Manifest{}, ErrUnsafePath
		}
		entry, ok := expected[name]
		if !ok {
			return Manifest{}, fmt.Errorf("%w: unexpected file %s", ErrCorrupt, name)
		}
		if header.Size != entry.Size {
			return Manifest{}, fmt.Errorf("%w: size mismatch for %s", ErrCorrupt, name)
		}
		destination := filepath.Join(target, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return Manifest{}, err
		}
		output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return Manifest{}, err
		}
		hash := sha256.New()
		if _, err := io.Copy(io.MultiWriter(output, hash), reader); err != nil {
			_ = output.Close()
			return Manifest{}, err
		}
		if err := output.Close(); err != nil {
			return Manifest{}, err
		}
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return Manifest{}, fmt.Errorf("%w: checksum mismatch for %s", ErrCorrupt, name)
		}
		seen[name] = true
	}
	if len(seen) != len(expected) {
		return Manifest{}, fmt.Errorf("%w: archive is missing files", ErrCorrupt)
	}
	return manifest, nil
}

func sortedFiles(files []FileEntry) []FileEntry {
	sorted := append([]FileEntry{}, files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return sorted
}

func safeRelative(rel string) bool {
	if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.Contains(filepath.ToSlash(rel), "/../")
}
