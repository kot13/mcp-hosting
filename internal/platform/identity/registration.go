package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"time"

	"mcp-hosting/internal/security"
)

// CreateRegistrationInvite issues a 24-hour code for a new user. Issuing
// another code for the same email replaces the previous one.
func (s *Service) CreateRegistrationInvite(ctx context.Context, email string) (string, time.Time, error) {
	email = normalizeEmail(email)
	if !validEmail(email) {
		return "", time.Time{}, errInvalidEmail
	}
	code := "inv_" + rand.Text()
	expiresAt := s.now().UTC().Add(registrationInviteTTL).Truncate(time.Millisecond)
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO registration_invites (email, code_hash, expires_at)
		SELECT ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM users WHERE email = ?)
		ON CONFLICT(email) DO UPDATE SET code_hash = excluded.code_hash, expires_at = excluded.expires_at`,
		email, security.HashToken(code), formatTime(expiresAt), email)
	if err != nil {
		return "", time.Time{}, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return "", time.Time{}, ErrEmailTaken
	}
	return code, expiresAt, nil
}

// Register creates the user and their personal account in one transaction.
// In invite mode the same transaction consumes the email-bound invitation.
func (s *Service) Register(ctx context.Context, policy, email, displayName, password, inviteCode string) (User, error) {
	email = normalizeEmail(email)
	inviteCode = strings.TrimSpace(inviteCode)
	var codeHash []byte
	if policy != "open" && policy != "invite" {
		return User{}, ErrRegistrationClosed
	}
	if policy == "invite" || inviteCode != "" {
		if inviteCode == "" {
			return User{}, ErrRegistrationInvite
		}
		codeHash = security.HashToken(inviteCode)
		// Check before hashing the password, then check again atomically
		// when consuming the code so concurrent submissions can only win once.
		var valid int
		err := s.db.QueryRowContext(ctx, `
			SELECT 1 FROM registration_invites WHERE email = ? AND code_hash = ? AND expires_at > ?`,
			email, codeHash, formatTime(s.now())).Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrRegistrationInvite
		}
		if err != nil {
			return User{}, err
		}
	}
	user, hash, err := s.newPasswordUser(email, displayName, password)
	if err != nil {
		return User{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if codeHash != nil {
		result, err := tx.ExecContext(ctx, `
			DELETE FROM registration_invites WHERE email = ? AND code_hash = ? AND expires_at > ?`,
			email, codeHash, formatTime(s.now()))
		if err != nil {
			return User{}, err
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return User{}, ErrRegistrationInvite
		}
	}
	if err := insertPasswordUser(ctx, tx, user, hash); err != nil {
		return User{}, err
	}
	if err := insertPersonalAccount(ctx, tx, user); err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	return user, nil
}

func insertPersonalAccount(ctx context.Context, tx *sql.Tx, user User) error {
	name := user.DisplayName + " (personal)"
	if len(name) <= 200 {
		_, err := insertOwnedAccount(ctx, tx, user.ID, name, user.CreatedAt)
		if !errors.Is(err, errAccountNameTaken) {
			return err
		}
	}
	// Account names are globally unique, while display names are not.
	_, err := insertOwnedAccount(ctx, tx, user.ID, "Personal "+user.ID, user.CreatedAt)
	return err
}
