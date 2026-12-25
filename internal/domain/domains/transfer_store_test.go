// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package domains

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	coreaudit "github.com/yousysadmin/mailyard/internal/core/audit"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/notify"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/internal/domain/notification"
	"github.com/yousysadmin/mailyard/internal/domain/plan"
	amodel "github.com/yousysadmin/mailyard/internal/models/audit"
	dmodel "github.com/yousysadmin/mailyard/internal/models/domain"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
)

// zoneFixture drives claim and verify through the handlers over a DNS
// answered from maps.
type zoneFixture struct {
	t    *testing.T
	s    *Store
	h    *Handler
	txt  map[string][]string
	down map[string]bool

	// lost is every audit event the handlers recorded, readable once
	// the recorder is closed.
	lost *lostEvents
}

// lostEvents is an audit sink that keeps what it is given.
type lostEvents struct {
	mu   sync.Mutex
	seen []*amodel.Event
}

func (l *lostEvents) Put(_ context.Context, e *amodel.Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.seen = append(l.seen, e)

	return nil
}

func newZoneFixture(t *testing.T) *zoneFixture {
	t.Helper()
	s, ps := grantStore(t)
	s.crypto = crypto.New("a-test-encryption-key-of-32-byte")
	f := &zoneFixture{t: t, s: s, txt: map[string][]string{}, down: map[string]bool{}, lost: &lostEvents{}}
	st := &store.Store{Domain: s, Project: ps, Plan: plan.NewStore(s.DB()), Notification: notification.NewStore(s.DB())}
	log := slog.New(slog.DiscardHandler)
	f.h = &Handler{
		Runtime: &env.Runtime{
			Config: &env.Config{},
			Store:  st,
			Audit:  coreaudit.New(f.lost, log),
			Notify: &notify.Raiser{Store: st, Log: log},
		},
		Lookup: func(_ context.Context, name string) ([]string, error) {
			if f.down[name] {
				return nil, &net.DNSError{Err: "server misbehaving", Name: name, IsTemporary: true}
			}

			if records, ok := f.txt[name]; ok {
				return records, nil
			}

			return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
		},
	}

	return f
}

func (f *zoneFixture) call(projID, path, body string) int {
	f.t.Helper()
	a := fiber.New()
	a.Use(func(c fiber.Ctx) error {
		c.Locals(domain.ContextKey, &domain.RequestContext{Project: &projmodel.Project{ID: projID}})

		return c.Next()
	})
	a.Post("/domains", f.h.Create)
	a.Post("/domains/:id/verify", f.h.Verify)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := a.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		f.t.Fatal(err)
	}

	_ = res.Body.Close()

	return res.StatusCode
}

// claim creates name in projID through the API.
func (f *zoneFixture) claim(projID, name string) *dmodel.Domain {
	f.t.Helper()
	if code := f.call(projID, "/domains", `{"domain":"`+name+`"}`); code != http.StatusCreated {
		f.t.Fatalf("claiming %s: %d, want 201", name, code)
	}

	d, err := f.s.GetByNameIn(f.t.Context(), projID, name)
	if err != nil || d == nil {
		f.t.Fatalf("%s after the claim: %v %v", name, d, err)
	}

	return d
}

func (f *zoneFixture) verify(d *dmodel.Domain, want int) {
	f.t.Helper()
	if code := f.call(d.ProjectID, "/domains/"+d.ID+"/verify", ""); code != want {
		f.t.Fatalf("verifying %s for %s: %d, want %d", d.Domain, d.ProjectID, code, want)
	}
}

func (f *zoneFixture) publish(ds ...*dmodel.Domain) {
	clear(f.txt)
	for _, d := range ds {
		f.txt[d.Domain] = append(f.txt[d.Domain], d.TXTRecordValue())
	}
}

func (f *zoneFixture) row(d *dmodel.Domain) *dmodel.Domain {
	f.t.Helper()
	got, err := f.s.Get(f.t.Context(), d.ProjectID, d.ID)
	if err != nil || got == nil {
		f.t.Fatalf("%s is gone from its project: %v", d.Domain, err)
	}

	return got
}

// owner is the project name routes to, or "".
func (f *zoneFixture) owner(name string) string {
	f.t.Helper()
	d, err := f.s.GetVerifiedCovering(f.t.Context(), name)
	if err != nil {
		f.t.Fatal(err)
	}

	if d == nil {
		return ""
	}

	return d.ProjectID
}

