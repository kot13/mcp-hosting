package domain

import "testing"

// FuzzNormalizeHost ensures hostname normalization never panics and only
// returns valid ASCII labels.
func FuzzNormalizeHost(f *testing.F) {
	for _, seed := range []string{"example.com", "Shop.Example.COM.", "xn--80ak6aa92e.com", "127.0.0.1", "a b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		host, err := Normalize(raw)
		if err != nil {
			return
		}
		for _, char := range host {
			if char > 0x7f {
				t.Fatalf("non-ASCII host returned: %q", host)
			}
		}
	})
}
