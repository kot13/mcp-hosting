// Command render-worker is the portable worker fixture for tests. The release
// runs the OS-isolated worker through the hosting-server executable.
package main

import (
	"os"

	"mcp-hosting/internal/platform/dynamic/renderworker"
)

func main() {
	os.Exit(renderworker.Serve(os.Stdin, os.Stdout))
}
