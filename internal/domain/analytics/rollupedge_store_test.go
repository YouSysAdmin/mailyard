// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package analytics

import (
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
)

// The day at the edge of the recompute window is counted whole. A
// window opening at the time of day replaced it with the rest of it,
// 240 messages became 133, and the next day it was out of reach.
func TestTheEdgeOfTheWindowKeepsItsWholeDay(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	st := NewStore(db)
	ctx := t.Context()

	projID := ids.New()
	if _, err := db.ExecContext(ctx, `
        INSERT INTO projects (id, name, slug, owner_id, default_language, created_at)
        VALUES ($1, 'edge', 'edge', $2, 'en', now())`, projID, ids.New()); err != nil {
		t.Fatalf("project: %v", err)
	}

	midnight := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -15)
	plant := func(from time.Time, n int, status string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `
            INSERT INTO emails (id, project_id, sender, recipients, subject, status, created_at)
            SELECT gen_random_uuid(), $1, 'a@b.test', '["c@d.test"]', 's', $4, $2::timestamptz + g * interval '6 minutes'
            FROM generate_series(0, $3::int - 1) g`, projID, from, n, status); err != nil {
			t.Fatalf("plant: %v", err)
		}
	}
	total := func(day time.Time) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(n), 0) FROM email_daily WHERE day = $1::date`,
			day.Format(time.DateOnly)).Scan(&n); err != nil {
			t.Fatalf("total: %v", err)
		}

		return n
	}
	recompute := func() {
		t.Helper()
		if err := st.RecomputeDaily(ctx, 15); err != nil {
			t.Fatalf("recompute: %v", err)
		}
	}

	plant(midnight, 240, "sent")
	recompute()
	if got := total(midnight); got != 240 {
		t.Fatalf("the edge day holds %d, want 240", got)
	}

	// The first day anybody sent keeps growing and changing status.
	plant(midnight, 5, "queued")
	recompute()
	if got := total(midnight); got != 245 {
		t.Errorf("the edge day holds %d after more mail, want 245", got)
	}

	if _, err := db.ExecContext(ctx, `UPDATE emails SET status = 'sent' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}

	recompute()
	var queued int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM email_daily WHERE status = 'queued'`).Scan(&queued); err != nil {
		t.Fatal(err)
	}

	if queued != 0 || total(midnight) != 245 {
		t.Errorf("after delivery: %d queued rows, total %d, want 0 and 245", queued, total(midnight))
	}

	// Retention takes the morning. What is left is not that day.
	if _, err := db.ExecContext(ctx, `DELETE FROM emails WHERE created_at < $1`, midnight.Add(12*time.Hour)); err != nil {
		t.Fatal(err)
	}

	recompute()
	if got := total(midnight); got != 245 {
		t.Errorf("a half purged day was recounted to %d, want 245 kept", got)
	}
}
