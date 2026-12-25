// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package subscriber

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	plmodel "github.com/yousysadmin/mailyard/internal/models/plan"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
)

type anyProject struct{ store.ProjectStore }

func (anyProject) Get(_ context.Context, id string) (*projmodel.Project, error) {
	return &projmodel.Project{ID: id}, nil
}

type noLimits struct{ store.PlanStore }

func (noLimits) GetDefault(context.Context) (*plmodel.Plan, error) { return &plmodel.Plan{}, nil }

// racedStore runs a one-click once, right after a handler read the row
// it is about to write.
type racedStore struct {
	*Store
	afterRead func(sub *submodel.Subscriber)
}

func (s *racedStore) raced(sub *submodel.Subscriber, err error) (*submodel.Subscriber, error) {
	if hook := s.afterRead; hook != nil && sub != nil {
		s.afterRead = nil
		hook(sub)
	}

	return sub, err
}

func (s *racedStore) Get(ctx context.Context, projID, id string) (*submodel.Subscriber, error) {
	return s.raced(s.Store.Get(ctx, projID, id))
}

func (s *racedStore) GetByEmail(ctx context.Context, projID, email string) (*submodel.Subscriber, error) {
	return s.raced(s.Store.GetByEmail(ctx, projID, email))
}

type subFixture struct {
	t       *testing.T
	app     *fiber.App
	st      *racedStore
	project string
	sub     *submodel.Subscriber
}