// A domain that changed hands goes to the project that proves it, and
// only once DNS says the former owner's record is gone. Every refusal on
// the way changes nothing.
func TestAZoneMovesToTheProjectThatProvesIt(t *testing.T) {
	f := newZoneFixture(t)
	ctx := t.Context()
	old := f.claim(ownerProj, "lost.example")
	f.publish(old)
	f.verify(old, http.StatusOK)
	oldSub := f.claim(ownerProj, "mail.lost.example")
	f.publish(old, oldSub)
	f.verify(oldSub, http.StatusOK)

	if err := f.s.Grant(ctx, &dmodel.Grant{DomainID: old.ID, ProjectID: thirdProj}); err != nil {
		t.Fatal(err)
	}

	if ok, err := f.s.AcceptGrant(ctx, old.ID, thirdProj); !ok || err != nil {
		t.Fatal(ok, err)
	}

	claim := f.claim(granteeProj, "lost.example")
	standing := func(when string) {
		t.Helper()
		if got := f.row(old); !got.Verified || !got.CanSign() || f.owner("lost.example") != ownerProj {
			t.Fatalf("%s: the holder lost its domain", when)
		}

		if f.row(claim).Verified {
			t.Fatalf("%s: the claim is verified", when)
		}
	}

	f.publish(old, oldSub)
	f.verify(claim, http.StatusConflict)
	standing("a claim that proves nothing")

	f.publish()
	f.verify(claim, http.StatusConflict)
	standing("nobody's record is published")

	f.publish(old, oldSub, claim)
	f.verify(claim, http.StatusConflict)
	standing("both records are published")

	f.publish(oldSub, claim)
	f.verify(claim, http.StatusConflict)
	standing("the record of a name below is published")

	f.publish(claim)
	f.down[oldSub.Domain] = true
	f.verify(claim, http.StatusServiceUnavailable)
	standing("no answer about a holder")

	clear(f.down)
	f.verify(claim, http.StatusOK)
	if got := f.row(claim); !got.CanSign() {
		t.Errorf("the new owner cannot sign: %+v", got)
	}

	for _, name := range []string{"lost.example", "mail.lost.example"} {
		if got := f.owner(name); got != granteeProj {
			t.Errorf("%s belongs to %q, want the project that proved it", name, got)
		}

		for _, projID := range []string{ownerProj, thirdProj} {
			if d, err := f.s.GetVerifiedCoveringFor(ctx, name, projID); err != nil || d != nil {
				t.Errorf("%s still sends as %s: %v", projID, name, err)
			}
		}
	}

	// The former owner keeps unverified claims, with no key and no shares.
	for _, d := range []*dmodel.Domain{old, oldSub} {
		if got := f.row(d); got.Verified || got.DKIMPrivateKey != "" || got.DKIMPublicKey != "" || got.DKIMVerified {
			t.Errorf("%s in the former project: %+v", d.Domain, got)
		}
	}

	if grants, err := f.s.ListGrants(ctx, ownerProj, old.ID); err != nil || len(grants) != 0 {
		t.Errorf("the grants survived: %v %v", grants, err)
	}

	f.verify(old, http.StatusConflict)

	// It is told, once per domain, and not who has them now. The refused
	// attempts above told nobody anything.
	f.h.Runtime.Audit.Close(5 * time.Second)
	var names []string
	for _, e := range f.lost.seen {
		if e.Type != amodel.TypeDomainLost || e.Category != amodel.CategoryProject || e.ProjectID != ownerProj ||
			e.ActorID != "" || strings.Contains(e.Detail, granteeProj) {
			t.Errorf("recorded %+v", e)
		}

		name, _, _ := strings.Cut(e.Detail, " ")
		names = append(names, name)
	}

	slices.Sort(names)
	if !slices.Equal(names, []string{"lost.example", "mail.lost.example"}) {
		t.Errorf("the former project was told about %v", names)
	}

	for projID, want := range map[string]int{ownerProj: 2, granteeProj: 0, thirdProj: 0} {
		if n, err := f.h.Runtime.Store.Notification.CountUnread(ctx, projID); err != nil || n != want {
			t.Errorf("%s has %d notifications (%v), want %d", projID, n, err, want)
		}
	}
}

// A proof of a name inside the zone takes that name and not the zone:
// whoever was delegated mail.example.com does not control example.com.
func TestAProofBelowDoesNotTakeTheParent(t *testing.T) {
	f := newZoneFixture(t)
	parent := f.claim(ownerProj, "parent.example")
	f.publish(parent)
	f.verify(parent, http.StatusOK)

	child := f.claim(granteeProj, "mail.parent.example")
	f.publish(parent, child)
	f.verify(child, http.StatusConflict)

	f.publish(child)
	f.verify(child, http.StatusOK)
	if got := f.row(parent); !got.CanSign() || f.owner("parent.example") != ownerProj {
		t.Errorf("the parent was taken with a proof of a name below it: %+v", got)
	}

	if got := f.owner("mail.parent.example"); got != granteeProj {
		t.Errorf("the proved name belongs to %q", got)
	}
}

// What the caller read before the DNS lookups may be old by the time it
// writes. A holder it did not check, or one that was checked again since,
// refuses the transfer, and a save of a stale row brings nothing back.
func TestATransferIsDecidedOnTheRowsAsTheyAre(t *testing.T) {
	f := newZoneFixture(t)
	ctx := t.Context()
	old := f.claim(ownerProj, "race.example")
	f.publish(old)
	f.verify(old, http.StatusOK)
	claim := f.claim(granteeProj, "race.example")

	holders, err := f.s.ZoneHolders(ctx, "race.example", granteeProj)
	if err != nil || len(holders) != 1 {
		t.Fatalf("ZoneHolders = %v %v", holders, err)
	}

	if _, err := f.s.VerifyOwned(ctx, claim, nil); !errors.Is(err, ErrZoneTaken) {
		t.Errorf("a holder nobody checked: %v, want ErrZoneTaken", err)
	}

	f.verify(old, http.StatusOK)
	if _, err := f.s.VerifyOwned(ctx, claim, holders); !errors.Is(err, ErrZoneTaken) {
		t.Errorf("a holder that verified again since: %v, want ErrZoneTaken", err)
	}

	stale := f.row(old)
	if holders, err = f.s.ZoneHolders(ctx, "race.example", granteeProj); err != nil {
		t.Fatal(err)
	}

	if taken, err := f.s.VerifyOwned(ctx, claim, holders); err != nil || len(taken) != 1 {
		t.Fatalf("VerifyOwned = %v %v, want the one holder taken", taken, err)
	}

	if err := f.s.Put(ctx, stale); err != nil {
		t.Fatal(err)
	}

	if f.row(old).Verified {
		t.Error("a stale save gave the verification back")
	}
}
