package ids

import (
	"regexp"
	"testing"
)

func TestNewFormat(t *testing.T) {
	pattern := regexp.MustCompile(`^site_[a-z2-7]{26}$`)
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		id, err := New("site")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if !pattern.MatchString(id) {
			t.Fatalf("unexpected id format: %q", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate id: %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestNewRejectsEmptyPrefix(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Fatal("expected an error for an empty prefix")
	}
}
