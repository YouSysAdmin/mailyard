// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package campaign

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/core/tracking"
	"github.com/yousysadmin/mailyard/internal/database"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain/email"
	"github.com/yousysadmin/mailyard/internal/domain/plan"
	"github.com/yousysadmin/mailyard/internal/domain/project"
	"github.com/yousysadmin/mailyard/internal/domain/sender"
	"github.com/yousysadmin/mailyard/internal/domain/stylesheet"
	"github.com/yousysadmin/mailyard/internal/domain/subscriber"
	"github.com/yousysadmin/mailyard/internal/domain/subscriberlist"
	"github.com/yousysadmin/mailyard/internal/domain/suppression"
	"github.com/yousysadmin/mailyard/internal/domain/template"
	cmodel "github.com/yousysadmin/mailyard/internal/models/campaign"
	dmodel "github.com/yousysadmin/mailyard/internal/models/domain"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
	slmodel "github.com/yousysadmin/mailyard/internal/models/subscriberlist"
	tmodel "github.com/yousysadmin/mailyard/internal/models/template"
)

// The routing half of a send, answered without rows: every domain is the
// project's, and the shared pool carries it.
type (
	ownDomains   struct{ store.DomainStore }
	noServers    struct{ store.SMTPServerStore }
	defaultGroup struct{ store.SMTPGroupStore }
	onePool      struct{ store.SharedSMTPStore }
)

func (ownDomains) GetVerifiedCoveringFor(_ context.Context, name, projID string) (*dmodel.Domain, error) {
	return &dmodel.Domain{Domain: name, ProjectID: projID, Verified: true}, nil
}

func (noServers) Count(context.Context, string) (int, error) { return 0, nil }

func (noServers) ListInGroup(context.Context, string, string) ([]*ssmodel.Server, error) {
	return nil, nil
}

func (defaultGroup) GetDefault(_ context.Context, projID string) (*ssmodel.Group, error) {
	return &ssmodel.Group{ID: ids.New(), ProjectID: projID, Default: true}, nil
}

func (onePool) ListEnabled(context.Context) ([]*ssmodel.Shared, error) {
	return []*ssmodel.Shared{{
		ID: ids.New(), Name: "pool", Host: "smtp.example.net", Port: 587,
		Status: ssmodel.StatusEnabled, SecurityMode: ssmodel.SecurityPermissive,
	}}, nil
}

// hookedEmails is the real email store with a look in before the write.
type hookedEmails struct {
	*email.Store
	before func(e *emailmodel.Email) error
}

func (h *hookedEmails) Put(ctx context.Context, e *emailmodel.Email) error {
	if h.before != nil {
		if err := h.before(e); err != nil {
			return err
		}
	}

	return h.Store.Put(ctx, e)
}

type deliverFixture struct {
	db     *sql.DB
	runner *Runner
	store  *Store
	emails *hookedEmails
	c      *cmodel.Campaign
	msg    *cmodel.Message
}

