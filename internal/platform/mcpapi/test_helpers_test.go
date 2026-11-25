package mcpapi

import (
	"errors"
	"strings"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

type sitedbValidation = sitedb.ErrValidation

type wrappedError struct{ sentinel error }

func (e *wrappedError) Error() string { return e.sentinel.Error() }
func (e *wrappedError) Unwrap() error { return e.sentinel }

func errNotFoundSentinel() error { return model.ErrNotFound }
func errUnknownSentinel() error  { return errors.New("boom") }

func asAPIError(err error, target **apiError) bool { return errors.As(err, target) }

var _ = strings.TrimSpace
