// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package audit

import (
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
)

// An export ends at the size of what was recorded as well as at the
// number of events, and says so.
func TestAnExportIsBoundedByTheSizeOfTheText(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s := NewStore(db)

	projID := ids.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO projects (id, name, slug) VALUES ($1, 'P', 'p')`, projID); err != nil {
		t.Fatal(err)
	}

	export := func() (int, int, bool) {
		events, cut, err := s.ExportProject(t.Context(), projID, time.Unix(0, 0), time.Now().Add(time.Hour), exportCap+1)
		if err != nil {
			t.Fatal(err)
		}

		size := 0
		for _, e := range events {
			size += len(e.Detail)
		}

		return len(events), size, cut
	}

	add := func(n int) {
		if _, err := db.ExecContext(t.Context(), `
            INSERT INTO audit_events (id, category, type, project_id, detail)
            SELECT gen_random_uuid(), 'project', 'x', $1, repeat('d', 1048576) FROM generate_series(1, $2::int)`,
			projID, n); err != nil {
			t.Fatal(err)
		}
	}

	add(3)
	if n, _, cut := export(); n != 3 || cut {
		t.Errorf("a small trail: %d events, cut %v", n, cut)
	}

	add(20)
	if n, size, cut := export(); !cut || n == 0 || size > exportBytes {
		t.Errorf("a large trail: %d events of %d bytes, cut %v", n, size, cut)
	}
}