func newDeliverFixture(t *testing.T) *deliverFixture {
	t.Helper()
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	ctx := t.Context()
	s := &Store{Base: database.NewBase(db)}
	emails := &hookedEmails{Store: email.NewStore(db)}
	st := &store.Store{
		Campaign: s, Email: emails,
		Project: project.NewStore(db), Plan: plan.NewStore(db), Sender: sender.NewStore(db, crypto.New("test-secret-test-secret-test-secret")),
		Suppression: suppression.NewStore(db), Template: template.NewStore(db),
		Stylesheet: stylesheet.NewStore(db), Subscriber: subscriber.NewStore(db),
		SubscriberList: subscriberlist.NewStore(db),
		Domain:         ownDomains{}, SMTPServer: noServers{}, SMTPGroup: defaultGroup{}, SharedSMTP: onePool{},
	}

	c := seedCampaign(t, s, ctx, cmodel.StatusSending)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	tpl := &tmodel.Template{ID: ids.New(), ProjectID: c.ProjectID, Name: "t", DefaultLanguage: "en"}
	must(st.Template.Put(ctx, tpl))
	v := &tmodel.Version{ID: ids.New(), TemplateID: tpl.ID}
	must(st.Template.PutVersion(ctx, c.ProjectID, v))
	must(st.Template.PutLocalization(ctx, c.ProjectID, &tmodel.Localization{
		ID: ids.New(), VersionID: v.ID, Language: "en", Subject: "hi", HTML: "<p>hi</p>",
	}))
	must(st.Template.SetActiveVersion(ctx, c.ProjectID, tpl.ID, v.ID))

	list := &slmodel.List{ID: ids.New(), ProjectID: c.ProjectID, Name: "l"}
	must(st.SubscriberList.Put(ctx, list))
	sub := &submodel.Subscriber{
		ID: ids.New(), ProjectID: c.ProjectID, Email: "ada@x.test", Status: submodel.StatusSubscribed,
	}
	must(st.Subscriber.Put(ctx, sub))

	c.TemplateID, c.ListID, c.Language = tpl.ID, list.ID, "en"
	must(s.Put(ctx, c))

	msg := &cmodel.Message{ID: ids.New(), CampaignID: c.ID, SubscriberID: sub.ID, Status: cmodel.MsgPending}
	must(s.BulkCreateMessages(ctx, []*cmodel.Message{msg}))

	log := slog.New(slog.DiscardHandler)
	svc := &email.Service{
		Store: st, Log: log, MaxAttempts: 3, Wake: func() {},
		Emit:     func(context.Context, string, *emailmodel.Email) {},
		Tracking: tracking.NewSigner("", ""),
		Cancelled: func(ctx context.Context, projID, emailID string) {
			must(Settle(ctx, st, func(context.Context, string, string, string, any) {}, nil,
				projID, emailID, cmodel.MsgSkipped, "email cancelled"))
		},
	}

	return &deliverFixture{
		db: db, store: s, emails: emails, c: c, msg: msg,
		runner: NewRunner(st, svc, log, nil, nil, 10, time.Second),
	}
}

func (f *deliverFixture) message(t *testing.T) *cmodel.Message {
	t.Helper()
	m, err := f.store.GetMessageAny(t.Context(), f.msg.ID)
	if err != nil || m == nil {
		t.Fatalf("read message: %v", err)
	}

	return m
}

