// Package buildinfo exposes version metadata injected at build time
// (-ldflags "-X mcp-hosting/internal/platform/buildinfo.Version=...").
package buildinfo

import (
	"fmt"
	"runtime"
)

// Values are overridden by the build.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String renders a single human-readable version line.
func String() string {
	return fmt.Sprintf("mcp-hosting %s (commit %s, built %s, %s %s/%s)",
		Version, Commit, Date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
