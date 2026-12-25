package user

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// Store persists accounts. Not project scoped - these belong to the
// installation, not to a tenant.
type Store struct {
	database.Base
}

// NewStore binds the user store to db.
func NewStore(db *sql.DB) *Store {
	return &Store{Base: database.NewBase(db)}
}

const userSelect = `
SELECT id, email, password_hash, account_type, admin, disabled,
       email_verified, email_proven, totp_secret, totp_enabled, created_at, last_login_at,
       (SELECT COUNT(*) FROM user_passkeys p WHERE p.user_id = users.id)
FROM users`

// Get fetches a user by email (the login key). Returns (nil, nil)
// when the row is missing so the auth handler can return a uniform
// "invalid credentials" without leaking which half was wrong.
func (s *Store) Get(ctx context.Context, email string) (*usermodel.User, error) {
	row := s.QueryRow(ctx, userSelect+` WHERE email = ?`, email)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return u, err
}

// GetByID returns one account by id, or nil when there is no such row.
func (s *Store) GetByID(ctx context.Context, id string) (*usermodel.User, error) {
	row := s.QueryRow(ctx, userSelect+` WHERE id = ?`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return u, err
}

// Put upserts the user keyed by id. An empty PasswordHash is stored
// as SQL NULL rather than an empty string, so an OIDC-only account
// holds no value that a comparison could ever match.
func (s *Store) Put(ctx context.Context, u *usermodel.User) error {
	return s.put(ctx, s.DB(), u)
}

// execer is the half of *sql.DB and *sql.Tx that put needs.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) put(ctx context.Context, db execer, u *usermodel.User) error {
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}

	if u.AccountType == 0 {
		u.AccountType = usermodel.AccountLocal
	}

	_, err := db.ExecContext(ctx, s.Q(`
        INSERT INTO users (
            id, email, password_hash, account_type, admin, disabled,
            email_verified, email_proven, totp_secret, totp_enabled, created_at, last_login_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            email           = excluded.email,
            password_hash   = excluded.password_hash,
            account_type    = excluded.account_type,
            admin           = excluded.admin,
            disabled        = excluded.disabled,
            email_verified  = excluded.email_verified,
            email_proven    = excluded.email_proven,
            totp_secret     = excluded.totp_secret,
            totp_enabled    = excluded.totp_enabled,
            last_login_at   = excluded.last_login_at
    `),
		u.ID, u.Email,
		database.NullStr(u.PasswordHash),
		int(u.AccountType), u.Admin, u.Disabled, u.EmailVerified, u.EmailProven,
		u.TOTPSecret, u.TOTPEnabled, u.CreatedAt, database.NullTime(u.LastLoginAt),
	)

	return err
}

// ErrLastAdmin is PutKeepingAnAdmin refusing to leave the installation
// with nobody who can administer it.
var ErrLastAdmin = errors.New("this is the last enabled administrator")

// PutKeepingAnAdmin writes the row like Put, unless doing so would
// leave no enabled administrator. The administrators are locked first,
// so two demotions at once cannot both succeed. Compare lockOwners in
// the project store.
func (s *Store) PutKeepingAnAdmin(ctx context.Context, u *usermodel.User) error {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer func() { _ = tx.Rollback() }()

	others, _, err := s.lockActiveAdmins(ctx, tx, u.ID)
	if err != nil {
		return err
	}

	if others == 0 && (!u.Admin || u.Disabled) {
		return ErrLastAdmin
	}

	if err := s.put(ctx, tx, u); err != nil {
		return err
	}

	return tx.Commit()
}

// DeleteKeepingAnAdmin removes the row like Delete, unless it is the
// last enabled administrator. Same lock as PutKeepingAnAdmin, so a
// demotion and a deletion racing each other cannot both succeed.
func (s *Store) DeleteKeepingAnAdmin(ctx context.Context, id string) error {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer func() { _ = tx.Rollback() }()

	others, target, err := s.lockActiveAdmins(ctx, tx, id)
	if err != nil {
		return err
	}

	if target && others == 0 {
		return ErrLastAdmin
	}

	if _, err := tx.ExecContext(ctx, s.Q(`DELETE FROM users WHERE id = ?`), id); err != nil {
		return err
	}

	return tx.Commit()
}

// lockActiveAdmins locks the enabled administrators, counts the ones
// that are not exceptID, and reports whether exceptID is one of them.
func (s *Store) lockActiveAdmins(ctx context.Context, tx *sql.Tx, exceptID string) (others int, target bool, err error) {
	rows, err := tx.QueryContext(ctx, s.Q(`
        SELECT id FROM users WHERE admin AND NOT disabled FOR UPDATE
    `))
	if err != nil {
		return 0, false, err
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, false, err
		}

		if id == exceptID {
			target = true
		} else {
			others++
		}
	}

	return others, target, rows.Err()
}

