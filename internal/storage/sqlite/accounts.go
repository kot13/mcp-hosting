package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Bootstrap creates the installation admin account, its principal and the first
// admin credential in a single transaction. It fails if the installation has
// already been bootstrapped, so a repeated call never resets the password or
// creates a second administrator (FR-005).
func (s *Store) Bootstrap(ctx context.Context, account model.Account, principal model.Principal, token model.NewToken, audit model.AuditEvent) (model.Account, model.Principal, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Account{}, model.Principal{}, fmt.Errorf("storage: begin bootstrap: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existing int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM accounts WHERE kind = ?", model.KindInstallationAdmin,
	).Scan(&existing); err != nil {
		return model.Account{}, model.Principal{}, fmt.Errorf("storage: check installation admin: %w", err)
	}
	if existing > 0 {
		return model.Account{}, model.Principal{}, ErrUniqueViolation
	}

	if err := insertAccount(ctx, tx, account); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	if err := insertPrincipal(ctx, tx, principal); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	token.PrincipalID = principal.ID
	if err := insertToken(ctx, tx, token); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Account{}, model.Principal{}, fmt.Errorf("storage: commit bootstrap: %w", err)
	}
	return account, principal, nil
}

// CreateAccountWithPrincipal creates an owner (or other) account and its primary
// principal atomically.
func (s *Store) CreateAccountWithPrincipal(ctx context.Context, account model.Account, principal model.Principal, audit model.AuditEvent) (model.Account, model.Principal, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Account{}, model.Principal{}, fmt.Errorf("storage: begin create account: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertAccount(ctx, tx, account); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	if err := insertPrincipal(ctx, tx, principal); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Account{}, model.Principal{}, fmt.Errorf("storage: commit create account: %w", err)
	}
	return account, principal, nil
}

func insertAccount(ctx context.Context, tx *sql.Tx, a model.Account) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO accounts (id, name, kind, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		a.ID, a.Name, a.Kind, formatTime(a.CreatedAt), formatTime(a.UpdatedAt))
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: account %q", ErrUniqueViolation, a.Name)
		}
		return fmt.Errorf("storage: insert account: %w", err)
	}
	return nil
}

func insertPrincipal(ctx context.Context, tx *sql.Tx, p model.Principal) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO principals (id, account_id, kind, name, created_at) VALUES (?, ?, ?, ?, ?)`,
		p.ID, p.AccountID, p.Kind, p.Name, formatTime(p.CreatedAt))
	if err != nil {
		return fmt.Errorf("storage: insert principal: %w", err)
	}
	return nil
}

func insertToken(ctx context.Context, tx *sql.Tx, t model.NewToken) error {
	scopes, err := json.Marshal(t.Scopes)
	if err != nil {
		return fmt.Errorf("storage: encode scopes: %w", err)
	}
	var site any
	if t.SiteID != "" {
		site = t.SiteID
	}
	var expires any
	if t.ExpiresAt != nil {
		expires = formatTime(*t.ExpiresAt)
	}
	kind := t.Kind
	if kind == "" {
		kind = "service"
	}
	audience := t.Audience
	if audience == "" {
		audience = "management"
	}
	var userID, accountID any
	if t.UserID != "" {
		userID = t.UserID
	}
	if t.AccountID != "" {
		accountID = t.AccountID
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO tokens (id, principal_id, user_id, account_id, kind, audience, site_id, token_hash, token_prefix, scopes, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.PrincipalID, userID, accountID, kind, audience, site, t.TokenHash, t.Prefix, string(scopes), formatTime(t.CreatedAt), expires)
	if err != nil {
		return fmt.Errorf("storage: insert token: %w", err)
	}
	return nil
}

// InsertToken stores a new credential and its audit event atomically.
func (s *Store) InsertToken(ctx context.Context, token model.NewToken, audit model.AuditEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin insert token: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM principals WHERE id = ?", token.PrincipalID).Scan(&exists); err != nil {
		return fmt.Errorf("storage: check principal: %w", err)
	}
	if exists == 0 {
		return ErrNotFound
	}
	if err := insertToken(ctx, tx, token); err != nil {
		return err
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeToken marks a credential as revoked. Repeated revocation is a no-op.
func (s *Store) RevokeToken(ctx context.Context, tokenID, note string, audit model.AuditEvent, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin revoke token: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE tokens SET revoked_at = ?, revoked_note = ? WHERE id = ? AND revoked_at IS NULL`,
		formatTime(now), nullableString(note), tokenID)
	if err != nil {
		return fmt.Errorf("storage: revoke token: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: revoke token rows: %w", err)
	}
	if affected == 0 {
		// Either the token does not exist or it was already revoked. Distinguish
		// for a precise CLI message.
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tokens WHERE id = ?", tokenID).Scan(&count); err != nil {
			return fmt.Errorf("storage: check token: %w", err)
		}
		if count == 0 {
			return ErrNotFound
		}
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return err
	}
	return tx.Commit()
}

