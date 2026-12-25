// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package inbound

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/eventbus"
	"github.com/yousysadmin/mailyard/internal/core/store"
	dmodel "github.com/yousysadmin/mailyard/internal/models/domain"
	imodel "github.com/yousysadmin/mailyard/internal/models/inbound"
	suppressionmodel "github.com/yousysadmin/mailyard/internal/models/suppression"
)

// fakeDomains serves one verified domain.
type fakeDomains struct{ verified *dmodel.Domain }

func (f *fakeDomains) Get(context.Context, string, string) (*dmodel.Domain, error) { return nil, nil }
func (f *fakeDomains) GetVerifiedByName(_ context.Context, name string) (*dmodel.Domain, error) {
	if f.verified != nil && f.verified.Domain == name {
		return f.verified, nil
	}

	return nil, nil
}

// GetVerifiedCovering accepts the name and anything under it, which
// is what lets an MX on a subdomain deliver to a project that
// verified the apex.
func (f *fakeDomains) GetVerifiedCovering(_ context.Context, name string) (*dmodel.Domain, error) {
	if f.verified == nil {
		return nil, nil
	}

	if name == f.verified.Domain || strings.HasSuffix(name, "."+f.verified.Domain) {
		return f.verified, nil
	}

	return nil, nil
}
func (f *fakeDomains) GetVerifiedCoveringFor(context.Context, string, string) (*dmodel.Domain, error) {
	return nil, nil
}
func (f *fakeDomains) ZoneHolders(context.Context, string, string) ([]*dmodel.Domain, error) {
	return nil, nil
}

func (f *fakeDomains) VerifyOwned(context.Context, *dmodel.Domain, []*dmodel.Domain) ([]*dmodel.Domain, error) {
	return nil, nil
}

func (f *fakeDomains) GetByNameIn(context.Context, string, string) (*dmodel.Domain, error) {
	return nil, nil
}

func (f *fakeDomains) List(context.Context, string) ([]*dmodel.Domain, error) { return nil, nil }
func (f *fakeDomains) VerifiedNames(context.Context) ([]string, error) {
	if f.verified == nil {
		return nil, nil
	}

	return []string{f.verified.Domain}, nil
}
func (f *fakeDomains) VerifiedNamesIn(_ context.Context, projID string) ([]string, error) {
	if f.verified == nil || f.verified.ProjectID != projID {
		return nil, nil
	}

	return []string{f.verified.Domain}, nil
}
func (f *fakeDomains) Put(context.Context, *dmodel.Domain) error    { return nil }
func (f *fakeDomains) Delete(context.Context, string, string) error { return nil }
func (f *fakeDomains) Count(context.Context, string) (int, error)   { return 0, nil }
func (f *fakeDomains) Grant(context.Context, *dmodel.Grant) error   { return nil }
func (f *fakeDomains) Revoke(context.Context, string, string) (bool, error) {
	return false, nil
}
func (f *fakeDomains) ListGrants(context.Context, string, string) ([]*dmodel.Grant, error) {
	return nil, nil
}
func (f *fakeDomains) ListShared(context.Context, string) ([]*dmodel.Shared, error) {
	return nil, nil
}
func (f *fakeDomains) AcceptGrant(context.Context, string, string) (bool, error) { return false, nil }
func (f *fakeDomains) GetShared(context.Context, string, string) (*dmodel.Shared, error) {
	return nil, nil
}

// fakeInbound stores rows in memory.
type fakeInbound struct{ rows []*imodel.Email }

