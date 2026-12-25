// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package template

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/domain"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
)

// countedSheets answers a fixed number of stylesheets.
type countedSheets struct {
	store.StylesheetStore
	n int
}

func (c countedSheets) Count(context.Context, string) (int, error) { return c.n, nil }

// An import creates a stylesheet per version, so it is held to the same
// cap as creating them one by one.
func TestAnImportCountsItsStylesheets(t *testing.T) {
	s, _ := openStore(t)
	const doc = `{"format":"mailyard-template-v1","template":{"name":"NAME"},"versions":[` +
		`{"stylesheet":{"name":"a"}},{"stylesheet":{"name":"b"}}]}`

	for _, tc := range []struct {
		name string
		held int
		want int
	}{
		{"full", quota.MaxStylesheets - 1, fiber.StatusTooManyRequests},
		{"fits", quota.MaxStylesheets - 2, fiber.StatusCreated},
	} {
		h := &Handler{Runtime: &env.Runtime{Store: &store.Store{Template: s, Stylesheet: countedSheets{n: tc.held}}}}
		app := fiber.New()
		app.Post("/", func(c fiber.Ctx) error {
			c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: projID}})

			return h.Import(c)
		})

		req := httptest.NewRequest("POST", "/", strings.NewReader(strings.Replace(doc, "NAME", tc.name, 1)))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s: %d stylesheets held answered %d, want %d", tc.name, tc.held, res.StatusCode, tc.want)
		}
	}
}
