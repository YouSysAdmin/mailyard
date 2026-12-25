// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package data

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/exportgate"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/contact"
	"github.com/yousysadmin/mailyard/internal/domain/domains"
	"github.com/yousysadmin/mailyard/internal/domain/language"
	"github.com/yousysadmin/mailyard/internal/domain/sender"
	"github.com/yousysadmin/mailyard/internal/domain/smtpserver"
	"github.com/yousysadmin/mailyard/internal/domain/stylesheet"
	"github.com/yousysadmin/mailyard/internal/domain/subscriber"
	"github.com/yousysadmin/mailyard/internal/domain/subscriberlist"
	"github.com/yousysadmin/mailyard/internal/domain/suppression"
	"github.com/yousysadmin/mailyard/internal/domain/template"
	"github.com/yousysadmin/mailyard/internal/domain/unsubscribelist"
	"github.com/yousysadmin/mailyard/internal/domain/webhook"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	sendermodel "github.com/yousysadmin/mailyard/internal/models/sender"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
)

// exportRig is the export route over a real database whose pool has ONE
// connection, so an export that kept a query open between two rows would
// block the next one.
type exportRig struct {
	db   *sql.DB
	st   *store.Store
	rt   *env.Runtime
	proj string
	url  string
}

func newExportRig(t *testing.T) *exportRig {
	t.Helper()

	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	r := &exportRig{db: db, proj: ids.New()}
	r.exec(t, `INSERT INTO projects (id, name, slug) VALUES ($1, 'P', 'p')`, r.proj)

	cr := &crypto.Service{}
	r.st = &store.Store{
		Template:        template.NewStore(db),
		Stylesheet:      stylesheet.NewStore(db),
		Language:        language.NewStore(db),
		Contact:         contact.NewStore(db),
		Subscriber:      subscriber.NewStore(db),
		SubscriberList:  subscriberlist.NewStore(db),
		Suppression:     suppression.NewStore(db),
		UnsubscribeList: unsubscribelist.NewStore(db),
		Webhook:         webhook.NewStore(db, cr),
		SMTPServer:      smtpserver.NewStore(db, cr),
		Domain:          domains.NewStore(db, cr),
		Sender:          sender.NewStore(db, cr),
	}
	r.rt = &env.Runtime{Store: r.st}

	app := fiber.New(fiber.Config{JSONEncoder: func(v any) ([]byte, error) { return response.Marshal(v) }})
	app.Get("/export", func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{Ctx: c, Project: r.project()})

		return (&Handler{Runtime: r.rt}).ExportData(c)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	r.url = "http://" + ln.Addr().String() + "/export"

	return r
}

func (r *exportRig) project() *projmodel.Project {
	return &projmodel.Project{ID: r.proj, Name: "P", Slug: "p"}
}

func (r *exportRig) exec(t *testing.T, query string, args ...any) {
	t.Helper()

	//sqlconst:allow statements written in this file, never from a request
	if _, err := r.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// answer is one response, its body closed with the test at the latest.
type answer struct {
	status int
	header http.Header
	body   io.ReadCloser
}

func (r *exportRig) get(t *testing.T) answer {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.url, nil)
	if err != nil {
		t.Fatal(err)
	}

	// A transport of its own, so no connection is reused between tests.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, ReadBufferSize: 4 << 10}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = resp.Body.Close() })

	return answer{status: resp.StatusCode, header: resp.Header, body: resp.Body}
}

func boxed[T any](t *testing.T, rows []T, err error) []any {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}

	out := make([]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r)
	}

	return out
}

