// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package auth

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/audit"
	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/clientip"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/sessioncache"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain/session"
	userdomain "github.com/yousysadmin/mailyard/internal/domain/user"
	amodel "github.com/yousysadmin/mailyard/internal/models/audit"
	sessmodel "github.com/yousysadmin/mailyard/internal/models/session"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// heldSessions runs something between the moment a sign-in was judged
// and the moment its session is written.
type heldSessions struct {
	store.SessionStore
	meanwhile func()
}

func (s *heldSessions) Open(ctx context.Context, m *sessmodel.Session, u *usermodel.User) (bool, error) {
	if s.meanwhile != nil {
		s.meanwhile()
	}

	return s.SessionStore.Open(ctx, m, u)
}

// signInRuntime is a runtime that can sign a local account in, behind a
// proxy that names the caller.
func signInRuntime(t *testing.T) (*env.Runtime, *fiber.App, *Handler) {
	t.Helper()
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)

	rt := &env.Runtime{Config: &env.Config{}, Sessions: sessioncache.New()}
	rt.Config.Auth.Local.Enabled = true
	rt.Config.Auth.JWTSecret = "jwt-secret-jwt-secret-jwt-secret-jwt"
	rt.Crypto = crypto.New("0123456789abcdef0123456789abcdef")
	rt.Store = &store.Store{User: userdomain.NewStore(db), Session: session.NewStore(db)}
	h := &Handler{Runtime: rt}

	// 0.0.0.0 is the peer app.Test reports.
	res, err := clientip.New([]string{"0.0.0.0/32"})
	if err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		res.Stamp(c)

		return c.Next()
	})
	app.Post("/login", h.Login)

	return rt, app, h
}

func seedLocal(t *testing.T, rt *env.Runtime, email, password string) *usermodel.User {
	t.Helper()
	hash, err := authenticator.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}

	u := &usermodel.User{ID: ids.New(), Email: email, PasswordHash: hash, EmailVerified: true, EmailProven: true}
	if err := rt.Store.User.Put(t.Context(), u); err != nil {
		t.Fatal(err)
	}

	return u
}

