// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package domains

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/domain"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
)

// Pressing Verify while the resolver is down leaves a working domain
// working. A record that is really gone still un-verifies it.
func TestVerifyWithoutDNSChangesNothing(t *testing.T) {
	s, _ := grantStore(t)
	id := ids.New()
	seedDomain(t, s, id, ownerProj, "steady.example", true)

	for _, tc := range []struct {
		name     string
		err      error
		status   int
		verified bool
	}{
		{"no answer", errors.New("i/o timeout"), http.StatusServiceUnavailable, true},
		{"record removed", nil, http.StatusOK, false},
	} {
		h := &Handler{
			Runtime: &env.Runtime{Config: &env.Config{}, Store: &store.Store{Domain: s}},
			Lookup:  func(context.Context, string) ([]string, error) { return nil, tc.err },
		}
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: ownerProj}})

			return c.Next()
		})
		app.Post("/domains/:id/verify", h.Verify)
		res, err := app.Test(httptest.NewRequest(http.MethodPost, "/domains/"+id+"/verify", nil))
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()
		d, err := s.Get(t.Context(), ownerProj, id)
		if err != nil || d == nil {
			t.Fatal(err)
		}

		if res.StatusCode != tc.status || d.Verified != tc.verified {
			t.Errorf("%s: answered %d with verified=%v, want %d and %v", tc.name, res.StatusCode, d.Verified, tc.status, tc.verified)
		}
	}
}
