package app

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func integrationSecretsKey(ctx context.Context, db *sql.DB, dataDir string, logger *slog.Logger) ([]byte, error) {
	path := filepath.Join(dataDir, "integration-secrets.key")
	key, err := readIntegrationSecretsKey(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}

	var hasSecrets bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM integration_secrets)`).Scan(&hasSecrets); err != nil {
		return nil, err
	}
	if err := installKeyFile(path); err != nil {
		return nil, err
	}
	if hasSecrets {
		logger.Warn("integration_secrets_key_missing",
			"message", "restore the original key before startup to recover saved integration secrets, or re-enter the values")
	}
	return readIntegrationSecretsKey(path)
}

func readIntegrationSecretsKey(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("integration secret key must be a private regular file")
	}
	key, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid integration secret key size")
	}
	return key, nil
}