// AdminAccount returns the installation admin account.
func (s *Store) AdminAccount(ctx context.Context) (model.Account, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, kind, created_at, updated_at FROM accounts WHERE kind = ? LIMIT 1`,
		model.KindInstallationAdmin)
	return scanAccount(row)
}

// AccountByID returns a single account.
func (s *Store) AccountByID(ctx context.Context, id string) (model.Account, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, kind, created_at, updated_at FROM accounts WHERE id = ?`, id)
	return scanAccount(row)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccount(row rowScanner) (model.Account, error) {
	var a model.Account
	var createdAt, updatedAt string
	if err := row.Scan(&a.ID, &a.Name, &a.Kind, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Account{}, ErrNotFound
		}
		return model.Account{}, fmt.Errorf("storage: scan account: %w", err)
	}
	var err error
	if a.CreatedAt, err = parseTime(createdAt); err != nil {
		return model.Account{}, err
	}
	if a.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return model.Account{}, err
	}
	return a, nil
}

// PrimaryPrincipal returns the account principal credentials are issued to.
func (s *Store) PrimaryPrincipal(ctx context.Context, accountID string) (model.Principal, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, account_id, kind, name, created_at FROM principals
		 WHERE account_id = ? ORDER BY created_at ASC, id ASC LIMIT 1`, accountID)
	var p model.Principal
	var createdAt string
	if err := row.Scan(&p.ID, &p.AccountID, &p.Kind, &p.Name, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Principal{}, ErrNotFound
		}
		return model.Principal{}, fmt.Errorf("storage: scan principal: %w", err)
	}
	t, err := parseTime(createdAt)
	if err != nil {
		return model.Principal{}, err
	}
	p.CreatedAt = t
	return p, nil
}

// LookupCredential resolves a token digest to its authentication record.
func (s *Store) LookupCredential(ctx context.Context, tokenHash []byte) (security.Credential, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT t.id, t.principal_id, COALESCE(t.user_id, ''), COALESCE(t.account_id, p.account_id),
		        a.kind, COALESCE(t.site_id, ''), t.scopes, t.kind, t.audience,
		        COALESCE(m.role, ''), COALESCE(t.expires_at, ''), COALESCE(t.revoked_at, '')
		 FROM tokens t
		 JOIN principals p ON p.id = t.principal_id
		 JOIN accounts a ON a.id = COALESCE(t.account_id, p.account_id)
		 LEFT JOIN memberships m ON m.user_id = t.user_id AND m.account_id = a.id
		 WHERE t.token_hash = ? AND a.status = 'active'`, tokenHash)

	var cred security.Credential
	var rawScopes, expiresAt, revokedAt, role string
	if err := row.Scan(&cred.TokenID, &cred.PrincipalID, &cred.UserID, &cred.AccountID,
		&cred.AccountKind, &cred.SiteID, &rawScopes, &cred.Kind, &cred.Audience, &role,
		&expiresAt, &revokedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return security.Credential{}, security.ErrCredentialNotFound
		}
		return security.Credential{}, fmt.Errorf("storage: lookup credential: %w", err)
	}
	if err := json.Unmarshal([]byte(rawScopes), &cred.Scopes); err != nil {
		return security.Credential{}, fmt.Errorf("storage: decode token scopes: %w", err)
	}
	parsedRole, ok := security.ParseRole(role)
	if !ok {
		// A user-bound credential without a live membership is dead: a removed
		// member must not fall back to owner (CONSTITUTION §3a).
		if cred.UserID != "" {
			return security.Credential{}, security.ErrCredentialNotFound
		}
		// Legacy account principals predate memberships and own their account.
		parsedRole = security.RoleOwner
	}
	cred.Role = parsedRole
	if expiresAt != "" {
		t, err := parseTime(expiresAt)
		if err != nil {
			return security.Credential{}, err
		}
		cred.ExpiresAt = t
	}
	if revokedAt != "" {
		t, err := parseTime(revokedAt)
		if err != nil {
			return security.Credential{}, err
		}
		cred.RevokedAt = t
	}
	return cred, nil
}

