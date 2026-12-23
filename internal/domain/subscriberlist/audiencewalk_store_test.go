// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package subscriberlist

import (
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain/subscriber"
	slmodel "github.com/yousysadmin/mailyard/internal/models/subscriberlist"
)

// A campaign reads its audience once, so somebody removed while that
// read runs must not cost somebody else their message, and members added
// in the same instant must each come back once. Read in numbered pages,
// a row gone from an earlier page moved the next one up past the reader.
func TestAnAudienceReadBesideRemovalsLosesNobody(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	project, first := seedProjectAndSubscriber(t, db)
	static := seedList(t, db, project, slmodel.TypeStatic)
	dynamic := seedList(t, db, project, slmodel.TypeDynamic)

	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO subscribers (id, project_id, email, created_at)
		SELECT gen_random_uuid(), $1, 'u' || i || '@walk.test', '2026-01-01' FROM generate_series(1, 20000) i`, project); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO subscriber_list_members (id, list_id, subscriber_id, created_at)
		SELECT gen_random_uuid(), $1, id, '2026-01-01' FROM subscribers WHERE id <> $2`, static, first); err != nil {
		t.Fatal(err)
	}

	// The ones that go while the audience is read. Everybody else is
	// owed a message.
	peer := dbtest.Peer(t)
	for _, tc := range []struct{ name, list, doomed string }{
		{"static", static, "u1%"},
		{"dynamic", dynamic, "u2%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := map[string]bool{}
			rows, err := db.QueryContext(t.Context(), `SELECT email FROM subscribers WHERE email LIKE 'u%' AND email NOT LIKE $1`, tc.doomed)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = rows.Close() }()

			for rows.Next() {
				var email string
				if err := rows.Scan(&email); err != nil {
					t.Fatal(err)
				}

				want[email] = true
			}

			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}

			gone := make(chan error, 1)
			go func() {
				time.Sleep(30 * time.Millisecond)
				_, err := peer.ExecContext(t.Context(), `DELETE FROM subscribers WHERE email LIKE $1`, tc.doomed)
				gone <- err
			}()

			s := NewStore(db)
			l, err := s.Get(t.Context(), project, tc.list)
			if err != nil {
				t.Fatal(err)
			}

			recipients, _, err := s.ResolveAudience(t.Context(), subscriber.NewStore(db), project, l)
			if err != nil {
				t.Fatal(err)
			}

			if err := <-gone; err != nil {
				t.Fatal(err)
			}

			seen := map[string]int{}
			for _, r := range recipients {
				seen[r.Email]++
			}

			missing, twice := 0, 0
			for email := range want {
				if seen[email] == 0 {
					missing++
				}

				if seen[email] > 1 {
					twice++
				}
			}

			if missing > 0 || twice > 0 {
				t.Errorf("of %d owed a message, %d were missed and %d came twice", len(want), missing, twice)
			}
		})
	}
}
