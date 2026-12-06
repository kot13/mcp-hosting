//go:build linux && (amd64 || arm64)

package renderworker

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

func TestIsolationRestrictsWorker(t *testing.T) {
	if os.Getenv("MCP_TEST_RENDER_ISOLATE") == "1" {
		if Isolate() != nil {
			os.Exit(1)
		}
		if fd, err := unix.Open("/dev/null", unix.O_RDONLY, 0); !errors.Is(err, unix.EPERM) {
			if err == nil {
				_ = unix.Close(fd)
			}
			os.Exit(2)
		}
		if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0); !errors.Is(err, unix.EPERM) {
			if err == nil {
				_ = unix.Close(fd)
			}
			os.Exit(3)
		}
		os.Exit(0)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIsolationRestrictsWorker$")
	cmd.Env = []string{"MCP_TEST_RENDER_ISOLATE=1", "GOMAXPROCS=1"}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated subprocess: %v\n%s", err, output)
	}
}