// SiteAccountActive checks access for site-scoped management links that do
// not use a management bearer credential.
func (s *Store) SiteAccountActive(ctx context.Context, siteID string) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM sites s JOIN accounts a ON a.id = s.account_id
		              WHERE s.id = ? AND a.status = 'active')`, siteID).Scan(&active)
	return active, err
}

// GetToken returns credential metadata (never the plaintext).
func (s *Store) GetToken(ctx context.Context, id string) (model.Token, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, principal_id, COALESCE(site_id, ''), token_prefix, scopes, created_at,
		        COALESCE(expires_at, ''), COALESCE(revoked_at, '')
		 FROM tokens WHERE id = ?`, id)
	return scanToken(row)
}

// ListTokens returns credential metadata for an account.
func (s *Store) ListTokens(ctx context.Context, accountID string) ([]model.Token, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.id, t.principal_id, COALESCE(t.site_id, ''), t.token_prefix, t.scopes, t.created_at,
		        COALESCE(t.expires_at, ''), COALESCE(t.revoked_at, '')
		 FROM tokens t JOIN principals p ON p.id = t.principal_id
		 WHERE p.account_id = ? ORDER BY t.created_at ASC, t.id ASC`, accountID)
	if err != nil {
		return nil, fmt.Errorf("storage: list tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.Token, 0)
	for rows.Next() {
		token, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate tokens: %w", err)
	}
	return out, nil
}

func scanToken(row rowScanner) (model.Token, error) {
	var t model.Token
	var rawScopes, createdAt, expiresAt, revokedAt string
	if err := row.Scan(&t.ID, &t.PrincipalID, &t.SiteID, &t.Prefix, &rawScopes, &createdAt,
		&expiresAt, &revokedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Token{}, ErrNotFound
		}
		return model.Token{}, fmt.Errorf("storage: scan token: %w", err)
	}
	if err := json.Unmarshal([]byte(rawScopes), &t.Scopes); err != nil {
		return model.Token{}, fmt.Errorf("storage: decode token scopes: %w", err)
	}
	created, err := parseTime(createdAt)
	if err != nil {
		return model.Token{}, err
	}
	t.CreatedAt = created
	if t.ExpiresAt, err = parseOptionalTime(expiresAt); err != nil {
		return model.Token{}, err
	}
	if t.RevokedAt, err = parseOptionalTime(revokedAt); err != nil {
		return model.Token{}, err
	}
	return t, nil
}

func parseOptionalTime(raw string) (*time.Time, error) {
	if raw == "" {
		return nil, nil
	}
	t, err := parseTime(raw)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
