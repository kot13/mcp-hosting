//go:build !linux || (!amd64 && !arm64)

package renderworker

import (
	"errors"
	"time"
)

func Isolate() error {
	return errors.New("SSR worker isolation requires Linux amd64 or arm64")
}

func workerCPUTime() time.Duration { return 0 }
