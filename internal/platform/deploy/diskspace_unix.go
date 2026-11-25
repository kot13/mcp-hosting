//go:build !windows

package deploy

import (
	"fmt"
	"syscall"
)

// diskFree reports the free bytes available to the process on the filesystem
// containing path.
func diskFree(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("deploy: statfs: %w", err)
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}
