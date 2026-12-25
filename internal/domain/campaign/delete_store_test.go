// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package campaign

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/email"
	cmodel "github.com/yousysadmin/mailyard/internal/models/campaign"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
)

// A campaign goes only while nothing it sent, or may still send, needs
// its messages: the unsubscribe link in a delivered one names its row.
func TestDeleteKeepsACampaignWhoseMailWentOut(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s := &Store{Base: database.NewBase(db)}
	ctx := t.Context()

	cases := []struct {
		campaign, message string
		code              int
	}{
		{cmodel.StatusDraft, "", 204},
		{cmodel.StatusCancelled, "", 204},
		{cmodel.StatusCancelled, cmodel.MsgSkipped, 204},
		{cmodel.StatusCancelled, cmodel.MsgFailed, 204},
		{cmodel.StatusCancelled, cmodel.MsgPending, 409},
		{cmodel.StatusCancelled, cmodel.MsgQueued, 409},
		{cmodel.StatusCancelled, cmodel.MsgSent, 409},
		{cmodel.StatusSent, cmodel.MsgFailed, 409},
		{cmodel.StatusSending, "", 409},
	}
	for _, tc := range cases {
		c := seedCampaign(t, s, ctx, tc.campaign)
		if tc.message != "" {
			if err := s.BulkCreateMessages(ctx, []*cmodel.Message{
				{CampaignID: c.ID, SubscriberID: ids.New(), Status: cmodel.MsgSkipped},
				{CampaignID: c.ID, SubscriberID: ids.New(), Status: tc.message},
			}); err != nil {
				t.Fatal(err)
			}
		}

		if ok, err := s.Delete(ctx, ids.New(), c.ID); err != nil || ok {
			t.Errorf("%s/%s: another project deleted it (%v)", tc.campaign, tc.message, err)
		}

		app := fiber.New()
		app.Delete("/:id", func(fc fiber.Ctx) error {
			fc.Locals(domain.ContextKey, &domain.RequestContext{Ctx: fc, Project: &projmodel.Project{ID: c.ProjectID}})

			return (&Handler{Runtime: &env.Runtime{Store: &store.Store{Campaign: s}}}).Delete(fc)
		})

		resp, err := app.Test(httptest.NewRequest("DELETE", "/"+c.ID, nil))
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
		if resp.StatusCode != tc.code {
			t.Errorf("%s/%s: answered %d, want %d", tc.campaign, tc.message, resp.StatusCode, tc.code)
		}

		if got, err := s.Get(ctx, c.ProjectID, c.ID); err != nil || (got == nil) != (tc.code == 204) {
			t.Errorf("%s/%s: campaign after it = %v (%v)", tc.campaign, tc.message, got, err)
		}
	}
}

// The handler reads a cancelled campaign, and the statement decides: one
// that moved since is not deleted.
func TestDeleteChecksTheStatusItself(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s := &Store{Base: database.NewBase(db)}
	c := seedCampaign(t, s, t.Context(), cmodel.StatusSending)
	if ok, err := s.Delete(t.Context(), c.ProjectID, c.ID); err != nil || ok {
		t.Errorf("deleted a sending campaign: %v, %v", ok, err)
	}
}

// A cancel that lands while the fan-out writes has nothing to skip yet.
// The runner skips what it left, or the campaign could never be deleted.
func TestABatchOfACancelledCampaignIsSkipped(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	if _, err := f.store.TransitionStatus(ctx, f.c.ProjectID, f.c.ID, cmodel.StatusCancelled, cmodel.StatusSending); err != nil {
		t.Fatal(err)
	}

	mine := *f.msg
	f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})
	if m := f.message(t); m.Status != cmodel.MsgSkipped {
		t.Errorf("message is %q, want skipped", m.Status)
	}
}

// failedEmail runs the fixture's message to a failed email.
func (f *deliverFixture) failedEmail(t *testing.T) *emailmodel.Email {
	t.Helper()
	ctx := t.Context()
	mine := *f.msg
	f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})
	if _, err := f.db.ExecContext(ctx, `UPDATE emails SET status = 'failed', error_message = 'no route'`); err != nil {
		t.Fatal(err)
	}

	m := f.message(t)
	if _, err := f.store.MarkMessageByEmail(ctx, m.EmailID, cmodel.MsgFailed, "no route"); err != nil {
		t.Fatal(err)
	}

	e, err := f.emails.Get(ctx, f.c.ProjectID, m.EmailID)
	if err != nil || e == nil || e.Status != emailmodel.StatusFailed {
		t.Fatalf("failed email = %+v, %v", e, err)
	}

	return e
}

