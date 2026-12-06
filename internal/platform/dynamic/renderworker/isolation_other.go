//go:build !linux || (!amd64 && !arm64)

package renderworker

import "errors"

func Isolate() error {
	return errors.New("SSR worker isolation requires Linux amd64 or arm64")
}
