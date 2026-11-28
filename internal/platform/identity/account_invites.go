package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"

	"mcp-hosting/internal/security"
)

const accountInvitePrefix = "account_inv_"
const registrationInviteTTL = 24 * time.Hour

// AccountInvite describes a pending invitation. The code is derived on demand.
type AccountInvite struct {
	ID           string
	AccountID    string
	AccountName  string
	Email        string
	Role         string
	ExpiresAt    time.Time
	ExistingUser bool
}

func RegistrationURL(issuer, code string) string {
	return strings.TrimRight(issuer, "/") + "/portal/register?" + url.Values{"invite_code": {code}}.Encode()
}

func IsAccountInvite(code string) bool {
	return strings.HasPrefix(strings.TrimSpace(code), accountInvitePrefix)
}

func (s *Service) accountInviteCode(id string) string {
	mac := hmac.New(sha256.New, s.inviteKey)
	_, _ = mac.Write([]byte(id))
	return accountInvitePrefix + id + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// CreateAccountInvite invites an email to join an accessible account.
func (s *Service) CreateAccountInvite(ctx context.Context, inviterID, accountID, email, role string) (AccountInvite, error) {
	email = normalizeEmail(email)
	if !validEmail(email) {
		return AccountInvite{}, errInvalidEmail
	}
	targetRole, ok := security.ParseRole(role)
	if !ok {
		return AccountInvite{}, ErrInvalidRole
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountInvite{}, err
	}
	defer func() { _ = tx.Rollback() }()
	actorRole, err := activeAccountRole(ctx, tx, inviterID, accountID)
	if err != nil {
		return AccountInvite{}, err
	}
	if err := authorizeRoleChange(actorRole, security.RoleNone, targetRole); err != nil {
		return AccountInvite{}, err
	}
	invite, err := s.insertAccountInvite(ctx, tx, inviterID, accountID, email, actorRole, targetRole)
	if err != nil {
		return AccountInvite{}, err
	}
	if err := tx.Commit(); err != nil {
		return AccountInvite{}, err
	}
	return invite, nil
}

func (s *Service) insertAccountInvite(ctx context.Context, tx *sql.Tx, inviterID, accountID, email string, actorRole, role security.Role) (AccountInvite, error) {
	id, err := newID("inv_")
	if err != nil {
		return AccountInvite{}, err
	}
	invite := AccountInvite{
		ID: id, AccountID: accountID, Email: email, Role: string(role),
		ExpiresAt: s.now().UTC().Add(registrationInviteTTL).Truncate(time.Millisecond),
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO account_invites (id, account_id, inviter_user_id, email, role, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, email) DO UPDATE SET
			id = excluded.id, inviter_user_id = excluded.inviter_user_id,
			role = excluded.role, expires_at = excluded.expires_at
		WHERE account_invites.role <> 'owner' OR account_invites.expires_at <= ? OR ? = 'owner'`,
		id, accountID, inviterID, email, role, formatTime(invite.ExpiresAt), formatTime(s.now()), actorRole)
	if err != nil {
		return AccountInvite{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return AccountInvite{}, err
	}
	if affected == 0 {
		return AccountInvite{}, ErrForbidden
	}
	return invite, nil
}

// AccountInvites lists pending invitations that the caller can manage.
func (s *Service) AccountInvites(ctx context.Context, userID, accountID string) ([]AccountInvite, error) {
	role, err := s.RoleIn(ctx, userID, accountID)
	if err != nil {
		return nil, err
	}
	if role.Rank() < security.RoleAdmin.Rank() {
		return nil, ErrForbidden
	}
	rows, err := s.db.QueryContext(ctx, accountInviteSelect+`
		AND i.account_id = ? AND i.expires_at > ? AND (i.role <> 'owner' OR ? = 'owner')
		ORDER BY i.expires_at DESC, i.id`, accountID, formatTime(s.now()), role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var invites []AccountInvite
	for rows.Next() {
		invite, err := scanAccountInvite(rows)
		if err != nil {
			return nil, err
		}
		invites = append(invites, invite)
	}
	return invites, rows.Err()
}

// AccountInviteLink returns the same code while the invitation is pending and
// the caller can grant the corresponding role.
func (s *Service) AccountInviteLink(ctx context.Context, userID, accountID, id string) (AccountInvite, string, error) {
	role, err := s.RoleIn(ctx, userID, accountID)
	if err != nil {
		return AccountInvite{}, "", err
	}
	invite, err := s.lookupAccountInvite(ctx, s.db, id)
	if err != nil {
		return AccountInvite{}, "", err
	}
	if invite.AccountID != accountID {
		return AccountInvite{}, "", ErrNotFound
	}
	if err := authorizeRoleChange(role, security.RoleNone, security.Role(invite.Role)); err != nil {
		return AccountInvite{}, "", err
	}
	return invite, s.accountInviteCode(invite.ID), nil
}

// LookupAccountInvite verifies the signed code and returns its pending invite.
func (s *Service) LookupAccountInvite(ctx context.Context, code string) (AccountInvite, error) {
	code = strings.TrimSpace(code)
	id, _, ok := strings.Cut(strings.TrimPrefix(code, accountInvitePrefix), ".")
	if !ok || len(id) > 64 || len(s.inviteKey) == 0 || !hmac.Equal([]byte(code), []byte(s.accountInviteCode(id))) {
		return AccountInvite{}, ErrRegistrationInvite
	}
	return s.lookupAccountInvite(ctx, s.db, id)
}

const accountInviteSelect = `
	SELECT i.id, i.account_id, a.name, i.email, i.role, i.expires_at,
	       EXISTS(SELECT 1 FROM users u WHERE u.email = i.email)
	FROM account_invites i
	JOIN accounts a ON a.id = i.account_id
	JOIN memberships m ON m.account_id = i.account_id AND m.user_id = i.inviter_user_id
	JOIN users issuer ON issuer.id = i.inviter_user_id
	WHERE a.status = 'active' AND issuer.status = 'active'
	  AND (m.role = 'owner' OR (m.role = 'admin' AND i.role <> 'owner'))`

func (s *Service) lookupAccountInvite(ctx context.Context, db rowQueryer, id string) (AccountInvite, error) {
	invite, err := scanAccountInvite(db.QueryRowContext(ctx, accountInviteSelect+`
		AND i.id = ? AND i.expires_at > ?`, id, formatTime(s.now())))
	if errors.Is(err, sql.ErrNoRows) {
		return AccountInvite{}, ErrRegistrationInvite
	}
	return invite, err
}

func scanAccountInvite(row interface{ Scan(...any) error }) (AccountInvite, error) {
	var invite AccountInvite
	var expiresAt string
	if err := row.Scan(&invite.ID, &invite.AccountID, &invite.AccountName, &invite.Email, &invite.Role,
		&expiresAt, &invite.ExistingUser); err != nil {
		return AccountInvite{}, err
	}
	var err error
	invite.ExpiresAt, err = parseTime(expiresAt)
	return invite, err
}

// AcceptAccountInvite registers or verifies the invitee and claims membership
// in the same transaction as consuming the single-use invitation.
func (s *Service) AcceptAccountInvite(ctx context.Context, code, email, displayName, password string) (User, string, error) {
	invite, err := s.LookupAccountInvite(ctx, code)
	if err != nil {
		return User{}, "", err
	}
	if normalizeEmail(email) != invite.Email {
		return User{}, "", ErrRegistrationInvite
	}
	var user User
	var passwordHash string
	if invite.ExistingUser {
		user, err = s.AuthenticatePassword(ctx, invite.Email, password)
	} else {
		user, passwordHash, err = s.newPasswordUser(invite.Email, displayName, password)
	}
	if err != nil {
		return User{}, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, "", err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := s.lookupAccountInvite(ctx, tx, invite.ID)
	if err != nil {
		return User{}, "", err
	}
	if !invite.ExistingUser {
		if err := insertPasswordUser(ctx, tx, user, passwordHash); err != nil {
			return User{}, "", err
		}
		if err := insertPersonalAccount(ctx, tx, user); err != nil {
			return User{}, "", err
		}
	}
	id, err := newID("mem_")
	if err != nil {
		return User{}, "", err
	}
	now := formatTime(s.now())
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO memberships (id, user_id, account_id, role, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(user_id, account_id) DO NOTHING`,
		id, user.ID, current.AccountID, current.Role, now, now); err != nil {
		return User{}, "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_invites WHERE id = ?`, current.ID); err != nil {
		return User{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return User{}, "", err
	}
	return user, current.AccountID, nil
}
