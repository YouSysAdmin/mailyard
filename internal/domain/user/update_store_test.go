// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package user

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/sessioncache"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/passwordreset"
	"github.com/yousysadmin/mailyard/internal/domain/session"
	"github.com/yousysadmin/mailyard/internal/domain/signupverify"
	akmodel "github.com/yousysadmin/mailyard/internal/models/apikey"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// What an administrator's edit ends. A new address kills the links in
// the old mailbox, disabling ends the sessions, and an edit of neither
// leaves both alone.
func TestAnAdminEditEndsWhatItShould(t *testing.T) {
	for _, tc := range []struct {
		name, body                 string
		wantSession, wantResetLink bool
	}{
		{"unrelated edit", `{"email_verified": true}`, true, true},
		{"same address", `{"email": "a@example.com"}`, true, true},
		{"new address", `{"email": "b@example.com"}`, true, false},
		{"disabled", `{"disabled": true}`, false, true},
		{"new password", `{"password": "a-long-enough-password-1"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dbtest.Open(t)
			dbtest.Migrate(t, db)
			ctx := t.Context()
			users := NewStore(db)
			u := &usermodel.User{ID: ids.New(), Email: "a@example.com", AccountType: usermodel.AccountLocal}
			if err := users.Put(ctx, u); err != nil {
				t.Fatal(err)
			}

			later := time.Now().UTC().Add(time.Hour)
			dbtestExec(t, db, `INSERT INTO sessions (id, user_id, created_at, last_seen_at, expires_at) VALUES ($1, $2, now(), now(), $3)`, ids.New(), u.ID, later)
			dbtestExec(t, db, `INSERT INTO password_resets (id, user_id, token_hash, expires_at, created_at) VALUES ($1, $2, 'r', $3, now())`, ids.New(), u.ID, later)
			dbtestExec(t, db, `INSERT INTO signup_verifications (id, user_id, token_hash, expires_at, created_at) VALUES ($1, $2, 'v', $3, now())`, ids.New(), u.ID, later)

			h := &Handler{Runtime: &env.Runtime{
				Sessions: sessioncache.New(),
				Store: &store.Store{
					User: users, Session: session.NewStore(db),
					PasswordReset: passwordreset.NewStore(db), SignupVerify: signupverify.NewStore(db),
				},
			}}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals(domain.ContextKey, &domain.RequestContext{AdminAPIKey: &akmodel.Admin{ID: "k"}})

				return c.Next()
			})
			app.Patch("/users/:id", h.Update)
			req := httptest.NewRequest(http.MethodPatch, "/users/"+u.ID, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			// Hashing a password outlasts the default second under -race.
			res, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}

			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("answered %d", res.StatusCode)
			}

			alive := func(q string) bool {
				t.Helper()
				var n int
				//sqlconst:allow every caller passes a literal
				if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
					t.Fatal(err)
				}

				return n == 1
			}
			if got := alive(`SELECT COUNT(*) FROM sessions WHERE NOT revoked`); got != tc.wantSession {
				t.Errorf("session alive = %v, want %v", got, tc.wantSession)
			}

			if got := alive(`SELECT COUNT(*) FROM password_resets WHERE used_at IS NULL`); got != tc.wantResetLink {
				t.Errorf("reset link alive = %v, want %v", got, tc.wantResetLink)
			}

			wantVerify := tc.name != "new address"
			if got := alive(`SELECT COUNT(*) FROM signup_verifications WHERE used_at IS NULL`); got != wantVerify {
				t.Errorf("confirmation link alive = %v, want %v", got, wantVerify)
			}
		})
	}
}

func dbtestExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	//sqlconst:allow every caller passes a literal
	if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// A lockout that cannot be read is an error, never "not locked".
func TestALockoutThatCannotBeReadIsNotOpen(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s := NewStore(db)
	_ = db.Close()

	if reserved, _, err := s.ReserveTOTPAttempt(t.Context(), ids.New(), 5, time.Minute); err == nil || reserved {
		t.Error("ReserveTOTPAttempt admitted an attempt on a dead database")
	}

	if reserved, _, err := s.ReserveLoginAttempt(t.Context(), ids.New(), 5, time.Minute); err == nil || reserved {
		t.Error("ReserveLoginAttempt admitted an attempt on a dead database")
	}
}
