// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/sessioncache"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain/passwordreset"
	"github.com/yousysadmin/mailyard/internal/domain/session"
	"github.com/yousysadmin/mailyard/internal/domain/signupverify"
	"github.com/yousysadmin/mailyard/internal/domain/store"
	userdomain "github.com/yousysadmin/mailyard/internal/domain/user"
	prmodel "github.com/yousysadmin/mailyard/internal/models/passwordreset"
	svmodel "github.com/yousysadmin/mailyard/internal/models/signupverify"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// Whoever registers an address first chooses the row's password, so a
// mailbox owner clicking the link must not turn that password into a
// working credential. Confirming takes the password as well, and a
// wrong one leaves the link unspent and the account unverified.
func TestConfirmingAnAddressTakesTheAccountPassword(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)

	rt := &env.Runtime{Config: &env.Config{}}
	rt.Config.Auth.Local.Enabled = true
	rt.Store = &store.Store{User: userdomain.NewStore(db), SignupVerify: signupverify.NewStore(db)}
	h := &Handler{Runtime: rt}

	hash, err := authenticator.HashPassword("the-squatters-password")
	if err != nil {
		t.Fatal(err)
	}

	u := &usermodel.User{ID: ids.New(), Email: "victim@example.invalid", PasswordHash: hash}
	if err := rt.Store.User.Put(t.Context(), u); err != nil {
		t.Fatal(err)
	}

	token := strings.Repeat("t", 40)
	if err := rt.Store.SignupVerify.Put(t.Context(), &svmodel.Token{
		ID: ids.New(), UserID: u.ID, TokenHash: svmodel.Hash(token), ExpiresAt: time.Now().UTC().Add(svmodel.TTL),
	}); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	app.Post("/", h.VerifyEmailConfirm)
	confirm := func(body string) int {
		t.Helper()
		req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req, fiber.TestConfig{Timeout: 0})
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()

		return res.StatusCode
	}

	verified := func() bool {
		t.Helper()
		got, err := rt.Store.User.GetByID(t.Context(), u.ID)
		if err != nil {
			t.Fatal(err)
		}

		return got.EmailVerified
	}

	if status := confirm(`{"token":"` + token + `"}`); status != fiber.StatusBadRequest || verified() {
		t.Fatalf("the link alone: status %d, verified %v", status, verified())
	}

	if status := confirm(`{"token":"` + token + `","password":"a-wrong-guess"}`); status != fiber.StatusForbidden || verified() {
		t.Fatalf("a wrong password: status %d, verified %v", status, verified())
	}

	if status := confirm(`{"token":"` + token + `","password":"the-squatters-password"}`); status != fiber.StatusOK || !verified() {
		t.Fatalf("the registrant's own password: status %d, verified %v, the link was spent by a refusal", status, verified())
	}
}

// A mailbox owner who never chose the row's password confirms the
// address through a reset, which replaces that password in one step.
func TestAResetConfirmsTheAddress(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)

	rt := &env.Runtime{Config: &env.Config{}, Sessions: sessioncache.New()}
	rt.Config.Auth.Local.Enabled = true
	rt.Store = &store.Store{
		User: userdomain.NewStore(db), Session: session.NewStore(db), PasswordReset: passwordreset.NewStore(db),
	}
	h := &Handler{Runtime: rt}

	hash, err := authenticator.HashPassword("the-squatters-password")
	if err != nil {
		t.Fatal(err)
	}

	u := &usermodel.User{ID: ids.New(), Email: "owner@example.invalid", PasswordHash: hash}
	if err := rt.Store.User.Put(t.Context(), u); err != nil {
		t.Fatal(err)
	}

	token := strings.Repeat("r", 40)
	if err := rt.Store.PasswordReset.Put(t.Context(), &prmodel.Token{
		ID: ids.New(), UserID: u.ID, TokenHash: prmodel.Hash(token), ExpiresAt: time.Now().UTC().Add(prmodel.TTL),
	}); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	app.Post("/", h.PasswordResetConfirm)
	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(`{"token":"`+token+`","password":"the-owners-new-password"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req, fiber.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}

	_ = res.Body.Close()

	got, err := rt.Store.User.GetByID(t.Context(), u.ID)
	if err != nil {
		t.Fatal(err)
	}

	if res.StatusCode != fiber.StatusOK || !got.EmailVerified {
		t.Fatalf("reset: status %d, verified %v", res.StatusCode, got.EmailVerified)
	}
}