// The streamed answer is, byte for byte, the Export struct encoded in
// one go: same fields, same order, same rows.
func TestTheStreamIsTheDocument(t *testing.T) {
	r := newExportRig(t)

	check := func(t *testing.T) {
		t.Helper()

		resp := r.get(t)
		got, err := io.ReadAll(resp.body)
		if err != nil || resp.status != http.StatusOK {
			t.Fatalf("status %d, %v", resp.status, err)
		}

		if ct := resp.header.Get("Content-Type"); ct != fiber.MIMEApplicationJSONCharsetUTF8 {
			t.Errorf("Content-Type %q", ct)
		}

		var echo struct {
			Export struct {
				ExportedAt time.Time `json:"exported_at"`
			} `json:"export"`
		}
		if err := json.Unmarshal(got, &echo); err != nil {
			t.Fatalf("not a JSON document: %v", err)
		}

		ctx := t.Context()
		want := &Export{MailyardVersion: "devel", ExportedAt: echo.Export.ExportedAt, Project: r.project()}
		templates, err := r.st.Template.List(ctx, r.proj)
		want.Templates = boxed(t, templates, err)
		sheets, _, err := r.st.Stylesheet.Find(ctx, r.proj, 0, 0, 1<<30)
		want.Stylesheets = boxed(t, sheets, err)
		languages, err := r.st.Language.List(ctx, r.proj)
		want.Languages = boxed(t, languages, err)
		people, err := r.st.Contact.List(ctx, r.proj, "", 10000, 0)
		want.Contacts = boxed(t, people, err)
		var subs []*submodel.Subscriber
		err = r.st.Subscriber.Each(ctx, r.proj, func(sub *submodel.Subscriber) { subs = append(subs, sub) })
		slices.SortFunc(subs, func(a, b *submodel.Subscriber) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
		})
		want.Subscribers = boxed(t, subs, err)
		lists, err := r.st.SubscriberList.List(ctx, r.proj)
		want.SubscriberLists = boxed(t, lists, err)
		blocked, err := r.st.Suppression.List(ctx, r.proj, store.SuppressionFilter{Limit: 200})
		want.Suppressions = boxed(t, blocked, err)
		scopes, err := r.st.UnsubscribeList.List(ctx, r.proj)
		want.UnsubscribeLists = boxed(t, scopes, err)
		hooks, err := r.st.Webhook.List(ctx, r.proj)
		want.Webhooks = boxed(t, hooks, err)
		servers, err := r.st.SMTPServer.List(ctx, r.proj)
		want.SMTPServers = boxed(t, servers, err)
		names, err := r.st.Domain.List(ctx, r.proj)
		want.Domains = boxed(t, names, err)
		from, err := r.st.Sender.List(ctx, r.proj)
		want.Senders = boxed(t, from, err)

		raw, err := response.Marshal(ExportResponse{Export: want})
		if err != nil {
			t.Fatal(err)
		}

		// The version is whatever this binary was built as.
		got = got[bytes.Index(got, []byte(`"exported_at"`)):]
		raw = raw[bytes.Index(raw, []byte(`"exported_at"`)):]
		if !bytes.Equal(got, raw) {
			i := 0
			for i < min(len(got), len(raw)) && got[i] == raw[i] {
				i++
			}

			t.Errorf("the documents part at byte %d of %d and %d:\nstream %.300s\nstruct %.300s",
				i, len(got), len(raw), got[max(i-80, 0):], raw[max(i-80, 0):])
		}
	}

	t.Run("an empty project", check)

	r.exec(t, `INSERT INTO templates (id, project_id, name) SELECT gen_random_uuid(), $1, 't' || i FROM generate_series(1, 7) i`, r.proj)
	r.exec(t, `INSERT INTO stylesheets (id, project_id, name, css) SELECT gen_random_uuid(), $1, 's' || i, repeat('<&>', 9000) FROM generate_series(1, 9) i`, r.proj)
	r.exec(t, `INSERT INTO languages (id, project_id, code, name) VALUES (gen_random_uuid(), $1, 'en', 'English')`, r.proj)
	r.exec(t, `INSERT INTO contacts (id, project_id, email, last_sent_at)
		SELECT gen_random_uuid(), $1, 'c' || i || '@example.test', now() - make_interval(secs => i) FROM generate_series(1, 1203) i`, r.proj)

	// Some share a created_at, so the page boundaries fall on ties, and
	// some are larger than a page.
	r.exec(t, `INSERT INTO subscribers (id, project_id, email, custom_fields, created_at)
		SELECT gen_random_uuid(), $1, 'u' || i || '@example.test',
		       json_build_object('note', repeat('x', CASE WHEN i % 300 = 0 THEN 1500000 ELSE 40 END))::text,
		       now() - make_interval(secs => i / 100)
		FROM generate_series(1, 1203) i`, r.proj)
	r.exec(t, `INSERT INTO subscriber_lists (id, project_id, name) SELECT gen_random_uuid(), $1, 'l' || i FROM generate_series(1, 3) i`, r.proj)
	r.exec(t, `INSERT INTO suppressions (id, project_id, email) SELECT gen_random_uuid(), $1, 'b' || i || '@example.test' FROM generate_series(1, 5) i`, r.proj)
	r.exec(t, `INSERT INTO unsubscribe_lists (id, project_id, name) VALUES (gen_random_uuid(), $1, 'news')`, r.proj)
	r.exec(t, `INSERT INTO webhooks (id, project_id, url, events, secret) VALUES (gen_random_uuid(), $1, 'https://example.test', '["*"]', '')`, r.proj)
	r.exec(t, `INSERT INTO smtp_servers (id, project_id, name, host, port) VALUES (gen_random_uuid(), $1, 'm', 'mail.example.test', 25)`, r.proj)
	r.exec(t, `INSERT INTO domains (id, project_id, domain, verification_token) VALUES (gen_random_uuid(), $1, 'example.test', 'v')`, r.proj)
	r.exec(t, `INSERT INTO senders (id, project_id, email) VALUES (gen_random_uuid(), $1, 'a@example.test')`, r.proj)
	r.exec(t, `INSERT INTO projects (id, name, slug) VALUES (gen_random_uuid(), 'Other', 'other')`)
	r.exec(t, `INSERT INTO stylesheets (id, project_id, name) SELECT gen_random_uuid(), id, 'not yours' FROM projects WHERE slug = 'other'`)

	t.Run("a project with rows in every section", check)
}

