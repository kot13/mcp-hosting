package model

import (
	"errors"
	"time"
)

// Storage-independent sentinel errors used by the domain services. The SQLite
// adapter returns these (or wraps them), so services never import the driver.
var (
	// ErrNotFound means the requested row does not exist.
	ErrNotFound = errors.New("model: not found")
	// ErrUniqueViolation means a uniqueness constraint was violated.
	ErrUniqueViolation = errors.New("model: unique violation")
	// ErrConflict means a conditional/optimistic operation lost a race.
	ErrConflict = errors.New("model: conflict")
	// ErrInvalidState means the object is not in a state that allows the operation.
	ErrInvalidState = errors.New("model: invalid state")
)

// NewToken is the write model of a credential. Only the digest is stored; the
// plaintext never reaches persistence (ADR-0003).
type NewToken struct {
	ID          string
	PrincipalID string
	UserID      string
	AccountID   string
	Kind        string
	Audience    string
	SiteID      string
	TokenHash   []byte
	Prefix      string
	Scopes      []string
	CreatedAt   time.Time
	ExpiresAt   *time.Time
}

// SitePatch contains the mutable site fields. Nil fields are left unchanged, so
// concurrent edits of different fields do not overwrite each other.
type SitePatch struct {
	Name      *string
	Slug      *string
	UpdatedAt time.Time
}