func (f *deliverFixture) emailCount(t *testing.T) (n int) {
	t.Helper()
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM emails`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

// The message is claimed before its email exists, and a second runner
// holding the same batch sends nothing. The other order sent the
// recipient two copies.
func TestTwoRunnersWithOneBatchSendItOnce(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()

	raced := false
	f.emails.before = func(e *emailmodel.Email) error {
		m := f.message(t)
		if m.Status != cmodel.MsgQueued || m.EmailID != e.ID {
			t.Errorf("the email is being written while its message is %q for %q", m.Status, m.EmailID)
		}

		if raced {
			t.Error("a second email was written")

			return nil
		}

		// The other runner, with the batch it read earlier.
		raced = true
		other := *f.msg
		f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&other})

		return nil
	}

	mine := *f.msg
	f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})

	if n := f.emailCount(t); n != 1 {
		t.Errorf("%d emails for one recipient, want 1", n)
	}

	if m := f.message(t); m.Status != cmodel.MsgQueued {
		t.Errorf("message is %q, want queued", m.Status)
	}
}

// A send the service refuses fails the message it claimed.
func TestARefusedSendFailsItsMessage(t *testing.T) {
	f := newDeliverFixture(t)
	f.emails.before = func(*emailmodel.Email) error { return email.NewRequestError("no") }
	mine := *f.msg
	f.runner.deliverBatch(t.Context(), f.c, []*cmodel.Message{&mine})

	if m := f.message(t); m.Status != cmodel.MsgFailed || m.ErrorMessage == "" {
		t.Errorf("message is %q (%q), want failed with a reason", m.Status, m.ErrorMessage)
	}
}

// A cancel landing during the send withdraws the email.
func TestACancelDuringTheSendWithdrawsTheEmail(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	f.emails.before = func(*emailmodel.Email) error {
		_, err := f.store.TransitionStatus(ctx, f.c.ProjectID, f.c.ID, cmodel.StatusCancelled, cmodel.StatusSending)

		return err
	}

	mine := *f.msg
	f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})

	if m := f.message(t); m.Status != cmodel.MsgSkipped {
		t.Errorf("message is %q, want skipped", m.Status)
	}

	var status string
	if err := f.db.QueryRowContext(ctx, `SELECT status FROM emails`).Scan(&status); err != nil || status != emailmodel.StatusCancelled {
		t.Errorf("email is %q (%v), want cancelled", status, err)
	}
}

// A runner that died between the claim and the send leaves a queued
// message no email stands behind. The campaign waits for it, takes it
// back once the claim is old, and gives up on one too old to be sure of.
func TestAMessageClaimedByADeadRunnerIsSent(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	claimedAt := func(age time.Duration) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, `
            UPDATE campaign_messages SET status = 'queued', email_id = $1 WHERE id = $2`,
			ids.Floor(time.Now().Add(-age)), f.msg.ID); err != nil {
			t.Fatal(err)
		}
	}
	campaignStatus := func() string {
		t.Helper()
		s, err := f.store.Status(ctx, f.c.ProjectID, f.c.ID)
		if err != nil {
			t.Fatal(err)
		}

		return s
	}

	claimedAt(time.Minute)
	f.runner.processBatch(ctx, f.c)
	if m := f.message(t); m.Status != cmodel.MsgQueued || campaignStatus() != cmodel.StatusSending {
		t.Fatalf("a fresh claim: message %q, campaign %q, want both left alone", m.Status, campaignStatus())
	}

	claimedAt(unsentAfter + time.Minute)
	f.runner.processBatch(ctx, f.c)
	if m := f.message(t); m.Status != cmodel.MsgPending || campaignStatus() != cmodel.StatusSending {
		t.Fatalf("an old claim: message %q, campaign %q, want pending and sending", m.Status, campaignStatus())
	}

	// Taken back, so the next batch sends it and the campaign completes.
	f.runner.processBatch(ctx, f.c)
	if n := f.emailCount(t); n != 1 || campaignStatus() != cmodel.StatusSent {
		t.Fatalf("%d emails, campaign %q, want 1 and sent", n, campaignStatus())
	}
}

func TestAMessageLostForADayIsFailedNotResent(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	if _, err := f.db.ExecContext(ctx, `
        UPDATE campaign_messages SET status = 'queued', email_id = $1 WHERE id = $2`,
		ids.Floor(time.Now().Add(-lostAfter-time.Hour)), f.msg.ID); err != nil {
		t.Fatal(err)
	}

	f.runner.processBatch(ctx, f.c)
	if m := f.message(t); m.Status != cmodel.MsgFailed || f.emailCount(t) != 0 {
		t.Errorf("message is %q with %d emails, want failed with none", m.Status, f.emailCount(t))
	}
}

// A quota refusal gives the message back, for the next window.
func TestAQuotaRefusalReleasesItsMessage(t *testing.T) {
	f := newDeliverFixture(t)
	f.emails.before = func(*emailmodel.Email) error { return &quota.Error{} }
	mine := *f.msg
	if paused := f.runner.deliverBatch(t.Context(), f.c, []*cmodel.Message{&mine}); !paused {
		t.Error("the batch did not pause")
	}

	if m := f.message(t); m.Status != cmodel.MsgPending || m.EmailID != "" {
		t.Errorf("message is %q for %q, want pending for nothing", m.Status, m.EmailID)
	} else if m.Attempts != 0 {
		t.Errorf("a full quota cost %d attempts", m.Attempts)
	}
}

// A database that did not answer is not the message's fault. Before the
// claim the message waits and is tried again, and only the last of its
// attempts fails it.
func TestAFailureBeforeTheClaimPutsTheMessageOff(t *testing.T) {
	f := newDeliverFixture(t)
	ctx := t.Context()
	f.runner.Store.SubscriberList = brokenLists{f.runner.Store.SubscriberList}

	f.runner.processBatch(ctx, f.c)
	m := f.message(t)
	if m.Status != cmodel.MsgPending || m.Attempts != 1 || m.ErrorMessage == "" ||
		m.DeliverAt == nil || time.Until(*m.DeliverAt) < 30*time.Second {
		t.Fatalf("message = %+v, want pending, one attempt, due later", m)
	}

	if s, err := f.store.Status(ctx, f.c.ProjectID, f.c.ID); err != nil || s != cmodel.StatusSending {
		t.Fatalf("campaign is %q (%v), want still sending", s, err)
	}

	for range maxHandoffs - 1 {
		f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{f.message(t)})
	}

	if m := f.message(t); m.Status != cmodel.MsgFailed || m.Attempts != maxHandoffs {
		t.Errorf("message is %q after %d attempts, want failed at %d", m.Status, m.Attempts, maxHandoffs)
	}
}

// After the claim the error may have come from a commit that landed, so
// the claim stands. When the email is there it is not sent again, when it
// is not the message goes back, until it has been tried enough.
func TestAFailureAfterTheClaimKeepsIt(t *testing.T) {
	for _, landed := range []bool{true, false} {
		f := newDeliverFixture(t)
		ctx := t.Context()
		f.emails.before = func(e *emailmodel.Email) error {
			if landed {
				if err := f.emails.Store.Put(ctx, e); err != nil {
					t.Fatal(err)
				}
			}

			return errors.New("connection reset")
		}

		mine := *f.msg
		f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})
		m := f.message(t)
		if m.Status != cmodel.MsgQueued || m.EmailID == "" || m.ErrorMessage == "" {
			t.Fatalf("landed=%v: message = %+v, want its claim and the reason", landed, m)
		}

		recoverAt := func(limit int) {
			t.Helper()
			now := time.Now().Add(unsentAfter + time.Minute)
			if _, _, err := f.store.RecoverUnsent(ctx, f.c.ProjectID, f.c.ID, now.Add(-48*time.Hour),
				now.Add(-unsentAfter), now.Add(-lostAfter), limit); err != nil {
				t.Fatal(err)
			}
		}

		want := cmodel.MsgPending
		if landed {
			want = cmodel.MsgQueued
		}

		recoverAt(maxHandoffs)
		if m := f.message(t); m.Status != want {
			t.Errorf("landed=%v: message is %q, want %q", landed, m.Status, want)
		}

		if landed {
			continue
		}

		// Claimed a second time, which is all this limit allows.
		mine = *f.message(t)
		f.runner.deliverBatch(ctx, f.c, []*cmodel.Message{&mine})
		recoverAt(2)
		if m := f.message(t); m.Status != cmodel.MsgFailed || m.ErrorMessage != "connection reset" {
			t.Errorf("message is %q (%q), want failed with the reason", m.Status, m.ErrorMessage)
		}
	}
}

type brokenLists struct{ store.SubscriberListStore }

func (brokenLists) IsOptedOut(context.Context, string, string, string) (bool, error) {
	return false, errors.New("connection refused")
}

func TestDeferralGrowsToACeiling(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		0: time.Minute, 1: 2 * time.Minute, 4: 16 * time.Minute, 5: 30 * time.Minute, 500: 30 * time.Minute,
	} {
		if got := deferral(attempts); got != want {
			t.Errorf("deferral(%d) = %v, want %v", attempts, got, want)
		}
	}
}
