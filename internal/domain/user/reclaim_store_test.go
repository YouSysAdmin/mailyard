// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package user

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/sessioncache"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/oauthprovider"
	"github.com/yousysadmin/mailyard/internal/domain/passwordreset"
	"github.com/yousysadmin/mailyard/internal/domain/session"
	"github.com/yousysadmin/mailyard/internal/domain/signupverify"
	opmodel "github.com/yousysadmin/mailyard/internal/models/oauthprovider"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// The backfill marks only the accounts nobody can have registered: no
// password, an identity provider's, or an administrator's.
func TestExistingAccountsAreProvenOnlyWhenTheyCannotBeSquatted(t *testing.T) {
	db := dbtest.Open(t)
	all := dbtest.MigrationsUp(t)
	at := slices.IndexFunc(all, func(s string) bool { return strings.Contains(s, "ADD COLUMN email_proven") })
	if at < 0 {
		t.Fatal("no migration adds email_proven")
	}

	dbtest.Schema(t, db, all[:at]...)
	for _, row := range []struct {
		email         string
		hash          any
		accountType   int
		admin, verify bool
	}{
		{"password@x.test", "h", 1, false, true},
		{"pending@x.test", "h", 1, false, false},
		{"nopassword@x.test", nil, 1, false, true},
		{"provider@x.test", nil, 2, false, true},
		{"admin@x.test", "h", 1, true, true},
	} {
		dbtestExec(t, db, `INSERT INTO users (id, email, password_hash, account_type, admin, email_verified) VALUES ($1, $2, $3, $4, $5, $6)`,
			ids.New(), row.email, row.hash, row.accountType, row.admin, row.verify)
	}

	dbtest.Schema(t, db, all[at:]...)

	users, err := NewStore(db).List(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	var proven []string
	for _, u := range users {
		if u.EmailProven {
			proven = append(proven, u.Email)
		}
	}

	slices.Sort(proven)
	if want := []string{"admin@x.test", "nopassword@x.test", "provider@x.test"}; !slices.Equal(proven, want) {
		t.Errorf("proven after the migration: %v, want %v", proven, want)
	}
}

// adminFixture is the user endpoints driven by a signed-in
// administrator.
type adminFixture struct {
	t     *testing.T
	app   *fiber.App
	st    *store.Store
	admin *usermodel.User
}

func newAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	f := &adminFixture{t: t, app: fiber.New(), st: &store.Store{
		User: NewStore(db), Session: session.NewStore(db),
		PasswordReset: passwordreset.NewStore(db), SignupVerify: signupverify.NewStore(db),
		OAuthProvider: oauthprovider.NewStore(db, crypto.New("0123456789abcdef0123456789abcdef")),
		OAuthIdentity: oauthprovider.NewIdentityStore(db),
	}}
	f.admin = f.seed("admin@x.test", func(u *usermodel.User) { u.Admin = true })

	h := &Handler{Runtime: &env.Runtime{Sessions: sessioncache.New(), Store: f.st}}
	f.app.Use(func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{User: f.admin})

		return c.Next()
	})
	f.app.Patch("/users/:id", h.Update)
	f.app.Get("/users/:id/identities", h.Identities)
	f.app.Delete("/users/:id/identities/:providerId", h.UnlinkIdentity)

	return f
}

// seed stores an unproven account with a passkey, a second factor, a
// recovery code and a live session.
func (f *adminFixture) seed(email string, edit func(*usermodel.User)) *usermodel.User {
	f.t.Helper()
	u := &usermodel.User{ID: ids.New(), Email: email, PasswordHash: "h", EmailVerified: true, TOTPSecret: "s", TOTPEnabled: true}
	if edit != nil {
		edit(u)
	}

	if err := f.st.User.Put(f.t.Context(), u); err != nil {
		f.t.Fatal(err)
	}

	db := f.st.User.(*Store).DB()
	dbtestExec(f.t, db, `INSERT INTO user_passkeys (id, user_id, credential_id, credential) VALUES ($1, $2, $3, '{}')`, ids.New(), u.ID, u.ID)
	dbtestExec(f.t, db, `INSERT INTO user_recovery_codes (id, user_id, code_hash) VALUES ($1, $2, 'c')`, ids.New(), u.ID)
	dbtestExec(f.t, db, `INSERT INTO sessions (id, user_id, expires_at) VALUES ($1, $2, $3)`, ids.New(), u.ID, time.Now().UTC().Add(time.Hour))

	return u
}

func (f *adminFixture) call(method, path, body string) int {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := f.app.Test(req, fiber.TestConfig{Timeout: 0})
	if err != nil {
		f.t.Fatal(err)
	}

	_ = res.Body.Close()

	return res.StatusCode
}

// state reads an account back with its live sessions.
func (f *adminFixture) state(id string) (*usermodel.User, int) {
	f.t.Helper()
	u, err := f.st.User.GetByID(f.t.Context(), id)
	if err != nil || u == nil {
		f.t.Fatalf("user %s: %v, %v", id, u, err)
	}

	live, err := f.st.Session.ListForUser(f.t.Context(), id, time.Now().UTC())
	if err != nil {
		f.t.Fatal(err)
	}

	return u, len(live)
}

