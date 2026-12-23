// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package partition

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/database/dbtest"
)

// Dropping a spent day must not fail the queries running beside it. A
// query locks emails and then its partitions, so a drop that takes the
// partition first and emails second meets it head on, and Postgres ends
// one of the two.
func TestDroppingADayDoesNotDeadlockWithQueries(t *testing.T) {
	m, db := testMaintainer(t)
	projID := newProject(t, db)

	old := dayStart(time.Now().UTC()).AddDate(0, 0, -400)
	const days = 12
	for i := range days {
		from := old.AddDate(0, 0, i)
		name := "emails_d" + from.Format("2006_01_02")
		//sqlconst:allow a name and two dates made here, and DDL takes no parameters
		if _, err := db.ExecContext(t.Context(), `CREATE TABLE `+name+` PARTITION OF emails FOR VALUES FROM ('`+
			from.Format(time.DateOnly)+`') TO ('`+from.AddDate(0, 0, 1).Format(time.DateOnly)+`')`); err != nil {
			t.Fatal(err)
		}

		insertEmail(t, db, projID, "sent", from.Add(time.Hour))
	}

	// What runs beside it: a read over every partition, one that names
	// projects first, and an insert, which checks its project last.
	queries := []func(context.Context, *sql.DB) error{
		func(ctx context.Context, db *sql.DB) error {
			var n int

			return db.QueryRowContext(ctx, `SELECT count(*) FROM emails`).Scan(&n)
		},
		func(ctx context.Context, db *sql.DB) error {
			var n int

			return db.QueryRowContext(ctx, `SELECT count(*) FROM projects p JOIN emails e ON e.project_id = p.id`).Scan(&n)
		},
		func(ctx context.Context, db *sql.DB) error {
			_, err := db.ExecContext(ctx, `
				INSERT INTO emails (id, project_id, sender, recipients, subject, status, created_at)
				VALUES (gen_random_uuid(), $1, 'a@b.invalid', '["c@d.invalid"]', 's', 'sent', now())`, projID)

			return err
		},
	}

	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for i := range 6 {
		peer := dbtest.Peer(t)
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := queries[i%len(queries)](t.Context(), peer); err != nil {
					t.Errorf("a query beside the drop failed: %v", err)

					return
				}
			}
		})
	}

	dropped, err := m.DropSpent(t.Context(), old.AddDate(0, 0, days))
	stop()
	wg.Wait()
	if err != nil {
		t.Fatalf("DropSpent: %v", err)
	}

	if len(dropped) != days {
		t.Errorf("dropped %d days, want %d", len(dropped), days)
	}
}
