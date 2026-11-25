package preview

import (
	"strings"
	"testing"
	"time"
)

func TestIssueAndVerify(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	key := []byte(strings.Repeat("k", 32))
	signer, err := NewSigner(key, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	token, expires, err := signer.Issue("site_abc", "dep_def", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !expires.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("expires = %v", expires)
	}
	verified, err := signer.Verify(token)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.SiteID != "site_abc" || verified.DeploymentID != "dep_def" || !verified.ExpiresAt.Equal(expires) {
		t.Fatalf("verified = %+v", verified)
	}

	// Expired capabilities are rejected.
	later, _ := NewSigner(key, func() time.Time { return now.Add(11 * time.Minute) })
	if _, err := later.Verify(token); err != ErrInvalidToken {
		t.Fatalf("expired token error = %v", err)
	}

	// Any tampering invalidates the token.
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		t.Fatalf("token format: %q", token)
	}
	for _, forged := range []string{
		"x" + parts[0] + "." + parts[1],
		parts[0] + "." + "x" + parts[1],
		parts[0],
		"",
		"a.b.c",
	} {
		if _, err := signer.Verify(forged); err != ErrInvalidToken {
			t.Fatalf("forged %q error = %v", forged, err)
		}
	}

	// A different installation key cannot verify the token.
	other, err := NewSigner([]byte(strings.Repeat("z", 32)), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Verify(token); err != ErrInvalidToken {
		t.Fatalf("other key error = %v", err)
	}
}

func TestSignerValidation(t *testing.T) {
	if _, err := NewSigner([]byte("short"), nil); err == nil {
		t.Fatal("short key must be rejected")
	}
	signer, err := NewSigner([]byte(strings.Repeat("k", 32)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := signer.Issue("", "dep", time.Minute); err == nil {
		t.Fatal("empty site must be rejected")
	}
	if _, _, err := signer.Issue("site", "dep", 0); err == nil {
		t.Fatal("zero ttl must be rejected")
	}
}
