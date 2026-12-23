// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package keyexpiry

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	nmodel "github.com/yousysadmin/mailyard/internal/models/notification"
	smodel "github.com/yousysadmin/mailyard/internal/models/sender"
)

type fakeStore struct{ rows []*smodel.SigningKey }

func (f *fakeStore) SigningExpiringBefore(context.Context, time.Time) ([]*smodel.SigningKey, error) {
	return f.rows, nil
}

type fakeMail struct {
	sent map[string]int
	last string
	err  error
}

func (m *fakeMail) Enabled() bool { return true }
func (m *fakeMail) Send(_ context.Context, to []string, subject, _, text string) error {
	if m.err != nil {
		return m.err
	}

	if m.sent == nil {
		m.sent = map[string]int{}
	}

	m.sent[to[0]]++
	m.last = subject + "\n" + text

	return nil
}

func key(project, email string, d time.Duration) *smodel.SigningKey {
	return &smodel.SigningKey{
		ProjectID: project, SenderEmail: email, Kind: "smime", NotAfter: new(time.Now().Add(d)),
	}
}

func checker(rows []*smodel.SigningKey, mail *fakeMail) *Checker {
	return &Checker{
		Store: &fakeStore{rows: rows},
		Mail:  mail,
		Recipients: func(_ context.Context, project string) ([]string, error) {
			return []string{"owner-of-" + project + "@example.com"}, nil
		},
		Log: slog.New(slog.DiscardHandler),
	}
}

// Each project hears about its own keys and a quiet installation hears
// nothing.
func TestEachProjectIsMailedAboutItsOwnKeys(t *testing.T) {
	mail := &fakeMail{}
	if err := checker(nil, mail).Run(t.Context()); err != nil || len(mail.sent) != 0 {
		t.Fatalf("quiet sweep: %v, mailed %v", err, mail.sent)
	}

	c := checker([]*smodel.SigningKey{
		key("p1", "billing@one.example", 3*24*time.Hour),
		key("p1", "sales@one.example", 20*24*time.Hour),
		key("p2", "hello@two.example", -24*time.Hour),
	}, mail)
	for range 3 {
		if err := c.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if mail.sent["owner-of-p1@example.com"] != 1 || mail.sent["owner-of-p2@example.com"] != 1 {
		t.Errorf("mailed %v, want one each", mail.sent)
	}

	if !strings.Contains(mail.last, "EXPIRED") && !strings.Contains(mail.last, "within a week") {
		t.Errorf("the digest does not carry the urgency:\n%s", mail.last)
	}
}

// A key nobody renews is mailed about as it comes closer, not every day
// of the month before it runs out and every day after.
func TestAKeyIsMailedAboutOncePerStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mail := &fakeMail{}
		c := checker([]*smodel.SigningKey{key("p1", "billing@one.example", 30*24*time.Hour-time.Hour)}, mail)

		// Sixty days of the job's own six hour round.
		for range 60 * 4 {
			if err := c.Run(t.Context()); err != nil {
				t.Fatal(err)
			}

			time.Sleep(6 * time.Hour)
		}

		if got := mail.sent["owner-of-p1@example.com"]; got != 4 {
			t.Errorf("mailed %d times over sixty days, want 4", got)
		}
	})
}

// A digest that did not leave is owed until it does.
func TestADigestThatFailedIsSentOnTheNextRun(t *testing.T) {
	mail := &fakeMail{err: errors.New("no route")}
	c := checker([]*smodel.SigningKey{key("p1", "billing@one.example", 3*24*time.Hour)}, mail)
	if err := c.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	mail.err = nil
	for range 2 {
		if err := c.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if got := mail.sent["owner-of-p1@example.com"]; got != 1 {
		t.Errorf("mailed %d times once the mail worked, want 1", got)
	}
}

type fakeNotify struct{ filed []*nmodel.Notification }

func (f *fakeNotify) RaiseInConsole(_ context.Context, n *nmodel.Notification) {
	f.filed = append(f.filed, n)
}

// The console hears about it even where platform mail is off, one
// notification per project, an error once anything has expired.
func TestEachProjectGetsOneConsoleNotification(t *testing.T) {
	notes := &fakeNotify{}
	c := checker([]*smodel.SigningKey{
		key("p1", "a@one.test", 10*24*time.Hour),
		key("p1", "b@one.test", -time.Hour),
		key("p2", "c@two.test", 20*24*time.Hour),
	}, nil)
	c.Mail = nil
	c.Notify = notes

	if err := c.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(notes.filed) != 2 {
		t.Fatalf("filed %d, want one per project", len(notes.filed))
	}

	for _, n := range notes.filed {
		want := nmodel.SeverityWarning
		if n.ProjectID == "p1" {
			want = nmodel.SeverityError
		}

		if n.Severity != want || n.Type != nmodel.TypeSigningKeyExpiry {
			t.Errorf("%s: type %q severity %q, want %q", n.ProjectID, n.Type, n.Severity, want)
		}
	}
}