// PutFirst inserts u under a lock that makes "first" mean exactly
// one, as an administrator when no user exists yet, and reports
// whether u was first. With onlyIfFirst nothing is written once users
// exist (bootstrap), without it u is written either way (an identity
// provider's auto-registration).
func (s *Store) PutFirst(ctx context.Context, u *usermodel.User, onlyIfFirst bool) (bool, error) {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}

	defer func() { _ = tx.Rollback() }()

	// One lock for the whole table, held to commit.
	if _, err := tx.ExecContext(ctx, s.Q(`SELECT pg_advisory_xact_lock(hashtext('users.first'))`)); err != nil {
		return false, err
	}

	var n int
	if err := tx.QueryRowContext(ctx, s.Q(`SELECT COUNT(*) FROM users`)).Scan(&n); err != nil {
		return false, err
	}

	first := n == 0
	if !first && onlyIfFirst {
		return false, nil
	}

	u.Admin = first
	if err := s.put(ctx, tx, u); err != nil {
		return false, err
	}

	return first, tx.Commit()
}

// provesMailbox is the email_proven an account has once the owner of its
// mailbox acted. An account with a second factor or a passkey stays as
// it was: somebody else may have enrolled them, a mailbox does not
// remove them, and linking an identity provider would then let two
// people into one account. Reclaim is the way out.
const provesMailbox = `email_proven OR (NOT totp_enabled
                AND NOT EXISTS (SELECT 1 FROM user_passkeys p WHERE p.user_id = users.id))`

// MarkEmailVerified records a confirmed address: the account may sign
// in, and the address is proven where provesMailbox says so. A dedicated
// UPDATE rather than a Put so the confirm handler cannot lose a
// concurrent change to the rest of the row.
func (s *Store) MarkEmailVerified(ctx context.Context, userID string) error {
	_, err := s.Exec(ctx, `
        UPDATE users SET email_verified = TRUE, email_proven = `+provesMailbox+`
        WHERE id = ?`, userID)

	return err
}

// ResetPassword stores the password of a mailed reset, which confirms
// the address as MarkEmailVerified does. The second factor, the recovery
// codes and the passkeys stay: a mailbox is no reason to drop them, and
// a person who lost them goes to an administrator.
func (s *Store) ResetPassword(ctx context.Context, userID, hash string) error {
	_, err := s.Exec(ctx, `
        UPDATE users SET password_hash = ?, email_verified = TRUE, email_proven = `+provesMailbox+`
        WHERE id = ?`, database.NullStr(hash), userID)

	return err
}

// SetPassword writes the hash and nothing else.
//
// Setting the field on a User that was read and calling Put would write
// the whole row, so an administrator disabling the account between that
// read and that write has the change undone and a locked-out account
// walks back in through its own password reset. `admin` and
// `email_verified` travel the same way.
// Same reasoning as MarkEmailVerified above, which is the precedent this
// follows.
func (s *Store) SetPassword(ctx context.Context, userID, hash string) error {
	_, err := s.Exec(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`,
		database.NullStr(hash), userID)

	return err
}

// ReplacePassword is SetPassword for the owner's own change: it writes
// only while oldHash is still the stored one, and reports whether it
// did. A change that verified the old password before a reset landed
// must not put its own password over the reset.
func (s *Store) ReplacePassword(ctx context.Context, userID, oldHash, hash string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE users SET password_hash = ?
        WHERE id = ? AND password_hash IS NOT DISTINCT FROM ?
    `, database.NullStr(hash), userID, database.NullStr(oldHash))
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// Reclaim hands an account whose address was never proven to the owner
// of that address, and reports whether there was one to hand over. The
// password is replaced, or removed when hash is empty, and everything
// else its earlier holder could sign in with goes in the same
// transaction: passkeys, second factor, recovery codes and sessions.
//
// An administrator's act, never a mailed link's. False, with nothing
// written, for an account already proven.
func (s *Store) Reclaim(ctx context.Context, userID, hash string) (bool, error) {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}

	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.Q(`
        UPDATE users SET
            password_hash      = ?,
            email_verified     = TRUE,
            email_proven       = TRUE,
            totp_secret        = '',
            totp_enabled       = FALSE,
            totp_failures      = 0,
            totp_locked_until  = NULL,
            login_failures     = 0,
            login_locked_until = NULL
        WHERE id = ? AND NOT email_proven
    `), database.NullStr(hash), userID)
	if err != nil {
		return false, err
	}

	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}

	if _, err := tx.ExecContext(ctx, s.Q(`DELETE FROM user_passkeys WHERE user_id = ?`), userID); err != nil {
		return false, err
	}

	if _, err := tx.ExecContext(ctx, s.Q(`DELETE FROM user_recovery_codes WHERE user_id = ?`), userID); err != nil {
		return false, err
	}

	if _, err := tx.ExecContext(ctx, s.Q(`UPDATE sessions SET revoked = TRUE WHERE user_id = ? AND revoked = FALSE`), userID); err != nil {
		return false, err
	}

	return true, tx.Commit()
}

