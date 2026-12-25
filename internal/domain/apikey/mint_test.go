// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package apikey

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/domain"
	akmodel "github.com/yousysadmin/mailyard/internal/models/apikey"
	perm "github.com/yousysadmin/mailyard/internal/models/permission"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
)

// A key may carry the whole catalogue, so the cap follows its size.
func TestTheWholeCatalogueFitsOnAKey(t *testing.T) {
	var all []string
	for _, d := range perm.Registry {
		for _, a := range d.Actions {
			all = append(all, string(perm.Of(d.Resource, a)))
		}
	}

	if len(all) != perm.Size() {
		t.Fatalf("Size() = %d, catalogue enumerates %d", perm.Size(), len(all))
	}

	out, bad := normalizePermissions(append(all, perm.All))
	if bad != "" {
		t.Fatalf("the whole catalogue plus the wildcard was refused: %s", bad)
	}

	if len(out) != len(all)+1 {
		t.Fatalf("normalized %d of %d", len(out), len(all)+1)
	}
}

// The sandbox flag adds sandbox grants, and those count as minted.
func TestASandboxKeyNeedsTheSandboxPermissions(t *testing.T) {
	held := perm.NewSet(
		perm.Of(perm.ResourceAPIKeys, perm.ActionWrite),
		perm.Of(perm.ResourceEmails, perm.ActionWrite),
	)

	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{
			Project:     &projmodel.Project{ID: "p"},
			Permissions: held,
		})

		return (&Handler{Runtime: &env.Runtime{}}).Create(c)
	})

	body := `{"name":"ci","permissions":["emails:write"],"sandbox":true}`
	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	got, _ := io.ReadAll(res.Body)
	if res.StatusCode != fiber.StatusForbidden || !strings.Contains(string(got), "sandbox:read") {
		t.Fatalf("status %d body %s, want 403 naming sandbox:read", res.StatusCode, got)
	}
}

// oneKeys answers for a single row, and counts the writes.
type oneKeys struct {
	store.APIKeyStore
	row    akmodel.Key
	writes int
}

func (f *oneKeys) Get(context.Context, string, string) (*akmodel.Key, error) {
	row := f.row

	return &row, nil
}

func (f *oneKeys) Put(_ context.Context, m *akmodel.Key) error {
	f.writes++
	f.row = *m

	return nil
}

func (f *oneKeys) Revoke(context.Context, string, string) error {
	f.writes++

	return nil
}

// A key is edited only by somebody who holds what it holds, or its
// address list and expiry come off a key they could not have minted.
// Switching it off is for anybody who may write keys.
func TestAStrongerKeyIsNotEdited(t *testing.T) {
	write := perm.Of(perm.ResourceAPIKeys, perm.ActionWrite)
	read := perm.Of(perm.ResourceEmails, perm.ActionRead)
	for name, tc := range map[string]struct {
		held perm.Set
		key  akmodel.Key
		want int
	}{
		"weaker":               {perm.NewSet(write, read), akmodel.Key{Permissions: []string{"emails:read"}}, 200},
		"stronger":             {perm.NewSet(write, read), akmodel.Key{Permissions: []string{"emails:write"}}, 403},
		"wildcard":             {perm.NewSet(write, read), akmodel.Key{Permissions: []string{perm.All}}, 403},
		"sandbox":              {perm.NewSet(write, read), akmodel.Key{Sandbox: true}, 403},
		"wildcard by an owner": {perm.NewSet(perm.All), akmodel.Key{Permissions: []string{perm.All}}, 200},
	} {
		keys := &oneKeys{row: tc.key}
		h := &Handler{Runtime: &env.Runtime{Store: &store.Store{APIKey: keys}}}
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: "p"}, Permissions: tc.held})

			return c.Next()
		})
		app.Patch("/:id", h.Update)
		app.Post("/:id/revoke", h.Revoke)

		call := func(method, path string) int {
			req := httptest.NewRequest(method, path, strings.NewReader(`{"allowed_ips":[],"expires_at":"never"}`))
			req.Header.Set("Content-Type", "application/json")
			res, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			_ = res.Body.Close()

			return res.StatusCode
		}

		if got := call(fiber.MethodPatch, "/k"); got != tc.want || (got == 403) != (keys.writes == 0) {
			t.Errorf("%s: edit answered %d with %d writes, want %d", name, got, keys.writes, tc.want)
		}

		if got := call(fiber.MethodPost, "/k/revoke"); got != 200 {
			t.Errorf("%s: revoke answered %d", name, got)
		}
	}
}
