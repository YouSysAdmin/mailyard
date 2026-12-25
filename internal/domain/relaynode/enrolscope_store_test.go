// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/relayca"
	"github.com/yousysadmin/mailyard/internal/core/settings"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/certificate"
	"github.com/yousysadmin/mailyard/internal/domain/plan"
	"github.com/yousysadmin/mailyard/internal/domain/project"
	"github.com/yousysadmin/mailyard/internal/domain/relaynode"
	"github.com/yousysadmin/mailyard/internal/domain/smtpserver"
	akmodel "github.com/yousysadmin/mailyard/internal/models/apikey"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
	"github.com/yousysadmin/mailyard/internal/relayagent"
)

const poolToken = "platform-enrolment-token"

// projectKeys resolves one enrolment key per project.
type projectKeys struct {
	store.APIKeyStore
	keys map[string]*akmodel.Key
}

func (p projectKeys) GetByPrefix(_ context.Context, prefix string) (*akmodel.Key, error) {
	return p.keys[prefix], nil
}

// fleet is an installation with two projects over the real stores.
type fleet struct {
	t      *testing.T
	app    *fiber.App
	st     *store.Store
	ca     *relaynode.Authority
	projA  string
	projB  string
	tokenA string
	tokenB string
}

func newFleet(t *testing.T) *fleet {
	t.Helper()

	db := dbtest.Open(t)
	dbtest.Migrate(t, db)

	f := &fleet{t: t, projA: ids.New(), projB: ids.New(),
		tokenA: "myk_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", tokenB: "myk_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	seedProject(t, db, f.projA)
	seedProject(t, db, f.projB)

	keys := projectKeys{keys: map[string]*akmodel.Key{}}
	for raw, proj := range map[string]string{f.tokenA: f.projA, f.tokenB: f.projB} {
		keys.keys[akmodel.TokenPrefix(raw)] = &akmodel.Key{ID: ids.New(), ProjectID: proj,
			KeyHash: akmodel.Hash(raw), Permissions: []string{"relay:write"}}
	}

	cr := crypto.New("0123456789abcdef0123456789abcdef")
	f.st = &store.Store{
		APIKey:      keys,
		Project:     project.NewStore(db),
		Plan:        plan.NewStore(db),
		SMTPServer:  smtpserver.NewStore(db, cr),
		SharedSMTP:  smtpserver.NewSharedStore(db, cr),
		SMTPGroup:   smtpserver.NewGroupStore(db),
		RelayNode:   relaynode.NewStore(db),
		Certificate: certificate.NewStore(db, cr),
	}
	f.ca = &relaynode.Authority{Store: f.st.Certificate}

	cfg := &env.Config{}
	cfg.Sending.AllowPrivateSMTPTargets = true
	cfg.RelayNodes.Enabled = true
	cfg.RelayNodes.AutoRegisterToken = poolToken
	h := &relaynode.Handler{CA: f.ca, Runtime: &env.Runtime{
		Config: cfg, Log: slog.New(slog.DiscardHandler), Store: f.st, Settings: settings.New(nil),
	}}

	f.app = fiber.New()
	f.app.Use(func(c fiber.Ctx) error {
		if id := c.Get("X-Project"); id != "" {
			c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: id}})
		}

		return c.Next()
	})
	f.app.Post("/register", h.Register)
	f.app.Get("/my", h.ListMine)
	f.app.Post("/my/:id/approve", h.ApproveMine)
	f.app.Post("/my/:id/suspend", h.SuspendMine)
	f.app.Delete("/my/:id", h.DeleteMine)
	f.app.Post("/admin/:id/suspend", h.Suspend)
	f.app.Post("/admin/:id/lift-suspension", h.LiftSuspension)
	f.app.Delete("/admin/:id", h.Delete)

	return f
}

