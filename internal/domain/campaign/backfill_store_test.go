// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package campaign

import (
	"slices"
	"strings"
	"testing"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
)

// Messages sent before the recipient was stored get it from the
// subscriber, else from the email, and mail that may still go out or be
// retried gets its campaign.
func TestOldMessagesGetTheirRecipientAndMark(t *testing.T) {
	db := dbtest.Open(t)
	ups := dbtest.MigrationsUp(t)
	at := slices.IndexFunc(ups, func(s string) bool { return strings.Contains(s, "ADD COLUMN recipient") })
	if at < 0 {
		t.Fatal("the recipient migration is gone")
	}

	dbtest.Schema(t, db, ups[:at]...)
	ctx := t.Context()
	project, camp, live := ids.New(), ids.New(), ids.New()
	exec := func(q string, args ...any) {
		t.Helper()
		//sqlconst:allow statements written in this test
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}

	exec(`INSERT INTO projects (id, name, slug, created_at) VALUES ($1, 'p', 'p', now())`, project)
	exec(`INSERT INTO campaigns (id, project_id, created_by, name, from_email, template_id, list_id, status, created_at)
	      VALUES ($1, $2, '', 'c', 'a@x.test', $3, $4, 'sent', now())`, camp, project, ids.New(), ids.New())
	exec(`INSERT INTO subscribers (id, project_id, email) VALUES ($1, $2, 'live@x.test')`, live, project)

	message := func(sub, emailID, status string) string {
		id := ids.New()
		exec(`INSERT INTO campaign_messages (id, campaign_id, subscriber_id, email_id, status) VALUES ($1, $2, $3, $4, $5)`,
			id, camp, sub, emailID, status)

		return id
	}
	mail := func(status string) string {
		id := ids.New()
		exec(`INSERT INTO emails (id, project_id, created_by, sender, recipients, subject, status, max_attempts, created_at)
		      VALUES ($1, $2, '', 'a@x.test', '["Gone@x.test"]', 's', $3, 3, now())`, id, project, status)

		return id
	}

	failed, sent := mail("failed"), mail("sent")
	want := map[string]string{
		message(live, ids.New(), "sent"):      "live@x.test",
		message(ids.New(), failed, "failed"):  "gone@x.test",
		message(ids.New(), sent, "sent"):      "gone@x.test",
		message(ids.New(), ids.New(), "sent"): "",
	}

	dbtest.Schema(t, db, ups[at:]...)

	for id, recipient := range want {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT recipient FROM campaign_messages WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}

		if got != recipient {
			t.Errorf("recipient = %q, want %q", got, recipient)
		}
	}

	var marked []string
	rows, err := db.QueryContext(ctx, `SELECT id FROM emails WHERE campaign_id = $1`, camp)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}

		marked = append(marked, id)
	}

	if err := rows.Err(); err != nil || !slices.Equal(marked, []string{failed}) {
		t.Errorf("marked %v (%v), want the failed one alone", marked, err)
	}
}
