// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	coreoidc "github.com/yousysadmin/mailyard/internal/core/oidc"
	"github.com/yousysadmin/mailyard/internal/core/sessioncache"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain/oauthprovider"
	"github.com/yousysadmin/mailyard/internal/domain/passkey"
	"github.com/yousysadmin/mailyard/internal/domain/passwordreset"
	"github.com/yousysadmin/mailyard/internal/domain/session"
	userdomain "github.com/yousysadmin/mailyard/internal/domain/user"
	opmodel "github.com/yousysadmin/mailyard/internal/models/oauthprovider"
	pkmodel "github.com/yousysadmin/mailyard/internal/models/passkey"
	prmodel "github.com/yousysadmin/mailyard/internal/models/passwordreset"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// linkFixture is an installation with one identity provider and no
// platform mail.
type linkFixture struct {
	t    *testing.T
	rt   *env.Runtime
	h    *Handler
	prov *opmodel.Provider
	app  *fiber.App

	// identities is the real store, whatever a test puts in front of it.
	identities store.OAuthIdentityStore
}

func newLinkFixture(t *testing.T) *linkFixture {
	t.Helper()
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)

	rt := &env.Runtime{Config: &env.Config{}, Sessions: sessioncache.New()}
	rt.Config.Auth.Local.Enabled = true
	rt.Config.Auth.JWTSecret = "jwt-secret-jwt-secret-jwt-secret-jwt"
	rt.Crypto = crypto.New("0123456789abcdef0123456789abcdef")
	rt.Store = &store.Store{
		User: userdomain.NewStore(db), Session: session.NewStore(db), Passkey: passkey.NewStore(db),
		PasswordReset: passwordreset.NewStore(db),
		OAuthProvider: oauthprovider.NewStore(db, rt.Crypto), OAuthIdentity: oauthprovider.NewIdentityStore(db),
	}

	f := &linkFixture{t: t, rt: rt, h: &Handler{Runtime: rt}, app: fiber.New()}
	f.prov = &opmodel.Provider{ID: ids.New(), Name: "IdP", Slug: "idp", Type: opmodel.TypeOIDC,
		ClientID: "c", Enabled: true, AutoRegister: true}
	if err := rt.Store.OAuthProvider.Put(t.Context(), f.prov); err != nil {
		t.Fatal(err)
	}

	f.identities = rt.Store.OAuthIdentity
	f.app.Post("/register", f.h.Register)
	f.app.Post("/reset", f.h.PasswordResetConfirm)

	return f
}

func (f *linkFixture) post(path, body string) int {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := f.app.Test(req, fiber.TestConfig{Timeout: 0})
	if err != nil {
		f.t.Fatal(err)
	}

	_ = res.Body.Close()

	return res.StatusCode
}

// sso maps a verified sign-in at the provider to an account.
func (f *linkFixture) sso(subject, email string) (*usermodel.User, error) {
	f.t.Helper()
	var (
		u      *usermodel.User
		ssoErr error
	)
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		u, ssoErr = f.h.findOrCreateOAuthUser(c, f.prov, &coreoidc.Claims{Subject: subject, Email: email, EmailVerified: true})

		return nil
	})
	res, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil), fiber.TestConfig{Timeout: 0})
	if err != nil {
		f.t.Fatal(err)
	}

	_ = res.Body.Close()

	return u, ssoErr
}

func (f *linkFixture) subjects(userID string) []string {
	f.t.Helper()
	bound, err := f.identities.ListForUser(f.t.Context(), userID)
	if err != nil {
		f.t.Fatal(err)
	}

	var out []string
	for _, id := range bound {
		out = append(out, id.Subject)
	}

	return out
}

func (f *linkFixture) user(email string) *usermodel.User {
	f.t.Helper()
	u, err := f.rt.Store.User.Get(f.t.Context(), email)
	if err != nil || u == nil {
		f.t.Fatalf("user %s: %v, %v", email, u, err)
	}

	return u
}