func seedProject(t *testing.T, db *sql.DB, id string) {
	t.Helper()

	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO projects (id, name, slug, owner_id, created_at)
		VALUES ($1, 'p', $2, NULL, now())`, id, id); err != nil {
		t.Fatalf("seed project: %v", err)
	}
}

func (f *fleet) call(method, path, proj, body string) (int, string) {
	f.t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Project", proj)

	res, err := f.app.Test(req, fiber.TestConfig{Timeout: 0})
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, path, err)
	}

	defer func() { _ = res.Body.Close() }()

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}

	return res.StatusCode, string(raw)
}

type enrolled struct {
	NodeID      string `json:"node_id"`
	Certificate string `json:"certificate"`
}

// enrol registers host with token and returns the status with the
// identity it was given.
func (f *fleet) enrol(token, host string) (int, enrolled, string) {
	f.t.Helper()

	csr, _, err := relayagent.NewKeyAndCSR(host)
	if err != nil {
		f.t.Fatal(err)
	}

	body, err := json.Marshal(map[string]any{"token": token, "csr": csr, "hostname": host, "mode": "listen"})
	if err != nil {
		f.t.Fatal(err)
	}

	code, answer := f.call("POST", "/register", "", string(body))

	var out enrolled
	if code == fiber.StatusCreated {
		if err := json.Unmarshal([]byte(answer), &out); err != nil {
			f.t.Fatal(err)
		}
	}

	return code, out, answer
}

func (f *fleet) mustEnrol(token, host string) enrolled {
	f.t.Helper()

	code, out, answer := f.enrol(token, host)
	if code != fiber.StatusCreated {
		f.t.Fatalf("enrol %s answered %d: %s", host, code, answer)
	}

	return out
}

// A name nobody proved is held inside its own project and nowhere else,
// so a neighbour's node that was never approved cannot keep the owner of
// the name, or the platform, from enrolling.
func TestAnotherProjectsNodeDoesNotHoldAHostname(t *testing.T) {
	f := newFleet(t)

	const host = "relay.owner-b.example.com"
	a := f.mustEnrol(f.tokenA, host)
	b := f.mustEnrol(f.tokenB, host)
	pool := f.mustEnrol(poolToken, host)

	for name, token := range map[string]string{"project": f.tokenA, "pool": poolToken} {
		if code, _, answer := f.enrol(token, strings.ToUpper(host)+"."); code != fiber.StatusConflict {
			t.Errorf("a second node of one %s under one name answered %d: %s", name, code, answer)
		}
	}

	// What makes the shared name safe: each node is accepted on its own
	// certificate alone.
	worker := &relaynode.WorkerIdentity{Authority: f.ca}
	nodes := []enrolled{a, b, pool}
	for i, dialled := range nodes {
		cfg, err := worker.WorkerTLS(t.Context(), dialled.NodeID, host)
		if err != nil {
			t.Fatal(err)
		}

		for j, answering := range nodes {
			leaf, err := relayca.ParseCertificate(answering.Certificate)
			if err != nil {
				t.Fatal(err)
			}

			err = cfg.VerifyConnection(tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}})
			if (err == nil) != (i == j) {
				t.Errorf("dialling node %d, answered by node %d: %v", i, j, err)
			}
		}
	}
}

// The platform's suspension of a project's node is the platform's to
// lift. The project cannot approve the node, or remove it and enrol the
// same host again, and lifting it gives back the project's own status.
func TestAProjectCannotUndoAPlatformSuspension(t *testing.T) {
	f := newFleet(t)

	const host = "relay.tenant.example.com"
	node := f.mustEnrol(f.tokenA, host)

	status := func() string {
		t.Helper()

		code, answer := f.call("GET", "/my", f.projA, "")
		if code != fiber.StatusOK {
			t.Fatalf("list answered %d: %s", code, answer)
		}

		var out struct {
			Nodes []struct {
				Status              string  `json:"status"`
				PlatformSuspendedAt *string `json:"platform_suspended_at"`
			} `json:"relay_nodes"`
		}
		if err := json.Unmarshal([]byte(answer), &out); err != nil || len(out.Nodes) != 1 {
			t.Fatalf("list %s: %v", answer, err)
		}

		if out.Nodes[0].PlatformSuspendedAt != nil {
			return "platform:" + out.Nodes[0].Status
		}

		return out.Nodes[0].Status
	}

	step := func(method, path string, want int, wantStatus string) {
		t.Helper()

		proj := ""
		if strings.HasPrefix(path, "/my") {
			proj = f.projA
		}

		if code, answer := f.call(method, path, proj, ""); code != want {
			t.Fatalf("%s %s answered %d, want %d: %s", method, path, code, want, answer)
		}

		if got := status(); got != wantStatus {
			t.Fatalf("after %s %s the node reads %q, want %q", method, path, got, wantStatus)
		}
	}

	mine, admin := "/my/"+node.NodeID, "/admin/"+node.NodeID

	// The project's own decisions, both ways.
	step("POST", mine+"/approve", 200, "enabled")
	step("POST", mine+"/suspend", 200, "disabled")
	step("POST", mine+"/approve", 200, "enabled")

	step("POST", admin+"/suspend", 200, "platform:disabled")
	step("POST", mine+"/approve", 403, "platform:disabled")
	step("DELETE", mine, 403, "platform:disabled")

	if code, _, answer := f.enrol(f.tokenA, host); code != fiber.StatusForbidden || !strings.Contains(answer, "platform administrator") {
		t.Errorf("enrolling the suspended host again answered %d: %s", code, answer)
	}

	// What delivery asks, and not only the page.
	n, err := f.st.RelayNode.Get(t.Context(), node.NodeID)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := f.st.SMTPServer.Get(t.Context(), f.projA, n.ServerID)
	if err != nil {
		t.Fatal(err)
	}

	group, err := f.st.SMTPServer.ListInGroup(t.Context(), f.projA, srv.GroupID)
	if err != nil || len(group) != 1 || group[0].Status != ssmodel.StatusDisabled {
		t.Errorf("the group delivery reads holds %+v (%v), want the node disabled", group, err)
	}

	step("POST", admin+"/lift-suspension", 200, "enabled")

	// A project suspension under the platform's is still there after it.
	step("POST", admin+"/suspend", 200, "platform:disabled")
	step("POST", mine+"/suspend", 200, "platform:disabled")
	step("POST", admin+"/lift-suspension", 200, "disabled")
	step("POST", mine+"/approve", 200, "enabled")

	// The operator may still remove a suspended node, which ends it.
	step("POST", admin+"/suspend", 200, "platform:disabled")
	if code, answer := f.call("DELETE", admin, "", ""); code != fiber.StatusNoContent {
		t.Fatalf("admin delete answered %d: %s", code, answer)
	}

	again := f.mustEnrol(f.tokenA, host)
	if code, answer := f.call("DELETE", "/my/"+again.NodeID, f.projA, ""); code != fiber.StatusNoContent {
		t.Fatalf("removing a node nobody suspended answered %d: %s", code, answer)
	}

	if left, err := f.st.SMTPServer.Count(t.Context(), f.projA); err != nil || left != 0 {
		t.Errorf("%d server rows left (%v)", left, err)
	}
}
