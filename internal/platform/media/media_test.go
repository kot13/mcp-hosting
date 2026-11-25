package media

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/sitedb"
)

func testService(t *testing.T, now func() time.Time) *Service {
	t.Helper()
	manager, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), MaxOpen: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	service, err := New(Config{
		Manager:    manager,
		SigningKey: []byte(strings.Repeat("k", 32)),
		MaxBytes:   1024,
		QuotaBytes: 4096,
		UploadTTL:  time.Hour,
		Now:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestMIMEPolicy(t *testing.T) {
	service := testService(t, nil)
	for _, mime := range []string{"image/svg+xml", "text/html", "application/javascript", "application/xhtml+xml"} {
		if _, err := service.Prepare(t.Context(), "site_a", mime, 10, strings.Repeat("a", 64)); err == nil {
			t.Fatalf("%s accepted", mime)
		}
	}
	for _, mime := range []string{"image/png", "application/pdf", "font/woff2"} {
		if _, err := service.Prepare(t.Context(), "site_a", mime, 10, strings.Repeat("a", 64)); err != nil {
			t.Fatalf("%s rejected: %v", mime, err)
		}
	}
	if _, err := service.Prepare(t.Context(), "site_a", "image/png", 2048, strings.Repeat("a", 64)); err == nil {
		t.Fatal("size above the per-object limit accepted")
	}
	if _, err := service.Prepare(t.Context(), "site_a", "image/png", 10, "not-a-hash"); err == nil {
		t.Fatal("malformed checksum accepted")
	}
}

func TestUploadToken(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	service := testService(t, func() time.Time { return now })
	prepared, err := service.Prepare(t.Context(), "site_a", "image/png", 4, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	claim, err := service.verify(prepared.Token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claim.SiteID != "site_a" || claim.MediaID != prepared.MediaID || claim.Size != 4 {
		t.Fatalf("claim = %+v", claim)
	}

	// A token is bound to its site and media id.
	for _, forged := range []string{
		"x" + prepared.Token,
		prepared.Token + "x",
		"",
		"a.b",
	} {
		if _, err := service.verify(forged); err == nil {
			t.Fatalf("forged token %q accepted", forged)
		}
	}

	// Expired tokens are rejected.
	later := now.Add(2 * time.Hour)
	expiredService := testService(t, func() time.Time { return later })
	expiredService.cfg.SigningKey = service.cfg.SigningKey
	if _, err := expiredService.verify(prepared.Token); err == nil {
		t.Fatal("expired token accepted")
	}

	// A different installation cannot verify the token.
	other := testService(t, func() time.Time { return now })
	other.cfg.SigningKey = []byte(strings.Repeat("z", 32))
	if _, err := other.verify(prepared.Token); err == nil {
		t.Fatal("token accepted with a foreign key")
	}
}

func TestUploadChecksumAndQuota(t *testing.T) {
	service := testService(t, nil)
	body := []byte("abcd")
	digest := sha256Hex(body)
	prepared, err := service.Prepare(t.Context(), "site_a", "image/png", int64(len(body)), digest)
	if err != nil {
		t.Fatal(err)
	}
	object, err := service.Upload(t.Context(), prepared.Token, strings.NewReader("abce"))
	if err == nil {
		t.Fatalf("mismatched checksum accepted: %+v", object)
	}
	object, err = service.Upload(t.Context(), prepared.Token, strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if object.SHA256 != digest || object.Public {
		t.Fatalf("object = %+v", object)
	}
	// Repeating the same bytes is idempotent.
	again, err := service.Upload(t.Context(), prepared.Token, strings.NewReader(string(body)))
	if err != nil || again.ID != object.ID {
		t.Fatalf("idempotent upload: %+v %v", again, err)
	}

	// Public read requires the public flag.
	if _, file, err := service.Open(t.Context(), "site_a", object.ID, true); err == nil {
		_ = file.Close()
		t.Fatal("private object opened publicly")
	}
	if _, err := service.SetPublic(t.Context(), "site_a", object.ID, true); err != nil {
		t.Fatal(err)
	}
	_, file, err := service.Open(t.Context(), "site_a", object.ID, true)
	if err != nil {
		t.Fatalf("public open: %v", err)
	}
	_ = file.Close()

	// Cross-site access is not found.
	if _, err := service.Get(t.Context(), "site_b", object.ID); err == nil {
		t.Fatal("object readable from another site")
	}
}

func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
