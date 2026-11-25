package bundle

import "testing"

// FuzzParseManifest ensures the strict manifest parser never panics.
func FuzzParseManifest(f *testing.F) {
	f.Add([]byte(`{"schema_version":1,"name":"site","public_dir":"public"}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`not json`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseManifest(data, 1<<20)
	})
}
