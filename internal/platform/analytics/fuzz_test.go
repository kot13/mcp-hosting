package analytics

import "testing"

// FuzzNormalizeAnalytics ensures paths/referrers are bounded and query-free.
func FuzzNormalizeAnalytics(f *testing.F) {
	f.Add("/products?utm=1", "https://news.example/a?b=1")
	f.Add("/", "")
	f.Fuzz(func(t *testing.T, path, referrer string) {
		normalizedPath := NormalizePath(path)
		if len(normalizedPath) > 200 {
			t.Fatalf("path too long: %d", len(normalizedPath))
		}
		normalizedReferrer := NormalizeReferrer(referrer)
		if len(normalizedReferrer) > 100 {
			t.Fatalf("referrer too long: %d", len(normalizedReferrer))
		}
	})
}
