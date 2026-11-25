// Package ids generates opaque, prefixed, URL-safe identifiers.
package ids

import (
	"crypto/rand"
	"encoding/base32"
	"errors"
	"strings"
)

// entropyBytes is the amount of random data in an identifier. 128 bits is
// enough to make identifiers unguessable (site IDs are publicly addressable).
const entropyBytes = 16

var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// New returns <prefix>_<26 lowercase base32 chars>. The prefix makes the kind of
// identifier visible in logs without making it meaningful for routing.
func New(prefix string) (string, error) {
	if prefix == "" {
		return "", errors.New("ids: empty prefix")
	}
	buf := make([]byte, entropyBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + "_" + strings.ToLower(encoding.EncodeToString(buf)), nil
}