func (f *fakeInbound) Get(context.Context, string, string) (*imodel.Email, error) { return nil, nil }
func (f *fakeInbound) List(context.Context, string, store.InboundFilter) ([]*imodel.Email, error) {
	return f.rows, nil
}
func (f *fakeInbound) Put(_ context.Context, e *imodel.Email) error {
	f.rows = append(f.rows, e)

	return nil
}
func (f *fakeInbound) Delete(context.Context, string, string) error { return nil }
func (f *fakeInbound) FindByDedupHash(_ context.Context, _, h string) (*imodel.Email, error) {
	for _, r := range f.rows {
		if r.DedupHash == h {
			return r, nil
		}
	}

	return nil, nil
}
func (f *fakeInbound) CountByStatus(context.Context, string, *time.Time, *time.Time) (map[string]int, error) {
	return nil, nil
}
func (f *fakeInbound) StorageKeysOlderThan(context.Context, time.Time) ([]string, error) {
	return nil, nil
}
func (f *fakeInbound) StorageKeysForProject(context.Context, string) ([]string, error) {
	return nil, nil
}
func (f *fakeInbound) PurgeOlderThan(context.Context, time.Time) (int64, error) { return 0, nil }
func (f *fakeInbound) ClearContentOlderThan(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// fakeSuppressions suppresses one address and records what the DSN
// pipeline writes back.
type fakeSuppressions struct {
	blocked  string
	recorded []*suppressionmodel.Suppression
}

func (f *fakeSuppressions) List(context.Context, string, store.SuppressionFilter) ([]*suppressionmodel.Suppression, error) {
	return nil, nil
}
func (f *fakeSuppressions) Upsert(_ context.Context, s *suppressionmodel.Suppression) error {
	f.recorded = append(f.recorded, s)

	return nil
}
func (f *fakeSuppressions) UpsertAll(ctx context.Context, sups []*suppressionmodel.Suppression) error {
	for _, s := range sups {
		if err := f.Upsert(ctx, s); err != nil {
			return err
		}
	}

	return nil
}
func (f *fakeSuppressions) Insert(ctx context.Context, s *suppressionmodel.Suppression) (bool, error) {
	return true, f.Upsert(ctx, s)
}
func (f *fakeSuppressions) Delete(context.Context, string, string) (bool, error) { return false, nil }
func (f *fakeSuppressions) PurgeForAddress(context.Context, string, string) (int64, error) {
	return 0, nil
}
func (f *fakeSuppressions) IsSuppressed(_ context.Context, _, email string) (bool, error) {
	return email == f.blocked, nil
}
func (f *fakeSuppressions) FilterSuppressed(_ context.Context, _ string, emails []string) ([]string, []string, error) {
	return emails, nil, nil
}
func (f *fakeSuppressions) IsSuppressedForList(_ context.Context, _, email, _ string) (bool, error) {
	return email == f.blocked, nil
}
func (f *fakeSuppressions) FilterSuppressedForList(_ context.Context, _, _ string, emails []string) ([]string, []string, error) {
	return emails, nil, nil
}
func (f *fakeSuppressions) CountForList(context.Context, string, string) (int, error) {
	return 0, nil
}
func (f *fakeSuppressions) DeleteForList(context.Context, string, string, string) (bool, error) {
	return false, nil
}

func startListener(t *testing.T, blockedSender string) (string, *fakeInbound, *[]string) {
	t.Helper()
	rows := &fakeInbound{}
	var events []string
	svc := &Service{
		Domains:      &fakeDomains{verified: &dmodel.Domain{ID: "dom-1", ProjectID: "proj-1", Domain: "in.example.com", Verified: true}},
		Inbound:      rows,
		Suppressions: &fakeSuppressions{blocked: blockedSender},
		Emit: func(_ context.Context, _, event, _ string, _ any) {
			events = append(events, event)
		},
		Log: slog.New(slog.DiscardHandler),
	}
	b := &Backend{Service: svc, MaxMessageSize: 1 << 20}
	srv := NewServer(b, "127.0.0.1:0", "mx-test", nil)
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	return ln.Addr().String(), rows, &events
}

func deliver(addr, from string, to []string, msg string) error {
	c, err := smtp.Dial(addr)
	if err != nil {
		return err
	}

	defer func() { _ = c.Close() }()
	if err := c.Mail(from); err != nil {
		return err
	}

	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return err
		}
	}

	w, err := c.Data()
	if err != nil {
		return err
	}

	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}

	if err := w.Close(); err != nil {
		return err
	}

	return c.Quit()
}

const inboundMsg = "From: Sender <someone@remote.example>\r\n" +
	"To: support@in.example.com\r\n" +
	"Subject: help please\r\n" +
	"Message-Id: <m1@remote.example>\r\n" +
	"Content-Type: text/plain; charset=UTF-8\r\n" +
	"\r\n" +
	"inbound body\r\n"

