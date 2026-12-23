// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package project

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/domain"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// A role an invitation offers cannot be swapped for the project default
// by deleting it. The default may hold more than the inviter could give.
func TestARoleAnInvitationOffersIsNotSwappedForTheDefault(t *testing.T) {
	st, proj, _ := roleFixture(t)
	ctx := t.Context()
	role := &projmodel.Role{ProjectID: proj, Name: "narrow", Permissions: []string{"emails:read"}}
	if err := st.PutRole(ctx, role); err != nil {
		t.Fatal(err)
	}

	userID := ids.New()
	if _, err := st.DB().ExecContext(ctx, `
		INSERT INTO users (id, email, account_type) VALUES ($1, 'invitee@example.invalid', 1)`, userID); err != nil {
		t.Fatal(err)
	}

	inv := &projmodel.Invitation{
		ID: ids.New(), ProjectID: proj, Email: "invitee@example.invalid", RoleID: role.ID, Token: "tok",
		Status: projmodel.InvitationPending, InvitedBy: userID, ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := st.PutInvitation(ctx, inv); err != nil {
		t.Fatal(err)
	}

	deleted, use, err := st.DeleteRole(ctx, proj, role.ID)
	if err != nil || deleted || use.Invitations != 1 {
		t.Fatalf("deleted=%v use=%+v err=%v, want refused over one invitation", deleted, use, err)
	}

	// One that got past the guard, as every such invitation before it did.
	if _, err := st.DB().ExecContext(ctx, `DELETE FROM project_roles WHERE id = $1`, role.ID); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Runtime: &env.Runtime{Store: &store.Store{Project: st}, Config: &env.Config{}}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{
			User: &usermodel.User{ID: userID, Email: "invitee@example.invalid"},
		})

		return c.Next()
	})
	app.Post("/invitations/:token/accept", h.AcceptInvitation)
	res, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/invitations/tok/accept", nil))
	if err != nil {
		t.Fatal(err)
	}

	_ = res.Body.Close()
	if res.StatusCode != fiber.StatusGone {
		t.Errorf("accepting it answered %d, want 410", res.StatusCode)
	}

	if m, err := st.GetMember(ctx, proj, userID); err != nil || m != nil {
		t.Errorf("member = %+v err = %v, want nobody joined", m, err)
	}
}

// An expired invitation holds nothing.
func TestAnExpiredInvitationDoesNotHoldARole(t *testing.T) {
	st, proj, _ := roleFixture(t)
	ctx := t.Context()
	role := &projmodel.Role{ProjectID: proj, Name: "narrow", Permissions: []string{"emails:read"}}
	if err := st.PutRole(ctx, role); err != nil {
		t.Fatal(err)
	}

	if err := st.PutInvitation(ctx, &projmodel.Invitation{
		ID: ids.New(), ProjectID: proj, Email: "x@example.invalid", RoleID: role.ID, Token: "tok",
		Status: projmodel.InvitationPending, InvitedBy: ids.New(), ExpiresAt: time.Now().UTC().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if deleted, use, err := st.DeleteRole(ctx, proj, role.ID); err != nil || !deleted {
		t.Errorf("deleted=%v use=%+v err=%v, want it gone", deleted, use, err)
	}
}
