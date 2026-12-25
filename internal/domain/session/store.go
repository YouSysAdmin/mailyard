// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package session persists tracked sign-ins and serves the
// list/revoke surface.
package session

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/yousysadmin/mailyard/internal/database"
	smodel "github.com/yousysadmin/mailyard/internal/models/session"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// Store persists tracked sign-ins. Not project scoped - these belong
// to the installation, not to a tenant.
type Store struct {
	database.Base
}

// NewStore builds the store on db, wiring the shared query helpers
// through database.Base.
func NewStore(db *sql.DB) *Store {
	return &Store{Base: database.NewBase(db)}
}

const sessionSelect = `
SELECT id, user_id, user_agent, ip, created_at, last_seen_at, expires_at, revoked,
       auth_provider_id,
       COALESCE((SELECT o.name FROM oauth_providers o WHERE o.id = sessions.auth_provider_id), '')
FROM sessions`

// Get is the auth-path lookup, keyed by the token's jti. Not user
// scoped - the token names the session.
func (s *Store) Get(ctx context.Context, id string) (*smodel.Session, error) {
	row := s.QueryRow(ctx, sessionSelect+` WHERE id = ?`, id)
	m, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return m, err
}

// ListForUser returns a user's sessions, newest first. Expired rows
// are filtered out here rather than deleted, so the retention job
// stays the only thing that removes data.
func (s *Store) ListForUser(ctx context.Context, userID string, now time.Time) ([]*smodel.Session, error) {
	rows, err := s.Query(ctx, sessionSelect+`
        WHERE user_id = ? AND revoked = FALSE AND expires_at > ?
        ORDER BY last_seen_at DESC`, userID, now)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*smodel.Session
	for rows.Next() {
		m, err := scanSession(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, m)
	}

	return out, rows.Err()
}

// Open inserts the session of a sign-in that was judged on u, and
// reports whether it did. It does not when the account was deleted or
// disabled since u was read, or when its password or second factor is no
// longer the one the sign-in proved.
//
// The condition and the insert are one statement holding the account row
// FOR SHARE, which orders it against the credential change: before it,
// where the change revokes this row with the rest, or after it, where
// the condition no longer holds. An insert with no condition lands after
// the revoke and leaves the old password a live session.
func (s *Store) Open(ctx context.Context, m *smodel.Session, u *usermodel.User) (bool, error) {
	now := time.Now().UTC()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}

	if m.LastSeenAt.IsZero() {
		m.LastSeenAt = now
	}

	res, err := s.Exec(ctx, `
        INSERT INTO sessions (
            id, user_id, user_agent, ip, created_at, last_seen_at, expires_at, revoked,
            auth_provider_id
        )
        SELECT ?, u.id, ?, ?, ?, ?, ?, FALSE, ?
        FROM users u
        WHERE u.id = ? AND NOT u.disabled
          AND u.password_hash IS NOT DISTINCT FROM ?
          AND u.totp_enabled = ?
        FOR SHARE OF u
    `, m.ID, m.UserAgent, m.IP, m.CreatedAt, m.LastSeenAt, m.ExpiresAt,
		database.NullStr(m.AuthProviderID), m.UserID,
		database.NullStr(u.PasswordHash), u.TOTPEnabled)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// Revoke kills one live session. Scoped by user so a caller can only
// revoke their own - the id alone is not authority. false means no
// such session, or one already revoked.
func (s *Store) Revoke(ctx context.Context, userID, id string) (bool, error) {
	res, err := s.Exec(ctx, `UPDATE sessions SET revoked = TRUE WHERE user_id = ? AND id = ? AND revoked = FALSE`, userID, id)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// RevokeOthers kills every session for a user except the one named,
// the "sign out everywhere else" action.
//
// An empty keepID names no session to keep, so every session goes.
// It is bound as a NULL, which is distinct from every id, because an
// empty string compared against the uuid column fails the statement.
func (s *Store) RevokeOthers(ctx context.Context, userID, keepID string) (int64, error) {
	res, err := s.Exec(ctx, `
        UPDATE sessions SET revoked = TRUE
        WHERE user_id = ? AND id IS DISTINCT FROM ?::uuid AND revoked = FALSE`,
		userID, database.NullStr(keepID))
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// RevokeAllForUser kills every session for a user. Used when an admin
// disables an account or a password is reset - a credential change
// that leaves old sessions alive is not a credential change.
func (s *Store) RevokeAllForUser(ctx context.Context, userID string) (int64, error) {
	res, err := s.Exec(ctx, `UPDATE sessions SET revoked = TRUE WHERE user_id = ? AND revoked = FALSE`, userID)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// Touch refreshes last_seen_at. Called at most once per touchInterval
// per session by the auth middleware - writing on every request
// would put a database write in front of every read the console
// makes.
func (s *Store) Touch(ctx context.Context, id string, t time.Time) error {
	_, err := s.Exec(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ?`, t, id)

	return err
}

// PurgeExpired drops rows that can no longer authenticate. Revoked
// rows are kept until they would have expired anyway, so a user can
// still see a recent "signed out everywhere" in their list.
func (s *Store) PurgeExpired(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `DELETE FROM sessions WHERE expires_at < ?`, before)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

func scanSession(r interface{ Scan(...any) error }) (*smodel.Session, error) {
	var m smodel.Session
	if err := r.Scan(&m.ID, &m.UserID, &m.UserAgent, &m.IP,
		&m.CreatedAt, &m.LastSeenAt, &m.ExpiresAt, &m.Revoked,
		database.Str(&m.AuthProviderID), &m.AuthProviderName); err != nil {
		return nil, err
	}

	return &m, nil
}
