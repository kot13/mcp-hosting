// Package identity owns platform users, accounts, memberships, credentials,
// portal sessions and the OAuth authorization server (multi-tenancy stage).
package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Errors returned by the identity service.
var (
	ErrNotFound           = errors.New("identity: not found")
	ErrEmailTaken         = errors.New("identity: email is already registered")
	ErrInvalidLogin       = errors.New("identity: invalid email or password")
	ErrMembershipExists   = errors.New("identity: user is already a member")
	ErrLastOwner          = errors.New("identity: an account must keep at least one owner")
	ErrForbidden          = errors.New("identity: forbidden")
	ErrRegistrationClosed = errors.New("identity: registration is closed")
	ErrRegistrationInvite = errors.New("identity: registration requires an invitation")
	ErrInvalidRole        = errors.New("identity: invalid role")
	errInvalidEmail       = errors.New("identity: email is invalid")
	errAccountNameTaken   = errors.New("identity: account name is already used")
)

// User is a platform account owner.
type User struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
}

// Account is a personal or corporate tenant that owns sites.
type Account struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	Status    string    `json:"status"`
	Role      string    `json:"role,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Token is credential metadata (never the plaintext).
type Token struct {
	ID        string     `json:"id"`
	UserID    string     `json:"user_id,omitempty"`
	AccountID string     `json:"account_id"`
	Kind      string     `json:"kind"`
	Prefix    string     `json:"prefix"`
	Scopes    []string   `json:"scopes"`
	CreatedAt time.Time  `json:"created_at"`
	SiteID    string     `json:"site_id,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// Session is an authenticated browser session of the Account Portal.
type Session struct {
	UserID    string
	CSRF      string
	ExpiresAt time.Time
}

// Service implements identity management.
type Service struct {
	db        *sql.DB
	now       func() time.Time
	inviteKey []byte
}

// New creates the service.
func New(db *sql.DB, now func() time.Time, inviteKey []byte) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{db: db, now: now, inviteKey: inviteKey}
}

const timestampLayout = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timestampLayout) }

func parseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(timestampLayout, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("identity: parse time %q: %w", value, err)
	}
	return parsed.UTC(), nil
}

func newID(prefix string) (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return prefix + strings.ToLower(base64.RawURLEncoding.EncodeToString(buffer)), nil
}

// --- passwords ------------------------------------------------------------

const (
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16
)

// HashPassword derives an Argon2id hash (x/crypto, no custom cryptography).
func HashPassword(password string) (string, error) {
	if len(password) < 12 {
		return "", errors.New("identity: password must be at least 12 characters")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	digest := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(digest)), nil
}

// VerifyPassword compares a plaintext password with a stored Argon2id hash.
func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var memory uint32
	var iterations uint32
	var parallelism uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &parallelism); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	actual := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

// --- users ----------------------------------------------------------------

