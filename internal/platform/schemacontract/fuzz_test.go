package schemacontract

import "testing"

// FuzzParseSchema ensures the collections parser never panics.
func FuzzParseSchema(f *testing.F) {
	f.Add([]byte(`{"schema_version":1,"collections":[]}`))
	f.Add([]byte(`{"schema_version":1,"collections":[{"name":"x","fields":{"t":{"type":"string"}}}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Parse(data)
	})
}
