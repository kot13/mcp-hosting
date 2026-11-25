package sitedb

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
)

var recordEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewRecordID returns an opaque record identifier.
func NewRecordID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return "rec_" + strings.ToLower(recordEncoding.EncodeToString(buffer)), nil
}

// NewMediaID returns an opaque media identifier.
func NewMediaID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return "med_" + strings.ToLower(recordEncoding.EncodeToString(buffer)), nil
}
