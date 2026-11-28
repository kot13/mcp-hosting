package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// The key lives outside the registry so a database copy alone cannot recreate
// an invitation. Install a complete file atomically when Core and CLI start
// together.
func invitationSigningKey(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, "account-invite.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := installInvitationKey(dataDir, path); err != nil {
			return nil, err
		}
		key, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid invitation signing key")
	}
	return key, nil
}

func installInvitationKey(dataDir, path string) error {
	file, err := os.CreateTemp(dataDir, ".account-invite-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(randomKey())
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	err = os.Link(file.Name(), path)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	return err
}
