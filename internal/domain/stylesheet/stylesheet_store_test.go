// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package stylesheet

import (
	"database/sql"
	"encoding/json/v2"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/plan"
	"github.com/yousysadmin/mailyard/internal/domain/project"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
)

func openRig(t *testing.T) (*sql.DB, *fiber.App, string) {
	t.Helper()

	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	projID := ids.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO projects (id, name, slug) VALUES ($1, 'P', 'p')`, projID); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Runtime: &env.Runtime{Store: &store.Store{
		Stylesheet: NewStore(db),
		Project:    project.NewStore(db),
		Plan:       plan.NewStore(db),
		Locks:      database.NewLocks(dbtest.Peer(t)),
	}}}

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{Ctx: c, Project: &projmodel.Project{ID: projID}})

		return c.Next()
	})
	app.Get("/", h.List)
	app.Post("/", h.Create)

	return db, app, projID
}

func seed(t *testing.T, db *sql.DB, projID string, n, size int) {
	t.Helper()

	if _, err := db.ExecContext(t.Context(), `
        INSERT INTO stylesheets (id, project_id, name, css)
        SELECT gen_random_uuid(), $1, 'same name', repeat('x', $3::int) FROM generate_series(1, $2::int)`,
		projID, n, size); err != nil {
		t.Fatal(err)
	}
}

// One answer of the list carries a bounded amount of CSS, and following
// total from there reaches every stylesheet once.
func TestTheListIsBoundedByTheSizeOfTheCSS(t *testing.T) {
	db, app, projID := openRig(t)
	const count, size = 30, 262144
	seed(t, db, projID, count, size)

	seen := map[string]bool{}
	for calls := 0; len(seen) < count; calls++ {
		if calls > count {
			t.Fatalf("%d of %d stylesheets after %d answers", len(seen), count, calls)
		}

		resp, err := app.Test(httptest.NewRequest("GET", "/?offset="+strconv.Itoa(len(seen)), nil))
		if err != nil {
			t.Fatal(err)
		}

		var page ListResponse
		if err := json.UnmarshalRead(resp.Body, &page); err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
		if page.Total != count || len(page.Stylesheets) == 0 {
			t.Fatalf("total %d, %d rows", page.Total, len(page.Stylesheets))
		}

		carried := 0
		for _, sh := range page.Stylesheets {
			if seen[sh.ID] {
				t.Fatalf("stylesheet %s came twice", sh.ID)
			}

			seen[sh.ID] = true
			carried += len(sh.CSS)
		}

		if carried > 3<<20 {
			t.Fatalf("one answer carried %d bytes of CSS", carried)
		}
	}
}

// The cap holds when creates arrive together, and needs no plan.
func TestAProjectHoldsABoundedNumberOfStylesheets(t *testing.T) {
	db, app, projID := openRig(t)
	seed(t, db, projID, quota.MaxStylesheets-2, 1)

	var mu sync.Mutex
	got := map[int]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			req := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"one more"}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 0})
			if err != nil {
				t.Error(err)

				return
			}

			_ = resp.Body.Close()
			mu.Lock()
			got[resp.StatusCode]++
			mu.Unlock()
		})
	}

	wg.Wait()

	if got[fiber.StatusCreated] != 2 || got[fiber.StatusTooManyRequests] != 6 {
		t.Errorf("answers %v, want 2 created and 6 refused", got)
	}
}