func TestInboundAcceptsVerifiedDomain(t *testing.T) {
	addr, rows, events := startListener(t, "")
	if err := deliver(addr, "someone@remote.example", []string{"support@in.example.com"}, inboundMsg); err != nil {
		t.Fatalf("deliver: %v", err)
	}

	if len(rows.rows) != 1 {
		t.Fatalf("stored rows = %d, want 1", len(rows.rows))
	}

	rec := rows.rows[0]
	if rec.ProjectID != "proj-1" || rec.DomainID != "dom-1" {
		t.Errorf("routing = proj %q dom %q", rec.ProjectID, rec.DomainID)
	}

	if rec.Subject != "help please" || !strings.Contains(rec.TextBody, "inbound body") {
		t.Errorf("parsed subject %q body %q", rec.Subject, rec.TextBody)
	}

	if rec.MessageID != "m1@remote.example" {
		t.Errorf("message id = %q", rec.MessageID)
	}

	if len(*events) != 1 || (*events)[0] != "inbound.received" {
		t.Errorf("events = %v", *events)
	}
}

// The sender is the From header, and the envelope MAIL FROM is kept as
// the return path. Return-Path records the envelope, replacing any the
// sender wrote.
func TestInboundSenderIsTheFromHeaderNotTheEnvelope(t *testing.T) {
	addr, rows, _ := startListener(t, "")
	msg := "Return-Path: <forged@remote.example>\r\n" + inboundMsg
	if err := deliver(addr, "bounces@remote.example", []string{"support@in.example.com"}, msg); err != nil {
		t.Fatalf("deliver: %v", err)
	}

	if len(rows.rows) != 1 {
		t.Fatalf("stored rows = %d, want 1", len(rows.rows))
	}

	rec := rows.rows[0]
	if rec.BounceAddress != "bounces@remote.example" {
		t.Errorf("return path = %q, want the envelope", rec.BounceAddress)
	}

	if rec.Sender != "Sender <someone@remote.example>" {
		t.Errorf("sender = %q, want the From header", rec.Sender)
	}

	if got := rec.Headers["Return-Path"]; got != "<bounces@remote.example>" {
		t.Errorf("Return-Path = %q, want the envelope", got)
	}
}

func TestInboundRejectsUnknownDomain(t *testing.T) {
	addr, rows, _ := startListener(t, "")
	err := deliver(addr, "a@remote.example", []string{"x@other.example.com"}, inboundMsg)
	if err == nil || !strings.Contains(err.Error(), "550") {
		t.Errorf("unknown domain must get 550, got %v", err)
	}

	if len(rows.rows) != 0 {
		t.Errorf("nothing must be stored, got %d rows", len(rows.rows))
	}
}

func TestInboundRejectsSuppressedSender(t *testing.T) {
	addr, rows, events := startListener(t, "spammer@remote.example")
	err := deliver(addr, "spammer@remote.example", []string{"support@in.example.com"}, inboundMsg)
	if err == nil || !strings.Contains(err.Error(), "550") {
		t.Errorf("suppressed sender must get 550, got %v", err)
	}

	if len(rows.rows) != 1 || rows.rows[0].Status != imodel.StatusRejected {
		t.Errorf("rejection must be persisted for audit, rows = %+v", rows.rows)
	}

	if len(*events) != 0 {
		t.Errorf("no webhook for rejected mail, events = %v", *events)
	}
}

func TestInboundDuplicateIsIdempotent(t *testing.T) {
	addr, rows, events := startListener(t, "")
	for range 2 {
		if err := deliver(addr, "someone@remote.example", []string{"support@in.example.com"}, inboundMsg); err != nil {
			t.Fatalf("deliver: %v", err)
		}
	}

	if len(rows.rows) != 1 {
		t.Errorf("duplicate message-id must store once, got %d", len(rows.rows))
	}

	if len(*events) != 1 {
		t.Errorf("duplicate must not re-emit, events = %v", *events)
	}
}