func signIn(t *testing.T, app *fiber.App, email, password, from string) (status int, cookie bool) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/login",
		strings.NewReader(`{"email":"`+email+`","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", from)
	res, err := app.Test(req, fiber.TestConfig{Timeout: 0})
	if err != nil {
		t.Error(err)

		return 0, false
	}

	_ = res.Body.Close()
	for _, ck := range res.Cookies() {
		if strings.HasSuffix(ck.Name, SessionCookie) && ck.Value != "" {
			cookie = true
		}
	}

	return res.StatusCode, cookie
}

// A sign-in judged on the old credential opens nothing once the
// credential changed, though it was right when it was checked. The
// change has revoked the sessions it could see, and this one was not
// there yet.
func TestASignInInFlightDoesNotOutliveACredentialChange(t *testing.T) {
	rt, app, _ := signInRuntime(t)
	held := &heldSessions{SessionStore: rt.Store.Session}
	rt.Store.Session = held
	ctx := t.Context()

	for i, tc := range []struct {
		name   string
		change func(u *usermodel.User) error
		want   int
	}{
		{"nothing changed", func(*usermodel.User) error { return nil }, fiber.StatusOK},
		{"password replaced", func(u *usermodel.User) error {
			return rt.Store.User.SetPassword(ctx, u.ID, "another-hash")
		}, fiber.StatusUnauthorized},
		{"second factor enabled", func(u *usermodel.User) error {
			return rt.Store.User.SetTOTP(ctx, u.ID, "sealed", true)
		}, fiber.StatusUnauthorized},
		{"account disabled", func(u *usermodel.User) error {
			off := *u
			off.Disabled = true

			return rt.Store.User.Put(ctx, &off)
		}, fiber.StatusUnauthorized},
		{"account deleted", func(u *usermodel.User) error {
			return rt.Store.User.Delete(ctx, u.ID)
		}, fiber.StatusUnauthorized},
	} {
		u := seedLocal(t, rt, fmt.Sprintf("race%d@example.invalid", i), "the-first-password")
		held.meanwhile = func() {
			if err := tc.change(u); err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}

			if _, err := held.RevokeAllForUser(ctx, u.ID); err != nil {
				t.Errorf("%s: revoke: %v", tc.name, err)
			}
		}

		status, cookie := signIn(t, app, u.Email, "the-first-password", "203.0.113.5")
		live, err := held.ListForUser(ctx, u.ID, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}

		open := tc.want == fiber.StatusOK
		if status != tc.want || cookie != open || (len(live) == 1) != open {
			t.Errorf("%s: status %d, cookie %v, %d live sessions, want status %d", tc.name, status, cookie, len(live), tc.want)
		}
	}
}

// evaluated counts the passwords that were looked at, from the reason
// each refusal was recorded with.
type evaluated struct{ wrong, locked atomic.Int32 }

func (e *evaluated) Put(_ context.Context, ev *amodel.Event) error {
	switch ev.Detail {
	case "wrong password":
		e.wrong.Add(1)
	case "account locked":
		e.locked.Add(1)
	}

	return nil
}

// A burst of guesses is held to the same count as guesses sent one after
// another, from one subscriber or from many, and the owner still gets in
// from an address of their own once one subscriber locked the account.
func TestABurstOfGuessesIsHeldToTheLimit(t *testing.T) {
	const burst = 30

	for _, tc := range []struct {
		name string
		from func(i int) string

		// most is the ceiling. One subscriber may get one attempt over the
		// lock: its first, when the others took the ten before it.
		most int32

		// owner says whether a fresh address is still admitted.
		owner bool
	}{
		{"one IPv6 /64", func(i int) string { return fmt.Sprintf("2001:db8:3::%x", i+1) }, loginMaxFailures + 1, true},
		{"an address each", func(i int) string { return fmt.Sprintf("198.51.100.%d", i+1) }, 2 * loginMaxFailures, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, app, _ := signInRuntime(t)
			seen := &evaluated{}
			rt.Audit = audit.New(seen, slog.New(slog.DiscardHandler))
			u := seedLocal(t, rt, "burst@example.invalid", "the-right-password")

			var wg sync.WaitGroup
			for i := range burst {
				wg.Go(func() { signIn(t, app, u.Email, "a-wrong-guess", tc.from(i)) })
			}

			wg.Wait()

			status, _ := signIn(t, app, u.Email, "the-right-password", "203.0.113.9")
			rt.Audit.Close(5 * time.Second)

			if got := seen.wrong.Load(); got < loginMaxFailures || got > tc.most {
				t.Errorf("%d of %d wrong guesses were evaluated, want %d to %d", got, burst, loginMaxFailures, tc.most)
			}

			if (status == fiber.StatusOK) != tc.owner {
				t.Errorf("the owner's sign-in answered %d, want admitted %v", status, tc.owner)
			}
		})
	}
}

// countedCodes counts the recovery codes that were compared.
type countedCodes struct {
	store.UserStore
	compared atomic.Int32
}

func (s *countedCodes) ClaimRecoveryCode(ctx context.Context, userID, hash string) (bool, error) {
	s.compared.Add(1)

	return s.UserStore.ClaimRecoveryCode(ctx, userID, hash)
}

// The same for the second factor.
func TestABurstOfCodesIsHeldToTheLimit(t *testing.T) {
	rt, _, h := signInRuntime(t)
	u := seedLocal(t, rt, "codes@example.invalid", "the-right-password")
	counted := &countedCodes{UserStore: rt.Store.User}
	rt.Store.User = counted

	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		if h.consumeSecondFactor(c, u, "aaaa-aaaa-aaaa-aaaa") {
			return c.SendStatus(fiber.StatusOK)
		}

		return c.SendStatus(fiber.StatusUnauthorized)
	})

	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			res, err := app.Test(httptest.NewRequest(http.MethodPost, "/", nil), fiber.TestConfig{Timeout: 0})
			if err != nil {
				t.Error(err)

				return
			}

			_ = res.Body.Close()
		})
	}

	wg.Wait()
	if got := counted.compared.Load(); got != totpMaxFailures {
		t.Errorf("%d codes were compared, want %d", got, totpMaxFailures)
	}
}

// A password change is written over the password it proved and no other,
// so one in flight does not undo a reset.
func TestAPasswordChangeDoesNotUndoAReset(t *testing.T) {
	rt, _, _ := signInRuntime(t)
	u := seedLocal(t, rt, "change@example.invalid", "the-first-password")
	if err := rt.Store.User.SetPassword(t.Context(), u.ID, "the-reset-hash"); err != nil {
		t.Fatal(err)
	}

	replaced, err := rt.Store.User.ReplacePassword(t.Context(), u.ID, u.PasswordHash, "the-intruders-hash")
	if err != nil || replaced {
		t.Fatalf("replaced = %v, %v, want refused", replaced, err)
	}

	got, err := rt.Store.User.GetByID(t.Context(), u.ID)
	if err != nil || got.PasswordHash != "the-reset-hash" {
		t.Fatalf("stored hash %q, %v", got.PasswordHash, err)
	}

	replaced, err = rt.Store.User.ReplacePassword(t.Context(), u.ID, "the-reset-hash", "the-next-hash")
	if err != nil || !replaced {
		t.Fatalf("replaced = %v, %v, want written", replaced, err)
	}
}