// SetTOTP writes the second-factor columns and nothing else, for the
// reason on SetPassword: enrolling or removing a second factor is not a
// statement about whether the account is disabled or an administrator,
// and a full-row write makes it one.
func (s *Store) SetTOTP(ctx context.Context, userID, secret string, enabled bool) error {
	_, err := s.Exec(ctx, `UPDATE users SET totp_secret = ?, totp_enabled = ? WHERE id = ?`,
		secret, enabled, userID)

	return err
}

// Delete removes one account by id.
func (s *Store) Delete(ctx context.Context, id string) error {
	_, err := s.Exec(ctx, `DELETE FROM users WHERE id = ?`, id)

	return err
}

// ClaimTOTPStep records step as spent for this user and reports
// whether the claim succeeded.
//
// The guard is the WHERE clause, not a read-then-write in Go: two
// requests presenting the same code at the same instant would both
// pass a check-then-set, and the whole point is that a code works
// once. The engine settles it - exactly one UPDATE matches, the
// other affects no rows and is refused.
//
// The comparison is strictly-less-than, so replaying a code is
// refused and so is going backwards to an earlier step within the
// skew window.
func (s *Store) ClaimTOTPStep(ctx context.Context, userID string, step uint64) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE users SET totp_last_step = ?
        WHERE id = ? AND totp_last_step < ?
    `, step, userID, step)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		// A driver that cannot report this cannot support the guard.
		// Refuse rather than silently accepting every replay.
		return false, err
	}

	return n > 0, nil
}

// Find is List narrowed by f, with the count of what f matches.
// Unscoped like List: accounts belong to the installation.
func (s *Store) Find(ctx context.Context, f store.UserFilter) ([]*usermodel.User, int, error) {
	var where strings.Builder
	where.WriteString(` WHERE TRUE`)
	var args []any
	if f.Query != "" {
		where.WriteString(` AND email ILIKE ? ESCAPE '\'`)
		args = append(args, "%"+database.EscapeLike(f.Query)+"%")
	}

	if f.Admin != nil {
		where.WriteString(` AND admin = ?`)
		args = append(args, *f.Admin)
	}

	if f.Disabled != nil {
		where.WriteString(` AND disabled = ?`)
		args = append(args, *f.Disabled)
	}

	var total int
	if err := s.QueryRow(ctx, `SELECT COUNT(*) FROM users`+where.String(), args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	var sb strings.Builder
	sb.WriteString(userSelect)
	sb.WriteString(where.String())
	sb.WriteString(` ORDER BY created_at ASC`)
	if f.Limit > 0 {
		sb.WriteString(` LIMIT ? OFFSET ?`)
		args = append(args, f.Limit, f.Offset)
	}

	rows, err := s.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, 0, err
	}

	defer func() { _ = rows.Close() }()
	out := []*usermodel.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, err
		}

		out = append(out, u)
	}

	return out, total, rows.Err()
}