// CreateUser registers a user with a password identity.
func (s *Service) CreateUser(ctx context.Context, email, displayName, password string) (User, error) {
	user, hash, err := s.newPasswordUser(email, displayName, password)
	if err != nil {
		return User{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertPasswordUser(ctx, tx, user, hash); err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	return user, nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func validEmail(email string) bool {
	return strings.Contains(email, "@") && len(email) <= 254
}

func (s *Service) newPasswordUser(email, displayName, password string) (User, string, error) {
	email = normalizeEmail(email)
	displayName = strings.TrimSpace(displayName)
	if !validEmail(email) {
		return User{}, "", errInvalidEmail
	}
	if displayName == "" || len(displayName) > 200 {
		displayName = email
	}
	hash, err := HashPassword(password)
	if err != nil {
		return User{}, "", err
	}
	userID, err := newID("usr_")
	if err != nil {
		return User{}, "", err
	}
	return User{ID: userID, Email: email, DisplayName: displayName, Status: "active", CreatedAt: s.now().UTC()}, hash, nil
}

func insertPasswordUser(ctx context.Context, tx *sql.Tx, user User, hash string) error {
	now := formatTime(user.CreatedAt)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO users (id, email, display_name, status, created_at, updated_at) VALUES (?, ?, ?, 'active', ?, ?)`,
		user.ID, user.Email, user.DisplayName, now, now); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrEmailTaken
		}
		return fmt.Errorf("identity: create user: %w", err)
	}
	identityID, err := newID("idn_")
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO identities (id, user_id, kind, secret_hash, created_at, updated_at) VALUES (?, ?, 'password', ?, ?, ?)`,
		identityID, user.ID, []byte(hash), now, now); err != nil {
		return fmt.Errorf("identity: create identity: %w", err)
	}
	return nil
}

// AuthenticatePassword verifies credentials and returns the user.
func (s *Service) AuthenticatePassword(ctx context.Context, email, password string) (User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var user User
	var createdAt string
	var hash []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT u.id, u.email, u.display_name, u.status, u.created_at, i.secret_hash
		 FROM users u JOIN identities i ON i.user_id = u.id AND i.kind = 'password'
		 WHERE u.email = ?`, email).Scan(&user.ID, &user.Email, &user.DisplayName, &user.Status, &createdAt, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrInvalidLogin
	}
	if err != nil {
		return User{}, fmt.Errorf("identity: lookup user: %w", err)
	}
	if user.Status != "active" || !VerifyPassword(password, string(hash)) {
		return User{}, ErrInvalidLogin
	}
	user.CreatedAt, _ = parseTime(createdAt)
	return user, nil
}

// UserByID returns a user by id.
func (s *Service) UserByID(ctx context.Context, id string) (User, error) {
	var user User
	var createdAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, display_name, status, created_at FROM users WHERE id = ?`, id).
		Scan(&user.ID, &user.Email, &user.DisplayName, &user.Status, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	user.CreatedAt, _ = parseTime(createdAt)
	return user, nil
}

// --- accounts and memberships --------------------------------------------

// CreateAccount creates an account owned by the user.
func (s *Service) CreateAccount(ctx context.Context, userID, name string) (Account, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return Account{}, errors.New("identity: account name is invalid")
	}
	account, _, err := s.createAccount(ctx, userID, name, "", false)
	return account, err
}

// CreateAccountForOwner names a new account after the requested owner email.
// The creator retains ownership. The requested owner joins immediately when
// registered or receives an owner invitation in the same transaction.
func (s *Service) CreateAccountForOwner(ctx context.Context, creatorID, email string, allowInvite bool) (Account, AccountInvite, error) {
	email = normalizeEmail(email)
	address, err := mail.ParseAddress(email)
	if !validEmail(email) || err != nil || address.Address != email {
		return Account{}, AccountInvite{}, errInvalidEmail
	}
	return s.createAccount(ctx, creatorID, email, email, allowInvite)
}

func (s *Service) createAccount(ctx context.Context, creatorID, name, ownerEmail string, allowInvite bool) (Account, AccountInvite, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, AccountInvite{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var ownerID string
	if ownerEmail != "" {
		err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE email = ?`, ownerEmail).Scan(&ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			if !allowInvite {
				return Account{}, AccountInvite{}, ErrRegistrationClosed
			}
		} else if err != nil {
			return Account{}, AccountInvite{}, err
		}
	}
	now := s.now().UTC()
	account, err := insertOwnedAccount(ctx, tx, creatorID, name, now)
	if err != nil {
		return Account{}, AccountInvite{}, err
	}
	var invite AccountInvite
	switch {
	case ownerEmail != "" && ownerID == "":
		invite, err = s.insertAccountInvite(ctx, tx, creatorID, account.ID, ownerEmail, security.RoleOwner, security.RoleOwner)
		if err != nil {
			return Account{}, AccountInvite{}, err
		}
	case ownerID != "" && ownerID != creatorID:
		if err := insertAccountMembership(ctx, tx, ownerID, account.ID, security.RoleOwner, now); err != nil {
			return Account{}, AccountInvite{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Account{}, AccountInvite{}, err
	}
	return account, invite, nil
}

func insertOwnedAccount(ctx context.Context, tx *sql.Tx, userID, name string, now time.Time) (Account, error) {
	accountID, err := newID("acc_")
	if err != nil {
		return Account{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO accounts (id, name, kind, owner_user_id, status, created_at, updated_at)
		 VALUES (?, ?, 'owner', ?, 'active', ?, ?)`,
		accountID, name, userID, formatTime(now), formatTime(now)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Account{}, errAccountNameTaken
		}
		return Account{}, fmt.Errorf("identity: create account: %w", err)
	}
	if err := insertAccountMembership(ctx, tx, userID, accountID, security.RoleOwner, now); err != nil {
		return Account{}, err
	}
	return Account{ID: accountID, Name: name, Kind: "owner", Status: "active", Role: "owner", CreatedAt: now}, nil
}

func insertAccountMembership(ctx context.Context, tx *sql.Tx, userID, accountID string, role security.Role, now time.Time) error {
	membershipID, err := newID("mem_")
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memberships (id, user_id, account_id, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		membershipID, userID, accountID, role, formatTime(now), formatTime(now)); err != nil {
		return fmt.Errorf("identity: create membership: %w", err)
	}
	return nil
}

// AccountsForUser lists accounts with the user's role.
func (s *Service) AccountsForUser(ctx context.Context, userID string) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.id, a.name, a.kind, a.status, m.role, a.created_at
		 FROM memberships m JOIN accounts a ON a.id = m.account_id
		 WHERE m.user_id = ? ORDER BY a.created_at, a.id`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Account
	for rows.Next() {
		var account Account
		var createdAt string
		if err := rows.Scan(&account.ID, &account.Name, &account.Kind, &account.Status, &account.Role, &createdAt); err != nil {
			return nil, err
		}
		account.CreatedAt, _ = parseTime(createdAt)
		out = append(out, account)
	}
	return out, rows.Err()
}

// RoleIn returns the user's role in an account.
func (s *Service) RoleIn(ctx context.Context, userID, accountID string) (security.Role, error) {
	return activeAccountRole(ctx, s.db, userID, accountID)
}

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func activeAccountRole(ctx context.Context, db rowQueryer, userID, accountID string) (security.Role, error) {
	var role string
	err := db.QueryRowContext(ctx, `
		SELECT m.role FROM memberships m
		JOIN accounts a ON a.id = m.account_id
		JOIN users u ON u.id = m.user_id
		WHERE m.user_id = ? AND m.account_id = ? AND a.status = 'active' AND u.status = 'active'`,
		userID, accountID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return security.RoleNone, ErrNotFound
	}
	if err != nil {
		return security.RoleNone, err
	}
	parsed, ok := security.ParseRole(role)
	if !ok {
		return security.RoleNone, ErrNotFound
	}
	return parsed, nil
}

// SetAccountBlocked switches management access for an owner account. The
// membership check deliberately includes blocked accounts so owners can undo it.
func (s *Service) SetAccountBlocked(ctx context.Context, userID, accountID string, blocked bool) error {
	status := "active"
	if blocked {
		status = "blocked"
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE accounts SET status = ?, updated_at = ?
		WHERE id = ? AND kind = 'owner' AND EXISTS (
			SELECT 1 FROM memberships m JOIN users u ON m.user_id = u.id
			WHERE m.account_id = accounts.id AND m.user_id = ? AND m.role = 'owner' AND u.status = 'active'
		)`, status, formatTime(s.now()), accountID, userID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrForbidden
	}
	return nil
}