// enrol gives the account a passkey, a second factor and a recovery
// code.
func (f *linkFixture) enrol(u *usermodel.User) {
	f.t.Helper()
	ctx := f.t.Context()
	if err := f.rt.Store.Passkey.Put(ctx, &pkmodel.Passkey{ID: ids.New(), UserID: u.ID, CredentialID: "cred-" + u.ID, Credential: "{}"}); err != nil {
		f.t.Fatal(err)
	}

	if err := f.rt.Store.User.SetTOTP(ctx, u.ID, "sealed", true); err != nil {
		f.t.Fatal(err)
	}

	if err := f.rt.Store.User.ReplaceRecoveryCodes(ctx, u.ID, []string{"h1"}); err != nil {
		f.t.Fatal(err)
	}
}

// reset completes a mailed password reset for the account.
func (f *linkFixture) reset(u *usermodel.User, password string) {
	f.t.Helper()
	token := strings.Repeat("r", 40) + u.ID
	if err := f.rt.Store.PasswordReset.Put(f.t.Context(), &prmodel.Token{
		ID: ids.New(), UserID: u.ID, TokenHash: prmodel.Hash(token), ExpiresAt: time.Now().UTC().Add(prmodel.TTL),
	}); err != nil {
		f.t.Fatal(err)
	}

	if status := f.post("/reset", `{"token":"`+token+`","password":"`+password+`"}`); status != fiber.StatusOK {
		f.t.Fatalf("reset answered %d", status)
	}
}

