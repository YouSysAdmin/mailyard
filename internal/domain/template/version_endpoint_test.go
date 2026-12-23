// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package template

import (
	"encoding/json/v2"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/stylesheet"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
)

// A PATCH of a version clears what it names empty and keeps what it
// leaves out. An empty value used to read as absent, so a stylesheet or
// sample data once set could never be taken off.
func TestAVersionPatchClearsWhatItNamesEmpty(t *testing.T) {
	s, db := openStore(t)
	const sheet = "0198f6a1-3c7e-7b21-9f4d-2a5c8e0b1d33"
	if _, err := db.ExecContext(t.Context(), `
        INSERT INTO stylesheets (id, project_id, name, css, created_at)
        VALUES ($1, $2, 'house', 'p{}', now())`, sheet, projID); err != nil {
		t.Fatal(err)
	}

	h := &Handler{Runtime: &env.Runtime{
		Store:  &store.Store{Template: s, Stylesheet: stylesheet.NewStore(db)},
		Config: &env.Config{},
	}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: projID}})

		return c.Next()
	})
	app.Patch("/templates/:id/versions/:versionId", h.UpdateVersion)

	tpl := newTemplate(t, s, "welcome")
	versions, err := s.ListVersions(t.Context(), projID, tpl.ID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions = %d, %v", len(versions), err)
	}

	for _, step := range []struct {
		body, sheet, data string
		code              int
	}{
		{`{"stylesheet_id":"` + sheet + `","sample_data":"{\"a\":1}"}`, sheet, `{"a":1}`, 200},
		{`{}`, sheet, `{"a":1}`, 200},
		{`{"stylesheet_id":"nope"}`, sheet, `{"a":1}`, 400},
		{`{"stylesheet_id":"0198f6a1-3c7e-7b21-9f4d-000000000000"}`, sheet, `{"a":1}`, 404},
		{`{"stylesheet_id":""}`, "", `{"a":1}`, 200},
		{`{"stylesheet_id":"` + sheet + `","sample_data":""}`, sheet, "", 200},
	} {
		req := httptest.NewRequest("PATCH", "/templates/"+tpl.ID+"/versions/"+versions[0].ID, strings.NewReader(step.body))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}

		var out VersionResponse
		err = json.UnmarshalRead(res.Body, &out)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != step.code {
			t.Fatalf("%s = %d %v, want %d", step.body, res.StatusCode, err, step.code)
		}

		v, err := s.GetVersion(t.Context(), projID, tpl.ID, versions[0].ID)
		if err != nil {
			t.Fatal(err)
		}

		got := ""
		if v.StylesheetID != nil {
			got = *v.StylesheetID
		}

		if got != step.sheet || v.SampleData != step.data {
			t.Errorf("after %s: stylesheet %q data %q, want %q and %q", step.body, got, v.SampleData, step.sheet, step.data)
		}
	}
}