// What an export costs the process does not follow what the project
// stored, and several at once stay cheap.
func TestAnExportIsNotHeldInMemory(t *testing.T) {
	r := newExportRig(t)
	r.exec(t, `INSERT INTO stylesheets (id, project_id, name, css)
		SELECT gen_random_uuid(), $1, 's' || i, repeat('x', 262144) FROM generate_series(1, 160) i`, r.proj)
	r.exec(t, `INSERT INTO subscribers (id, project_id, email, custom_fields)
		SELECT gen_random_uuid(), $1, 'u' || i || '@example.test', json_build_object('note', repeat('y', 40000))::text
		FROM generate_series(1, 1000) i`, r.proj)

	const stored = 160*262144 + 1000*40000
	const budget = 24 << 20

	defer debug.SetGCPercent(debug.SetGCPercent(10))

	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)

		return m.HeapAlloc
	}

	before, peak := heap(), uint64(0)
	open := []io.Reader{}
	for range exportgate.MaxPerOwner {
		resp := r.get(t)
		if resp.status != http.StatusOK {
			t.Fatalf("status %d", resp.status)
		}

		open = append(open, resp.body)
	}

	// One too many for the project, while both are being read.
	if resp := r.get(t); resp.status != http.StatusTooManyRequests {
		t.Errorf("a third export at once answered %d, want 429", resp.status)
	}

	read := make([]int64, len(open))
	for live := len(open); live > 0; {
		live = 0
		for i, body := range open {
			n, err := io.CopyN(io.Discard, body, 4<<20)
			read[i] += n
			if err == nil {
				live++
			} else if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
		}

		peak = max(peak, heap())
	}

	for i, n := range read {
		if n < stored {
			t.Errorf("export %d carried %d bytes of at least %d", i, n, stored)
		}
	}

	if grew := int64(peak) - int64(before); grew > budget {
		t.Errorf("%d exports of %d MiB grew the heap by %d MiB, budget %d",
			len(open), stored>>20, grew>>20, budget>>20)
	}

	// Both slots came back.
	for range exportgate.MaxPerOwner + 1 {
		resp := r.get(t)
		if _, err := io.Copy(io.Discard, resp.body); err != nil || resp.status != http.StatusOK {
			t.Fatalf("after the first two ended: status %d, %v", resp.status, err)
		}

		_ = resp.body.Close()
		waitIdle(t, r)
	}
}

// waitIdle waits for the server to have closed the last body, which it
// does just after the client has read the end of it.
func waitIdle(t *testing.T, r *exportRig) {
	t.Helper()

	for range 200 {
		first, err := r.rt.Exports.Enter(r.proj)
		if err == nil {
			second, err := r.rt.Exports.Enter(r.proj)
			first()
			if err == nil {
				second()

				return
			}
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("an export that ended kept its slot")
}

// brokenSenders fails the last section.
type brokenSenders struct{ store.SenderStore }

func (brokenSenders) List(context.Context, string) ([]*sendermodel.Sender, error) {
	return nil, errors.New("connection reset")
}

// A failure before anything was sent is an ordinary 500, and one after
// that breaks the download rather than ending it early.
func TestAFailedExportNeverLooksComplete(t *testing.T) {
	r := newExportRig(t)
	r.rt.Store.Sender = brokenSenders{}

	resp := r.get(t)
	if resp.status != http.StatusInternalServerError {
		t.Fatalf("a small export that failed answered %d, want 500", resp.status)
	}

	_ = resp.body.Close()
	waitIdle(t, r)

	r.exec(t, `INSERT INTO stylesheets (id, project_id, name, css) VALUES (gen_random_uuid(), $1, 's', repeat('x', 262144))`, r.proj)
	resp = r.get(t)
	if resp.status != http.StatusOK {
		t.Fatalf("status %d", resp.status)
	}

	if raw, err := io.ReadAll(resp.body); err == nil {
		t.Errorf("a cut off export read as %d complete bytes", len(raw))
	}

	waitIdle(t, r)
}

// A caller that goes away gives the slot back.
func TestAnAbandonedExportGivesItsSlotBack(t *testing.T) {
	r := newExportRig(t)
	r.exec(t, `INSERT INTO stylesheets (id, project_id, name, css)
		SELECT gen_random_uuid(), $1, 's' || i, repeat('x', 262144) FROM generate_series(1, 100) i`, r.proj)

	for range exportgate.MaxPerOwner {
		resp := r.get(t)
		_, _ = io.CopyN(io.Discard, resp.body, 1<<10)
		_ = resp.body.Close()
	}

	waitIdle(t, r)
}

// A section past the row cap is cut there and named.
func TestACutSectionIsNamed(t *testing.T) {
	r := newExportRig(t)
	r.exec(t, `INSERT INTO subscribers (id, project_id, email)
		SELECT gen_random_uuid(), $1, 'u' || i || '@example.test' FROM generate_series(1, $2::int) i`, r.proj, exportRowCap+1)

	resp := r.get(t)
	raw, err := io.ReadAll(resp.body)
	if err != nil {
		t.Fatal(err)
	}

	var doc ExportResponse
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	if len(doc.Export.Subscribers) != exportRowCap || !slices.Equal(doc.Export.Truncated, []string{"subscribers"}) {
		t.Errorf("%d subscribers, truncated %v", len(doc.Export.Subscribers), doc.Export.Truncated)
	}
}