// Member is a membership view.
type Member struct {
	UserID      string    `json:"user_id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
}

// Members lists account members.
func (s *Service) Members(ctx context.Context, accountID string) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT u.id, u.email, u.display_name, m.role, m.created_at
		 FROM memberships m JOIN users u ON u.id = m.user_id
		 WHERE m.account_id = ? ORDER BY m.created_at, u.email`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Member
	for rows.Next() {
		var member Member
		var createdAt string
		if err := rows.Scan(&member.UserID, &member.Email, &member.DisplayName, &member.Role, &createdAt); err != nil {
			return nil, err
		}
		member.CreatedAt, _ = parseTime(createdAt)
		out = append(out, member)
	}
	return out, rows.Err()
}

// AddMember adds an existing user to an account with a role. It is the
// internal/bootstrap variant; interactive callers use AddMemberWithRole so that
// separation of duties is enforced.
func (s *Service) AddMember(ctx context.Context, accountID, email, role string) (Member, error) {
	parsed, ok := security.ParseRole(role)
	if !ok {
		return Member{}, ErrInvalidRole
	}
	return s.addMember(ctx, accountID, email, parsed)
}

// AddMemberWithRole adds a member on behalf of an actor with the given role.
// Only an owner may grant ownership.
func (s *Service) AddMemberWithRole(ctx context.Context, accountID string, actorRole security.Role, email, role string) (Member, error) {
	parsed, ok := security.ParseRole(role)
	if !ok {
		return Member{}, ErrInvalidRole
	}
	if actorRole.Rank() < security.RoleAdmin.Rank() {
		return Member{}, fmt.Errorf("%w: role admin or owner is required", ErrForbidden)
	}
	if parsed == security.RoleOwner && actorRole != security.RoleOwner {
		return Member{}, fmt.Errorf("%w: only an owner may grant ownership", ErrForbidden)
	}
	return s.addMember(ctx, accountID, email, parsed)
}