// List returns every account.
func (s *Store) List(ctx context.Context) ([]*usermodel.User, error) {
	rows, err := s.Query(ctx, userSelect+` ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*usermodel.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, u)
	}

	return out, rows.Err()
}

// Count returns how many accounts exist.
func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)

	return n, err
}

// TouchLastLogin stamps a successful sign-in. Keyed by email because
// that is what the caller just authenticated with.
func (s *Store) TouchLastLogin(ctx context.Context, email string) error {
	_, err := s.Exec(ctx, `UPDATE users SET last_login_at = ? WHERE email = ?`, time.Now().UTC(), email)

	return err
}

func scanUser(r interface{ Scan(...any) error }) (*usermodel.User, error) {
	var u usermodel.User
	var passwordHash sql.NullString
	var lastLogin sql.NullTime
	// Admin / Disabled scan straight into bool over Postgres' native
	// BOOLEAN.
	var accountType int
	if err := r.Scan(&u.ID, &u.Email, &passwordHash, &accountType,
		&u.Admin, &u.Disabled, &u.EmailVerified, &u.EmailProven, &u.TOTPSecret, &u.TOTPEnabled,
		&u.CreatedAt, &lastLogin, &u.PasskeyCount); err != nil {
		return nil, err
	}

	u.PasswordHash = passwordHash.String
	u.AccountType = usermodel.AccountType(accountType)
	if lastLogin.Valid {
		u.LastLoginAt = new(lastLogin.Time)
	}

	return &u, nil
}

// ReserveTOTPAttempt counts one second-factor code BEFORE it is evaluated and
// reports whether it may be. False means the account is locked, or gone.
// The attempt that reaches limit starts the lock and resets the count,
// so last says a wrong answer to it leaves the account locked. A right
// answer clears both.
//
// One conditional UPDATE, so a burst cannot have more than limit
// attempts evaluated, on however many nodes: a lock that is read first
// and counted afterwards lets through everything that arrives between.
func (s *Store) ReserveTOTPAttempt(ctx context.Context, userID string, limit int, lock time.Duration) (reserved, last bool, err error) {
	err = s.QueryRow(ctx, `
        UPDATE users SET
            totp_locked_until = CASE WHEN totp_failures + 1 >= ?
                THEN now() + make_interval(secs => ?) END,
            totp_failures = CASE WHEN totp_failures + 1 >= ? THEN 0 ELSE totp_failures + 1 END
        WHERE id = ? AND (totp_locked_until IS NULL OR totp_locked_until <= now())
        RETURNING totp_locked_until IS NOT NULL
    `, limit, lock.Seconds(), limit, userID).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}

	return err == nil, last, err
}

// ClearTOTPFailures forgets the count and the lock after a right code.
func (s *Store) ClearTOTPFailures(ctx context.Context, userID string) error {
	_, err := s.Exec(ctx, `UPDATE users SET totp_failures = 0, totp_locked_until = NULL WHERE id = ?`, userID)

	return err
}

// ReserveLoginAttempt counts one password BEFORE it is evaluated and
// reports whether it may be. False means the account is locked, or gone.
// The attempt that reaches limit starts the lock and resets the count,
// so last says a wrong answer to it leaves the account locked. A right
// answer clears both.
//
// One conditional UPDATE, so a burst cannot have more than limit
// attempts evaluated, on however many nodes: a lock that is read first
// and counted afterwards lets through everything that arrives between.
func (s *Store) ReserveLoginAttempt(ctx context.Context, userID string, limit int, lock time.Duration) (reserved, last bool, err error) {
	err = s.QueryRow(ctx, `
        UPDATE users SET
            login_locked_until = CASE WHEN login_failures + 1 >= ?
                THEN now() + make_interval(secs => ?) END,
            login_failures = CASE WHEN login_failures + 1 >= ? THEN 0 ELSE login_failures + 1 END
        WHERE id = ? AND (login_locked_until IS NULL OR login_locked_until <= now())
        RETURNING login_locked_until IS NOT NULL
    `, limit, lock.Seconds(), limit, userID).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}

	return err == nil, last, err
}

// ClearLoginFailures forgets the count and the lock after a right
// password.
func (s *Store) ClearLoginFailures(ctx context.Context, userID string) error {
	_, err := s.Exec(ctx, `UPDATE users SET login_failures = 0, login_locked_until = NULL WHERE id = ?`, userID)

	return err
}

// ReplaceRecoveryCodes stores a fresh set, dropping whatever the account
// had. One transaction: a failure half way must not leave the owner
// with some of the old set and some of the new.
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, userID string, hashes []string) error {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			slog.Warn("store: rollback failed", "err", rerr)
		}
	}()
	if _, err := tx.ExecContext(ctx, s.Q(`DELETE FROM user_recovery_codes WHERE user_id = ?`), userID); err != nil {
		return err
	}

	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, s.Q(`
            INSERT INTO user_recovery_codes (id, user_id, code_hash) VALUES (?, ?, ?)
        `), ids.New(), userID, h); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// ClaimRecoveryCode spends the code whose hash matches, once.
func (s *Store) ClaimRecoveryCode(ctx context.Context, userID, hash string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE user_recovery_codes SET used_at = now()
        WHERE user_id = ? AND code_hash = ? AND used_at IS NULL
    `, userID, hash)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	return n > 0, nil
}

// RemainingRecoveryCodes counts the unspent codes.
func (s *Store) RemainingRecoveryCodes(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.QueryRow(ctx, `
        SELECT count(*) FROM user_recovery_codes WHERE user_id = ? AND used_at IS NULL
    `, userID).Scan(&n)

	return n, err
}

// DeleteRecoveryCodes removes every code the account has.
func (s *Store) DeleteRecoveryCodes(ctx context.Context, userID string) error {
	_, err := s.Exec(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID)

	return err
}
