// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package campaign

import (
	"testing"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/database"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	cmodel "github.com/yousysadmin/mailyard/internal/models/campaign"
)

// Marking a message failed or skipped carries no email id, and that is
// the path this covers.
//
// The empty path, taken deliberately - the rule tests/nulluuid_test.go
// settled on, because nothing static reaches this. email_id is a uuid
// column, the parameter feeding it is typed uuid, and a parameter is
// bound before the CASE picks a branch, so an empty string is refused
// whichever way the CASE would go. The statement PREPAREs, which is why
// TestEveryQueryMatchesTheSchema cannot see it: that guard prepares and
// never binds.
//
// A refusal here leaves the row pending, CountPending never reaches
// zero, complete() never runs, and the campaign redelivers the same
// failing message every batch forever. One recipient unsubscribing
// between fan-out and delivery is enough to start it.
func TestMarkingAMessageWithNoEmailIDSucceeds(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s := &Store{Base: database.NewBase(db)}
	ctx := t.Context()

	c := seedCampaign(t, s, ctx, cmodel.StatusSending)
	msg := &cmodel.Message{
		ID: ids.New(), CampaignID: c.ID, SubscriberID: ids.New(),
		Status: cmodel.MsgPending,
	}
	if err := s.BulkCreateMessages(ctx, []*cmodel.Message{msg}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	// The two calls the runner actually makes with no id, each from a
	// message still pending.
	for _, tc := range []struct {
		status string
		reason string
	}{
		{cmodel.MsgSkipped, "recipient is suppressed"},
		{cmodel.MsgFailed, "no route for this send"},
	} {
		if _, err := db.ExecContext(ctx,
			`UPDATE campaign_messages SET status = 'pending' WHERE id = $1`, msg.ID); err != nil {
			t.Fatal(err)
		}

		if err := s.SettleMessage(ctx, msg.ID, "", tc.status, tc.reason); err != nil {
			t.Fatalf("marking %s with no email id: %v", tc.status, err)
		}

		var status string
		if err := db.QueryRowContext(ctx,
			`SELECT status FROM campaign_messages WHERE id = $1`, msg.ID).Scan(&status); err != nil {
			t.Fatalf("read back: %v", err)
		}

		if status != tc.status {
			t.Fatalf("status = %q, want %q - the row stayed put, so the campaign "+
				"never finishes and redelivers this message every batch", status, tc.status)
		}
	}

	// The whole point of the campaign being able to finish.
	if n, err := s.CountPending(ctx, c.ID); err != nil || n != 0 {
		t.Errorf("pending = %d err = %v, want 0", n, err)
	}
}

// A runner that no longer holds the message changes nothing: not one
// without a claim, not one with somebody else's, and not its own once
// the worker's outcome has landed.
func TestOnlyTheClaimHolderSettlesAMessage(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s := &Store{Base: database.NewBase(db)}
	ctx := t.Context()

	c := seedCampaign(t, s, ctx, cmodel.StatusSending)
	msg := &cmodel.Message{
		ID: ids.New(), CampaignID: c.ID, SubscriberID: ids.New(),
		Status: cmodel.MsgPending,
	}
	if err := s.BulkCreateMessages(ctx, []*cmodel.Message{msg}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	expect := func(when, status, emailID string) {
		t.Helper()
		got, err := s.GetMessageAny(ctx, msg.ID)
		if err != nil || got == nil {
			t.Fatalf("%s: read message: %v", when, err)
		}

		if got.Status != status || got.EmailID != emailID {
			t.Errorf("%s: status %q email %q, want %q and %q", when, got.Status, got.EmailID, status, emailID)
		}
	}

	mine := ids.New()
	if ok, err := s.QueueMessage(ctx, msg.ID, mine, "ada@x.test"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	if ok, err := s.QueueMessage(ctx, msg.ID, ids.New(), "ada@x.test"); err != nil || ok {
		t.Fatalf("a second claim: %v %v, want refused", ok, err)
	}

	for _, other := range []string{"", ids.New()} {
		if err := s.SettleMessage(ctx, msg.ID, other, cmodel.MsgFailed, "not mine"); err != nil {
			t.Fatal(err)
		}

		if err := s.ReleaseMessage(ctx, c.ProjectID, msg.ID, ids.New()); err != nil {
			t.Fatal(err)
		}

		expect("somebody else's outcome", cmodel.MsgQueued, mine)
	}

	if err := s.ReleaseMessage(ctx, c.ProjectID, msg.ID, mine); err != nil {
		t.Fatal(err)
	}

	expect("released", cmodel.MsgPending, "")

	if ok, err := s.QueueMessage(ctx, msg.ID, mine, "ada@x.test"); err != nil || !ok {
		t.Fatalf("claim again: %v %v", ok, err)
	}

	if _, err := s.MarkMessageByEmail(ctx, mine, cmodel.MsgSent, ""); err != nil {
		t.Fatal(err)
	}

	if err := s.SettleMessage(ctx, msg.ID, mine, cmodel.MsgFailed, "late"); err != nil {
		t.Fatal(err)
	}

	expect("after the worker's outcome", cmodel.MsgSent, mine)
}