// A message that will not parse is stored failed, announced once, and
// a redelivery of the same bytes is the same row.
func TestInboundMalformedStoredAsFailed(t *testing.T) {
	addr, rows, events := startListener(t, "")
	for range 2 {
		if err := deliver(addr, "someone@remote.example", []string{"support@in.example.com"},
			"Content-Type: multipart/mixed\r\n\r\nnot a boundary\r\n"); err != nil {
			t.Fatalf("deliver: %v", err)
		}
	}

	if len(rows.rows) != 1 || rows.rows[0].Status != imodel.StatusFailed {
		t.Fatalf("malformed message must be stored failed once, rows = %+v", rows.rows)
	}

	if len(rows.rows[0].Raw) == 0 {
		t.Error("raw bytes must be retained for failed parses")
	}

	if rows.rows[0].DedupHash == "" {
		t.Error("a failed parse must carry a dedup key")
	}

	if len(*events) != 1 || (*events)[0] != "inbound.received" {
		t.Errorf("a failed parse must be announced once, events = %v", *events)
	}
}

// An arrival reaches the live event stream, which the console reads.
func TestAnArrivalIsPublishedOnTheEventStream(t *testing.T) {
	rows := &fakeInbound{}
	var published []eventbus.Event
	svc := &Service{
		Inbound:      rows,
		Suppressions: &fakeSuppressions{},
		Publish:      func(e eventbus.Event) { published = append(published, e) },
		Log:          slog.New(slog.DiscardHandler),
	}
	d := &dmodel.Domain{ID: "dom-1", ProjectID: "proj-1", Domain: "in.example.com", Verified: true}

	if _, err := svc.Ingest(t.Context(), d, "", []string{"support@in.example.com"},
		[]byte(inboundMsg), Conn{}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	if len(published) != 1 || published[0].Type != eventbus.TypeInboundReceived ||
		published[0].ProjectID != "proj-1" {
		t.Fatalf("published = %+v, want one email.inbound.received for proj-1", published)
	}
}

// With the refusal on, a From nobody can read is refused, and the row
// says why. With it off the message is stored as before. No case asks
// DNS anything.
func TestAnUnreadableFromIsRefusedOnlyWhenAskedTo(t *testing.T) {
	d := &dmodel.Domain{ID: "dom-1", ProjectID: "proj-1", Domain: "in.example.com", Verified: true}
	for _, reject := range []bool{true, false} {
		rows := &fakeInbound{}
		svc := &Service{
			Inbound: rows, Suppressions: &fakeSuppressions{},
			RejectOnDMARCFail: reject, Log: slog.New(slog.DiscardHandler),
		}

		_, err := svc.Ingest(t.Context(), d, "", []string{"support@in.example.com"},
			[]byte("From: Bank <\r\nSubject: x\r\n\r\nhi\r\n"), Conn{})
		if errors.Is(err, ErrDMARCFail) != reject || len(rows.rows) != 1 {
			t.Fatalf("reject=%v: %v with %d rows", reject, err, len(rows.rows))
		}

		if reject && !strings.Contains(rows.rows[0].ErrorMessage, "could not be read") {
			t.Errorf("the refusal says %q", rows.rows[0].ErrorMessage)
		}
	}
}

// The verdict in the stored headers is ours alone, however the sender
// spelled the name of its own.
func TestASuppliedVerdictIsReplacedInAnySpelling(t *testing.T) {
	rows := &fakeInbound{}
	svc := &Service{Inbound: rows, Suppressions: &fakeSuppressions{}, Log: slog.New(slog.DiscardHandler)}
	d := &dmodel.Domain{ID: "dom-1", ProjectID: "proj-1", Domain: "in.example.com", Verified: true}
	raw := "Authentication-Results : mx; dmarc=pass header.from=bank.example\r\nReturn-Path\t: <ceo@bank.example>\r\n" +
		"Subject: x\r\n\r\nhi\r\n"
	if _, err := svc.Ingest(t.Context(), d, "", []string{"support@in.example.com"}, []byte(raw), Conn{}); err != nil {
		t.Fatal(err)
	}

	for name, value := range rows.rows[0].Headers {
		if strings.Contains(value, "bank.example") {
			t.Errorf("%q: %q was kept from the sender", name, value)
		}
	}
}
