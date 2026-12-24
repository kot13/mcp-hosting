package integrations

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSecretStoreRequiresPrivateRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "integration-secrets.json")
	store := NewFileSecretStore(path)
	const fixture = `{"schema_version":1,"secrets":[{"site_id":"site_a","name":"fixture","value":"synthetic"}]}`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if value, err := store.Resolve(t.Context(), "site_a", "fixture", TypeTelegram); err != nil || value != "synthetic" {
		t.Fatalf("private store rejected: %v", err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if value, err := store.Resolve(t.Context(), "site_a", "fixture", TypeTelegram); value != "" || !errors.Is(err, ErrSecretUnavailable) {
		t.Fatal("group-readable secret store was accepted")
	}
	store.Path = filepath.Dir(path)
	if value, err := store.Resolve(t.Context(), "site_a", "fixture", TypeTelegram); value != "" || !errors.Is(err, ErrSecretUnavailable) {
		t.Fatal("non-regular secret store was accepted")
	}
}