func (s *Service) addMember(ctx context.Context, accountID, email string, parsed security.Role) (Member, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var userID, displayName string
	if err := s.db.QueryRowContext(ctx,
		`SELECT id, display_name FROM users WHERE email = ?`, email).Scan(&userID, &displayName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Member{}, ErrNotFound
		}
		return Member{}, err
	}
	now := s.now().UTC()
	id, err := newID("mem_")
	if err != nil {
		return Member{}, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO memberships (id, user_id, account_id, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, userID, accountID, string(parsed), formatTime(now), formatTime(now)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Member{}, ErrMembershipExists
		}
		return Member{}, err
	}
	return Member{UserID: userID, Email: email, DisplayName: displayName, Role: string(parsed), CreatedAt: now}, nil
}

// SetRole changes a member role. The owner-count check and the update share one
// transaction so two owners cannot demote each other concurrently, and only an
// owner may grant or revoke ownership.
func (s *Service) SetRole(ctx context.Context, accountID string, actorRole security.Role, userID, role string) error {
	parsed, ok := security.ParseRole(role)
	if !ok {
		return ErrInvalidRole
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var current string
	if err := tx.QueryRowContext(ctx,
		`SELECT role FROM memberships WHERE account_id = ? AND user_id = ?`, accountID, userID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := authorizeRoleChange(actorRole, security.Role(current), parsed); err != nil {
		return err
	}
	if current == "owner" && parsed != security.RoleOwner {
		if err := ensureAnotherOwner(ctx, tx, accountID, userID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE memberships SET role = ?, updated_at = ? WHERE account_id = ? AND user_id = ?`,
		string(parsed), formatTime(s.now().UTC()), accountID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveMember deletes a membership, revokes the member's credentials for that
// account and invalidates their OAuth sessions. The last owner cannot be removed.
func (s *Service) RemoveMember(ctx context.Context, accountID string, actorRole security.Role, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var current string
	if err := tx.QueryRowContext(ctx,
		`SELECT role FROM memberships WHERE account_id = ? AND user_id = ?`, accountID, userID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := authorizeRoleChange(actorRole, security.Role(current), security.RoleNone); err != nil {
		return err
	}
	if current == "owner" {
		if err := ensureAnotherOwner(ctx, tx, accountID, userID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memberships WHERE account_id = ? AND user_id = ?`, accountID, userID); err != nil {
		return err
	}
	now := formatTime(s.now().UTC())
	if _, err := tx.ExecContext(ctx,
		`UPDATE tokens SET revoked_at = ? WHERE user_id = ? AND account_id = ? AND revoked_at IS NULL`,
		now, userID, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE oauth_sessions SET active = 0 WHERE user_id = ? AND account_id = ?`,
		userID, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// authorizeRoleChange enforces separation of duties: only an owner may grant or
// revoke ownership.
func authorizeRoleChange(actorRole, current, next security.Role) error {
	if actorRole.Rank() < security.RoleAdmin.Rank() {
		return fmt.Errorf("%w: role admin or owner is required", ErrForbidden)
	}
	touchesOwner := current == security.RoleOwner || next == security.RoleOwner
	if touchesOwner && actorRole != security.RoleOwner {
		return fmt.Errorf("%w: only an owner may change ownership", ErrForbidden)
	}
	return nil
}

type ownerQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func ensureAnotherOwner(ctx context.Context, q ownerQueryer, accountID, excludingUser string) error {
	var owners int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memberships WHERE account_id = ? AND role = 'owner' AND user_id != ?`,
		accountID, excludingUser).Scan(&owners); err != nil {
		return err
	}
	if owners == 0 {
		return ErrLastOwner
	}
	return nil
}

// AccountByID returns an account.
func (s *Service) AccountByID(ctx context.Context, id string) (Account, error) {
	var account Account
	var createdAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, kind, status, created_at FROM accounts WHERE id = ?`, id).
		Scan(&account.ID, &account.Name, &account.Kind, &account.Status, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, err
	}
	account.CreatedAt, _ = parseTime(createdAt)
	return account, nil
}

// OwnerEmail returns the e-mail of an account owner (notification recipient).
func (s *Service) OwnerEmail(ctx context.Context, accountID string) (string, error) {
	var email string
	err := s.db.QueryRowContext(ctx,
		`SELECT u.email FROM memberships m JOIN users u ON u.id = m.user_id
		 WHERE m.account_id = ? AND m.role = 'owner' ORDER BY m.created_at LIMIT 1`, accountID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return email, err
}

// --- credentials ----------------------------------------------------------

// IssueToken creates a personal or service credential for a user in an account.
func (s *Service) IssueToken(ctx context.Context, userID, accountID, kind string, scopes []string, ttl time.Duration) (string, Token, error) {
	return s.issueToken(ctx, userID, accountID, kind, "", scopes, ttl)
}

// IssueCollectionToken creates a revocable credential for the records of one site.
func (s *Service) IssueCollectionToken(ctx context.Context, userID, accountID, siteID string) (string, Token, error) {
	return s.issueToken(ctx, userID, accountID, "service", strings.TrimSpace(siteID),
		[]string{string(security.ScopeCollectionsRead), string(security.ScopeCollectionsWrite)}, 0)
}

func (s *Service) issueToken(ctx context.Context, userID, accountID, kind, siteID string, scopes []string, ttl time.Duration) (string, Token, error) {
	if kind != "personal" && kind != "service" {
		return "", Token{}, errors.New("identity: credential kind must be personal or service")
	}
	role, err := s.RoleIn(ctx, userID, accountID)
	if err != nil {
		return "", Token{}, err
	}
	scopeSet, err := security.ParseScopeList(scopes)
	if err != nil {
		return "", Token{}, err
	}
	if scopeSet.Granted(security.ScopeIntegrationSecretsWrite) {
		return "", Token{}, ErrForbidden
	}
	if err := security.ValidateCollectionToken(kind, siteID, scopeSet); err != nil {
		return "", Token{}, err
	}
	if siteID != "" {
		if role.Rank() < security.RoleAdmin.Rank() {
			return "", Token{}, ErrForbidden
		}
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sites WHERE id = ? AND account_id = ?)`, siteID, accountID).Scan(&exists); err != nil {
			return "", Token{}, err
		}
		if !exists {
			return "", Token{}, ErrNotFound
		}
	}
	// The credential cannot carry scopes above the member's role.
	for _, scope := range scopes {
		parsed, err := security.ParseScope(scope)
		if err != nil {
			return "", Token{}, fmt.Errorf("identity: unknown scope %q", scope)
		}
		if !role.Allows(parsed) {
			return "", Token{}, fmt.Errorf("%w: role %s cannot grant %s", ErrForbidden, role, scope)
		}
	}
	principalID, err := s.ensurePrincipal(ctx, accountID, userID, kind)
	if err != nil {
		return "", Token{}, err
	}
	plaintext, hash, prefix, err := security.GenerateToken()
	if err != nil {
		return "", Token{}, err
	}
	now := s.now().UTC()
	id, err := newID("tok_")
	if err != nil {
		return "", Token{}, err
	}
	var expires *time.Time
	if ttl > 0 {
		value := now.Add(ttl)
		expires = &value
	}
	encoded, _ := json.Marshal(scopes)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens (id, principal_id, user_id, account_id, kind, audience, site_id, token_hash, token_prefix, scopes, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, 'management', NULLIF(?, ''), ?, ?, ?, ?, ?)`,
		id, principalID, userID, accountID, kind, siteID, hash, prefix, string(encoded), formatTime(now), nullableTime(expires)); err != nil {
		return "", Token{}, fmt.Errorf("identity: insert credential: %w", err)
	}
	return plaintext, Token{ID: id, UserID: userID, AccountID: accountID, Kind: kind, Prefix: prefix,
		Scopes: scopes, SiteID: siteID, CreatedAt: now, ExpiresAt: expires}, nil
}

func (s *Service) ensurePrincipal(ctx context.Context, accountID, userID, kind string) (string, error) {
	var principalID string
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM principals WHERE account_id = ? AND kind = 'account' LIMIT 1`, accountID).Scan(&principalID)
	if err == nil {
		return principalID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	principalID, err = newID("prn_")
	if err != nil {
		return "", err
	}
	name := "user " + userID
	if kind == "service" {
		name = "service " + userID
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO principals (id, account_id, kind, name, created_at) VALUES (?, ?, 'account', ?, ?)`,
		principalID, accountID, name, formatTime(s.now().UTC())); err != nil {
		return "", err
	}
	return principalID, nil
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return formatTime(*value)
}

// Tokens lists credentials of a user.
func (s *Service) Tokens(ctx context.Context, userID string) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, COALESCE(user_id,''), COALESCE(account_id,''), kind, COALESCE(site_id,''), token_prefix, scopes, created_at,
		        COALESCE(expires_at,''), COALESCE(revoked_at,'')
		 FROM tokens WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Token
	for rows.Next() {
		var token Token
		var scopes, createdAt, expiresAt, revokedAt string
		if err := rows.Scan(&token.ID, &token.UserID, &token.AccountID, &token.Kind, &token.SiteID, &token.Prefix,
			&scopes, &createdAt, &expiresAt, &revokedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(scopes), &token.Scopes)
		token.CreatedAt, _ = parseTime(createdAt)
		if expiresAt != "" {
			parsed, _ := parseTime(expiresAt)
			token.ExpiresAt = &parsed
		}
		if revokedAt != "" {
			parsed, _ := parseTime(revokedAt)
			token.RevokedAt = &parsed
		}
		out = append(out, token)
	}
	return out, rows.Err()
}

// RevokeToken revokes a credential owned by the user in the account.
func (s *Service) RevokeToken(ctx context.Context, userID, accountID, tokenID string) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE tokens SET revoked_at = ? WHERE id = ? AND user_id = ? AND account_id = ? AND revoked_at IS NULL`,
		formatTime(s.now().UTC()), tokenID, userID, accountID)
	if err != nil {
		return err
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// --- portal sessions ------------------------------------------------------

// CreateSession opens a portal session and returns the cookie value.
func (s *Service) CreateSession(ctx context.Context, userID string) (string, Session, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", Session{}, err
	}
	csrf := make([]byte, 24)
	if _, err := rand.Read(csrf); err != nil {
		return "", Session{}, err
	}
	plaintext := base64.RawURLEncoding.EncodeToString(secret)
	session := Session{
		UserID:    userID,
		CSRF:      base64.RawURLEncoding.EncodeToString(csrf),
		ExpiresAt: s.now().UTC().Add(12 * time.Hour),
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO portal_sessions (id_hash, user_id, csrf, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		security.HashToken(plaintext), userID, session.CSRF, formatTime(session.ExpiresAt), formatTime(s.now().UTC())); err != nil {
		return "", Session{}, err
	}
	return plaintext, session, nil
}

// LookupSession resolves a portal cookie value.
func (s *Service) LookupSession(ctx context.Context, plaintext string) (Session, error) {
	if plaintext == "" {
		return Session{}, ErrNotFound
	}
	var session Session
	var expiresAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, csrf, expires_at FROM portal_sessions WHERE id_hash = ?`, security.HashToken(plaintext)).
		Scan(&session.UserID, &session.CSRF, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	session.ExpiresAt, _ = parseTime(expiresAt)
	if !session.ExpiresAt.After(s.now().UTC()) {
		return Session{}, ErrNotFound
	}
	return session, nil
}

// DeleteSession logs the browser session out.
func (s *Service) DeleteSession(ctx context.Context, plaintext string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM portal_sessions WHERE id_hash = ?`, security.HashToken(plaintext))
	return err
}

var _ = model.KindOwner

// UserByEmail looks up a user by e-mail.
func (s *Service) UserByEmail(ctx context.Context, email string) (User, error) {
	var user User
	var createdAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, display_name, status, created_at FROM users WHERE email = ?`,
		strings.ToLower(strings.TrimSpace(email))).
		Scan(&user.ID, &user.Email, &user.DisplayName, &user.Status, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	user.CreatedAt, _ = parseTime(createdAt)
	return user, nil
}

// EnsureMembership adds or updates a membership (idempotent bootstrap helper).
func (s *Service) EnsureMembership(ctx context.Context, userID, accountID, role string) (string, error) {
	parsed, ok := security.ParseRole(role)
	if !ok {
		return "", ErrInvalidRole
	}
	now := formatTime(s.now().UTC())
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM memberships WHERE user_id = ? AND account_id = ?`, userID, accountID).Scan(&id)
	if err == nil {
		_, err := s.db.ExecContext(ctx, `UPDATE memberships SET role = ?, updated_at = ? WHERE id = ?`, string(parsed), now, id)
		return id, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id, err = newID("mem_")
	if err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO memberships (id, user_id, account_id, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, userID, accountID, string(parsed), now, now); err != nil {
		return "", err
	}
	return id, nil
}

// RandomPassword returns a high-entropy one-time password.
func RandomPassword() (string, error) {
	buffer := make([]byte, 18)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}