func newSubFixture(t *testing.T) *subFixture {
	t.Helper()
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	project := ids.New()
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO projects (id, name, slug, created_at) VALUES ($1, 'p', $2, now())`, project, project); err != nil {
		t.Fatal(err)
	}

	st := &racedStore{Store: NewStore(db)}
	h := &Handler{Runtime: &env.Runtime{Store: &store.Store{
		Subscriber: st, Project: anyProject{}, Plan: noLimits{},
	}}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{Ctx: c, Project: &projmodel.Project{ID: project}})

		return c.Next()
	})
	app.Post("/", h.Create)
	app.Patch("/:id", h.Update)
	app.Post("/import", h.Import)
	app.Post("/import/csv", h.ImportCSV)

	sub := &submodel.Subscriber{ProjectID: project, Email: "reader@x.test", Name: "Reader"}
	if err := st.Put(t.Context(), sub); err != nil {
		t.Fatal(err)
	}

	return &subFixture{t: t, app: app, st: st, project: project, sub: sub}
}

func (f *subFixture) do(method, path, body string) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if !strings.HasSuffix(path, "csv") {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := f.app.Test(req)
	if err != nil {
		f.t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()
	var out json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&out)

	return resp.StatusCode, string(out)
}

func (f *subFixture) stored() *submodel.Subscriber {
	f.t.Helper()
	sub, err := f.st.Store.Get(f.t.Context(), f.project, f.sub.ID)
	if err != nil || sub == nil {
		f.t.Fatalf("read subscriber: %v", err)
	}

	return sub
}

// An unsubscribe landing between the read and the write of an edit that
// names no status survives it.
func TestAnEditDoesNotUndoAnUnsubscribe(t *testing.T) {
	cases := map[string]struct{ method, path, body string }{
		"patch":                  {"PATCH", "/{id}", `{"email":"reader@x.test","name":"New"}`},
		"patch, status unmoved":  {"PATCH", "/{id}", `{"email":"reader@x.test","name":"New","status":"subscribed"}`},
		"json import":            {"POST", "/import", `{"subscribers":[{"email":"reader@x.test","name":"New"}]}`},
		"csv import":             {"POST", "/import/csv", "email,name\nreader@x.test,New\n"},
		"csv import, same state": {"POST", "/import/csv", "email,name,status\nreader@x.test,New,subscribed\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSubFixture(t)
			f.st.afterRead = func(sub *submodel.Subscriber) {
				if _, err := f.st.SetStatus(t.Context(), f.project, sub.ID, submodel.StatusUnsubscribed); err != nil {
					t.Error(err)
				}
			}

			if code, body := f.do(tc.method, strings.Replace(tc.path, "{id}", f.sub.ID, 1), tc.body); code != 200 {
				t.Fatalf("answered %d %s", code, body)
			}

			got := f.stored()
			if got.Name != "New" {
				t.Errorf("name = %q, want the edit applied", got.Name)
			}

			if got.Status != submodel.StatusUnsubscribed || got.UnsubscribedAt == nil {
				t.Errorf("status = %q at %v, want still unsubscribed", got.Status, got.UnsubscribedAt)
			}
		})
	}
}

// A status somebody asked for is written, through every route, with its
// dates.
func TestANamedStatusIsApplied(t *testing.T) {
	f := newSubFixture(t)
	steps := []struct{ method, path, body, want string }{
		{"PATCH", "/" + f.sub.ID, `{"email":"reader@x.test","status":"unsubscribed"}`, submodel.StatusUnsubscribed},
		{"PATCH", "/" + f.sub.ID, `{"email":"reader@x.test","status":"subscribed"}`, submodel.StatusSubscribed},
		{"POST", "/import", `{"subscribers":[{"email":"reader@x.test","status":"unsubscribed"}]}`, submodel.StatusUnsubscribed},
		{"POST", "/import/csv", "email,status\nreader@x.test,subscribed\n", submodel.StatusSubscribed},
	}
	for _, s := range steps {
		if code, body := f.do(s.method, s.path, s.body); code != 200 {
			t.Fatalf("%s %s answered %d %s", s.method, s.path, code, body)
		}

		got := f.stored()
		if got.Status != s.want || (got.UnsubscribedAt != nil) != (s.want == submodel.StatusUnsubscribed) {
			t.Errorf("%s %s: status %q, unsubscribed_at %v, want %s", s.method, s.path, got.Status, got.UnsubscribedAt, s.want)
		}
	}
}

// A deleted subscriber is not brought back by the edit that raced it.
func TestAnEditDoesNotBringBackADeletedSubscriber(t *testing.T) {
	f := newSubFixture(t)
	f.st.afterRead = func(sub *submodel.Subscriber) {
		if err := f.st.Delete(t.Context(), f.project, sub.ID); err != nil {
			t.Error(err)
		}
	}

	if code, _ := f.do("PATCH", "/"+f.sub.ID, `{"email":"reader@x.test","name":"New"}`); code != 404 {
		t.Errorf("answered %d, want 404", code)
	}

	if n, err := f.st.Count(t.Context(), f.project); err != nil || n != 0 {
		t.Errorf("%d subscribers (%v), want none", n, err)
	}
}

// manyFields is n distinct custom fields as a JSON object.
func manyFields(prefix string, n int) string {
	fields := map[string]any{}
	for i := range n {
		fields[prefix+strings.Repeat("x", i+1)] = i
	}

	out, _ := json.Marshal(fields)

	return string(out)
}

// Custom fields are bounded in size and number on every route, and the
// bound is on what a merge would store.
func TestCustomFieldsAreBounded(t *testing.T) {
	f := newSubFixture(t)
	big := `{"a":[` + strings.TrimSuffix(strings.Repeat("{},", 9000), ",") + `]}`
	half := strings.Repeat("v", 9000)

	for name, req := range map[string][3]string{
		"create": {"POST", "/", `{"email":"n@x.test","custom_fields":` + big + `}`},
		"update": {"PATCH", "/" + f.sub.ID, `{"email":"reader@x.test","custom_fields":` + big + `}`},
	} {
		if code, body := f.do(req[0], req[1], req[2]); code != 400 || !strings.Contains(body, `"custom_fields"`) {
			t.Errorf("%s answered %d %s, want a 400 naming custom_fields", name, code, body)
		}
	}

	if code, body := f.do("PATCH", "/"+f.sub.ID,
		`{"email":"reader@x.test","custom_fields":{"nested":{"a":[1,2]},"first":"`+half+`"}}`); code != 200 {
		t.Fatalf("nested fields under the bound answered %d %s", code, body)
	}

	for name, req := range map[string][2]string{
		"json, too large":   {"/import", `{"subscribers":[{"email":"reader@x.test","custom_fields":{"second":"` + half + `"}}]}`},
		"csv, too large":    {"/import/csv", "email,second\nreader@x.test," + half + "\n"},
		"json, too many":    {"/import", `{"subscribers":[{"email":"reader@x.test","custom_fields":` + manyFields("k", 49) + `}]}`},
		"json, a new row":   {"/import", `{"subscribers":[{"email":"n@x.test","custom_fields":` + big + `}]}`},
		"csv, a large cell": {"/import/csv", "email,a\nn@x.test," + half + half + "\n"},
	} {
		code, body := f.do("POST", req[0], req[1])
		var out ImportResponse
		_ = json.Unmarshal([]byte(body), &out)
		if code != 200 || out.Skipped != 1 || out.Created+out.Updated != 0 || !strings.Contains(out.Errors[0].Error, "Custom fields") {
			t.Errorf("%s answered %d %s, want the row refused", name, code, body)
		}
	}

	if got := f.stored(); len(got.CustomFields) != 2 {
		t.Errorf("%d custom fields stored, want the 2 accepted ones", len(got.CustomFields))
	}
}

// A row stored before there was a bound is read, and edited as long as
// its fields are left alone.
func TestARowPastTheBoundIsStillEdited(t *testing.T) {
	f := newSubFixture(t)
	old := *f.sub
	old.CustomFields = map[string]any{"a": strings.Repeat("v", 20000)}
	if _, err := f.st.UpdateProfile(t.Context(), &old); err != nil {
		t.Fatal(err)
	}

	for name, req := range map[string][3]string{
		"patch":          {"PATCH", "/" + f.sub.ID, `{"email":"reader@x.test","name":"A"}`},
		"patch, as read": {"PATCH", "/" + f.sub.ID, `{"email":"reader@x.test","name":"B","custom_fields":{"a":"` + strings.Repeat("v", 20000) + `"}}`},
		"import":         {"POST", "/import", `{"subscribers":[{"email":"reader@x.test","name":"C"}]}`},
	} {
		if code, body := f.do(req[0], req[1], req[2]); code != 200 || strings.Contains(body, `"skipped":1`) {
			t.Errorf("%s answered %d %.200s, want the edit accepted", name, code, body)
		}
	}

	if got := f.stored(); len(got.CustomFields) != 1 {
		t.Error("the stored fields were lost")
	}
}