// A retry of campaign mail asks for consent again, by the runner's rule.
// An opt-out writes no suppression, so nothing else would stop it.
func TestARetryOfCampaignMailAsksForConsent(t *testing.T) {
	cases := map[string]struct {
		change  func(ctx context.Context, f *deliverFixture) error
		allowed bool
	}{
		"still subscribed": {func(context.Context, *deliverFixture) error { return nil }, true},
		"unsubscribed from everything": {func(ctx context.Context, f *deliverFixture) error {
			_, err := f.runner.Store.Subscriber.SetStatus(ctx, f.c.ProjectID, f.msg.SubscriberID, submodel.StatusUnsubscribed)

			return err
		}, false},
		"opted out of the list": {func(ctx context.Context, f *deliverFixture) error {
			return f.runner.Store.SubscriberList.Unsubscribe(ctx, f.c.ProjectID, f.c.ListID, f.msg.SubscriberID, "page")
		}, false},
		"subscriber deleted": {func(ctx context.Context, f *deliverFixture) error {
			return f.runner.Store.Subscriber.Delete(ctx, f.c.ProjectID, f.msg.SubscriberID)
		}, false},
		"campaign cancelled and deleted": {func(ctx context.Context, f *deliverFixture) error {
			if _, err := f.store.TransitionStatus(ctx, f.c.ProjectID, f.c.ID, cmodel.StatusCancelled, cmodel.StatusSending); err != nil {
				return err
			}

			ok, err := f.store.Delete(ctx, f.c.ProjectID, f.c.ID)
			if err == nil && !ok {
				return errors.New("the campaign was not deleted")
			}

			return err
		}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newDeliverFixture(t)
			ctx := t.Context()
			e := f.failedEmail(t)
			if err := tc.change(ctx, f); err != nil {
				t.Fatal(err)
			}

			_, err := f.runner.EmailService.Retry(ctx, f.c.ProjectID, e.ID)
			after, gerr := f.emails.Get(ctx, f.c.ProjectID, e.ID)
			if gerr != nil {
				t.Fatal(gerr)
			}

			if tc.allowed {
				if err != nil || after.Status != emailmodel.StatusQueued || !slices.Equal(after.Recipients, []string{"ada@x.test"}) {
					t.Fatalf("retry = %v, email %q to %v, want it queued", err, after.Status, after.Recipients)
				}

				if m := f.message(t); m.Status != cmodel.MsgQueued {
					t.Errorf("message is %q, want queued with its email", m.Status)
				}

				return
			}

			if _, ok := errors.AsType[*email.ConflictError](err); !ok {
				t.Errorf("retry = %v, want a conflict", err)
			}

			if after.Status != emailmodel.StatusFailed {
				t.Errorf("email is %q, want still failed", after.Status)
			}
		})
	}
}

// Mail being retried goes out with a link naming its message, so its
// campaign stays.
func TestARetriedMessageKeepsItsCampaign(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	e := f.failedEmail(t)
	if _, err := f.runner.EmailService.Retry(ctx, f.c.ProjectID, e.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.TransitionStatus(ctx, f.c.ProjectID, f.c.ID, cmodel.StatusCancelled, cmodel.StatusSending); err != nil {
		t.Fatal(err)
	}

	if ok, err := f.store.Delete(ctx, f.c.ProjectID, f.c.ID); err != nil || ok {
		t.Errorf("delete = %v, %v, want refused", ok, err)
	}
}

// The address a message went to is kept with the claim, and erased on
// request, for this project alone and never while the mail is in flight.
func TestTheRecipientIsKeptAndForgotten(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	mine := *f.msg
	f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})
	if m := f.message(t); m.Recipient != "ada@x.test" {
		t.Fatalf("recipient = %q, want the address", m.Recipient)
	}

	if n, err := f.store.ForgetRecipient(ctx, f.c.ProjectID, "ada@x.test"); err != nil || n != 0 {
		t.Errorf("erased %d queued messages (%v), want none", n, err)
	}

	if _, err := f.store.MarkMessageByEmail(ctx, f.message(t).EmailID, cmodel.MsgSent, ""); err != nil {
		t.Fatal(err)
	}

	if n, err := f.store.ForgetAllRecipients(ctx, ids.New()); err != nil || n != 0 {
		t.Errorf("another project erased %d (%v)", n, err)
	}

	if n, err := f.store.ForgetRecipient(ctx, f.c.ProjectID, "Ada@x.test"); err != nil || n != 1 {
		t.Errorf("erased %d (%v), want 1", n, err)
	}

	if m := f.message(t); m.Recipient != "" || m.Status != cmodel.MsgSent {
		t.Errorf("message = %q %q, want sent with no address", m.Status, m.Recipient)
	}
}