// An account registered while no confirmation mail can be sent signs in,
// and is not handed to whoever arrives through a provider with its
// address. A mailed reset proves the address, and drops the registrant's
// password and sessions.
func TestAnAddressNobodyProvedIsNotLinked(t *testing.T) {
	f := newLinkFixture(t)
	const email = "victim@corp.example"

	if status := f.post("/register", `{"email":"`+email+`","password":"the-squatters-password"}`); status != fiber.StatusCreated {
		t.Fatalf("register answered %d", status)
	}

	u := f.user(email)
	live, err := f.rt.Store.Session.ListForUser(t.Context(), u.ID, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	if !u.EmailVerified || u.EmailProven || len(live) != 1 {
		t.Fatalf("registered: verified %v, proven %v, %d sessions, want signed in and unproven", u.EmailVerified, u.EmailProven, len(live))
	}

	if got, err := f.sso("sub-victim", email); err == nil {
		t.Fatalf("the provider sign-in entered account %s", got.ID)
	}

	if got := f.subjects(u.ID); len(got) != 0 {
		t.Fatalf("identities %v were bound by a refused sign-in", got)
	}

	f.reset(u, "the-owners-new-password")

	got := f.user(email)
	live, err = f.rt.Store.Session.ListForUser(t.Context(), u.ID, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	if !got.EmailProven || len(live) != 0 || !authenticator.VerifyPassword(got.PasswordHash, "the-owners-new-password") {
		t.Fatalf("after the reset: proven %v, %d sessions", got.EmailProven, len(live))
	}

	if linked, err := f.sso("sub-victim", email); err != nil || linked.ID != u.ID {
		t.Fatalf("the owner's sign-in after the reset: %v, %v", linked, err)
	}
}

// A mailbox is not a way past the second factor, whether or not the
// address was proven before. An unproven account that has one stays
// unproven, by a reset and by a confirmation link, since whoever
// enrolled it could still sign in to what a provider would be linked to.
func TestAResetChangesThePasswordAlone(t *testing.T) {
	for _, tc := range []struct {
		name          string
		proven        bool
		totp, passkey bool
	}{
		{"proven", true, true, true},
		{"unproven with both", false, true, true},
		{"unproven with a second factor", false, true, false},
		{"unproven with a passkey", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLinkFixture(t)
			ctx := t.Context()
			u := seedLocal(t, f.rt, "owner@example.invalid", "the-first-password")
			f.enrol(u)
			u = f.user(u.Email)
			u.EmailProven = tc.proven
			if !tc.totp {
				u.TOTPSecret, u.TOTPEnabled = "", false
			}

			if err := f.rt.Store.User.Put(ctx, u); err != nil {
				t.Fatal(err)
			}

			keys := 1
			if !tc.passkey {
				keys = 0
				if _, err := f.rt.Store.Passkey.DeleteAllForUser(ctx, u.ID); err != nil {
					t.Fatal(err)
				}
			}

			f.reset(u, "the-second-password")
			if err := f.rt.Store.User.MarkEmailVerified(ctx, u.ID); err != nil {
				t.Fatal(err)
			}

			got := f.user(u.Email)
			codes, err := f.rt.Store.User.RemainingRecoveryCodes(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}

			if got.TOTPEnabled != tc.totp || got.TOTPSecret != u.TOTPSecret || got.PasskeyCount != keys || codes != 1 {
				t.Errorf("after the reset: 2fa %v, %d passkeys, %d codes, want all kept", got.TOTPEnabled, got.PasskeyCount, codes)
			}

			if !authenticator.VerifyPassword(got.PasswordHash, "the-second-password") {
				t.Error("the new password was not stored")
			}

			if got.EmailProven != tc.proven {
				t.Errorf("proven %v, want %v", got.EmailProven, tc.proven)
			}

			if _, err := f.sso("sub-owner", u.Email); (err == nil) != tc.proven {
				t.Errorf("the provider sign-in: %v, want linked %v", err, tc.proven)
			}
		})
	}
}

// blindIdentities hides the identities an account holds, which is what a
// sign-in reads when two first ones arrive together.
type blindIdentities struct{ store.OAuthIdentityStore }

func (blindIdentities) ListForUser(context.Context, string) ([]*opmodel.Identity, error) {
	return nil, nil
}

// An account bound to one subject is not entered by another that the
// provider gave the same address, also after the first was renamed
// there, and not when both arrive at once.
func TestASecondSubjectDoesNotEnterALinkedAccount(t *testing.T) {
	f := newLinkFixture(t)
	const email = "jane@corp.example"

	first, err := f.sso("sub-old", email)
	if err != nil {
		t.Fatal(err)
	}

	refused := func(when string) {
		t.Helper()
		if got, err := f.sso("sub-new", email); err == nil {
			t.Errorf("%s: the second subject entered account %s", when, got.ID)
		}

		if got := f.subjects(first.ID); len(got) != 1 || got[0] != "sub-old" {
			t.Errorf("%s: bound subjects %v, want sub-old alone", when, got)
		}
	}
	refused("same address")

	if again, err := f.sso("sub-old", "jane.doe@corp.example"); err != nil || again.ID != first.ID {
		t.Fatalf("the first subject after a rename: %v, %v", again, err)
	}

	refused("after a rename")

	f.rt.Store.OAuthIdentity = blindIdentities{f.identities}
	refused("both at once")
	f.rt.Store.OAuthIdentity = f.identities

	// Unlinked by an administrator, the address links again.
	if removed, err := f.identities.Unlink(t.Context(), first.ID, f.prov.ID); err != nil || !removed {
		t.Fatalf("unlink: %v, %v", removed, err)
	}

	if got, err := f.sso("sub-new", email); err != nil || got.ID != first.ID {
		t.Fatalf("the new subject after an unlink: %v, %v", got, err)
	}
}

// An address that becomes another one when it is lowercased opens
// nothing, links nothing and creates nothing.
func TestAnAddressIsNotFoldedIntoAnotherOne(t *testing.T) {
	f := newLinkFixture(t)
	u := seedLocal(t, f.rt, "kim@corp.example", "the-first-password")
	for _, email := range []string{"k\u0130m@corp.example", "\u212Aim@corp.example", "nobody@\u212Aorp.example"} {
		if got, err := f.sso("sub-"+email, email); err == nil {
			t.Errorf("%q signed in to %s (%s)", email, got.ID, got.Email)
		}
	}

	if got := f.subjects(u.ID); len(got) != 0 {
		t.Errorf("identities %v were bound", got)
	}

	if got, err := f.sso("sub-kim", "KIM@Corp.example"); err != nil || got.ID != u.ID {
		t.Errorf("the same address in capitals: %v, %v", got, err)
	}
}
