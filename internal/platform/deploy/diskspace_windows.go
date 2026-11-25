//go:build windows

package deploy

// diskFree is not implemented on Windows (target platforms are Linux/macOS).
func diskFree(string) (uint64, error) { return ^uint64(0), nil }