// An administrator marking an address as proven hands the account over:
// what its earlier holder signed in with is gone, the password included
// when no new one is given. Letting an account sign in proves nothing,
// and none of it is offered on the administrator's own row.
func TestAnAdministratorReclaimsAnUnprovenAccount(t *testing.T) {
	f := newAdminFixture(t)

	u := f.seed("verified@x.test", nil)
	if status := f.call(http.MethodPatch, "/users/"+u.ID, `{"email_verified": true}`); status != http.StatusOK {
		t.Fatalf("email_verified: %d", status)
	}

	if got, live := f.state(u.ID); got.EmailProven || !got.TOTPEnabled || got.PasskeyCount != 1 || live != 1 {
		t.Errorf("email_verified alone: proven %v, 2fa %v, %d passkeys, %d sessions", got.EmailProven, got.TOTPEnabled, got.PasskeyCount, live)
	}

	for name, body := range map[string]string{
		"without a password": `{"email_proven": true}`,
		"with a password":    `{"email_proven": true, "password": "the-owners-password"}`,
	} {
		u := f.seed(ids.New()+"@x.test", nil)
		if status := f.call(http.MethodPatch, "/users/"+u.ID, body); status != http.StatusOK {
			t.Fatalf("%s: %d", name, status)
		}

		got, live := f.state(u.ID)
		codes, err := f.st.User.RemainingRecoveryCodes(t.Context(), u.ID)
		if err != nil {
			t.Fatal(err)
		}

		if !got.EmailProven || got.TOTPEnabled || got.TOTPSecret != "" || got.PasskeyCount != 0 || codes != 0 || live != 0 {
			t.Errorf("%s: proven %v, 2fa %v, %d passkeys, %d codes, %d sessions",
				name, got.EmailProven, got.TOTPEnabled, got.PasskeyCount, codes, live)
		}

		if strings.Contains(body, "password") {
			if !authenticator.VerifyPassword(got.PasswordHash, "the-owners-password") {
				t.Errorf("%s: the new password was not stored", name)
			}
		} else if got.PasswordHash != "" {
			t.Errorf("%s: the earlier password still signs in", name)
		}
	}

	proven := f.seed("proven@x.test", func(u *usermodel.User) { u.EmailProven = true })
	if status := f.call(http.MethodPatch, "/users/"+proven.ID, `{"email_proven": true}`); status != http.StatusOK {
		t.Fatalf("an already proven account: %d", status)
	}

	if got, live := f.state(proven.ID); got.PasswordHash != "h" || !got.TOTPEnabled || got.PasskeyCount != 1 || live != 1 {
		t.Error("an account already proven lost its credentials")
	}

	if status := f.call(http.MethodPatch, "/users/"+f.admin.ID, `{"email_proven": true}`); status != http.StatusForbidden {
		t.Errorf("the administrator's own row: %d, want 403", status)
	}
}

// An administrator sees and removes the link to a provider, which ends
// the account's sessions. A missing link is a 404 and the own row is
// refused.
func TestAnAdministratorUnlinksAnIdentity(t *testing.T) {
	f := newAdminFixture(t)
	u := f.seed("linked@x.test", nil)
	prov := &opmodel.Provider{ID: ids.New(), Name: "IdP", Slug: "idp", Type: opmodel.TypeOIDC}
	if err := f.st.OAuthProvider.Put(t.Context(), prov); err != nil {
		t.Fatal(err)
	}

	if err := f.st.OAuthIdentity.Link(t.Context(), &opmodel.Identity{UserID: u.ID, ProviderID: prov.ID, Subject: "sub"}); err != nil {
		t.Fatal(err)
	}

	res, err := f.app.Test(httptest.NewRequest(http.MethodGet, "/users/"+u.ID+"/identities", nil), fiber.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}

	body := make([]byte, 1024)
	n, _ := res.Body.Read(body)
	_ = res.Body.Close()
	if got := string(body[:n]); !strings.Contains(got, `"provider_name":"IdP"`) || !strings.Contains(got, `"subject":"sub"`) {
		t.Errorf("identities answered %s", got)
	}

	path := "/users/" + u.ID + "/identities/" + prov.ID
	if status := f.call(http.MethodDelete, path, ""); status != http.StatusNoContent {
		t.Fatalf("unlink: %d", status)
	}

	if _, live := f.state(u.ID); live != 0 {
		t.Errorf("%d sessions survived the unlink", live)
	}

	if status := f.call(http.MethodDelete, path, ""); status != http.StatusNotFound {
		t.Errorf("a second unlink: %d, want 404", status)
	}

	if status := f.call(http.MethodDelete, "/users/"+f.admin.ID+"/identities/"+prov.ID, ""); status != http.StatusForbidden {
		t.Errorf("the administrator's own row: %d, want 403", status)
	}
}
