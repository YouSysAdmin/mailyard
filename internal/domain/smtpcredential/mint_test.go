// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package smtpcredential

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
	perm "github.com/yousysadmin/mailyard/internal/models/permission"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	scmodel "github.com/yousysadmin/mailyard/internal/models/smtpcredential"
)

// The host a client is told to dial is never the bare default greeting
// name.
func TestTheListenerHostIsDialable(t *testing.T) {
	cases := []struct {
		addr, hostname, public, want string
	}{
		{":587", "mailyard", "https://mail.example.com", "mail.example.com"},
		{":587", "mailyard", "", "localhost"},
		{"10.0.0.5:587", "mailyard", "https://mail.example.com", "mail.example.com"},
		{"10.0.0.5:587", "mailyard", "", "10.0.0.5"},
		{":587", "smtp.example.com", "https://mail.example.com", "smtp.example.com"},
	}
	for _, tc := range cases {
		cfg := &env.Config{}
		cfg.Submission.Addr = tc.addr
		cfg.Submission.Hostname = tc.hostname
		cfg.Server.PublicURL = tc.public

		got := (&Handler{Runtime: &env.Runtime{Config: cfg}}).listenerInfo().Host
		if got != tc.want {
			t.Errorf("%+v: host %q, want %q", tc, got, tc.want)
		}
	}
}

// A sandbox credential writes into the sandbox, so minting one needs
// sandbox:write.
func TestASandboxCredentialNeedsSandboxWrite(t *testing.T) {
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{
			Project:     &projmodel.Project{ID: "p"},
			Permissions: perm.NewSet(perm.Of(perm.ResourceAPIKeys, perm.ActionWrite)),
		})

		return (&Handler{Runtime: &env.Runtime{}}).Create(c)
	})

	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(`{"name":"ci","sandbox":true}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	got, _ := io.ReadAll(res.Body)
	if res.StatusCode != fiber.StatusForbidden || !strings.Contains(string(got), "sandbox:write") {
		t.Fatalf("status %d body %s, want 403 naming sandbox:write", res.StatusCode, got)
	}
}

// oneCredentials answers for a single row, and counts the writes.
type oneCredentials struct {
	store.SMTPCredentialStore
	row    scmodel.Credential
	writes int
}

func (f *oneCredentials) Get(context.Context, string, string) (*scmodel.Credential, error) {
	row := f.row

	return &row, nil
}

func (f *oneCredentials) Put(_ context.Context, m *scmodel.Credential) error {
	f.writes++
	f.row = *m

	return nil
}

func (f *oneCredentials) Revoke(context.Context, string, string) error {
	f.writes++

	return nil
}

// A credential is edited only by somebody who could have minted it.
func TestACredentialIsEditedByWhoMayUseIt(t *testing.T) {
	write := perm.Of(perm.ResourceAPIKeys, perm.ActionWrite)
	emails := perm.Of(perm.ResourceEmails, perm.ActionWrite)
	sandbox := perm.Of(perm.ResourceSandbox, perm.ActionWrite)
	for name, tc := range map[string]struct {
		held    perm.Set
		sandbox bool
		want    int
	}{
		"live with emails":     {perm.NewSet(write, emails), false, 200},
		"live without":         {perm.NewSet(write, sandbox), false, 403},
		"sandbox with sandbox": {perm.NewSet(write, sandbox), true, 200},
		"sandbox without":      {perm.NewSet(write, emails), true, 403},
	} {
		creds := &oneCredentials{row: scmodel.Credential{Sandbox: tc.sandbox}}
		app := fiber.New()
		app.Patch("/:id", func(c fiber.Ctx) error {
			c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: "p"}, Permissions: tc.held})

			return (&Handler{Runtime: &env.Runtime{Store: &store.Store{SMTPCredential: creds}}}).Update(c)
		})

		req := httptest.NewRequest(fiber.MethodPatch, "/c", strings.NewReader(`{"allowed_ips":[]}`))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()
		if res.StatusCode != tc.want || (tc.want == 403) != (creds.writes == 0) {
			t.Errorf("%s: %d with %d writes, want %d", name, res.StatusCode, creds.writes, tc.want)
		}
	}
}
